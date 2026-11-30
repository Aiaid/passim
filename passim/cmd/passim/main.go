package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/passim/passim/internal/api"
	"github.com/passim/passim/internal/appmetrics"
	"github.com/passim/passim/internal/auth"
	"github.com/passim/passim/internal/db"
	"github.com/passim/passim/internal/docker"
	"github.com/passim/passim/internal/node"
	"github.com/passim/passim/internal/setup"
	"github.com/passim/passim/internal/speedtest"
	"github.com/passim/passim/internal/sse"
	"github.com/passim/passim/internal/ssl"
	"github.com/passim/passim/internal/task"
	"github.com/passim/passim/internal/template"
	"github.com/passim/passim/internal/update"
	"github.com/passim/passim/internal/version"
)

//go:embed all:dist
var webDist embed.FS

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--version", "-v":
			fmt.Printf("passim %s (%s) built %s\n", version.Version, version.Commit, version.BuildTime)
			os.Exit(0)
		case "update-exec":
			runUpdateExec(os.Args[2:])
			os.Exit(0)
		case "reset-api-key":
			runResetAPIKey()
			os.Exit(0)
		}
	}

	dataDir := getEnvDefault("DATA_DIR", "/data")
	templateDir := getEnvDefault("TEMPLATE_DIR", "/etc/passim/templates")

	database, err := db.Open(filepath.Join(dataDir, "passim.db"))
	if err != nil {
		log.Fatalf("failed to open database: %v", err)
	}
	defer database.Close()

	if err := db.Migrate(database); err != nil {
		log.Fatalf("failed to run migrations: %v", err)
	}

	// First-time setup: generate node_id, API Key, JWT secret.
	// firstBootAPIKey is non-empty only on the first run — it's needed by
	// MaybeJoinHub so the hub can call back into us.
	firstBootAPIKey, err := setup.Init(database)
	if err != nil {
		log.Fatalf("failed to initialise: %v", err)
	}

	// Load JWT secret from DB
	jwtSecret, err := db.GetConfig(database, "jwt_secret")
	if err != nil || jwtSecret == "" {
		log.Fatal("jwt_secret not found in config")
	}
	jwtMgr := auth.NewJWTManager(jwtSecret, 7*24*time.Hour)

	// Docker client
	dockerClient, err := docker.NewClient()
	if err != nil {
		log.Printf("warning: docker not available: %v", err)
	}

	// Template registry
	registry := template.NewRegistry()
	if err := registry.LoadDir(templateDir); err != nil {
		log.Printf("warning: failed to load templates: %v", err)
	}

	// SSL configuration — SSL_MODE=off disables TLS entirely (dev mode)
	sslMode := getEnvDefault("SSL_MODE", "self-signed")
	sslDomain := os.Getenv("SSL_DOMAIN")
	sslBaseDomain := os.Getenv("DNS_BASE_DOMAIN") // DNS reflector (e.g., "dns.passim.io")
	sslEmail := os.Getenv("SSL_EMAIL")
	port := getEnvDefault("PORT", "8443")
	publicPort := getEnvDefault("MANAGEMENT_PORT", port)
	if n, err := strconv.Atoi(publicPort); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != publicPort {
		log.Fatal("MANAGEMENT_PORT must be a port number between 1 and 65535")
	}
	dualNetwork := os.Getenv("PASSIM_DUAL_STACK_NETWORK")
	appNetwork := getEnvDefault("PASSIM_APP_NETWORK", "passim")
	bind4, bind6 := getEnvDefault("PASSIM_BIND_IPV4", "0.0.0.0"), getEnvDefault("PASSIM_BIND_IPV6", "::")
	if dualNetwork != "" {
		ip4, err4 := netip.ParseAddr(bind4)
		ip6, err6 := netip.ParseAddr(bind6)
		if err4 != nil || !ip4.Is4() || err6 != nil || !ip6.Is6() || ip6.Is4In6() || ip6.Zone() != "" {
			log.Fatal("PASSIM_BIND_IPV4 and PASSIM_BIND_IPV6 must be IPv4 and IPv6 host addresses")
		}
		if dockerClient == nil || dualNetwork == appNetwork {
			log.Fatal("PASSIM_DUAL_STACK_NETWORK requires a separate Docker bridge")
		}
		hostname, _ := os.Hostname()
		info, err := dockerClient.InspectContainer(context.Background(), hostname)
		if err != nil || info.NetworkSettings == nil {
			log.Fatal("cannot inspect Passim's Docker network; check the Docker socket mount")
		}
		endpoint := info.NetworkSettings.Networks[dualNetwork]
		if info.HostConfig == nil || string(info.HostConfig.NetworkMode) != dualNetwork || endpoint == nil || endpoint.IPAddress == "" || endpoint.GlobalIPv6Address == "" {
			log.Fatalf("Passim must start on Docker network %q with both IPv4 and IPv6 addresses", dualNetwork)
		}
	}
	if sslDomain != "" {
		sslDomain, err = ssl.NormalizeDomain(sslDomain)
		if err != nil {
			log.Fatalf("invalid SSL_DOMAIN: %v", err)
		}
	} else if (sslMode == "auto" || sslMode == "letsencrypt") && os.Getenv("DNS_DUAL_STACK") == "true" {
		sslDomain, err = loadReflectorDomain(database, sslBaseDomain, ssl.DiscoverDualStackDomain)
		if err != nil {
			log.Fatalf("configure dual-stack TLS domain: %v", err)
		}
		if label, _, _ := strings.Cut(sslDomain, "."); len(label) == 8 {
			log.Printf("using IPv4-only 2DNS hostname %s; set SSL_DOMAIN to adopt a dual-stack hostname", sslDomain)
		}
	}

	var sslMgr *ssl.SSLManager
	var tlsConfig *tls.Config
	if sslMode != "off" {
		sslMgr = ssl.NewSSLManager(ssl.SSLManagerConfig{
			Mode:       sslMode,
			DataDir:    dataDir,
			Domain:     sslDomain,
			BaseDomain: sslBaseDomain,
			Email:      sslEmail,
		})
		if err := sslMgr.Init(); err != nil {
			log.Fatalf("SSL init failed: %v", err)
		}
		tlsConfig, err = sslMgr.GetTLSConfig()
		if err != nil {
			log.Fatalf("TLS configuration failed: %v", err)
		}
		sslDomain = sslMgr.GetDomain()
	}

	// Eagerly initialise the ACME HTTP-01 challenge handler so that
	// autocert.Manager.tryHTTP01 is true before any GetCertificate call.
	// The returned handler is reused by the port-80 HTTP server below.
	var acmeHandler http.Handler
	if sslMgr != nil {
		var redirect http.Handler
		if sslDomain != "" {
			redirect = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, managementURL("https", sslDomain, publicPort)+r.URL.RequestURI(), http.StatusMovedPermanently)
			})
		}
		acmeHandler = sslMgr.HTTPHandler(redirect)
	}

	// Export SSL cert to shared directory for child containers
	if sslMgr != nil {
		if sslMgr.GetMode() != "auto" {
			// self-signed / custom: cert is available immediately.
			if _, err := sslMgr.ExportToShared(); err != nil {
				log.Printf("warning: SSL cert export: %v", err)
			}
		}
		// Periodic re-export (catches autocert lazy init + renewals).
		// auto mode is lazy: the ACME flow only runs on the first TLS handshake
		// (or first explicit GetCertificate call). The initial 15s call may hit
		// transient ACME errors (e.g. stale "No such authorization"); retry on
		// a short interval until the first export succeeds, then switch to a
		// long ticker for renewals.
		go func() {
			// Wait for the HTTPS + HTTP-01 servers to start so that the
			// ACME HTTP-01 challenge can be served on port 80.
			time.Sleep(15 * time.Second)

			retry := time.NewTicker(30 * time.Second)
			defer retry.Stop()
			for {
				changed, err := sslMgr.ExportToShared()
				if err != nil {
					log.Printf("warning: SSL cert export: %v", err)
					<-retry.C
					continue
				}
				if changed && dockerClient != nil {
					restartTLSApps(database, dockerClient, dataDir)
				}
				break
			}

			ticker := time.NewTicker(1 * time.Hour)
			defer ticker.Stop()
			for range ticker.C {
				changed, err := sslMgr.ExportToShared()
				if err != nil {
					log.Printf("cert sync: export failed: %v", err)
					continue
				}
				if changed && dockerClient != nil {
					restartTLSApps(database, dockerClient, dataDir)
				}
			}
		}()
	}

	// Task queue
	taskQueue := task.NewQueue(database, 100)

	// SSE broker
	sseBroker := sse.NewBroker()

	// Iperf server (default off — start via API toggle)
	iperfSrv := speedtest.NewIperfServer("5201")
	defer iperfSrv.Stop()

	// WebAuthn manager — rpID/rpOrigin must match the domain the browser sees.
	// rpOrigin must include non-standard ports (anything other than 443 for HTTPS / 80 for HTTP).
	// Priority: explicit or discovered canonical domain, then localhost.
	rpID := "localhost"
	scheme := "https"
	if sslMode == "off" {
		scheme = "http"
	}
	if sslDomain != "" {
		rpID = sslDomain
	}
	rpOrigin := managementURL(scheme, rpID, publicPort)
	webauthnMgr, err := auth.NewWebAuthnManager(rpID, rpOrigin)
	if err != nil {
		log.Printf("warning: WebAuthn init failed: %v", err)
	}
	log.Printf("webauthn: rpID=%s rpOrigin=%s", rpID, rpOrigin)
	if sslDomain != "" {
		log.Printf("Passim URL: %s", rpOrigin)
	}

	// Auto-discover Docker volume/bind mount backing dataDir (for Docker-in-Docker deploys)
	dataVolume := os.Getenv("DATA_VOLUME") // explicit override
	var dataHostPath string
	if dataVolume == "" && dockerClient != nil {
		dataVolume, dataHostPath = discoverDataMount(dockerClient, dataDir)
		if dataVolume != "" {
			log.Printf("auto-discovered data volume: %s", dataVolume)
		} else if dataHostPath != "" {
			log.Printf("auto-discovered data host path: %s (bind mount mode)", dataHostPath)
		}
	}

	// Set up "passim" Docker network for container-to-container communication.
	// Passim joins with alias "passim" so deployed apps can reach it via DNS.
	if dockerClient != nil {
		ctx := context.Background()
		if err := dockerClient.EnsureNetwork(ctx, appNetwork); err != nil {
			if dualNetwork != "" {
				log.Fatalf("failed to ensure passim network: %v", err)
			}
			log.Printf("warning: failed to ensure passim network: %v", err)
		} else {
			hostname, _ := os.Hostname()
			aliases := []string{"passim"}
			if dualNetwork != "" && sslDomain != "" {
				aliases = append(aliases, sslDomain)
			}
			if err := dockerClient.ConnectNetwork(ctx, appNetwork, hostname, aliases); err != nil {
				// Ignore "already connected" errors
				if !strings.Contains(err.Error(), "already exists") {
					if dualNetwork != "" {
						log.Fatalf("failed to join passim network: %v", err)
					}
					log.Printf("warning: failed to join passim network: %v", err)
				}
			} else {
				log.Printf("joined Docker app network %s (alias: passim)", appNetwork)
			}
		}
	}

	// Initialize Node Hub for remote node management
	nodeHub := node.NewHub(database, sseBroker)
	nodeHub.Start(context.Background())
	defer nodeHub.Stop()

	// Update checker + updater
	githubRepo := getEnvDefault("GITHUB_REPO", "aiaid/passim")
	imageName := getEnvDefault("IMAGE_NAME", "ghcr.io/aiaid/passim")
	checker := update.NewChecker(githubRepo)
	var updater *update.Updater
	if dockerClient != nil {
		updater = update.NewUpdater(dockerClient, imageName)
	}

	pairingStore := auth.NewPairingStore()

	// Metrics collector — polls app containers for traffic/online stats
	var metricsCollector *appmetrics.Collector
	if dockerClient != nil && registry != nil {
		metricsCollector = appmetrics.NewCollector(database, dockerClient, registry)
	}

	deps := api.Deps{
		DB:                database,
		JWT:               jwtMgr,
		WebAuthn:          webauthnMgr,
		Pairing:           pairingStore,
		Docker:            dockerClient,
		Hy2:               api.NewHy2Maintenance(dockerClient),
		Templates:         registry,
		SSL:               sslMgr,
		Iperf:             iperfSrv,
		Tasks:             taskQueue,
		SSE:               sseBroker,
		NodeHub:           nodeHub,
		DataDir:           dataDir,
		DataVolume:        dataVolume,
		DataHostPath:      dataHostPath,
		DualStackNetwork:  dualNetwork,
		AppNetwork:        appNetwork,
		DualStackBindIPv4: bind4,
		DualStackBindIPv6: bind6,
		Checker:           checker,
		Updater:           updater,
		MetricsCollector:  metricsCollector,
	}

	// Register task handlers (deploy/undeploy) — after deps assembled
	if dockerClient == nil {
		deps.Docker = nil
	}
	api.RegisterTaskHandlers(taskQueue, deps)
	if err := api.RecoverHy2Updates(database); err != nil {
		log.Fatalf("recover Hy2 maintenance journal: %v", err)
	}
	taskQueue.Start(2)
	defer taskQueue.Stop()

	// Start metrics polling for running apps with metrics config
	if metricsCollector != nil {
		apps, _ := db.ListApps(database)
		for _, app := range apps {
			if app.Status != "running" {
				continue
			}
			if tmpl, ok := registry.Get(app.Template); ok && tmpl.Metrics != nil {
				metricsCollector.StartPolling(&app, tmpl)
			}
		}
	}

	router := api.NewRouter(deps)

	// Serve embedded web UI
	webFS, err := fs.Sub(webDist, "dist")
	if err != nil {
		log.Fatalf("failed to access embedded web files: %v", err)
	}
	api.ServeStatic(router.(*gin.Engine), webFS)

	addr := ":" + port

	srv := &http.Server{
		Addr:         addr,
		TLSConfig:    tlsConfig,
		Handler:      router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		if sslMode == "off" {
			log.Printf("passim listening on %s (HTTP — dev mode)", addr)
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("server error: %v", err)
			}
			return
		}

		log.Printf("passim listening on %s (HTTPS)", addr)
		if err := srv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	// HTTP server on port 80: ACME challenges + health check + redirect to HTTPS (skip in dev mode)
	if sslMode != "off" && acmeHandler != nil {
		go func() {
			mux := http.NewServeMux()
			mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("ok"))
			})
			mux.Handle("/", acmeHandler)
			httpSrv := &http.Server{
				Addr:    ":80",
				Handler: mux,
			}
			if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Printf("HTTP server (:80) error: %v (ACME challenges may not work)", err)
			}
		}()
	}

	// Start background update checker (every 24h)
	updateCtx, updateCancel := context.WithCancel(context.Background())
	defer updateCancel()
	checker.StartBackground(updateCtx, 24*time.Hour)
	api.StartHy2Scheduler(updateCtx, deps)

	// If the operator launched this node with INVITE/HUB env vars, register
	// with the hub in the background. Runs only on first boot (when Init
	// returned a plaintext key); subsequent boots skip silently.
	setup.MaybeJoinHub(updateCtx, database, sslMgr, publicPort, firstBootAPIKey)

	// Stop all metrics pollers on shutdown
	if metricsCollector != nil {
		defer metricsCollector.StopAll()
	}

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("shutting down...")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatalf("forced shutdown: %v", err)
	}
	log.Println("bye")
}

