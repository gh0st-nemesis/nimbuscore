package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/spiffe/go-spiffe/v2/spiffeid"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"

	v1 "github.com/gh0st-nemesis/nimbuscore/api/v1"
	"github.com/gh0st-nemesis/nimbuscore/internal/admission"
	"github.com/gh0st-nemesis/nimbuscore/internal/apiserver"
	"github.com/gh0st-nemesis/nimbuscore/internal/controller"
	"github.com/gh0st-nemesis/nimbuscore/internal/cosign"
	"github.com/gh0st-nemesis/nimbuscore/internal/csi/hostpath"
	"github.com/gh0st-nemesis/nimbuscore/internal/dashboard"
	"github.com/gh0st-nemesis/nimbuscore/internal/finops"
	"github.com/gh0st-nemesis/nimbuscore/internal/gitops"
	"github.com/gh0st-nemesis/nimbuscore/internal/identity"
	"github.com/gh0st-nemesis/nimbuscore/internal/imagesign"
	"github.com/gh0st-nemesis/nimbuscore/internal/policy"
	"github.com/gh0st-nemesis/nimbuscore/internal/rbac"
	"github.com/gh0st-nemesis/nimbuscore/internal/registry"
	"github.com/gh0st-nemesis/nimbuscore/internal/scheduler"
	"github.com/gh0st-nemesis/nimbuscore/internal/store"
	"github.com/gh0st-nemesis/nimbuscore/internal/telemetry"
)

// placeholderValue is what packaging/apiserver.env ships for every secret;
// starting with it would mean running a cluster anyone can guess into.
const placeholderValue = "CHANGEME"

// startupFlags are the flags validateStartupFlags checks before anything
// is started.
type startupFlags struct {
	joinToken               string
	dashboardAddr           string
	dashboardPassword       string
	dashboardInsecureNoAuth bool
	dashboardTLSCert        string
	dashboardTLSKey         string
}

// validateStartupFlags refuses configurations that would start an
// unprotected cluster: no join token, a placeholder secret left from
// apiserver.env, or a dashboard without a password (unless explicitly in
// development mode).
func validateStartupFlags(f startupFlags) error {
	switch {
	case f.joinToken == "":
		return errors.New("-join-token is required")
	case f.joinToken == placeholderValue:
		return fmt.Errorf("-join-token is still the %q placeholder from apiserver.env — set a real secret", placeholderValue)
	}
	if f.dashboardAddr == "" {
		return nil
	}
	switch {
	case f.dashboardPassword == placeholderValue:
		return fmt.Errorf("-dashboard-password is still the %q placeholder from apiserver.env — set a real password", placeholderValue)
	case f.dashboardPassword == "" && !f.dashboardInsecureNoAuth:
		return errors.New("-dashboard-password is required (or -dashboard-insecure-no-auth for local development, or -dashboard-addr= to disable the dashboard)")
	case (f.dashboardTLSCert == "") != (f.dashboardTLSKey == ""):
		return errors.New("-dashboard-tls-cert and -dashboard-tls-key must be set together")
	}
	return nil
}

type allowAllVerifier struct{}

func (allowAllVerifier) Verify(context.Context, string) error { return nil }

