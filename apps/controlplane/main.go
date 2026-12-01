// Command varde-control-plane serves the control-plane HTTP API,
// embeds the web UI, and runs the reconciler.
package main

import (
	"context"
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"net"
	"net/http"
	"net/url"

	"github.com/grendalaget/varde/go/identity"
	"github.com/grendalaget/varde/go/relay"

	"github.com/grendalaget/varde/apps/controlplane/internal/api"
	"github.com/grendalaget/varde/apps/controlplane/internal/auth"
	"github.com/grendalaget/varde/apps/controlplane/internal/outbound"
	"github.com/grendalaget/varde/apps/controlplane/internal/plugins"
	"github.com/grendalaget/varde/apps/controlplane/internal/plugins/supervisor"
	"github.com/grendalaget/varde/apps/controlplane/internal/reconciler"
	"github.com/grendalaget/varde/apps/controlplane/internal/secrets"
	"github.com/grendalaget/varde/apps/controlplane/internal/store"
	"github.com/grendalaget/varde/apps/controlplane/internal/webui"
)

// Set by -ldflags "-X main.version=...".
var version = "dev"

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func migrateOnPromotion(
	ctx context.Context,
	leader interface{ IsLeader() bool },
	migrate func() error,
	migrationComplete chan<- struct{},
	every time.Duration,
	log *slog.Logger,
) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !leader.IsLeader() {
				continue
			}
			if err := migrate(); err != nil {
				log.Warn("failed to apply migrations after promotion to LiteFS primary", "error", err)
				continue
			}
			close(migrationComplete)
			log.Info("applied migrations after promotion to LiteFS primary")
			return
		}
	}
}

type migrationGatedLeader struct {
	leader   interface{ IsLeader() bool }
	migrated <-chan struct{}
}

func (l migrationGatedLeader) IsLeader() bool {
	select {
	case <-l.migrated:
		return l.leader.IsLeader()
	default:
		return false
	}
}

// defaultDBURL keeps the sqlite db in ProgramData on Windows, where a
// service-context install expects it, and /var/lib elsewhere.
func defaultDBURL() string {
	if runtime.GOOS == "windows" {
		if pd := os.Getenv("ProgramData"); pd != "" {
			return "sqlite:///" + filepath.ToSlash(filepath.Join(pd, "VardeCP", "cp.db"))
		}
	}
	return "sqlite:///var/lib/varde-cp/cp.db"
}

// sqlitePath extracts the file path from a sqlite:/// db url, or "" for other
// schemes. Query params are stripped.
func sqlitePath(url string) string {
	if url != "" && !strings.HasPrefix(url, "sqlite://") {
		return ""
	}
	p := strings.TrimPrefix(url, "sqlite://")
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	// The Windows drive form sqlite:///C:/dir/db leaves /C:/dir/db after the
	// authority slash — drop it so os.MkdirAll sees a real drive path.
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' &&
		(p[1] >= 'A' && p[1] <= 'Z' || p[1] >= 'a' && p[1] <= 'z') {
		p = p[1:]
	}
	return p
}

func loopbackURL(listen, publicURL string) string {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		if parsed, parseErr := url.Parse(publicURL); parseErr == nil {
			port = parsed.Port()
		}
	}
	if port == "" {
		port = "8080"
	}
	return "http://127.0.0.1:" + port
}

// relayFlags collects repeatable --relay id=…,addr=… flags.
type relayFlags []api.RelayConf

func (r *relayFlags) String() string { return "" }
func (r *relayFlags) Set(v string) error {
	var rc api.RelayConf
	for _, kv := range strings.Split(v, ",") {
		k, val, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("bad --relay %q: want id=…,addr=…", v)
		}
		switch strings.TrimSpace(k) {
		case "id":
			rc.ID = val
		case "addr":
			rc.Addr = val
		}
	}
	if rc.ID == "" || rc.Addr == "" {
		return fmt.Errorf("bad --relay %q: need both id and addr", v)
	}
	*r = append(*r, rc)
	return nil
}

