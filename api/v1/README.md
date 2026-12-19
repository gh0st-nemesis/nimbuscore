# api/v1

Définitions Protobuf de l'API gRPC de NimbusCore (package `nimbuscore.v1`),
avec le code Go généré (`*.pb.go`, `*_grpc.pb.go`) commité à côté.

| Fichier | Contenu |
|---|---|
| `common.proto` | `ObjectMeta`, `Condition`, `ResourceRequirements` et autres types partagés |
| `pod.proto` | `Pod`, `Container`, `BuildSource` (build depuis Git), `SecurityContext` |
| `deployment.proto` | `Deployment` et son template de pod |
| `node.proto` | Nœuds (capacité, état) |
| `cluster.proto` | Enrôlement des identités SVID et adhésion au cluster Raft |
| `service.proto` | Ressource `Service` (sélecteur, ports, endpoints) |
| `services.proto` | Services gRPC `PodService`, `NodeService` et `DeploymentService` |
| `namespace.proto`, `secret.proto`, `volume.proto` | Ressources de base |
| `networkpolicy.proto`, `policy.proto` | Politiques réseau et d'admission (CEL) |
| `backup.proto`, `federation.proto`, `finops.proto`, `imageregistry.proto` | Services annexes |

Régénérer après modification d'un `.proto` (protoc + `protoc-gen-go` et
`protoc-gen-go-grpc` dans le `PATH`), depuis la racine du repo : `make proto`, qui lance

```bash
protoc -I api/v1 --go_out=. --go_opt=module=github.com/gh0st-nemesis/nimbuscore \
  --go-grpc_out=. --go-grpc_opt=module=github.com/gh0st-nemesis/nimbuscore api/v1/*.proto
```