func main() {
	fs := flag.NewFlagSet("nimbus-apiserver", flag.ExitOnError)
	nodeID := fs.String("node-id", defaultNodeID(), "unique Raft node ID for this replica")
	apiAddr := fs.String("api-addr", ":7443", "gRPC API listen address")
	raftAddr := fs.String("raft-addr", "127.0.0.1:7946", "Raft transport bind address; must be reachable by other replicas")
	advertiseAPIAddr := fs.String("advertise-api-addr", "", "gRPC address other replicas use to reach this one, for forwarding writes to the Raft leader (default: host of -raft-addr + port of -api-addr)")
	dataDir := fs.String("data-dir", "./data", "directory for the Raft log, stable store, and snapshots")
	trustDomain := fs.String("trust-domain", "nimbuscore.local", "SPIFFE trust domain (bootstrap only)")
	bootstrap := fs.Bool("bootstrap", false, "bootstrap a brand-new cluster — first replica only")
	joinAddr := fs.String("join-api-addr", "", "gRPC API address of the current Raft leader (required unless -bootstrap)")
	joinToken := fs.String("join-token", "", "shared bootstrap token (required)")
	imagePubKeyFile := fs.String("image-signing-pubkey", "", "PEM file with the image-signing public key (see nimbusctl generate-key)")
	imageTrustFile := fs.String("image-trust-file", "", "JSON file mapping image references to signatures (see nimbusctl sign-image)")
	cosignPubKeys := fs.String("cosign-pubkey", "", "comma-separated PEM files of cosign public keys (cosign generate-key-pair); images must carry a cosign signature from one of them")
	cosignRegistryAuth := fs.String("cosign-registry-auth", "", "Docker config.json with credentials for private registries, used to fetch cosign signatures")
	insecureSkipImageVerification := fs.Bool("insecure-skip-image-verification", false, "DEV ONLY: admit every image regardless of signature")
	allowedCapabilities := fs.String("allowed-capabilities", "", "comma-separated Linux capabilities containers may request (default: none)")
	cpuQuotaMillis := fs.Int64("namespace-cpu-quota-millis", 0, "per-namespace CPU quota in millicores (0 = unlimited)")
	memQuotaBytes := fs.Int64("namespace-memory-quota-bytes", 0, "per-namespace memory quota in bytes (0 = unlimited)")
	otelExporter := fs.String("otel-exporter", "none", "OpenTelemetry exporter: none, stdout, or otlp")
	otlpEndpoint := fs.String("otlp-endpoint", "127.0.0.1:4317", "OTLP gRPC collector endpoint (when -otel-exporter=otlp)")
	csiHostpathDir := fs.String("csi-hostpath-dir", "./data/volumes", "directory backing the built-in hostpath CSI driver")
	secretKeyRotationInterval := fs.Duration("secret-key-rotation-interval", 24*time.Hour, "how often the store's encryption key is rotated")
	gitOpsRepoURL := fs.String("gitops-repo-url", "", "Git repository URL to sync Deployment manifests from (disabled if empty)")
	gitOpsBranch := fs.String("gitops-branch", "main", "branch to sync when -gitops-repo-url is set")
	gitOpsPath := fs.String("gitops-path", "", "subdirectory within the repo containing *.json Deployment manifests")
	gitOpsWorkDir := fs.String("gitops-work-dir", "./data/gitops", "local working copy for the GitOps repository")
	gitOpsSyncInterval := fs.Duration("gitops-sync-interval", 30*time.Second, "how often the GitOps repository is re-synced")
	costCPUCoreHour := fs.Float64("cost-cpu-core-hour", finops.DefaultCostModel().CPUCoreHour, "estimated cost in $ per CPU core-hour, used by FinOpsService")
	costMemoryGBHour := fs.Float64("cost-memory-gb-hour", finops.DefaultCostModel().MemoryGBHour, "estimated cost in $ per memory GB-hour, used by FinOpsService")
	dashboardAddr := fs.String("dashboard-addr", ":8080", "listen address for the built-in web dashboard (empty disables it)")
	dashboardUsername := fs.String("dashboard-username", "admin", "dashboard login username")
	dashboardPassword := fs.String("dashboard-password", "", "dashboard login password (required unless -dashboard-insecure-no-auth)")
	dashboardInsecureNoAuth := fs.Bool("dashboard-insecure-no-auth", false, "DEV ONLY: serve the dashboard without any authentication")
	dashboardTLSCert := fs.String("dashboard-tls-cert", "", "PEM certificate file to serve the dashboard over HTTPS (with -dashboard-tls-key)")
	dashboardTLSKey := fs.String("dashboard-tls-key", "", "PEM private key file for -dashboard-tls-cert")
	agentLogPort := fs.Int("agent-log-port", 10250, "port each node's nimbus-agent serves container logs on (see nimbus-agent -log-addr)")
	agentFilesPort := fs.Int("agent-files-port", 10251, "port each node's nimbus-agent serves volume file operations on (see nimbus-agent -files-addr)")
	githubOAuthClientID := fs.String("github-oauth-client-id", "", "GitHub OAuth App client ID, enables the dashboard's 'Connect GitHub' repo picker (empty disables it)")
	githubOAuthClientSecret := fs.String("github-oauth-client-secret", "", "GitHub OAuth App client secret; callback URL must be <dashboard-addr>/auth/github/callback")
	fs.Parse(os.Args[1:])

	if err := validateStartupFlags(startupFlags{
		joinToken:               *joinToken,
		dashboardAddr:           *dashboardAddr,
		dashboardPassword:       *dashboardPassword,
		dashboardInsecureNoAuth: *dashboardInsecureNoAuth,
		dashboardTLSCert:        *dashboardTLSCert,
		dashboardTLSKey:         *dashboardTLSKey,
	}); err != nil {
		log.Fatalf("apiserver: %v", err)
	}
	if !*bootstrap && *joinAddr == "" {
		log.Fatal("apiserver: -join-api-addr is required unless -bootstrap is set")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	otelProvider, err := telemetry.Setup(ctx, telemetry.Config{
		ServiceName:  "nimbus-apiserver",
		Exporter:     *otelExporter,
		OTLPEndpoint: *otlpEndpoint,
	})
	if err != nil {
		log.Fatalf("apiserver: telemetry: %v", err)
	}
	defer otelProvider.Shutdown(context.Background())

	svid, ca, dek, err := loadOrBootstrapIdentity(ctx, *bootstrap, *trustDomain, *nodeID, *joinAddr, *joinToken, *dataDir)
	if err != nil {
		log.Fatalf("apiserver: %v", err)
	}

	raftStore, err := store.NewRaftStore(store.RaftConfig{
		NodeID:        *nodeID,
		BindAddr:      *raftAddr,
		DataDir:       *dataDir,
		Bootstrap:     *bootstrap,
		EncryptionKey: dek,
	})
	if err != nil {
		log.Fatalf("apiserver: raft: %v", err)
	}
	defer raftStore.Shutdown()

	selfID, err := svid.ID()
	if err != nil {
		log.Fatalf("apiserver: %v", err)
	}
	expectMember := spiffeid.MatchMemberOf(selfID.TrustDomain())
	log.Printf("apiserver: identity %s", selfID)

	if ca != nil {
		identity.StartSelfIssueRotateLoop(ctx, svid, ca, fmt.Sprintf("/control-plane/%s", *nodeID), identity.DefaultSVIDTTL)
	} else {
		identity.StartReenrollRotateLoop(ctx, svid, identity.EnrollConfig{
			ControlPlaneAddr: *joinAddr,
			JoinToken:        *joinToken,
			Name:             *nodeID,
			Role:             v1.SVIDRole_SVID_ROLE_CONTROL_PLANE,
		}, identity.DefaultSVIDTTL)
	}

	if !*bootstrap {
		if err := joinRaftCluster(ctx, svid, expectMember, *joinAddr, *nodeID, *raftAddr); err != nil {
			log.Fatalf("apiserver: join raft cluster: %v", err)
		}
	}

	authz := rbac.NewAuthorizer(apiserver.DefaultRBACBindings()...)
	srv := apiserver.New(apiserver.Config{
		Addr:            *apiAddr,
		TLSConfig:       svid.ServerTLSConfig(),
		AuthInterceptor: apiserver.AuthInterceptor(expectMember, authz),
	})

	// Writes reaching a follower (gRPC calls or this replica's dashboard)
	// are forwarded to the leader instead of failing with "not the raft
	// leader".
	advertise, err := resolveAdvertiseAPIAddr(*advertiseAPIAddr, *apiAddr, *raftAddr)
	if err != nil {
		log.Fatalf("apiserver: %v", err)
	}
	forwarder := apiserver.NewForwarder(raftStore, svid.ClientTLSConfig(identity.MatchPathPrefix(selfID.TrustDomain(), "/control-plane/")))
	defer forwarder.Close()
	raftStore.SetForwarder(func(ctx context.Context, leaderID string, cmd []byte) error {
		return forwarder.Forward(ctx, leaderID, cmd, raftStore.LeaderID)
	})
	apiserver.RegisterRaftForwardService(srv.GRPCServer(), raftStore)
	go keepAPIAddrRegistered(ctx, raftStore, *nodeID, advertise)
	log.Printf("apiserver: advertising gRPC address %s to other replicas", advertise)

	nodes := registry.New(raftStore, "nodes", func() *v1.Node { return &v1.Node{} })
	deployments := registry.New(raftStore, "deployments", func() *v1.Deployment { return &v1.Deployment{} })
	pods := registry.New(raftStore, "pods", func() *v1.Pod { return &v1.Pod{} })
	volumes := registry.New(raftStore, "volumes", func() *v1.Volume { return &v1.Volume{} })

	policyEngine, err := policy.NewEngine()
	if err != nil {
		log.Fatalf("apiserver: policy engine: %v", err)
	}
	policies := registry.New(raftStore, "policies", func() *v1.Policy { return &v1.Policy{} })

	imageVerifier, imageSigningPub := loadImageVerifier(*imageTrustFile, *imagePubKeyFile, *cosignPubKeys, *cosignRegistryAuth, *insecureSkipImageVerification)
	admissionChain := admission.NewChain(
		admission.NewSecurityContextPolicy(splitCSV(*allowedCapabilities)...),
		admission.NewImageSignaturePolicy(imageVerifier),
		admission.NewQuotaPolicy(pods, &v1.ResourceList{CpuMillis: *cpuQuotaMillis, MemoryBytes: *memQuotaBytes}),
		admission.NewPolicyValidator(policyEngine, policies),
		admission.NewVolumeReplicasPolicy(),
		admission.NewVolumeOwnershipPolicy(volumes),
	)

	csiDriver, err := hostpath.New(*nodeID, *csiHostpathDir)
	if err != nil {
		log.Fatalf("apiserver: csi hostpath driver: %v", err)
	}

	v1.RegisterPodServiceServer(srv.GRPCServer(), apiserver.NewPodService(raftStore, admissionChain))
	v1.RegisterLogServiceServer(srv.GRPCServer(), apiserver.NewLogService(pods, nodes,
		svid.ClientTLSConfig(identity.MatchPathPrefix(selfID.TrustDomain(), "/node/")), *agentLogPort))
	v1.RegisterNodeServiceServer(srv.GRPCServer(), apiserver.NewNodeService(raftStore))
	deploymentSvc := apiserver.NewDeploymentService(raftStore, admissionChain)
	v1.RegisterDeploymentServiceServer(srv.GRPCServer(), deploymentSvc)
	v1.RegisterAdminServiceServer(srv.GRPCServer(), apiserver.NewAdminService(raftStore))
	volumeSvc := apiserver.NewVolumeService(raftStore, csiDriver)
	v1.RegisterVolumeServiceServer(srv.GRPCServer(), volumeSvc)
	v1.RegisterNetworkPolicyServiceServer(srv.GRPCServer(), apiserver.NewNetworkPolicyService(raftStore))
	serviceSvc := apiserver.NewServiceService(raftStore)
	v1.RegisterServiceServiceServer(srv.GRPCServer(), serviceSvc)
	namespaceSvc := apiserver.NewNamespaceService(raftStore)
	v1.RegisterNamespaceServiceServer(srv.GRPCServer(), namespaceSvc)
	v1.RegisterPolicyServiceServer(srv.GRPCServer(), apiserver.NewPolicyService(raftStore, policyEngine))
	secretSvc := apiserver.NewSecretService(raftStore)
	v1.RegisterSecretServiceServer(srv.GRPCServer(), secretSvc)
	v1.RegisterBackupServiceServer(srv.GRPCServer(), apiserver.NewBackupService(raftStore))
	federationSvc, federationReconciler := apiserver.NewFederationService(raftStore)
	v1.RegisterFederationServiceServer(srv.GRPCServer(), federationSvc)
	v1.RegisterFinOpsServiceServer(srv.GRPCServer(), apiserver.NewFinOpsService(pods, finops.CostModel{CPUCoreHour: *costCPUCoreHour, MemoryGBHour: *costMemoryGBHour}))
	if imageSigningPub != nil {
		v1.RegisterImageRegistryServiceServer(srv.GRPCServer(), apiserver.NewImageRegistryService(raftStore, imageSigningPub))
	}
	if ca != nil {
		v1.RegisterIdentityServiceServer(srv.GRPCServer(), apiserver.NewIdentityService(ca, *joinToken, identity.DefaultSVIDTTL, dek))
	}

	mgr := controller.NewManager()
	mgr.Register(controller.NewDeploymentReconciler(deployments, pods, nodes, volumes, scheduler.New(), 0))
	mgr.Register(controller.NewPodReconciler(pods, nodes, scheduler.New(), 0))
	mgr.Register(controller.NewNodeHealthReconciler(nodes, 0, 0))
	mgr.Register(controller.NewHorizontalAutoscaler(deployments, pods, nodes, 0))
	mgr.Register(controller.NewVerticalAutoscaler(deployments, pods, 0))
	mgr.Register(federationReconciler)
	mgr.Register(controller.NewKeyRotationReconciler(raftStore, *secretKeyRotationInterval))
	var gitOpsReconciler *gitops.Reconciler
	if *gitOpsRepoURL != "" {
		gitOpsReconciler = gitops.NewReconciler(gitops.Config{
			RepoURL: *gitOpsRepoURL,
			Branch:  *gitOpsBranch,
			Path:    *gitOpsPath,
			WorkDir: *gitOpsWorkDir,
		}, deployments, *gitOpsSyncInterval)
		mgr.Register(gitOpsReconciler)
	}
	go controller.RunWhileLeader(ctx, raftStore, mgr, 0)

	if *dashboardAddr != "" {
		// Derived from the cluster's data key, so sessions (and in-flight
		// GitHub OAuth states) survive a restart and are valid on every
		// replica. Never derive from an empty key: that would be a
		// constant anyone could compute, so fall back to a random one.
		var sessionSecret []byte
		if len(dek) > 0 {
			sessionSecret, err = hkdf.Key(sha256.New, dek, nil, "nimbuscore dashboard session v1", 32)
			if err != nil {
				log.Fatalf("apiserver: derive dashboard session key: %v", err)
			}
		} else {
			log.Printf("apiserver: no cluster data key available — dashboard sessions will not survive a restart")
		}
		dashboardTLS := *dashboardTLSCert != ""
		dashboardHandler, err := dashboard.NewHandler(dashboard.Config{
			Nodes:              nodes,
			Pods:               pods,
			DeploymentSvc:      deploymentSvc,
			Services:           serviceSvc,
			Namespaces:         namespaceSvc,
			Volumes:            volumeSvc,
			GitOps:             gitOpsReconciler,
			CostModel:          finops.CostModel{CPUCoreHour: *costCPUCoreHour, MemoryGBHour: *costMemoryGBHour},
			Username:           *dashboardUsername,
			Password:           *dashboardPassword,
			AgentLogPort:       *agentLogPort,
			AgentFilesPort:     *agentFilesPort,
			SecretSvc:          secretSvc,
			GithubClientID:     *githubOAuthClientID,
			GithubClientSecret: *githubOAuthClientSecret,
			AgentTLS:           svid.ClientTLSConfig(identity.MatchPathPrefix(selfID.TrustDomain(), "/node/")),
			SessionSecret:      sessionSecret,
			SecureCookies:      dashboardTLS,
			SessionRevoker:     raftStore,
			Federation:         federationReconciler,
		})
		if err != nil {
			log.Fatalf("apiserver: dashboard: %v", err)
		}
		if *dashboardPassword == "" {
			log.Printf("apiserver: WARNING dashboard is served WITHOUT authentication (-dashboard-insecure-no-auth) — development only")
		}
		dashboardSrv := &http.Server{Addr: *dashboardAddr, Handler: dashboardHandler, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			var err error
			if dashboardTLS {
				err = dashboardSrv.ListenAndServeTLS(*dashboardTLSCert, *dashboardTLSKey)
			} else {
				err = dashboardSrv.ListenAndServe()
			}
			if err != nil && err != http.ErrServerClosed {
				log.Printf("apiserver: dashboard server: %v", err)
			}
		}()
		if dashboardTLS {
			log.Printf("apiserver: dashboard listening on %s (https)", *dashboardAddr)
		} else {
			log.Printf("apiserver: dashboard listening on %s (http — set -dashboard-tls-cert/-dashboard-tls-key for https)", *dashboardAddr)
		}
	}

	if err := srv.Serve(ctx); err != nil {
		log.Fatalf("apiserver: %v", err)
	}
}

func loadOrBootstrapIdentity(ctx context.Context, bootstrap bool, trustDomain, nodeID, joinAddr, joinToken, dataDir string) (*identity.SVID, *identity.CA, []byte, error) {
	if !bootstrap {
		svid, dek, err := identity.Enroll(ctx, identity.EnrollConfig{
			ControlPlaneAddr: joinAddr,
			JoinToken:        joinToken,
			Name:             nodeID,
			Role:             v1.SVIDRole_SVID_ROLE_CONTROL_PLANE,
		})
		return svid, nil, dek, err
	}

	statePath := identity.BootstrapStatePath(dataDir)
	ca, dek, err := identity.LoadBootstrapState(statePath)
	switch {
	case err == nil:
		log.Printf("apiserver: reusing persisted bootstrap identity from %s", statePath)
	case os.IsNotExist(err):
		ca, err = identity.NewCA(trustDomain)
		if err != nil {
			return nil, nil, nil, err
		}
		dek = make([]byte, store.EncryptionKeySize)
		if _, err := rand.Read(dek); err != nil {
			return nil, nil, nil, err
		}
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			return nil, nil, nil, fmt.Errorf("apiserver: create data dir: %w", err)
		}
		if err := identity.SaveBootstrapState(statePath, ca, dek); err != nil {
			return nil, nil, nil, fmt.Errorf("apiserver: persist bootstrap identity: %w", err)
		}
		log.Printf("apiserver: bootstrapped cluster, trust domain %q, join token %q", trustDomain, joinToken)
	default:
		return nil, nil, nil, fmt.Errorf("apiserver: load persisted bootstrap identity from %s: %w", statePath, err)
	}

	key, err := identity.GenerateKey()
	if err != nil {
		return nil, nil, nil, err
	}
	id, err := spiffeid.FromPathf(ca.TrustDomain(), "/control-plane/%s", nodeID)
	if err != nil {
		return nil, nil, nil, err
	}
	cert, err := ca.IssueSVID(&key.PublicKey, id, identity.DefaultSVIDTTL)
	if err != nil {
		return nil, nil, nil, err
	}

	return identity.NewSVID(key, cert, ca.TrustBundle()), ca, dek, nil
}

