package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"NYCU-SDC/caravanserai/internal/agent"
	agentapiserver "NYCU-SDC/caravanserai/internal/agent/apiserver"
	forwardhandler "NYCU-SDC/caravanserai/internal/agent/apiserver/handler/forward"
	logshandler "NYCU-SDC/caravanserai/internal/agent/apiserver/handler/logs"
	"NYCU-SDC/caravanserai/internal/agent/docker"
	"NYCU-SDC/caravanserai/internal/agent/identity"
	"NYCU-SDC/caravanserai/internal/agent/pgbackrest"
	"NYCU-SDC/caravanserai/internal/agent/proxy"
	"NYCU-SDC/caravanserai/internal/agentauth"
	"NYCU-SDC/caravanserai/internal/appinit"
	"NYCU-SDC/caravanserai/internal/config"
	"NYCU-SDC/caravanserai/internal/overlay"
	"NYCU-SDC/caravanserai/internal/overlay/keyref"
	"NYCU-SDC/caravanserai/internal/trace"

	"github.com/NYCU-SDC/summer/pkg/problem"
	"go.uber.org/zap"
)

// Build-time variables injected by the Makefile via -ldflags.
var (
	AppName    = "cara-agent"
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

	cfg, cfgLog := config.LoadAgent()
	if err := cfg.Validate(); err != nil {
		log.Fatalf("invalid config: %v", err)
	}

	logger, err := appinit.InitLogger(cfg.Debug, appMetadata)
	if err != nil {
		log.Fatalf("failed to init logger: %v", err)
	}

	cfgLog.FlushToZap(logger)
	logger.Info("Starting cara-agent...", zap.String("server", cfg.ServerURL))

	shutdownOtel, err := appinit.InitOpenTelemetry(AppName, Version, BuildTime, CommitHash, Env, cfg.OtelCollectorUrl)
	if err != nil {
		logger.Fatal("Failed to init OpenTelemetry", zap.Error(err))
	}

	// trace middleware is available for future HTTP callbacks from the server.
	_ = trace.NewMiddleware(logger, cfg.Debug)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	agentClient := agent.NewClient(logger, cfg.ServerURL, cfg.NodeName)
	// The Node token comes from AGENT_TOKEN_FILE, from an earlier enrolment, or
	// from trading JOIN_TOKEN_FILE for one (CARA-138). Without one, every
	// request would be refused, so the agent does not start.
	nodeToken, err := identity.Resolve(ctx, identity.Config{
		TokenFile:     cfg.TokenFile,
		JoinTokenFile: cfg.JoinTokenFile,
		Dir:           filepath.Join(cfg.DataRoot, "identity"),
		IsRefusal:     func(err error) bool { return errors.Is(err, agent.ErrJoinRefused) },
	}, agentClient, logger)
	if err != nil {
		logger.Fatal("Cannot obtain this Node's token", zap.Error(err))
	}
	agentClient.SetToken(nodeToken)

	// ── Headscale overlay join ────────────────────────────────────────────
	// Overlay networking is opt-in in 1.0 (CARA-55): the agent joins the
	// Headscale mesh only when both HeadscaleURL and PreauthKeyFile are
	// configured.  When they are unset the agent runs on the underlay as
	// before.  This is expected to become mandatory once the Headscale epic
	// (CARA-47) is complete.  A join failure is fatal — the agent must not
	// silently fall back to the underlay when overlay was requested.
	//
	// Held beyond the block below so the agent API can also be served on the
	// overlay; nil when overlay networking is disabled.
	var overlayClient *overlay.TsnetClient

	if cfg.HeadscaleURL != "" && cfg.PreauthKeyFile != "" {
		overlayHostname := cfg.OverlayHostname
		if overlayHostname == "" {
			overlayHostname = cfg.NodeName
		}

		overlayClient, err = overlay.NewTsnetClient(overlay.TsnetConfig{
			ControlURL:     cfg.HeadscaleURL,
			PreauthKeyFile: cfg.PreauthKeyFile,
			Hostname:       overlayHostname,
			StateDir:       filepath.Join(cfg.DataRoot, "overlay"),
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
		agentClient.SetOverlayIP(result.OverlayIP)

		// Derive the pre-auth key reference so heartbeats can be bound to the
		// Cara Node this key was issued for (CARA-68). Only the hash is sent;
		// the raw key never leaves this host beyond the overlay handshake.
		if rawKey, keyErr := os.ReadFile(cfg.PreauthKeyFile); keyErr != nil {
			logger.Warn("Could not read pre-auth key for identity binding; heartbeats will omit keyRef",
				zap.Error(keyErr))
		} else {
			hash, _ := keyref.Hash(strings.TrimSpace(string(rawKey)))
			agentClient.SetKeyRef(hash)
		}

		logger.Info("Joined Headscale overlay",
			zap.String("overlay_ip", result.OverlayIP),
			zap.String("dns_name", result.DNSName),
		)
	} else {
		logger.Info("Overlay networking disabled (headscale_url/preauth_key_file not set), running on underlay")
	}

	dockerRuntime, err := docker.NewDockerRuntime(cfg.DockerHost, cfg.DataRoot, logger)
	if err != nil {
		logger.Fatal("Failed to create Docker runtime", zap.Error(err))
	}
	defer func() {
		if closeErr := dockerRuntime.Close(); closeErr != nil {
			logger.Warn("Failed to close Docker runtime", zap.Error(closeErr))
		}
	}()

	// Every start of a Project's containers, from the poll loop and from a
	// backup alike, goes through this guard: an assignment this node has
	// reported stopped is never started here again (CARA-92). The raw runtime
	// is kept only for what never starts a Project container: capacity
	// probes, the pgBackRest repo host, logs and port forwarding.
	stopLatches := agent.NewStopLatches(cfg.DataRoot)
	projectRuntime := agent.GuardRuntime(dockerRuntime, stopLatches)

	// Parse agent port for heartbeat reporting.
	agentPort, err := strconv.Atoi(cfg.ListenPort)
	if err != nil {
		logger.Fatal("Invalid agent port", zap.String("port", cfg.ListenPort), zap.Error(err))
	}

	// ── Ingress reverse proxy ───────────────────────────────────────────
	routeTable := proxy.NewRouteTable(logger)
	proxyServer := proxy.NewServer(logger, cfg.ProxyListenAddr, routeTable)

	go func() {
		if proxyErr := proxyServer.ListenAndServe(); proxyErr != nil {
			logger.Fatal("Proxy server failed", zap.Error(proxyErr))
		}
	}()

	if overlayClient != nil {
		ingressLn, err := overlayIngressListener(overlayClient)
		if err != nil {
			logger.Fatal("Failed to open the overlay ingress listener", zap.Error(err))
		}
		go func() {
			if proxyErr := proxyServer.Serve(ingressLn); proxyErr != nil {
				logger.Fatal("Overlay ingress proxy failed", zap.Error(proxyErr))
			}
		}()
	}

	// ── Managed volume backups ──────────────────────────────────────────
	backupSupport, err := agent.NewBackupSupport(cfg, agentClient, projectRuntime, routeTable, Version, logger)
	if err != nil {
		logger.Fatal("Failed to configure Managed volume backups", zap.Error(err))
	}

	// ── pgBackRest repo host ────────────────────────────────────────────
	// Only with an object store: the repo host stores stanzas there. It does
	// nothing until a PostgresDifferential Project is authorized.
	var repoHost *pgbackrest.RepoHost
	if cfg.S3.Enabled() {
		repoHost = pgbackrest.NewRepoHost(dockerRuntime, pgbackrest.Config{
			DataRoot: cfg.DataRoot,
			NodeName: cfg.NodeName,
			S3: pgbackrest.S3{
				Endpoint:  cfg.S3.Endpoint,
				Bucket:    cfg.S3.Bucket,
				Region:    cfg.S3.Region,
				AccessKey: cfg.S3.AccessKey,
				SecretKey: cfg.S3.SecretKey,
				CAFile:    cfg.S3.CAFile,
			},
		}, logger)
	}

	// Validate has already rejected malformed values, so this cannot fail.
	reservedCPU, reservedMemory, _ := cfg.SystemReserved()

	go agent.Run(ctx, agent.RunConfig{
		Client:            agentClient,
		Runtime:           projectRuntime,
		StopLatches:       stopLatches,
		HeartbeatInterval: cfg.HeartbeatInterval,
		AgentPort:         agentPort,
		AdvertiseIP:       cfg.AdvertiseIP,
		Resources:         dockerRuntime,
		SystemReserved:    agent.SystemReserved{CPUMilli: reservedCPU, MemoryBytes: reservedMemory},
		DataRoot:          cfg.DataRoot,
		Routes:            routeTable,
		Backups:           backupSupport,
		RepoHost:          repoHost,
		Logger:            logger,
	})

	// ── Agent HTTP server ────────────────────────────────────────────────
	// Everything but /healthz accepts only requests cara-server signed
	// (CARA-139). The key is fetched with the Node token; until it arrives
	// those requests get 503.
	serverKeys := &agentauth.KeyHolder{}
	go agentauth.KeepFetched(ctx, agentClient.FetchSigningKey, serverKeys,
		5*time.Second, 10*time.Minute, logger)
	apiSrv := agentapiserver.New(logger, agentauth.NewVerifier(cfg.NodeName, serverKeys))

	forwardPW := problem.NewWithMapping(forwardhandler.NewProblemMapping())
	apiSrv.Register(forwardhandler.NewHandler(logger, dockerRuntime, forwardPW))

	logsPW := problem.NewWithMapping(logshandler.NewProblemMapping())
	apiSrv.Register(logshandler.NewHandler(logger, dockerRuntime, logsPW))

	httpServer := &http.Server{
		Handler: apiSrv.Handler(),
	}

	// A nil interface value and a nil *TsnetClient inside a non-nil interface
	// are different things; convert explicitly so agentListeners sees nil when
	// overlay networking is disabled.
	var overlayFor overlayListener
	if overlayClient != nil {
		overlayFor = overlayClient
	}

	listeners, err := agentListeners(cfg.ListenPort, overlayFor)
	if err != nil {
		logger.Fatal("Failed to open agent listeners", zap.Error(err))
	}

	// Every listener is served by the same http.Server so the handler set and
	// the shutdown path stay single-sourced: Shutdown closes all of them.
	for _, ln := range listeners {
		logger.Info("Agent HTTP server listening", zap.String("addr", ln.Addr().String()))
		go func() {
			if srvErr := httpServer.Serve(ln); srvErr != nil && srvErr != http.ErrServerClosed {
				logger.Fatal("Agent HTTP server failed", zap.Error(srvErr))
			}
		}()
	}

	logger.Info("Agent running, waiting for shutdown signal...")

	<-ctx.Done()
	logger.Info("Shutting down cara-agent...")

	// Gracefully shut down the proxy server.
	proxyShutdownCtx, proxyShutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer proxyShutdownCancel()
	if err := proxyServer.Shutdown(proxyShutdownCtx); err != nil {
		logger.Error("Proxy server forced to shutdown", zap.Error(err))
	}

	// Gracefully shut down the HTTP server.
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("Agent HTTP server forced to shutdown", zap.Error(err))
	}

	otelCtx, otelCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer otelCancel()
	if err := shutdownOtel(otelCtx); err != nil {
		logger.Error("OpenTelemetry forced to shutdown", zap.Error(err))
	}

	logger.Info("cara-agent stopped")
}