func managementURL(scheme, domain, port string) string {
	if (scheme == "https" && port != "443") || (scheme == "http" && port != "80") {
		domain += ":" + port
	}
	return scheme + "://" + domain
}

func loadReflectorDomain(database *sql.DB, base string, discover func(string) (string, error)) (string, error) {
	base, err := ssl.NormalizeDomain(base)
	if err != nil {
		return "", err
	}
	key := "dual_stack_domain:" + base
	domain, err := db.GetConfig(database, key)
	if err != nil || domain != "" {
		return domain, err
	}
	domain, err = discover(base)
	if err != nil {
		return "", err
	}
	return domain, db.SetConfig(database, key, domain)
}

// runUpdateExec handles the "passim update-exec" subcommand.
// This runs inside the helper container to orchestrate the container switch.
func runUpdateExec(args []string) {
	var targetID, name, config string

	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, "--target="):
			targetID = strings.TrimPrefix(arg, "--target=")
		case strings.HasPrefix(arg, "--name="):
			name = strings.TrimPrefix(arg, "--name=")
		case strings.HasPrefix(arg, "--config="):
			config = strings.TrimPrefix(arg, "--config=")
		}
	}

	if targetID == "" || name == "" || config == "" {
		log.Fatal("update-exec: --target, --name, and --config are required")
	}

	dockerClient, err := docker.NewClient()
	if err != nil {
		log.Fatalf("update-exec: docker client: %v", err)
	}
	defer dockerClient.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if err := update.ExecSwitch(ctx, dockerClient, targetID, name, config); err != nil {
		log.Fatalf("update-exec: %v", err)
	}

	log.Println("update-exec: switch completed successfully")
}

