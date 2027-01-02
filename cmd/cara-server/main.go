package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	v1 "NYCU-SDC/caravanserai/api/v1"
	"NYCU-SDC/caravanserai/internal/agentauth"
	"NYCU-SDC/caravanserai/internal/appinit"
	"NYCU-SDC/caravanserai/internal/config"
	"NYCU-SDC/caravanserai/internal/event"
	"NYCU-SDC/caravanserai/internal/headscale"
	"NYCU-SDC/caravanserai/internal/overlay"
	"NYCU-SDC/caravanserai/internal/server/adapter"
	"NYCU-SDC/caravanserai/internal/server/agentdialer"
	"NYCU-SDC/caravanserai/internal/server/apiserver"
	"NYCU-SDC/caravanserai/internal/server/auth"
	"NYCU-SDC/caravanserai/internal/server/authz"
	"NYCU-SDC/caravanserai/internal/server/controller"
	"NYCU-SDC/caravanserai/internal/server/handler"
	"NYCU-SDC/caravanserai/internal/server/handler/agentproxy"
	nodehandler "NYCU-SDC/caravanserai/internal/server/handler/node"
	overlayhandler "NYCU-SDC/caravanserai/internal/server/handler/overlay"
	projecthandler "NYCU-SDC/caravanserai/internal/server/handler/project"
	projectgrouphandler "NYCU-SDC/caravanserai/internal/server/handler/projectgroup"
	secrethandler "NYCU-SDC/caravanserai/internal/server/handler/secret"
	tokenhandler "NYCU-SDC/caravanserai/internal/server/handler/token"
	pgstore "NYCU-SDC/caravanserai/internal/store/postgres"
	"NYCU-SDC/caravanserai/internal/trace"

	"github.com/NYCU-SDC/summer/pkg/middleware"
	"github.com/NYCU-SDC/summer/pkg/problem"
	"go.uber.org/zap"
)

// Build-time variables injected by the Makefile via -ldflags.
var (
	AppName    = "cara-server"
	Version    = "dev"
	BuildTime  = "unknown"
	CommitHash = "unknown"
	Env        = "development"
)