type serveCfg struct {
	gateway          gatewayOptions
	listen           string
	dbURL            string
	dataDir          string
	secretsKeyFile   string
	publicURL        string
	steamAPIKey      string
	dev              bool
	signup           string
	authMode         string
	fedSecret        string
	pluginManifests  []string
	embeddedRelay    string
	embeddedAddr     string
	relays           relayFlags
	heartbeatMs      int64
	leaseTTLMs       int64
	shortHeartbeatMs int64
	shortLeaseTTLMs  int64
	startGraceMs     int64
	suspectAfterMs   int64
	offlineAfterMs   int64
	logLevel         string
	fastLeaseTTLMs   int64
	leaseRenewMs     int64
}

// serveFlags returns a FlagSet bound to a fresh serveCfg; both interactive
// serving and `service run` parse the same flags (env vars still apply as
// defaults).
func serveFlags() (*flag.FlagSet, *serveCfg) {
	cfg := &serveCfg{}
	fs := flag.NewFlagSet("varde-control-plane", flag.ExitOnError)
	cfg.gateway.flags(fs)
	fs.StringVar(&cfg.listen, "listen", envOr("VARDE_LISTEN", ":8080"), "HTTP listen address")
	fs.StringVar(&cfg.dbURL, "db", envOr("VARDE_DB", defaultDBURL()), "database URL (sqlite:///path | postgres://…)")
	fs.StringVar(&cfg.dataDir, "data-dir", envOr("VARDE_DATA_DIR", ""), "directory for control-plane plugin data")
	fs.StringVar(&cfg.secretsKeyFile, "secrets-key-file", envOr("VARDE_SECRETS_KEY_FILE", ""), "file containing the 32-byte secrets encryption key")
	fs.StringVar(&cfg.publicURL, "public-url", envOr("VARDE_PUBLIC_URL", "http://localhost:8080"), "external base URL for device-link verification")
	fs.StringVar(&cfg.steamAPIKey, "steam-api-key", envOr("VARDE_STEAM_API_KEY", ""), "optional Steam Web API key for profile details")
	fs.BoolVar(&cfg.dev, "dev", false, "allow HTTP server-addon URLs outside loopback")
	fs.StringVar(&cfg.signup, "signup", envOr("VARDE_SIGNUP", ""), "signup policy: open|invite|closed (empty = open until first user, then invite)")
	fs.StringVar(&cfg.authMode, "auth-mode", envOr("VARDE_AUTH_MODE", "local"), "auth mode: local|federated (federated trusts varde.games tokens on /v1/auth/external)")
	fs.StringVar(&cfg.fedSecret, "federation-secret", envOr("VARDE_FEDERATION_SECRET", ""), "shared secret for varde.games federation tokens (required with --auth-mode=federated)")
	for _, path := range strings.Split(os.Getenv("VARDE_PLUGINS"), ",") {
		if path = strings.TrimSpace(path); path != "" {
			cfg.pluginManifests = append(cfg.pluginManifests, path)
		}
	}
	fs.Var((*pluginManifestFlags)(&cfg.pluginManifests), "plugin", "plugin manifest path (repeatable; VARDE_PLUGINS is comma-separated)")
	fs.StringVar(&cfg.embeddedRelay, "embedded-relay", envOr("VARDE_EMBEDDED_RELAY", ""), "run an in-process relay on this UDP addr (e.g. :3478)")
	fs.StringVar(&cfg.embeddedAddr, "embedded-relay-addr", envOr("VARDE_EMBEDDED_RELAY_ADDR", ""), "public addr of the embedded relay (default: --public-url host + embedded-relay port)")
	fs.Int64Var(&cfg.heartbeatMs, "heartbeat-interval-ms", envInt("VARDE_HEARTBEAT_INTERVAL_MS", 5000), "agent heartbeat interval")
	fs.Int64Var(&cfg.leaseTTLMs, "lease-ttl-ms", envInt("VARDE_LEASE_TTL_MS", 20000), "execution lease TTL")
	fs.Int64Var(&cfg.shortHeartbeatMs, "short-heartbeat-interval-ms", envInt("VARDE_SHORT_HEARTBEAT_INTERVAL_MS", 1000), "short-profile agent heartbeat interval")
	fs.Int64Var(&cfg.shortLeaseTTLMs, "short-lease-ttl-ms", envInt("VARDE_SHORT_LEASE_TTL_MS", 5000), "short-profile execution lease TTL")
	fs.Int64Var(&cfg.fastLeaseTTLMs, "fast-lease-ttl-ms", envInt("VARDE_FAST_LEASE_TTL_MS", 8000), "lease TTL for agents that renew every --lease-renew-interval-ms (0 disables fast leases)")
	fs.Int64Var(&cfg.leaseRenewMs, "lease-renew-interval-ms", envInt("VARDE_LEASE_RENEW_INTERVAL_MS", 1000), "fast lease renewal interval")
	fs.Int64Var(&cfg.startGraceMs, "start-grace-ms", envInt("VARDE_START_GRACE_MS", 30000), "extra lease while preparing/restoring")
	fs.Int64Var(&cfg.suspectAfterMs, "suspect-after-ms", envInt("VARDE_SUSPECT_AFTER_MS", 15000), "node suspect threshold")
	fs.Int64Var(&cfg.offlineAfterMs, "offline-after-ms", envInt("VARDE_OFFLINE_AFTER_MS", 30000), "node offline threshold")
	fs.StringVar(&cfg.logLevel, "log-level", envOr("VARDE_LOG_LEVEL", "info"), "slog level")
	fs.Var(&cfg.relays, "relay", "declared relay id=…,addr=… (repeatable)")
	return fs, cfg
}