func joinRaftCluster(ctx context.Context, svid *identity.SVID, expect spiffeid.Matcher, joinAddr, nodeID, raftAddr string) error {
	conn, err := grpc.NewClient(joinAddr,
		grpc.WithTransportCredentials(credentials.NewTLS(svid.ClientTLSConfig(expect))),
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
	)
	if err != nil {
		return err
	}
	defer conn.Close()

	joinCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	_, err = v1.NewAdminServiceClient(conn).JoinRaft(joinCtx, &v1.JoinRaftRequest{
		NodeId:   nodeID,
		RaftAddr: raftAddr,
	})
	return err
}

func loadImageVerifier(trustFile, pubKeyFile, cosignKeys, cosignAuth string, insecureSkip bool) (admission.ImageVerifier, *ecdsa.PublicKey) {
	if insecureSkip {
		log.Printf("apiserver: WARNING image signature verification is DISABLED (-insecure-skip-image-verification) — do not run this in production")
		return allowAllVerifier{}, nil
	}

	var verifiers anyImageVerifier
	var pub *ecdsa.PublicKey

	if pubKeyFile != "" || trustFile != "" {
		if pubKeyFile == "" || trustFile == "" {
			log.Fatal("apiserver: -image-signing-pubkey and -image-trust-file must be set together")
		}
		pubPEM, err := os.ReadFile(pubKeyFile)
		if err != nil {
			log.Fatalf("apiserver: read image signing public key: %v", err)
		}
		pub, err = imagesign.ParsePublicKey(pubPEM)
		if err != nil {
			log.Fatalf("apiserver: parse image signing public key: %v", err)
		}
		tf, err := imagesign.LoadTrustFile(trustFile)
		if err != nil {
			log.Fatalf("apiserver: load image trust file: %v", err)
		}
		verifiers = append(verifiers, imagesign.NewKeyVerifier(pub, tf))
	}

	if cosignKeys != "" {
		keys, err := cosign.LoadPublicKeys(splitCSV(cosignKeys)...)
		if err != nil {
			log.Fatalf("apiserver: -cosign-pubkey: %v", err)
		}
		reg := cosign.NewRegistry()
		if cosignAuth != "" {
			if err := reg.LoadDockerConfig(cosignAuth); err != nil {
				log.Fatalf("apiserver: -cosign-registry-auth: %v", err)
			}
		}
		verifiers = append(verifiers, cosign.NewVerifier(keys, reg))
		log.Printf("apiserver: verifying cosign signatures with %d key(s)", len(keys))
	} else if cosignAuth != "" {
		log.Fatal("apiserver: -cosign-registry-auth needs -cosign-pubkey")
	}

	if len(verifiers) == 0 {
		log.Fatal("apiserver: image signature verification needs -cosign-pubkey, or -image-signing-pubkey with -image-trust-file (or -insecure-skip-image-verification, for development only)")
	}
	return verifiers, pub
}