func main() {
	if v := os.Getenv("APP_NAME"); v != "" {
		AppName = v
	}

	if BuildTime == "unknown" {
		BuildTime = "not provided (now: " + time.Now().Format(time.RFC3339) + ")"
	}

	if v := os.Getenv("ENV"); v != "" {
		Env = v
	}

	appMetadata := []zap.Field{
		zap.String("app_name", AppName),
		zap.String("version", Version),
		zap.String("build_time", BuildTime),
		zap.String("commit_hash", CommitHash),
		zap.String("environment", Env),
	}

	cfg, cfgLog := config.Load()
	if err := cfg.Validate(); err != nil {
		log.Fatalf("invalid config: %v", err)
	}
	// The lease settings are accepted and checked, but no election runs on
	// them yet (CARA-71 stage 2). Starting anyway would let an operator believe
	// two servers are protected from both serving at once.
	if cfg.LeaseEnabled() {
		log.Fatalf("invalid config: lease_s3_* configures the leader lease, which this version does not run yet; remove those settings")
	}

	logger, err := appinit.InitLogger(cfg.Debug, appMetadata)
	if err != nil {
		log.Fatalf("failed to init logger: %v", err)
	}

	cfgLog.FlushToZap(logger)
	logger.Info("Starting cara-server...")

	shutdownOtel, err := appinit.InitOpenTelemetry(AppName, Version, BuildTime, CommitHash, Env, cfg.OtelCollectorUrl)
	if err != nil {
		logger.Fatal("Failed to init OpenTelemetry", zap.Error(err))
	}

	// ============================================
	// Event Bus
	// ============================================

	eventBus := event.New(logger, 256)

	// ============================================
	// Store
	// ============================================

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pgStore, err := pgstore.New(ctx, cfg.DatabaseURL, logger, eventBus)
	if err != nil {
		logger.Fatal("Failed to connect to database", zap.Error(err))
	}
	defer pgStore.Close()

	// ============================================
	// Middleware
	// ============================================

	traceMiddleware := trace.NewMiddleware(logger, cfg.Debug)

	basicMiddleware := middleware.NewSet(traceMiddleware.RecoverMiddleware)
	basicMiddleware = basicMiddleware.Append(traceMiddleware.TraceMiddleware)

	// ============================================
	// API Server
	// ============================================

	apiSrv := apiserver.New(logger, basicMiddleware)

	// ── Headscale overlay join ────────────────────────────────────────────
	// Overlay networking is opt-in in 1.0 (CARA-74): cara-server joins the
	// Headscale mesh only when both HeadscaleURL and PreauthKeyFile are
	// configured.  Joining is what gives the server a route into the overlay
	// CGNAT range (100.64.0.0/10) so it can reach NAT-ed agents.  A join
	// failure is fatal — the server must not silently fall back to a transport
	// that cannot reach the overlay when overlay was requested.
	var overlayTransport http.RoundTripper
	if cfg.HeadscaleURL != "" && cfg.PreauthKeyFile != "" {
		overlayHostname := cfg.OverlayHostname
		if overlayHostname == "" {
			overlayHostname = "cara-server"
		}

		stateDir := cfg.OverlayStateDir
		if stateDir == "" {
			// Use a server-specific directory so tsnet state never collides
			// with a co-located cara-agent (whose default lives under
			// "cara-agent").
			base, err := os.UserConfigDir()
			if err != nil {
				logger.Fatal("Cannot determine overlay state directory", zap.Error(err))
			}
			stateDir = filepath.Join(base, "cara-server", "tsnet")
		}

		overlayClient, err := overlay.NewTsnetClient(overlay.TsnetConfig{
			ControlURL:     cfg.HeadscaleURL,
			PreauthKeyFile: cfg.PreauthKeyFile,
			Hostname:       overlayHostname,
			StateDir:       stateDir,
		}, logger)
		if err != nil {
			logger.Fatal("Invalid overlay configuration", zap.Error(err))
		}
		defer func() {
			if closeErr := overlayClient.Close(); closeErr != nil {
				logger.Warn("Failed to leave overlay network", zap.Error(closeErr))
			}
		}()

		logger.Info("Joining Headscale overlay...", zap.String("control_url", cfg.HeadscaleURL))
		result, err := overlay.JoinWithRetry(ctx, overlayClient, logger)
		if err != nil {
			logger.Fatal("Failed to join Headscale overlay", zap.Error(err))
		}
		overlayTransport = overlayClient.HTTPTransport()
		logger.Info("Joined Headscale overlay",
			zap.String("overlay_ip", result.OverlayIP),
			zap.String("dns_name", result.DNSName),
		)
	} else {
		logger.Info("Overlay networking disabled (headscale_url/preauth_key_file not set), using default transport")
	}

	// agentDialer is the single place cara-server resolves a Node name into a
	// dial-able HTTP endpoint for its agent.  When overlay is enabled it dials
	// through the tsnet-backed transport (reaching the agent's overlay IP);
	// otherwise Transport is nil and net/http.DefaultTransport is used.
	//
	// Every request to an agent is signed (CARA-139): agents refuse the rest.
	// The key lives in the database so a restored or new leader keeps it.
	signingKey, err := pgStore.AgentSigningKey(ctx, agentauth.GenerateKey)
	if err != nil {
		logger.Fatal("Cannot load the agent signing key", zap.Error(err))
	}
	agentSigner, err := agentauth.SignerFromKey(signingKey)
	if err != nil {
		logger.Fatal("Stored agent signing key is unusable", zap.Error(err))
	}
	agentDialer := agentdialer.New(agentdialer.Config{
		Nodes:     pgStore,
		Transport: overlayTransport,
		Signer:    agentSigner,
	})

	problemWriter := problem.NewWithMapping(handler.NewProblemMapping())
	apiSrv.Register(nodehandler.NewHandler(logger, pgStore, pgStore, pgStore, agentDialer, problemWriter))
	apiSrv.Register(projecthandler.NewHandler(logger, pgStore, problemWriter,
		projecthandler.WithPostgresDifferentialImage(cfg.PostgresDifferentialImage),
		projecthandler.WithDefaultBackupInterval(cfg.DefaultBackupInterval)))
	apiSrv.Register(secrethandler.NewHandler(logger, pgStore, problemWriter))
	apiSrv.Register(projectgrouphandler.NewHandler(logger, pgStore, problemWriter))
	apiSrv.Register(agentproxy.NewHandler(logger, pgStore, agentDialer, agentSigner, problemWriter))

	// Every route but the health probe needs a token (ADR-0031).
	breakGlassToken, err := readBreakGlassToken(cfg.BreakGlassTokenFile)
	if err != nil {
		logger.Fatal("Cannot read the break-glass token", zap.String("path", cfg.BreakGlassTokenFile), zap.Error(err))
	}
	if breakGlassToken == "" {
		logger.Warn("No break-glass token configured: only issued tokens can authenticate, and none can be issued until one exists")
	}
	apiSrv.RequireAuthentication(auth.NewAuthenticator(logger, pgStore, breakGlassToken))
	apiSrv.RequireAuthorization(authz.New(logger, pgStore))

	// Overlay administration (CARA-49): issue Headscale pre-auth keys and
	// list/revoke overlay nodes. Only active when Headscale admin credentials
	// are configured; otherwise the endpoints report "not configured".
	var hsClient headscale.Client
	if cfg.HeadscaleAPIURL != "" && cfg.HeadscaleAPIKey != "" {
		hsClient = headscale.NewHTTPClient(cfg.HeadscaleAPIURL, cfg.HeadscaleAPIKey, logger)
		logger.Info("Headscale overlay administration enabled", zap.String("api_url", cfg.HeadscaleAPIURL))
	}
	headscaleUser := cfg.HeadscaleUser
	if headscaleUser == "" {
		headscaleUser = "cara-node"
	}
	overlayHandler := overlayhandler.NewHandler(logger, hsClient, pgStore, pgStore, headscaleUser, problemWriter)
	apiSrv.Register(overlayHandler)

	nodeSettings := tokenhandler.NodeSettings{}
	if nodeSettings.ObjectStore, err = nodeObjectStore(cfg); err != nil {
		logger.Fatal("Cannot read the object store settings for Nodes", zap.Error(err))
	}
	if hsClient != nil && cfg.HeadscaleURL != "" {
		nodeSettings.HeadscaleURL = cfg.HeadscaleURL
		nodeSettings.IssuePreAuthKey = overlayHandler.IssuePreAuthKey
	}
	logger.Info("Settings given to Nodes that join with \"cara-agent join\"",
		zap.Bool("overlay", nodeSettings.IssuePreAuthKey != nil), zap.Bool("object_store", nodeSettings.ObjectStore != nil))
	apiSrv.Register(tokenhandler.NewHandler(logger, pgStore, problemWriter).WithNodeSettings(nodeSettings))

	// ============================================
	// Controller Manager
	// ============================================

	nodeAdapter := adapter.NewNodeStoreAdapter(pgStore)
	projectAdapter := adapter.NewProjectStoreAdapter(pgStore).WithGraceExpiredRelease(cfg.GraceExpiredRelease)

	ctrlManager := controller.NewManager(logger)

	ctrlManager.Add(controller.NewNodeHealthController(logger, nodeAdapter, eventBus))
	if cfg.DNSRecordsFile != "" {
		dnsController, err := controller.NewDNSRecordsController(logger, adapter.NewDNSStoreAdapter(pgStore), eventBus,
			cfg.DNSRecordsFile, controller.HostnamesUnder(cfg.DNSBaseDomain))
		if err != nil {
			logger.Fatal("Cannot set up DNS records", zap.Error(err))
		}
		ctrlManager.Add(dnsController)
		logger.Info("Publishing Project hostnames to Headscale",
			zap.String("path", cfg.DNSRecordsFile), zap.String("base_domain", cfg.DNSBaseDomain))
	}
	ctrlManager.Add(controller.NewProjectSchedulerController(logger,
		projectAdapter,
		adapter.NewNodeReadyAdapter(pgStore),
		eventBus,
	))
	ctrlManager.Add(controller.NewProjectTerminationController(logger,
		projectAdapter,
		eventBus,
	))
	ctrlManager.Add(controller.NewProjectReschedulerController(logger,
		projectAdapter,
		nodeAdapter,
		eventBus,
		controller.WithTerminatingTimeout(cfg.TerminatingTimeout),
		controller.WithRunningGracePeriod(cfg.RunningGracePeriod),
	))
	ctrlManager.Add(controller.NewFailedProjectReschedulerController(logger,
		projectAdapter,
		eventBus,
	))
	ctrlManager.Add(controller.NewProjectGCController(logger, pgStore, eventBus))
	// TODO: ProjectTimeoutController — reschedule Scheduled projects whose Agent goes silent (post-MVP)

	// ============================================
	// Run
	// ============================================

	// Start the Controller Manager in the background.
	go func() {
		if err := ctrlManager.Start(ctx); err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("Controller Manager stopped with error", zap.Error(err))
		}
	}()

	srv := &http.Server{
		Addr:    cfg.Host + ":" + cfg.Port,
		Handler: apiSrv.Handler(),
	}

	go func() {
		logger.Info("Listening", zap.String("addr", srv.Addr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatal("Server error", zap.Error(err))
		}
	}()

	<-ctx.Done()
	logger.Info("Shutting down gracefully...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("HTTP server forced to shutdown", zap.Error(err))
	}

	otelCtx, otelCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer otelCancel()
	if err := shutdownOtel(otelCtx); err != nil {
		logger.Error("OpenTelemetry forced to shutdown", zap.Error(err))
	}

	logger.Info("cara-server stopped")
}

