<p align="center">
  <img src="docs/nimbus.png" alt="NimbusCore" width="280">
</p>

<h1 align="center">NimbusCore</h1>
<p align="center"><b>Orchestrateur de conteneurs, en Go, façon Kubernetes</b></p>

<p align="center">
  <a href="https://github.com/gh0st-nemesis/nimbuscore/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/gh0st-nemesis/nimbuscore/actions/workflows/ci.yml/badge.svg"></a>
  <a href="https://github.com/gh0st-nemesis/nimbuscore/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/gh0st-nemesis/nimbuscore?label=release&color=blue"></a>
  <img alt="Go" src="https://img.shields.io/badge/Go-1.25-00ADD8?logo=go&logoColor=white">
  <img alt="Status" src="https://img.shields.io/badge/status-alpha-orange">
  <img alt="Platform" src="https://img.shields.io/badge/platform-linux%2Famd64-lightgrey">
  <img alt="containerd" src="https://img.shields.io/badge/requires-containerd-575757?logo=containerd&logoColor=white">
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-Apache%202.0-blue.svg"></a>
</p>

---

## Installer

Un `.deb` autonome (aucun besoin de Go ni de git sur la machine cible) :

```bash
curl -LO https://github.com/gh0st-nemesis/nimbuscore/releases/latest/download/nimbuscore_0.1.0_amd64.deb
sudo dpkg -i nimbuscore_0.1.0_amd64.deb
```

L'installation **demande le rôle de la machine** (`master` ou `worker`) et n'active que le service
correspondant — ça évite d'activer un agent sur le control plane ou l'inverse par erreur. Choisir
`worker` installe aussi containerd automatiquement si absent (`apt install containerd`). Sans
terminal interactif (script, CI, install à distance non-interactive), aucun rôle n'est présumé :
aucun service n'est activé tant que tu n'as pas relancé `sudo dpkg-reconfigure nimbuscore` ou activé
le bon toi-même.

> `nimbus-agent` tourne en root sur les nœuds `worker` (comme un vrai kubelet) : il pilote
> containerd directement via son client Go officiel (pas de binaire `ctr` shell-outé), et
> démarrer un conteneur implique des opérations de montage overlay qui demandent
> `CAP_SYS_ADMIN`+`CAP_DAC_OVERRIDE` — en pratique proche de root de toute façon.
> `nimbus-apiserver`, lui, tourne sous un utilisateur système dédié non-root (`nimbuscore`).

## Démarrer un cluster

Sur la machine qui sera le control plane (rôle `master` choisi à l'install) :

```bash
sudo nano /etc/nimbuscore/apiserver.env   # remplacer les CHANGEME (join-token, mot de passe dashboard)
sudo systemctl start nimbus-apiserver
```

Un dashboard web natif est servi sur `:8080` (`http://<ip-du-control-plane>:8080/`, identifiant
`admin` par défaut) — nodes, pods, deployments, services et coûts FinOps, rafraîchi toutes les 5s.

- `nimbus-apiserver` refuse de démarrer sans `-dashboard-password` (ou si un `CHANGEME` traîne
  encore dans `apiserver.env`). Pour du développement local uniquement :
  `-dashboard-insecure-no-auth`. Pour désactiver complètement le dashboard : `-dashboard-addr=`.
- Après 5 mots de passe erronés en 15 min, une IP est bloquée 15 min.
- Pour servir en HTTPS : `-dashboard-tls-cert=<cert.pem> -dashboard-tls-key=<key.pem>` (le cookie
  de session est alors marqué `Secure`).
- Les sessions survivent à un redémarrage de l'apiserver et sont valides sur toutes les répliques
  (la clé de signature est dérivée de la clé de données du cluster).

Sur chaque machine qui exécutera des pods (rôle `worker` choisi à l'install) :

```bash
sudo nano /etc/nimbuscore/agent.env       # node-name, control-plane-addr, même join-token
sudo systemctl start nimbus-agent
```

Configurer le client :

```bash
nimbusctl config set-context --control-plane-addr=<ip-du-control-plane>:7443 --join-token=<ton-token>
nimbusctl get nodes
```

## Déployer depuis un repo Git

Le dashboard peut construire et déployer directement depuis un repo Git — **pas besoin de
Dockerfile** : si le repo n'en a pas, la techno est détectée automatiquement (`package.json` →
Node.js, sinon `index.html` → site statique servi par nginx). Pour les apps Node.js qui déclarent un
script `"build"` (Next.js, Vite, Create React App, ...), ce build est exécuté avant le démarrage —
avec les devDependencies installées le temps du build, puis retirées de l'image finale. Les autres
stacks échouent avec un message clair plutôt que de déployer silencieusement un conteneur cassé.

### Connexion GitHub

Pour éviter de coller l'URL du repo à chaque déploiement, une connexion **GitHub OAuth** optionnelle
permet de choisir le repo (public ou privé) dans une liste, directement dans le formulaire de
déploiement :

1. Créer une OAuth App sur `github.com/settings/developers`, avec pour callback URL
   `http://<ip-du-control-plane>:8080/auth/github/callback`.
2. Ajouter les identifiants à `/etc/nimbuscore/apiserver.env`, à la suite de
   `NIMBUS_APISERVER_ARGS` :
   ```
   -github-oauth-client-id=<client-id> -github-oauth-client-secret=<client-secret>
   ```
3. `sudo systemctl restart nimbus-apiserver`, puis bouton **Connect GitHub** dans le formulaire
   « Deploy from Git repo ».

Une fois connecté, le token GitHub stocké sert aussi à cloner automatiquement les repos privés
choisis dans la liste (pas besoin de coller un token à la main). Sans cette configuration, la
fonctionnalité reste simplement invisible et l'URL du repo se saisit à la main (comportement par
défaut, aucune app GitHub requise) — les repos publics se clonent alors sans authentification.

