// Command controlplane runs the load balancer control plane: it watches a
// backend pool provider (a fake/simulated one by default, for local
// testing) and streams backend list updates to any connected data plane
// instances over gRPC.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	"github.com/Josephfell/Jbalance/internal/admin"
	"github.com/Josephfell/Jbalance/internal/config"
	"github.com/Josephfell/Jbalance/internal/controlplane"
	"github.com/Josephfell/Jbalance/internal/envflag"
	"github.com/Josephfell/Jbalance/internal/grpcauth"
	"github.com/Josephfell/Jbalance/internal/logging"
	"github.com/Josephfell/Jbalance/internal/pool"
	"github.com/Josephfell/Jbalance/internal/tlsutil"
	pb "github.com/Josephfell/Jbalance/proto"
)

// fatal logs a fatal error via slog (obeying the configured level/format)
// and exits non-zero, replacing the old log.Fatalf which bypassed the
// structured handler.
func fatal(msg string, args ...any) {
	slog.Error(msg, append([]any{"component", "controlplane"}, args...)...)
	os.Exit(1)
}

// Every flag below can also be set via the environment variable named in
// its usage string (e.g. from a Docker Compose env_file) — an explicitly
// passed flag always takes precedence over the environment.
func main() {
	grpcAddr := flag.String("grpc-addr", envflag.String("LB_GRPC_ADDR", ":9090"), "address for the control plane gRPC server to listen on [env: LB_GRPC_ADDR]")
	reconcileInterval := flag.Duration("reconcile-interval", envflag.Duration("LB_RECONCILE_INTERVAL", 2*time.Second), "how often to poll the backend pool provider for changes [env: LB_RECONCILE_INTERVAL]")
	redirectHosts := flag.String("redirect-allowed-hosts", envflag.String("LB_REDIRECT_ALLOWED_HOSTS", ""), "comma-separated hostnames that route redirect actions may point at with an absolute URL; empty (default) allows any http(s) host. Relative paths are always allowed [env: LB_REDIRECT_ALLOWED_HOSTS]")
	tlsCertFile := flag.String("tls-cert", envflag.String("LB_TLS_CERT", ""), "path to a TLS certificate file for the gRPC server; if unset, the server runs in plaintext [env: LB_TLS_CERT]")
	tlsKeyFile := flag.String("tls-key", envflag.String("LB_TLS_KEY", ""), "path to the TLS private key matching -tls-cert [env: LB_TLS_KEY]")
	tlsClientCAFile := flag.String("tls-client-ca", envflag.String("LB_TLS_CLIENT_CA", ""), "path to a CA cert used to require and verify data plane client certificates (mutual TLS); if unset, any client can connect once TLS is enabled [env: LB_TLS_CLIENT_CA]")

	authToken := flag.String("control-plane-auth-token", envflag.String("LB_CONTROL_PLANE_AUTH_TOKEN", ""), "shared bearer token required on the gRPC control API; data planes must present the same token via -control-plane-auth-token. If unset, the API is unauthenticated (any client that can reach it gets full access). Send it over TLS (-tls-cert) so the token is not exposed in cleartext [env: LB_CONTROL_PLANE_AUTH_TOKEN]")

	providerKind := flag.String("provider", envflag.String("LB_PROVIDER", "fake"), "backend pool provider to use: 'fake' (local testing), 'file' (YAML file), 'azure-vmss', or 'kubernetes' [env: LB_PROVIDER]")

	// Fake provider settings.
	simulateScaling := flag.Bool("simulate-scaling", envflag.Bool("LB_SIMULATE_SCALING", true), "(fake provider only) randomly add/remove backends on a timer to simulate scaling events [env: LB_SIMULATE_SCALING]")
	scalingInterval := flag.Duration("scaling-interval", envflag.Duration("LB_SCALING_INTERVAL", 5*time.Second), "(fake provider only) how often to simulate a scaling event [env: LB_SCALING_INTERVAL]")
	fakeBasePort := flag.Int("fake-base-port", envflag.Int("LB_FAKE_BASE_PORT", 8081), "(fake provider only) starting port number for fake backend addresses [env: LB_FAKE_BASE_PORT]")

	// Azure VMSS provider settings.
	azureSubscriptionID := flag.String("azure-subscription-id", envflag.String("LB_AZURE_SUBSCRIPTION_ID", ""), "(azure-vmss provider only) Azure subscription ID [env: LB_AZURE_SUBSCRIPTION_ID]")
	azureResourceGroup := flag.String("azure-resource-group", envflag.String("LB_AZURE_RESOURCE_GROUP", ""), "(azure-vmss provider only) resource group containing the scale set(s) [env: LB_AZURE_RESOURCE_GROUP]")
	azureVMSSGroups := flag.String("azure-vmss-groups", envflag.String("LB_AZURE_VMSS_GROUPS", ""), "(azure-vmss provider only) comma-separated group specs: group:scaleSetName:port[:weight], e.g. 'web-tier:vmss-web:8080,api-tier:vmss-api:8081' [env: LB_AZURE_VMSS_GROUPS]")

	// Kubernetes provider settings.
	k8sGroups := flag.String("k8s-groups", envflag.String("LB_K8S_GROUPS", ""), "(kubernetes provider only) comma-separated group specs: group:namespace:service:port[:weight], e.g. 'web-tier:default:web:8080,api-tier:default:api:8081' [env: LB_K8S_GROUPS]")
	k8sKubeconfig := flag.String("k8s-kubeconfig", envflag.String("LB_K8S_KUBECONFIG", ""), "(kubernetes provider only) explicit path to a kubeconfig file; if unset, uses in-cluster config when running as a pod, otherwise the default kubeconfig (KUBECONFIG env, then ~/.kube/config) [env: LB_K8S_KUBECONFIG]")

	// File provider settings.
	fileProviderPath := flag.String("file-provider-path", envflag.String("LB_FILE_PROVIDER_PATH", ""), "(file provider only) path to a YAML file listing groups and their backends; re-read on change [env: LB_FILE_PROVIDER_PATH]")

	// Admin web UI settings.
	adminAddr := flag.String("admin-addr", envflag.String("LB_ADMIN_ADDR", ":9091"), "address for the admin web management UI to listen on [env: LB_ADMIN_ADDR]")
	adminDisable := flag.Bool("admin-disable", envflag.Bool("LB_ADMIN_DISABLE", false), "disable the admin web management UI entirely [env: LB_ADMIN_DISABLE]")
	adminStorePath := flag.String("admin-store-path", envflag.String("LB_ADMIN_STORE_PATH", "/var/lib/go-loadbalancer/admin.json"), "path to the local admin store file (password hash + session secret) [env: LB_ADMIN_STORE_PATH]")
	adminAuditLogPath := flag.String("admin-audit-log-path", envflag.String("LB_ADMIN_AUDIT_LOG_PATH", "/var/lib/go-loadbalancer/audit.json"), "path to the local admin audit log file [env: LB_ADMIN_AUDIT_LOG_PATH]")
	adminOverridesPath := flag.String("admin-overrides-path", envflag.String("LB_ADMIN_OVERRIDES_PATH", "/var/lib/go-loadbalancer/overrides.json"), "path to the local file storing manual per-backend weight/drain overrides set via the admin web UI [env: LB_ADMIN_OVERRIDES_PATH]")
	adminAlgorithmsPath := flag.String("admin-algorithms-path", envflag.String("LB_ADMIN_ALGORITHMS_PATH", "/var/lib/go-loadbalancer/algorithms.json"), "path to the local file storing per-group load-balancing algorithm selections set via the admin web UI [env: LB_ADMIN_ALGORITHMS_PATH]")
	adminRoutesPath := flag.String("admin-routes-path", envflag.String("LB_ADMIN_ROUTES_PATH", "/var/lib/go-loadbalancer/routes.json"), "path to the local file storing the L7 route table set via the admin web UI [env: LB_ADMIN_ROUTES_PATH]")

	// Admin state store backend. "file" (default) keeps the local-JSON
	// behaviour; "postgres" stores admin state in a shared database so
	// multiple control-plane replicas share one source of truth (HA).
	storeBackend := flag.String("store-backend", envflag.String("LB_STORE_BACKEND", "file"), "admin state store backend: 'file' (local JSON, default) or 'postgres' (shared DB for multi-replica HA) [env: LB_STORE_BACKEND]")
	storeDSN := flag.String("store-dsn", envflag.String("LB_STORE_DSN", ""), "(postgres store) connection string, e.g. postgres://user:pass@host:5432/db?sslmode=require [env: LB_STORE_DSN]")
	adminStickyPath := flag.String("admin-sticky-path", envflag.String("LB_ADMIN_STICKY_PATH", "/var/lib/go-loadbalancer/sticky.json"), "path to the local file storing per-group sticky-session configuration set via the admin web UI [env: LB_ADMIN_STICKY_PATH]")
	adminRateLimitPath := flag.String("admin-ratelimit-path", envflag.String("LB_ADMIN_RATELIMIT_PATH", "/var/lib/go-loadbalancer/ratelimit.json"), "path to the local file storing per-group rate-limit configuration set via the admin web UI [env: LB_ADMIN_RATELIMIT_PATH]")
	adminTLSCert := flag.String("admin-tls-cert", envflag.String("LB_ADMIN_TLS_CERT", ""), "path to a TLS certificate for the admin web UI; if unset, it serves plain HTTP [env: LB_ADMIN_TLS_CERT]")
	adminTLSKey := flag.String("admin-tls-key", envflag.String("LB_ADMIN_TLS_KEY", ""), "path to the TLS private key matching -admin-tls-cert [env: LB_ADMIN_TLS_KEY]")
	adminTrustForwardedFor := flag.Bool("admin-trust-forwarded-for", envflag.Bool("LB_ADMIN_TRUST_FORWARDED_FOR", false), "trust the X-Forwarded-For header for admin login rate limiting; only enable behind a trusted reverse proxy [env: LB_ADMIN_TRUST_FORWARDED_FOR]")
	adminForceResetPassword := flag.Bool("admin-force-reset-password", envflag.Bool("LB_ADMIN_FORCE_RESET_PASSWORD", false), "generate a new random admin password on startup, printed to the log, even if a password is already set — use this to recover from a lost password [env: LB_ADMIN_FORCE_RESET_PASSWORD]")

	logLevel := flag.String("log-level", envflag.String("LB_LOG_LEVEL", "info"), "minimum log level: debug, info, warn, or error [env: LB_LOG_LEVEL]")
	logFormat := flag.String("log-format", envflag.String("LB_LOG_FORMAT", "text"), "structured log output format: 'json' (for log aggregation) or 'text' (human-readable, default) [env: LB_LOG_FORMAT]")

	flag.Parse()

	// Fail-fast: validate the whole configuration up front, before the
	// provider is built, any listener is opened, or the admin store is
	// touched. One clear error listing every problem, non-zero exit.
	if err := config.ValidateControlPlane(config.ControlPlaneConfig{
		GRPCAddr:          *grpcAddr,
		AdminAddr:         *adminAddr,
		AdminDisable:      *adminDisable,
		ReconcileInterval: *reconcileInterval,

		TLSCert:     *tlsCertFile,
		TLSKey:      *tlsKeyFile,
		TLSClientCA: *tlsClientCAFile,

		Provider: *providerKind,

		FakeBasePort:    *fakeBasePort,
		ScalingInterval: *scalingInterval,
		SimulateScaling: *simulateScaling,

		AzureSubscriptionID: *azureSubscriptionID,
		AzureResourceGroup:  *azureResourceGroup,
		AzureVMSSGroups:     *azureVMSSGroups,

		K8sGroups:     *k8sGroups,
		K8sKubeconfig: *k8sKubeconfig,

		FileProviderPath: *fileProviderPath,

		StoreBackend: *storeBackend,
		StoreDSN:     *storeDSN,

		AdminTLSCert: *adminTLSCert,
		AdminTLSKey:  *adminTLSKey,

		LogLevel:  *logLevel,
		LogFormat: *logFormat,
	}); err != nil {
		fatal("startup configuration invalid", "error", err)
	}

	// Install the process-wide structured logger before any log line is
	// emitted, so every component (and slog-aware libraries) share one
	// level and format.
	logging.Setup(logging.Config{Level: *logLevel, Format: *logFormat})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	provider, cleanup, err := buildProvider(ctx, *providerKind, providerConfig{
		fakeBasePort:    *fakeBasePort,
		simulateScaling: *simulateScaling,
		scalingInterval: *scalingInterval,

		azureSubscriptionID: *azureSubscriptionID,
		azureResourceGroup:  *azureResourceGroup,
		azureVMSSGroups:     *azureVMSSGroups,

		k8sGroups:     *k8sGroups,
		k8sKubeconfig: *k8sKubeconfig,

		fileProviderPath: *fileProviderPath,
	})
	if err != nil {
		fatal("startup error", "error", err)
	}
	if cleanup != nil {
		defer cleanup()
	}

	overrides := controlplane.NewOverrideStore(*adminOverridesPath)
	algorithms := controlplane.NewAlgorithmStore(*adminAlgorithmsPath)

	// The route table can be backed by a shared store (Postgres) so
	// multiple control-plane replicas serve the same routes — the basis
	// for control-plane HA. Other admin stores follow the same pattern.
	var routes *controlplane.RouteStore
	if *storeBackend == "postgres" {
		blob, closeStore, err := controlplane.NewBlobStore(*storeBackend, "", *storeDSN)
		if err != nil {
			fatal("failed to open admin state store", "error", err)
		}
		defer func() { _ = closeStore() }()
		routes = controlplane.NewRouteStoreWithBackend(blob, "routes")
		slog.Info("admin state store backend: postgres (shared)", "component", "controlplane")
	} else {
		routes = controlplane.NewRouteStore(*adminRoutesPath)
	}

	sticky := controlplane.NewStickyStore(*adminStickyPath)
	rateLimits := controlplane.NewRateLimitStore(*adminRateLimitPath)
	srv := controlplane.NewServer(provider, overrides, algorithms, routes, sticky, rateLimits)
	if *redirectHosts != "" {
		var hosts []string
		for _, h := range strings.Split(*redirectHosts, ",") {
			if h = strings.TrimSpace(h); h != "" {
				hosts = append(hosts, h)
			}
		}
		srv.SetRedirectAllowedHosts(hosts)
	}
	go srv.Run(ctx, *reconcileInterval)

	if !*adminDisable {
		if err := startAdminServer(ctx, srv, adminConfig{
			addr:              *adminAddr,
			storePath:         *adminStorePath,
			auditLogPath:      *adminAuditLogPath,
			tlsCert:           *adminTLSCert,
			tlsKey:            *adminTLSKey,
			trustForwardedFor: *adminTrustForwardedFor,
			forceReset:        *adminForceResetPassword,
		}); err != nil {
			fatal("failed to start admin web UI", "error", err)
		}
	} else {
		slog.Info("admin web UI disabled (-admin-disable)", "component", "controlplane")
	}

	lis, err := net.Listen("tcp", *grpcAddr)
	if err != nil {
		fatal("failed to listen", "addr", *grpcAddr, "error", err)
	}

	var serverOpts []grpc.ServerOption
	if *tlsCertFile != "" {
		tlsConfig, err := tlsutil.LoadServerConfig(*tlsCertFile, *tlsKeyFile, *tlsClientCAFile)
		if err != nil {
			fatal("startup error", "error", err)
		}
		serverOpts = append(serverOpts, grpc.Creds(credentials.NewTLS(tlsConfig)))
		slog.Info("TLS enabled", "component", "controlplane", "mutual_tls", *tlsClientCAFile != "")
	} else {
		slog.Warn("running without TLS - gRPC traffic is unencrypted; use -tls-cert/-tls-key outside of local development", "component", "controlplane")
	}

	if *authToken != "" {
		serverOpts = append(serverOpts,
			grpc.ChainUnaryInterceptor(grpcauth.UnaryInterceptor(*authToken)),
			grpc.ChainStreamInterceptor(grpcauth.StreamInterceptor(*authToken)),
		)
		slog.Info("gRPC control API authentication enabled (bearer token)", "component", "controlplane")
	} else {
		slog.Warn("gRPC control API is UNAUTHENTICATED - any client that can reach it gets full access; set -control-plane-auth-token outside of local development", "component", "controlplane")
	}

	grpcServer := grpc.NewServer(serverOpts...)
	pb.RegisterControlPlaneServer(grpcServer, srv)

	go func() {
		<-ctx.Done()
		slog.Info("shutting down gRPC server", "component", "controlplane")
		grpcServer.GracefulStop()
	}()

	slog.Info("gRPC server listening", "component", "controlplane", "addr", *grpcAddr)
	if err := grpcServer.Serve(lis); err != nil {
		fatal("gRPC server error", "error", err)
	}
}