// nodeObjectStore is the object store a joining Node is given, or nil when
// NODE_S3_ENDPOINT is not set.
func nodeObjectStore(cfg config.Config) (*v1.NodeObjectStore, error) {
	if cfg.NodeS3Endpoint == "" {
		return nil, nil
	}
	if cfg.NodeS3Bucket == "" || cfg.NodeS3AccessKey == "" || cfg.NodeS3SecretKey == "" {
		return nil, errors.New("NODE_S3_ENDPOINT needs NODE_S3_BUCKET, NODE_S3_ACCESS_KEY and NODE_S3_SECRET_KEY as well")
	}
	out := &v1.NodeObjectStore{
		Endpoint: cfg.NodeS3Endpoint, Bucket: cfg.NodeS3Bucket, Region: cfg.NodeS3Region,
		AccessKey: cfg.NodeS3AccessKey, SecretKey: cfg.NodeS3SecretKey,
	}
	if cfg.NodeS3CAFile != "" {
		ca, err := os.ReadFile(cfg.NodeS3CAFile)
		if err != nil {
			return nil, fmt.Errorf("NODE_S3_CA_FILE: %w", err)
		}
		out.CACert = string(ca)
	}
	return out, nil
}

// readBreakGlassToken returns the token in path, or "" when path is empty. A
// configured file that is unreadable or empty is an error: starting without the
// token the operator meant to set would lock them out.
func readBreakGlassToken(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", errors.New("the file is empty")
	}
	return token, nil
}