// runResetAPIKey regenerates the API key and prints the new one.
// Usage: passim reset-api-key [NEW_KEY]
func runResetAPIKey() {
	dataDir := getEnvDefault("DATA_DIR", "/data")
	database, err := db.Open(filepath.Join(dataDir, "passim.db"))
	if err != nil {
		log.Fatalf("reset-api-key: %v", err)
	}
	defer database.Close()

	var plain string
	if len(os.Args) > 2 {
		plain = os.Args[2]
	} else {
		var err error
		plain, _, err = auth.GenerateAPIKey()
		if err != nil {
			log.Fatalf("reset-api-key: generate key: %v", err)
		}
	}

	hash := auth.HashAPIKey(plain)
	if err := db.SetConfig(database, "api_key_hash", hash); err != nil {
		log.Fatalf("reset-api-key: %v", err)
	}

	// Bump auth_version to invalidate all existing JWTs
	if v, _ := db.GetConfig(database, "auth_version"); v != "" {
		n := 1
		fmt.Sscanf(v, "%d", &n)
		db.SetConfig(database, "auth_version", fmt.Sprintf("%d", n+1))
	}

	fmt.Printf("API key reset to: %s\n", plain)
	fmt.Println("Restart the container for changes to take effect.")
}

func getEnvDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// restartTLSApps restarts containers that have TLS cert files, after cert renewal.
func restartTLSApps(database *sql.DB, dockerClient docker.DockerClient, dataDir string) {
	apps, err := db.ListApps(database)
	if err != nil {
		log.Printf("cert sync: list apps: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, app := range apps {
		if app.ContainerID == "" || app.Status != "running" {
			continue
		}
		// Check if this app mounts the shared cert dir (has server.crt in config)
		appDir := filepath.Join(dataDir, "apps", app.Template+"-"+app.ID[:8], "configs")
		if _, err := os.Stat(filepath.Join(appDir, "server.crt")); err != nil {
			continue
		}
		if err := dockerClient.RestartContainer(ctx, app.ContainerID); err != nil {
			log.Printf("cert sync: restart %s-%s: %v", app.Template, app.ID[:8], err)
		} else {
			log.Printf("cert sync: restarted %s-%s after cert renewal", app.Template, app.ID[:8])
		}
	}
}

// discoverDataMount inspects the current container to find how dataDir is mounted.
// Returns (volumeName, "") for named volumes, or ("", hostPath) for bind mounts.
// Returns ("", "") if not running in Docker or no mount is found.
func discoverDataMount(dockerClient docker.DockerClient, dataDir string) (string, string) {
	hostname, err := os.Hostname()
	if err != nil {
		return "", ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	info, err := dockerClient.InspectContainer(ctx, hostname)
	if err != nil {
		return "", "" // not in Docker or can't inspect self
	}
	for _, m := range info.Mounts {
		if m.Destination == dataDir {
			if string(m.Type) == "volume" {
				return m.Name, ""
			}
			if string(m.Type) == "bind" {
				return "", m.Source
			}
		}
	}
	return "", ""
}
