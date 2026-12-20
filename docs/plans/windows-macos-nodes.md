# Plan : nœuds Windows et macOS

État : **plan, aucun code**. Aujourd'hui seuls les workers Linux amd64 sont pris en charge.

## Ce qui dépend de Linux dans l'agent

| Composant | Dépendance Linux |
|---|---|
| Lancement des conteneurs | containerd avec runc, spec OCI Linux (namespaces, capabilities, seccomp) |
| Réseau des pods | réseau de l'hôte (`--net-host`) |
| Volumes | bind mounts, montage NFS (`mount -t nfs`, `/proc/self/mountinfo`) |
| Builds depuis Git | buildkitd avec le worker containerd |
| Métriques | gopsutil (portable), mémoire des conteneurs via les cgroups |
| Packaging | .deb, services systemd |

`nimbusctl` et l'apiserver compilent déjà pour Windows (la CI le vérifie). Seul l'agent est en jeu.

## Windows : containerd + HCS

containerd fonctionne nativement sur Windows Server, avec `runhcs` à la place de `runc` : c'est la
même architecture qu'aujourd'hui, et le client Go de containerd que l'agent utilise déjà reste le
même. Le module `github.com/Microsoft/hcsshim` est d'ailleurs déjà dans les dépendances
indirectes.

### Ce qui change

1. **Spec OCI Windows.** Construire une spec avec la section `windows` (et non `linux`) : pas de
   capabilities ni de seccomp ; isolation `process` ou `hyperv`. Les règles d'admission de
   sécurité (capabilities, privileged) doivent savoir qu'elles ne s'appliquent pas, ou avoir un
   équivalent.
2. **Images.** Une image Windows doit correspondre à la version de Windows du nœud (en isolation
   `process`). Le scheduler doit donc connaître l'OS et la version de chaque nœud : ajouter
   `os`/`os_version` à `NodeStatus`, et un sélecteur d'OS au `PodSpec`, que l'admission remplit par
   défaut à `linux`.
3. **Réseau.** Le réseau de l'hôte n'existe pas tel quel. Utiliser HNS (Host Networking Service,
   via `hcsshim/hcn`) avec un réseau NAT par nœud et un endpoint par pod, puis publier les ports
   comme le fait le proxy NodePort actuel.
4. **Volumes.** Bind mounts Windows (dossiers NTFS). NFS : client NFS de Windows, ou SMB à la
   place ; à décider.
5. **Builds Git.** Le support Windows de BuildKit est encore limité : désactiver les builds depuis
   Git sur les nœuds Windows dans un premier temps (le scheduler les envoie sur Linux).
6. **Service et packaging.** Service Windows (`golang.org/x/sys/windows/svc`) et installeur MSI ;
   chemins de données sous `C:\ProgramData\NimbusCore`.

### Étapes

| Étape | Contenu | Fini quand |
|---|---|---|
| 1 | OS et version dans `NodeStatus`, sélecteur d'OS dans le scheduler | Un pod Linux n'est jamais placé sur un nœud Windows et inversement |
| 2 | Agent compilé pour Windows, spec OCI Windows, isolation process | Un conteneur `nanoserver` démarre, ses logs remontent |
| 3 | Réseau HNS, NodePort | Un Service atteint un pod Windows depuis un autre nœud |
| 4 | Volumes locaux, service Windows, MSI | Installation et mise à jour sans intervention manuelle |

Tests : runners GitHub Actions `windows-2022`, qui fournissent Windows Server avec la prise en
charge des conteneurs.

## macOS : une VM Linux gérée

macOS n'a pas de conteneurs natifs : il n'existe pas d'équivalent de runc ou de HCS. Comme Docker
Desktop, la seule voie réaliste est une VM Linux légère dans laquelle tourne un agent Linux normal.

1. **VM.** Utiliser le framework Virtualization d'Apple (via Lima ou `vz`) pour démarrer une VM
   Linux minimale avec containerd, au lancement d'un petit programme `nimbus-agent-macos`.
2. **Agent.** L'agent Linux tourne tel quel dans la VM ; c'est lui qui s'enregistre comme nœud.
   Le programme macOS ne fait que gérer la VM (démarrage, arrêt, ressources allouées).
3. **Réseau.** Rediriger les ports NodePort de la VM vers l'hôte macOS (redirection de ports de
   Lima), pour que les Services restent joignables à l'adresse du Mac.
4. **Volumes.** Partage de dossiers de la VM (virtiofs) pour les volumes locaux.
5. **Usage visé.** Développement local et tests, pas la production : la documentation doit le
   dire clairement.

Étapes : (1) VM + agent Linux s'enregistrant comme nœud ; (2) redirection des ports ; (3)
installeur (`.pkg` ou formule Homebrew).

## Ordre conseillé

Windows d'abord (il y a une vraie demande de production et la base containerd existe), macOS
ensuite (confort de développement). Les deux supposent l'étape 1 Windows (OS dans les nœuds et le
scheduler), utile seule : elle prépare aussi le support ARM64.