// anyImageVerifier admits an image that passes at least one verifier, so
// cosign-signed and nimbusctl sign-image images can coexist.
type anyImageVerifier []admission.ImageVerifier

func (vs anyImageVerifier) Verify(ctx context.Context, image string) error {
	var errs []error
	for _, v := range vs {
		err := v.Verify(ctx, image)
		if err == nil {
			return nil
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Resolve pins the image when a verifier that can (cosign) accepts it;
// an image accepted only by a verifier that can't is left as written.
func (vs anyImageVerifier) Resolve(ctx context.Context, image string) (string, error) {
	var errs []error
	for _, v := range vs {
		if r, ok := v.(admission.ImageResolver); ok {
			pinned, err := r.Resolve(ctx, image)
			if err == nil {
				return pinned, nil
			}
			errs = append(errs, err)
			continue
		}
		if err := v.Verify(ctx, image); err == nil {
			return image, nil
		} else {
			errs = append(errs, err)
		}
	}
	return "", errors.Join(errs...)
}

// resolveAdvertiseAPIAddr returns the gRPC address other replicas should
// dial: the explicit flag if set, else the -raft-addr host (which already
// has to be reachable by them) with the -api-addr port.
func resolveAdvertiseAPIAddr(explicit, apiAddr, raftAddr string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	_, apiPort, err := net.SplitHostPort(apiAddr)
	if err != nil {
		return "", fmt.Errorf("parse -api-addr %q: %w", apiAddr, err)
	}
	raftHost, _, err := net.SplitHostPort(raftAddr)
	if err != nil {
		return "", fmt.Errorf("parse -raft-addr %q: %w", raftAddr, err)
	}
	if ip := net.ParseIP(raftHost); raftHost == "" || (ip != nil && ip.IsUnspecified()) {
		return "", fmt.Errorf("cannot derive an address other replicas can reach from -raft-addr %q: set -advertise-api-addr", raftAddr)
	}
	return net.JoinHostPort(raftHost, apiPort), nil
}

// keepAPIAddrRegistered records this replica's advertised address in the
// replicated store, retrying until it sticks (a fresh follower may not
// know the leader yet), then re-checking periodically.
func keepAPIAddrRegistered(ctx context.Context, st *store.RaftStore, nodeID, addr string) {
	interval := 2 * time.Second
	for {
		if err := st.RegisterAPIAddr(ctx, nodeID, addr); err != nil {
			log.Printf("apiserver: register advertised address (will retry): %v", err)
			interval = 2 * time.Second
		} else {
			interval = 30 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func defaultNodeID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "node"
	}
	return host
}