## Stockage persistant

Un déploiement peut monter un volume persistant (namespace + nom réutilisés comme identifiant), à
cocher dans le formulaire de déploiement du dashboard avec un chemin de montage (ex.
`/usr/share/nginx/html`). Les déploiements avec stockage persistant sont limités à **1 réplica**
(le volume vit sur un seul nœud). Le contenu est éditable directement depuis l'onglet **Files** du
dashboard (lecture/écriture/suppression de fichiers), sans redéployer le conteneur.

Pour partager des données entre plusieurs réplicas (ou nœuds), utiliser un volume NFS, à créer
avec `nimbusctl apply` puis à monter comme les autres :

```json
{"kind":"Volume","metadata":{"name":"shared","namespace":"default"},
 "spec":{"nfs":{"server":"nas.lan","path":"/exports/app"}}}
```

Les workers ont alors besoin d'un client NFS (`apt install nfs-common`). Un volume NFS n'est pas
limité à un réplica, mais ses fichiers s'éditent sur le serveur NFS, pas dans l'onglet Files.

> Éditer un déploiement existant (image, commande, variables d'env, repo Git...) depuis le panneau
> du dashboard préserve automatiquement son stockage persistant s'il en a un — le formulaire
> d'édition n'a pas de case à cocher dédiée, donc omettre ce champ ne doit jamais être compris comme
> « retire le volume ».

## Exemple

Lancer un vrai conteneur nginx et le rendre joignable :

```bash
nimbusctl run web --image=nginx:alpine --port=80

cat > web-svc.json <<'EOF'
{"kind":"Service","metadata":{"name":"web-svc","namespace":"default"},
 "spec":{"selector":{"app":"web"},"port":80,"target_port":80}}
EOF
nimbusctl apply -f web-svc.json

nimbusctl get services
# NAME     NAMESPACE  PORT  ENDPOINTS
# web-svc  default    80    <ip-du-noeud>:30000   <- port généré automatiquement

curl http://<ip-du-noeud>:30000/
```

Autres commandes utiles :

```bash
nimbusctl get pods
nimbusctl get deployments
nimbusctl describe deployment api          # objet complet en JSON (réutilisable par apply)
nimbusctl edit deployment api              # édite dans $EDITOR et applique
nimbusctl logs web --tail 100              # logs d'un pod (--build : logs de construction de l'image)
nimbusctl delete pod web
nimbusctl run api --image=alpine:v1 --replicas=3 -- sleep 3600   # un Deployment
```

## Health checks

Chaque conteneur peut déclarer une sonde de disponibilité (`readiness_probe`) et une sonde de
vivacité (`liveness_probe`), exécutées par l'agent sur `127.0.0.1` (les pods utilisent le réseau de
l'hôte) :

```json
"readiness_probe": {"http_path": "/healthz", "port": 8080, "period_seconds": 5},
"liveness_probe":  {"port": 8080, "initial_delay_seconds": 30, "failure_threshold": 3}
```

Avec `http_path`, la sonde fait un GET (2xx ou 3xx : succès) ; sans, elle ouvre une connexion TCP.
Un pod qui ne passe pas sa sonde de disponibilité ne reçoit pas le trafic de ses Services et ne compte
pas comme prêt dans une mise à jour progressive. Un pod qui échoue à sa sonde de vivacité
`failure_threshold` fois de suite est redémarré, ce qui compte comme un crash (et déclenche donc le
rollback pendant une mise à jour). Sans sonde de disponibilité, un pod qui tourne est prêt.

## Mises à jour et rollback automatique

Modifier le modèle d'un déploiement (image, commande, variables…), depuis `nimbusctl apply`,
`nimbusctl edit`, GitOps ou le dashboard, déclenche une mise à jour progressive : les pods sont
remplacés un par un, chacun seulement quand les pods déjà mis à jour tournent. Si un nouveau pod
échoue, redémarre 3 fois, ou si la mise à jour n'est pas terminée au bout de
`progress_deadline_seconds` (300 s par défaut), le contrôleur remet le dernier modèle qui a tourné
correctement et le redéploie. `disable_auto_rollback: true` laisse au contraire la mise à jour en
échec en l'état. L'état s'affiche dans la colonne ROLLOUT de `nimbusctl get deployments` (et dans
`nimbusctl describe`). Dans le dashboard, enregistrer un déploiement sans rien changer le redéploie
immédiatement (par exemple pour reconstruire depuis le dernier commit Git).