type pluginManifestFlags []string

func (f *pluginManifestFlags) String() string { return strings.Join(*f, ",") }

func (f *pluginManifestFlags) Set(path string) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return errors.New("plugin manifest path must not be empty")
	}
	*f = append(*f, path)
	return nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "service" {
		os.Exit(serviceCmd(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "service-token" {
		os.Exit(serviceTokenCmd(os.Args[2:]))
	}
	fs, cfg := serveFlags()
	_ = fs.Parse(os.Args[1:])

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, cfg, nil); err != nil {
		slog.Error("control-plane failed", "error", err)
		os.Exit(1)
	}
}

// serve runs the control plane until ctx is canceled or the server fails.
// logOut overrides the JSON log destination (the Windows service logs to a
// file); nil means stdout.
func serve(ctx context.Context, cfg *serveCfg, logOut io.Writer) error {
	if err := validateTimingProfile("standard", cfg.heartbeatMs, cfg.leaseTTLMs); err != nil {
		return err
	}
	if err := validateTimingProfile("short", cfg.shortHeartbeatMs, cfg.shortLeaseTTLMs); err != nil {
		return err
	}
	pluginRegistry, err := plugins.Load(cfg.pluginManifests)
	if err != nil {
		return err
	}
	var level slog.Level
	_ = level.UnmarshalText([]byte(cfg.logLevel))
	if logOut == nil {
		logOut = os.Stdout
	}
	log := slog.New(slog.NewJSONHandler(logOut, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	if p := sqlitePath(cfg.dbURL); p != "" {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return fmt.Errorf("create db dir: %w", err)
		}
	}
	dataDir := cfg.dataDir
	if dataDir == "" {
		if p := sqlitePath(cfg.dbURL); p != "" {
			dataDir = filepath.Dir(p)
		} else if runtime.GOOS == "windows" && os.Getenv("ProgramData") != "" {
			dataDir = filepath.Join(os.Getenv("ProgramData"), "VardeCP")
		} else {
			dataDir = "/var/lib/varde-cp"
		}
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}
	primaryFile := envOr("VARDE_PRIMARY_FILE", "")
	storeOptions := store.Options{}
	if primaryFile != "" {
		primaryName, err := os.ReadFile(primaryFile)
		if err == nil {
			storeOptions.SkipMigrate = true
			log.Info("skipping migrations on LiteFS replica",
				"primary", strings.TrimSpace(string(primaryName)))
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("read LiteFS primary file: %w", err)
		}
	}
	st, err := store.OpenWith(cfg.dbURL, store.RealClock, storeOptions)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = st.Close() }()

	secretManager, secretKeyPath, err := secrets.Load(os.Getenv("VARDE_SECRETS_KEY"), cfg.secretsKeyFile, cfg.dbURL)
	if err != nil {
		return fmt.Errorf("secrets key: %w", err)
	}
	if secretManager == nil {
		log.Warn("plugin secrets are not configured; set VARDE_SECRETS_KEY (same value on every control plane replica) to use plugins")
	} else if secretKeyPath != "" {
		log.Info("loaded secrets encryption key", "path", secretKeyPath)
	}

	// CP signing key for relay tokens, persisted in kv.
	relayKey, err := loadOrCreateRelayKey(context.Background(), st)
	if err != nil {
		return fmt.Errorf("relay key: %w", err)
	}
	gatewayConf, err := cfg.gateway.start(ctx, relayKey, cfg.publicURL, log)
	if err != nil {
		return fmt.Errorf("gateway: %w", err)
	}

	timings := reconciler.DefaultTimings()
	timings.HeartbeatIntervalMs = cfg.heartbeatMs
	timings.LeaseTTLMs = cfg.leaseTTLMs
	timings.ShortHeartbeatIntervalMs = cfg.shortHeartbeatMs
	timings.ShortLeaseTTLMs = cfg.shortLeaseTTLMs
	timings.FastLeaseTTLMs = cfg.fastLeaseTTLMs
	timings.LeaseRenewIntervalMs = cfg.leaseRenewMs
	timings.StartGraceMs = cfg.startGraceMs
	timings.SuspectAfterMs = cfg.suspectAfterMs
	timings.OfflineAfterMs = cfg.offlineAfterMs

	recon := reconciler.New(st, timings, log)
	// Multi-instance safety: only one replica runs the periodic pass; the rest
	// serve HTTP only. Three modes:
	//   VARDE_PRIMARY_FILE set — LiteFS-style file naming the node holding the
	//     write lease (VARDE_NODE_NAME identifies us; defaults to hostname)
	//   postgres             — session-level advisory lock via Elector.Run
	//   sqlite               — no-op leader (single-writer by definition)
	var primaryFileElector *store.PrimaryFileElector
	var pluginLeader interface{ IsLeader() bool }
	if primaryFile != "" {
		self := envOr("VARDE_NODE_NAME", "")
		if self == "" {
			self, _ = os.Hostname()
		}
		primaryFileElector = store.NewPrimaryFileElector(primaryFile, self)
		recon.Leader = primaryFileElector
		pluginLeader = primaryFileElector
		if storeOptions.SkipMigrate {
			migrationComplete := make(chan struct{})
			pluginLeader = migrationGatedLeader{leader: primaryFileElector, migrated: migrationComplete}
			go migrateOnPromotion(ctx, primaryFileElector, st.Migrate, migrationComplete, time.Second, log)
		}
	} else {
		elector := st.NewElector(0x7661726465637000 /* "vardecp\0" */, log)
		recon.Leader = elector
		pluginLeader = elector
		electorCtx, stopElector := context.WithCancel(context.WithoutCancel(ctx))
		defer stopElector()
		go elector.Run(electorCtx)
	}

	if cfg.embeddedRelay != "" {
		uaddr, err := net.ResolveUDPAddr("udp", cfg.embeddedRelay)
		if err != nil {
			return fmt.Errorf("embedded relay addr %q: %w", cfg.embeddedRelay, err)
		}
		rconn, err := net.ListenUDP("udp", uaddr)
		if err != nil {
			return fmt.Errorf("embedded relay listen %s: %w", cfg.embeddedRelay, err)
		}
		rsrv, err := relay.New(relay.Config{
			ID: "embedded", PublicKey: relayKey.Public().(ed25519.PublicKey),
			Conn: rconn, Log: log,
		})
		if err != nil {
			return fmt.Errorf("embedded relay: %w", err)
		}
		go func() {
			if err := rsrv.Serve(ctx); err != nil {
				log.Error("embedded relay failed", "error", err)
			}
		}()
		addr := cfg.embeddedAddr
		if addr == "" {
			host := "localhost"
			if u, err := url.Parse(cfg.publicURL); err == nil && u.Hostname() != "" {
				host = u.Hostname()
			}
			addr = net.JoinHostPort(host, fmt.Sprint(rconn.LocalAddr().(*net.UDPAddr).Port))
		}
		cfg.relays = append(cfg.relays, api.RelayConf{ID: "embedded", Addr: addr})
		log.Info("embedded relay listening", "addr", addr)
	}

	local := &auth.Local{Store: st, Policy: auth.SignupPolicy(cfg.signup)}
	var fed *auth.Federation
	switch cfg.authMode {
	case "local":
	case "federated":
		f, err := auth.NewFederation(local, cfg.fedSecret)
		if err != nil {
			return fmt.Errorf("federation: %w", err)
		}
		fed = f
	default:
		return fmt.Errorf("unknown auth mode %q (want local|federated)", cfg.authMode)
	}

	catalog, err := plugins.LoadCatalog()
	if err != nil {
		return fmt.Errorf("plugin catalog: %w", err)
	}
	controlPlaneURL := loopbackURL(cfg.listen, cfg.publicURL)
	pluginSupervisor, err := supervisor.New(supervisor.Options{
		DataDir: dataDir, ControlPlaneURL: controlPlaneURL, Store: st, Registry: pluginRegistry,
		Catalog: catalog, Secrets: secretManager, HTTPClient: outbound.NewClient(10 * time.Second),
		Leader: pluginLeader, Log: log,
	})
	if err != nil {
		return fmt.Errorf("plugin supervisor: %w", err)
	}
	var primaryID func() string
	if primaryFileElector != nil {
		primaryID = primaryFileElector.Primary
	}

	srv := &api.Server{
		Store:         st,
		Auth:          local,
		Federation:    fed,
		Secrets:       secretManager,
		Plugins:       pluginRegistry,
		PluginManager: pluginSupervisor,
		ManagedLeader: pluginLeader,
		PluginHTTP:    outbound.NewClient(10 * time.Second),
		Cfg:           api.Config{PublicURL: cfg.publicURL, SteamAPIKey: cfg.steamAPIKey, Dev: cfg.dev, Timings: timings, Relays: cfg.relays, Gateway: gatewayConf, Version: version, Operators: api.ParseOperatorEmails(os.Getenv("VARDE_OPERATORS"))},
		Recon:         recon,
		PrimaryID:     primaryID,
		RelayKey:      relayKey,
		Log:           log,
		Draining:      ctx.Done(),
	}

	handler := api.NewHandler(srv, webui.Handler())

	httpSrv := &http.Server{
		Addr:              cfg.listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go recon.Run(ctx)
	go recon.RunRetention(ctx)
	pluginCtx, stopPlugins := context.WithCancel(ctx)
	pluginsDone := make(chan struct{})
	go func() {
		defer close(pluginsDone)
		pluginSupervisor.Run(pluginCtx)
	}()
	defer func() {
		stopPlugins()
		<-pluginsDone
	}()
	go srv.RunManagedServers(ctx)

	errCh := make(chan error, 1)
	go func() {
		log.Info("control-plane listening", "addr", cfg.listen, "db", cfg.dbURL, "version", version)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("server failed: %w", err)
		}
	case <-ctx.Done():
		log.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
	}
	return nil
}

func validateTimingProfile(profile string, heartbeatMs, leaseTTLMs int64) error {
	if heartbeatMs <= 0 || leaseTTLMs <= 0 || leaseTTLMs/heartbeatMs < 3 {
		return fmt.Errorf("%s lease TTL must be at least 3x its positive heartbeat interval", profile)
	}
	return nil
}

func envInt(key string, def int64) int64 {
	if v := os.Getenv(key); v != "" {
		var n int64
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
			return n
		}
	}
	return def
}

const relayKeyKV = "relay_signing_key_pkcs8"

func loadOrCreateRelayKey(ctx context.Context, st *store.Store) (ed25519.PrivateKey, error) {
	if pemStr, err := st.KVGet(ctx, relayKeyKV); err == nil {
		return identity.ParsePrivateKeyPEM([]byte(pemStr))
	}
	_, priv, err := identity.Generate()
	if err != nil {
		return nil, err
	}
	pemBytes, err := identity.MarshalPrivateKeyPEM(priv)
	if err != nil {
		return nil, err
	}
	// Insert-if-absent: two replicas starting against an empty store would
	// otherwise each write their own key and keep signing with it.
	created, err := st.KVSetNX(ctx, relayKeyKV, string(pemBytes))
	if err != nil {
		return nil, err
	}
	if !created {
		pemStr, err := st.KVGet(ctx, relayKeyKV)
		if err != nil {
			return nil, err
		}
		return identity.ParsePrivateKeyPEM([]byte(pemStr))
	}
	return priv, nil
}