type adminConfig struct {
	addr              string
	storePath         string
	auditLogPath      string
	tlsCert           string
	tlsKey            string
	trustForwardedFor bool
	forceReset        bool
}

// startAdminServer opens the local admin store (generating a random
// password on first run, printed once to the log), optionally force-resets
// the password, and starts the admin web UI in the background.
func startAdminServer(ctx context.Context, cpServer *controlplane.Server, cfg adminConfig) error {
	store, generated, err := admin.Open(cfg.storePath)
	if err != nil {
		return err
	}

	auditLog := admin.OpenAuditLog(cfg.auditLogPath)

	if generated != nil {
		// A one-time, human-readable console box, deliberately kept as
		// plain formatted output (not a structured slog record) so the
		// operator can read and copy the initial password at a glance. It
		// is shown once and never stored in plaintext.
		fmt.Fprintln(os.Stderr, "=========================================================")
		fmt.Fprintln(os.Stderr, " Go Load Balancer — admin web UI initial password")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintf(os.Stderr, "   Password: %s\n", generated.Password)
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, " This password is shown ONLY ONCE and is not stored in")
		fmt.Fprintln(os.Stderr, " plaintext anywhere. Save it now. You can change it from")
		fmt.Fprintln(os.Stderr, " the web UI after signing in, or recover a lost password")
		fmt.Fprintln(os.Stderr, " by restarting with -admin-force-reset-password.")
		fmt.Fprintln(os.Stderr, "=========================================================")
	} else if cfg.forceReset {
		newPassword, err := store.ResetToRandomPassword()
		if err != nil {
			return fmt.Errorf("failed to force-reset admin password: %w", err)
		}
		auditLog.Record(admin.AuditPasswordReset, "", "password force-reset via -admin-force-reset-password")
		fmt.Fprintln(os.Stderr, "=========================================================")
		fmt.Fprintln(os.Stderr, " Go Load Balancer — admin password RESET (-admin-force-reset-password)")
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintf(os.Stderr, "   New password: %s\n", newPassword)
		fmt.Fprintln(os.Stderr, "")
		fmt.Fprintln(os.Stderr, " All existing admin sessions have been signed out.")
		fmt.Fprintln(os.Stderr, "=========================================================")
	}

	adminSrv, err := admin.NewServer(store, cpServer, auditLog, cfg.tlsCert != "", cfg.trustForwardedFor)
	if err != nil {
		return fmt.Errorf("failed to create admin server: %w", err)
	}

	httpServer := &http.Server{
		Addr:              cfg.addr,
		Handler:           adminSrv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		// Deliberately use a fresh context here rather than the
		// already-cancelled ctx — Shutdown needs its own timeout budget to
		// drain in-flight requests, independent of why the parent context
		// was cancelled.
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	go func() {
		var serveErr error
		if cfg.tlsCert != "" {
			slog.Info("admin web UI listening (TLS enabled)", "component", "controlplane", "addr", cfg.addr)
			serveErr = httpServer.ListenAndServeTLS(cfg.tlsCert, cfg.tlsKey)
		} else {
			slog.Warn("admin web UI listening without TLS - use -admin-tls-cert/-admin-tls-key outside of local development", "component", "controlplane", "addr", cfg.addr)
			serveErr = httpServer.ListenAndServe()
		}
		if serveErr != nil && serveErr != http.ErrServerClosed {
			slog.Error("admin web UI server error", "component", "controlplane", "error", serveErr)
		}
	}()

	return nil
}