## Autoscaling

Les agents remontent la mémoire et le CPU consommés par chaque pod (`nimbusctl get pods`).

- **Horizontal** : avec `min_replicas`/`max_replicas`, le nombre de réplicas suit l'utilisation par
  rapport aux ressources demandées (mémoire et/ou CPU), en se calant sur la plus chargée des deux.
- **Vertical** (`vertical_autoscaling` dans la spec) : les demandes de mémoire et de CPU par conteneur
  suivent le pic de consommation des pods (pic qui décroît de moitié chaque jour, +25 % de marge,
  bornes `min_/max_memory_bytes` et `min_/max_cpu_millis`). Mode `VERTICAL_AUTOSCALING_MODE_RECOMMEND` :
  les recommandations apparaissent dans le statut (`nimbusctl describe`). Mode `…_AUTO` : elles sont
  appliquées, au plus toutes les 30 min et au-delà de 20 % d'écart, par une mise à jour progressive
  (donc avec rollback). Le mode AUTO se limite à recommander quand l'autoscaling horizontal est actif
  sur le même déploiement.
- Limite : la mesure porte sur le processus principal de chaque conteneur, pas sur ses éventuels
  processus enfants.

## Signature des images

L'admission refuse toute image non signée (sauf `-insecure-skip-image-verification`, pour le
développement). Deux méthodes, cumulables (une image passe si l'une des deux la valide) :

- **cosign**, par paire de clés : `-cosign-pubkey=/etc/nimbuscore/cosign.pub` (plusieurs fichiers
  séparés par des virgules). L'apiserver résout le digest de l'image auprès de son registre et
  vérifie la signature cosign attachée à ce digest (`cosign sign --key cosign.key <image>`). Pour
  un registre privé : `-cosign-registry-auth=<config.json Docker>`. Les signatures « keyless »
  (Fulcio/Rekor) ne sont pas prises en charge.
- **nimbusctl sign-image** (format maison) : `-image-signing-pubkey` et `-image-trust-file`.

Avec cosign, l'admission remplace le tag par le digest vérifié (`nginx:1.27` devient
`nginx@sha256:…`) : les nœuds exécutent exactement l'image contrôlée, même si le tag est redirigé
ensuite. Pour passer à une nouvelle version d'un même tag, réappliquer le déploiement (ou
l'enregistrer depuis le dashboard) : le tag est re-vérifié et le nouveau digest déclenche une mise à
jour progressive.

## Services et trafic entre applications

Chaque worker écoute sur le NodePort de chaque Service et répartit les connexions entre tous les
pods du Service : ceux du nœud d'abord, puis ceux des autres nœuds (joints sur leur propre port, les
pods utilisant le réseau de l'hôte). Seuls les pods prêts (sonde de disponibilité passée) reçoivent
du trafic. Une connexion refusée par un pod est retentée sur un autre, et
un pod qui échoue 3 fois de suite est écarté 15 s. Il faut donc que les ports des pods soient
ouverts entre workers. Une fois établie, une connexion est un simple tuyau : pas de nouvelle
tentative au niveau des requêtes, ni de mTLS entre applications.

## Fédération de clusters

Un control plane peut piloter d'autres clusters NimbusCore :

```bash
nimbusctl cluster add paris --api-addr=10.1.0.5:7443 --member-join-token=<token du cluster paris>
nimbusctl federate apply -f web.json --placement paris=3,berlin=1 --failover
nimbusctl federate status
```

