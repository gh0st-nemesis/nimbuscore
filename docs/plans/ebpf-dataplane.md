# Plan : dataplane eBPF

État : **plan, aucun code**. Il vise trois promesses du document de conception que NimbusCore ne
tient pas encore : des politiques réseau réellement appliquées (refus par défaut), le chiffrement du
trafic entre nœuds, et un mesh sans sidecar.

## Point de départ

- Les pods utilisent le **réseau de l'hôte** (`--net-host`) : ils partagent l'adresse IP de leur
  nœud et se distinguent seulement par leur port.
- Les `NetworkPolicy` sont stockées et `internal/netpolicy` sait dire si un flux est autorisé, mais
  rien ne consulte cette décision.
- Les Services passent par le proxy NodePort de l'agent (couche 4, espace utilisateur, avec
  répartition, nouvelle tentative et circuit breaker).

## Prérequis : un réseau par pod (étape 0)

Une politique réseau s'écrit « tel pod peut parler à tel pod ». Avec le réseau de l'hôte, le noyau
ne voit qu'une adresse par nœud : impossible de distinguer deux pods d'un même nœud, ni de leur
appliquer des règles différentes de manière fiable. Avant tout programme eBPF, il faut donc :

1. **Un espace de noms réseau par pod.** L'agent crée une paire veth (une extrémité dans le pod,
   l'autre sur l'hôte) au lancement du conteneur, via netlink (`github.com/vishvananda/netlink`),
   et passe le namespace à containerd dans la spec OCI.
2. **De l'IPAM.** Chaque nœud reçoit un sous-réseau (par exemple un /24 pris dans un /16 de
   cluster), attribué par l'apiserver dans `NodeStatus` ; l'agent distribue les adresses de ce
   sous-réseau à ses pods et les publie dans `PodStatus`.
3. **Le routage entre nœuds.** Routes statiques vers le sous-réseau de chaque nœud (même réseau
   L2), ou encapsulation (VXLAN/Geneve) sinon. La version WireGuard (plus bas) fait les deux à la
   fois.
4. **Migration.** Une option par déploiement (`host_network: true`) garde l'ancien mode, et reste
   le défaut tant que l'étape 0 n'est pas stabilisée.

C'est l'étape la plus lourde et la plus risquée ; tout le reste en dépend.

## Architecture eBPF

Bibliothèque : `github.com/cilium/ebpf`, en Go pur. Programmes en C, compilés et embarqués avec
`bpf2go` (génère le code Go de chargement des programmes et des maps). L'agent charge les
programmes au démarrage et met à jour les maps à chaque changement d'état reçu de l'apiserver.

### Identités de sécurité

Comme Cilium, raisonner en identités plutôt qu'en adresses : chaque combinaison distincte de labels
reçoit un numéro (attribué par l'apiserver et répliqué dans Raft). L'agent tient une map
`ip → identité` pour tous les pods du cluster.

### Politiques réseau (refus par défaut)

- Programme **TC** (`tc ingress`/`egress`) sur la veth côté hôte de chaque pod.
- Map `policy[(identité source, identité destination, protocole, port)] → autoriser`, calculée par
  l'agent à partir des `NetworkPolicy` avec la logique existante de `internal/netpolicy`
  (sélecteurs, ports, protocoles).
- Suivi de connexion minimal (map LRU) pour laisser passer les réponses.
- Compteurs de refus exportés en métriques OpenTelemetry.
- Mode « audit » d'abord (on compte ce qui serait refusé sans le refuser), puis application.

### Services sans proxy

- Programme **cgroup `connect4`/`sendmsg4`** : quand un pod se connecte à l'adresse virtuelle d'un
  Service, l'adresse de destination est réécrite vers un pod du Service, avant même la création du
  paquet. Plus de proxy en espace utilisateur sur le chemin des données.
- Map `service → liste des endpoints`, mise à jour par l'agent ; la logique de circuit breaker
  actuelle devient l'éviction d'un endpoint de cette liste.
- Le proxy NodePort actuel reste pour le trafic venant de l'extérieur du cluster.

### Chiffrement entre nœuds

- Une interface WireGuard par nœud (`golang.zx2c4.com/wireguard/wgctrl`), clés générées par
  l'agent et publiées dans `NodeStatus` (clé publique uniquement).
- Les routes vers les sous-réseaux des autres nœuds passent par cette interface : tout le trafic
  entre pods de nœuds différents est chiffré, sans rien changer aux applications.

### Mesh sans sidecar

Avec les identités et la réécriture au `connect`, on peut ensuite ajouter des métriques par Service
et par paire d'identités, et des reprises au niveau des connexions. Le mTLS applicatif (identité
SPIFFE par pod) demande en plus une terminaison TLS transparente : à traiter après tout le reste.

## Étapes et critères de fin

| Étape | Contenu | Fini quand |
|---|---|---|
| 0 | Réseau par pod, IPAM, routage | Deux pods d'un même nœud et de nœuds différents se joignent par leur IP ; `host_network` reste possible |
| 1 | Chargement eBPF dans l'agent, maps d'identités | L'agent charge et décharge proprement ses programmes ; état visible par une commande de debug |
| 2 | Politiques en mode audit | Les refus potentiels apparaissent dans les métriques, rien n'est bloqué |
| 3 | Politiques appliquées | Un namespace sans politique est fermé par défaut (option de cluster) |
| 4 | Services via `connect4` | Les Services fonctionnent sans proxy ; NodePort inchangé |
| 5 | WireGuard | Le trafic entre nœuds est chiffré (vérifiable par capture) |

## Tests

- Tests unitaires des calculs de maps (politiques → entrées), sans noyau.
- Tests d'intégration en VM Linux (noyau ≥ 5.10) : la CI GitHub Actions le permet sur les runners
  Ubuntu avec les droits root ; au besoin, VM dédiée (QEMU) pilotée par le workflow.
- Banc de trois nœuds (VM) pour le routage, WireGuard et les Services.

## Risques

- **Noyau** : les fonctions nécessaires (cgroup `connect4`, TC avec BTF/CO-RE) imposent un noyau
  récent ; vérifier au démarrage de l'agent et refuser clairement sinon.
- **Taille du chantier** : l'étape 0 change le modèle réseau de tous les pods ; à faire derrière
  une option, sur un cluster de test, longtemps avant d'en faire le défaut.
- **Compétences** : le C eBPF et le vérificateur du noyau demandent une expertise spécifique ;
  réutiliser autant que possible des programmes éprouvés plutôt que tout écrire.