type providerConfig struct {
	fakeBasePort    int
	simulateScaling bool
	scalingInterval time.Duration

	azureSubscriptionID string
	azureResourceGroup  string
	azureVMSSGroups     string

	k8sGroups     string
	k8sKubeconfig string

	fileProviderPath string
}

// buildProvider constructs the configured pool.Provider. The returned
// cleanup func (may be nil) should be called on shutdown.
func buildProvider(ctx context.Context, kind string, cfg providerConfig) (pool.Provider, func(), error) {
	switch kind {
	case "fake":
		provider := pool.NewFakeProvider(cfg.fakeBasePort, map[string]int{
			"web-tier": 3,
			"api-tier": 2,
		})
		if cfg.simulateScaling {
			go provider.SimulateScaling(ctx, cfg.scalingInterval, 1, 6)
			slog.Info("simulating scaling events", "component", "controlplane", "interval", cfg.scalingInterval)
		}
		return provider, nil, nil

	case "azure-vmss":
		if cfg.azureSubscriptionID == "" {
			return nil, nil, fmt.Errorf("-azure-subscription-id (or LB_AZURE_SUBSCRIPTION_ID) is required for the azure-vmss provider")
		}
		if cfg.azureResourceGroup == "" {
			return nil, nil, fmt.Errorf("-azure-resource-group (or LB_AZURE_RESOURCE_GROUP) is required for the azure-vmss provider")
		}
		groups, err := parseAzureVMSSGroups(cfg.azureVMSSGroups)
		if err != nil {
			return nil, nil, err
		}
		if len(groups) == 0 {
			return nil, nil, fmt.Errorf("-azure-vmss-groups (or LB_AZURE_VMSS_GROUPS) must specify at least one group")
		}

		cred, err := azidentity.NewDefaultAzureCredential(nil)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create Azure credential: %w", err)
		}

		provider, err := pool.NewAzureVMSSProvider(cfg.azureSubscriptionID, cfg.azureResourceGroup, groups, cred)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create azure-vmss provider: %w", err)
		}
		slog.Info("using azure-vmss provider", "component", "controlplane", "groups", len(groups), "resource_group", cfg.azureResourceGroup)
		return provider, nil, nil

	case "file":
		provider, err := pool.NewFileProvider(cfg.fileProviderPath)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create file provider: %w", err)
		}
		slog.Info("using file provider", "component", "controlplane", "path", cfg.fileProviderPath)
		return provider, nil, nil

	case "kubernetes":
		groups, err := pool.ParseKubernetesGroups(cfg.k8sGroups)
		if err != nil {
			return nil, nil, err
		}
		if len(groups) == 0 {
			return nil, nil, fmt.Errorf("-k8s-groups (or LB_K8S_GROUPS) must specify at least one group")
		}

		provider, err := pool.NewKubernetesProvider(cfg.k8sKubeconfig, groups)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create kubernetes provider: %w", err)
		}
		slog.Info("using kubernetes provider", "component", "controlplane", "groups", len(groups))
		return provider, nil, nil

	default:
		return nil, nil, fmt.Errorf("unknown provider %q (must be 'fake', 'azure-vmss', or 'kubernetes')", kind)
	}
}

// parseAzureVMSSGroups parses a comma-separated list of
// "group:scaleSetName:port[:weight]" specs into AzureVMSSGroup values.
func parseAzureVMSSGroups(spec string) ([]pool.AzureVMSSGroup, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}

	var groups []pool.AzureVMSSGroup
	for _, entry := range strings.Split(spec, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.Split(entry, ":")
		if len(parts) < 3 || len(parts) > 4 {
			return nil, fmt.Errorf("invalid azure-vmss-groups entry %q: expected group:scaleSetName:port[:weight]", entry)
		}

		portVal, err := strconv.ParseInt(parts[2], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid port in azure-vmss-groups entry %q: %w", entry, err)
		}
		port := int(portVal)

		var weight int32 = 1
		if len(parts) == 4 {
			w, err := strconv.ParseInt(parts[3], 10, 32)
			if err != nil {
				return nil, fmt.Errorf("invalid weight in azure-vmss-groups entry %q: %w", entry, err)
			}
			weight = int32(w)
		}

		groups = append(groups, pool.AzureVMSSGroup{
			Group:        parts[0],
			ScaleSetName: parts[1],
			Port:         port,
			Weight:       weight,
		})
	}

	return groups, nil
}