Le cluster pilote garde en mémoire la répartition voulue et maintient chaque membre au bon nombre de
réplicas (toutes les 30 s, côté leader). Avec `--failover`, si un membre ne répond plus 3 fois de
suite, ses réplicas sont répartis sur les autres membres placés, puis rendus à son retour. `0` retire
le déploiement d'un cluster ; `0` partout arrête de le gérer. Seuls la présence et le nombre de
réplicas sont maintenus (un membre qui a l'autoscaling horizontal garde son propre nombre).

Les membres sont enregistrés dans le store Raft (le join token y est chiffré et n'est jamais
renvoyé par l'API) : ils survivent aux redémarrages et aux changements de leader. L'identité obtenue
auprès de chaque membre est renouvelée automatiquement.

## Haute disponibilité

Plusieurs `nimbus-apiserver` peuvent former un cluster Raft (`-bootstrap` sur le premier,
`-join-api-addr=<leader>:7443` sur les suivants). Une écriture reçue par un follower (via nimbusctl,
un agent ou son dashboard) est transmise automatiquement au leader. Chaque réplique annonce aux
autres l'adresse gRPC où la joindre : par défaut l'hôte de `-raft-addr` avec le port de `-api-addr`,
modifiable avec `-advertise-api-addr`.

## Sécurité réseau entre composants

- Toutes les communications gRPC passent en mTLS avec des identités SPIFFE émises par la CA interne,
  sauf l'enrôlement initial, qui obtient ce certificat en présentant le join token.
- Les endpoints HTTP de l'agent (`:10250` logs, `:10251` fichiers des volumes) n'acceptent que le
  certificat du control plane : `nimbusctl logs` passe donc par l'apiserver.
- Les valeurs du store sont chiffrées au repos. La clé est tournée toutes les 24 h
  (`-secret-key-rotation-interval`) : les clés de données sont répliquées dans Raft et chiffrées par
  la clé maîtresse générée au bootstrap.

## Mettre à jour depuis 0.1.0

- Mettre à jour **l'apiserver et tous les agents ensemble** : les endpoints logs et fichiers de
  l'agent passent en mTLS, et une version mélangée casse l'onglet Files et les logs.
- `nimbus-apiserver` refuse désormais de démarrer sans `-dashboard-password`, ou si
  `apiserver.env` contient encore `CHANGEME`.
- 0.1.0 perdait la clé de chiffrement tournée à chaque redémarrage : un apiserver 0.1.0 qui a tourné
  plus de 24 h ne pourra plus relire ses données après redémarrage, même avec cette version. Exporter
  d'abord ce qui compte (`nimbusctl describe …`) avant de le redémarrer.

## État d'avancement

Par rapport au [document de conception](NimbusCore-document-de-conception.pdf) :

| Domaine | État |
|---|---|
| Control plane Raft, API gRPC/Protobuf, redirection vers le leader | ✅ |
| Identités SPIFFE, mTLS partout, RBAC refusé par défaut | ✅ |
| Admission (sécurité, quotas, politiques CEL, signature d'image) | ✅ (cosign par clé ; pas de keyless Fulcio/Rekor) |
| Pods containerd, Deployments, Services NodePort, self-healing | ✅ |
| Build depuis Git (Dockerfile ou détection Node/statique), OAuth GitHub | ✅ |
| Volumes persistants : disque local (CSI hostpath) ou partage NFS | ✅ (local : un réplica ; NFS : plusieurs, sur tous les nœuds) |
| Secrets chiffrés au repos, rotation de clé | ✅ |
| Autoscaling horizontal et vertical (mémoire et CPU) | ✅ (pas d'autoscaling des nœuds : il faudrait piloter un fournisseur de machines) |
| Observabilité OpenTelemetry | ✅ |
| WASM/WASI (wazero) | ✅ |
| GitOps (sync de manifests Deployment) | ✅ |
| Sauvegarde / restauration | ✅ (API gRPC ; pas encore de commande nimbusctl) |
| FinOps (estimation des coûts) | ✅ |
| Politiques réseau | ⚠️ expérimental : stockées et évaluables, **pas appliquées** (voir le [plan eBPF](docs/plans/ebpf-dataplane.md)) |
| Mesh | ⚠️ partiel : répartition, nouvelle tentative et circuit breaker sur les Services (couche 4) ; pas de mTLS entre applications |
| Fédération multi-cluster | ✅ membres persistants, déploiement réparti, bascule automatique (pas de plan de contrôle unique pour toutes les ressources) |
| Dataplane eBPF, chiffrement est-ouest WireGuard | ❌ prévu ([plan](docs/plans/ebpf-dataplane.md)) |
| Mises à jour progressives avec rollback automatique, health checks HTTP/TCP | ✅ |
| Nœuds Windows / macOS | ❌ prévu, Linux amd64 uniquement ([plan](docs/plans/windows-macos-nodes.md)) |

## Développement

```bash
make build      # binaires dans ./bin
make install    # compile et installe dans /usr/local/bin (PREFIX=… pour changer)
make test       # tests (make test-race avec le détecteur de courses)
make lint       # gofmt + go vet
make proto      # régénère api/v1/*.pb.go
make deb        # construit le .deb
```

La CI (GitHub Actions) lance gofmt, build, vet, tests avec `-race` et govulncheck sur chaque push et
chaque PR. Pousser un tag `vX.Y.Z` construit le `.deb` et le publie dans une release.
