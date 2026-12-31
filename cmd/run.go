package cmd

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"tresor/internal/api"
	"tresor/internal/config"
	"tresor/internal/engine"
	"tresor/internal/icons"
	"tresor/internal/inspect"
	"tresor/internal/jsplugins"
	"tresor/internal/oauth"
	"tresor/internal/plugins"
	"tresor/internal/providers"
	"tresor/internal/proxy"
	"tresor/internal/quota"
	"tresor/internal/store"

	"github.com/spf13/cobra"
	"strings"
	"tresor/internal/wire"
)

var runCmd = &cobra.Command{
	Use:   "run",
	Short: "Start the Tresor daemon (HTTP gateway + admin API)",
	Long: `Starts the gateway server using the YAML config file.
The config file is auto-detected (./config.yaml or $HOME/.tresor.yaml)
or can be specified with --config.

Example:
  tresor run
  tresor run --config /path/to/config.yaml`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfgPath, _ := cmd.Flags().GetString("config")

		cfg, err := config.Load(cfgPath)
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}

		return runDaemon(cfg)
	},
}

func init() {
	rootCmd.AddCommand(runCmd)
	runCmd.Flags().String("config", "", "path to YAML config file (default: ./config.yaml or $HOME/.tresor.yaml)")
}

func runDaemon(cfg *config.AppConfig) error {
	// Open store
	s, err := store.Open(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("failed to open store: %w", err)
	}
	defer s.Close()

	// Load YAML config data into DB (upsert). Falls back to seed defaults
	// if no downstreams/rules/aliases are defined in the config.
	//
	// Before the upsert, migrate any legacy top-level oauth_providers recipes
	// into the per-downstream auth blocks (both in the YAML being loaded and
	// in existing DB rows bound by name), so the new unified auth model takes
	// over seamlessly. Once written back, the old section is dropped.
	if len(cfg.LegacyOAuthProviders()) > 0 {
		legacy := cfg.LegacyOAuthProviders()
		// Resolve any DB rows still bound to a recipe by name, then drop the
		// legacy list so it is not written back to the YAML.
		migrateLegacyOAuthProvidersDB(s, legacy)
		migrateLegacyOAuthProvidersYAML(cfg)
	}

	if err := s.LoadConfigData(cfg); err != nil {
		return fmt.Errorf("failed to load config data: %w", err)
	}
	if cfg.LegacyPipelineSettings {
		if err := s.WriteConfig(cfg); err != nil {
			return fmt.Errorf("migrate legacy pipeline YAML: %w", err)
		}
	}

	// Build engine
	eng := engine.New(s)

	// A managed inference left 'running' by the previous process can never be
	// finished -- its execution id belongs to the request that started it -- so
	// settling it here stops rows accumulating that nothing will ever read.
	if n, err := s.AbandonManagedInferences(); err != nil {
		log.Printf("warning: abandon stale managed inferences failed: %v", err)
	} else if n > 0 {
		log.Printf("settled %d managed inference(s) left running by the previous process", n)
	}

	// Purge usage_stats rows older than the retention window. This runs once
	// at startup to catch up on any backlog (e.g. after a long downtime) and
	// bounds the size of the table on disk.
	if err := purgeOldUsageStats(s); err != nil {
		log.Printf("warning: usage_stats purge failed: %v", err)
	}

	// Load trusted local packages once; activation publishes immutable snapshots.
	pluginCacheDir := cfg.PluginCacheDir
	if pluginCacheDir == "" {
		pluginCacheDir = filepath.Join(filepath.Dir(cfg.DBPath), "tresor-plugins")
	}
	// The plugin KV store is a cache: an unusable path degrades to memory-only
	// with a logged warning rather than preventing the gateway from serving.
	// StopSharedKV is deferred so the final flush runs on every exit path,
	// including the early return in the signal select below.
	jsplugins.InitSharedKV(filepath.Join(pluginCacheDir, "kv.json"))
	defer jsplugins.StopSharedKV()
	pluginManager, err := jsplugins.NewManager(pluginCacheDir, plugins.BuiltinIDs())
	if err != nil {
		return fmt.Errorf("init JS plugin manager: %w", err)
	}
	reg := plugins.NewManagedRegistry(pluginManager)
	eng.SetRegistry(reg)

	// Provider dialects are plugins, not compiled-in Go. Installing the resolver
	// here makes `auth.wire` resolve through the manager's enabled packages, so a
	// new dialect is an install rather than a build.
	wire.SetSource(engine.NewDialectSource(pluginManager))

	// Checked only now, because a dialect comes from an installed package: the
	// resolver must exist first, or a config that correctly names an installed
	// dialect would look broken. A missing dialect is reported loudly but does not
	// stop the daemon — the dashboard is where the package gets installed, so
	// refusing to start would lock the user out of the only fix. Requests to that
	// downstream fail per-request with a shaping error; they are never forwarded
	// unshaped, which is what would silently strip the provider's policy.
	warnWireAdapters(cfg, s)

	// Configure outbound proxy for downstream requests
	eng.SetProxyMode(proxy.Mode(cfg.ProxyMode))

	// Configure inbound proxy request authentication
	eng.SetProxyAuthKeys(cfg.ProxyAPIKeys)

	// Build the OAuth manager. It is always created (even when no downstream
	// currently uses OAuth) so the web UI can configure and connect OAuth at
	// runtime without a restart. It resolves valid access tokens for
	// downstreams that use OAuth auth instead of a static API key.
	oauthMgr := oauth.NewManager(s, proxy.Mode(cfg.ProxyMode))
	if cfg.BindAddr != "" {
		if host, port, err := net.SplitHostPort(cfg.BindAddr); err == nil {
			if host == "" || host == "0.0.0.0" || host == "::" {
				host = "127.0.0.1"
			}
			oauthMgr.SetCallbackBase(host + ":" + port)
		}
	}
	eng.SetTokenManager(oauthMgr)

	// Build icon fetcher — resolves model IDs to SVG icons, lazily fetching
	// from a public CDN on first miss and caching to disk beside the DB.
	// Default cache dir is <db_dir>/tresor-icons unless icon_cache_dir is set
	// in the YAML.
	iconCacheDir := cfg.IconCacheDir
	if iconCacheDir == "" {
		iconCacheDir = filepath.Join(filepath.Dir(cfg.DBPath), "tresor-icons")
	}
	iconFetcher, err := icons.NewWithProxyMode(iconCacheDir, proxy.Mode(cfg.ProxyMode))
	if err != nil {
		return fmt.Errorf("init icon fetcher: %w", err)
	}

	// Start the periodic icon-index sync in the background. The cancel
	// func stops the goroutine on daemon shutdown; deferred so it
	// always runs even when we return early via the error path below.
	refreshCtx, stopRefresh := context.WithCancel(context.Background())
	defer stopRefresh()
	iconFetcher.StartPeriodicRefresh(refreshCtx)

	// Initialize request logger
	logger := engine.NewRequestLogger()
	if cfg.LogLevel != "" {
		logLevel, err := engine.ParseLogLevel(cfg.LogLevel)
		if err == nil {
			logger.SetLevel(logLevel)
		}
	}
	eng.SetLogger(logger)

	// Build the in-memory payload store for the inspector. It's bounded so a
	// chatty gateway cannot exhaust memory; the cap is enforced by the store.
	payloadStore := inspect.New(inspect.DefaultMaxEntries)
	if cfg.CapturePayloads {
		eng.SetPayloadStore(payloadStore)
	}

	// Initialize runtime config state in the API layer
	api.InitRuntimeConfig(cfg.BindAddr, cfg.ProxyMode, cfg.ProxyAPIKeys, cfg.AdminPassword, cfg.DefaultTab, cfg.LogLevel, cfg.CapturePayloads, cfg.RetryOnEmpty, cfg.DashboardCountsCacheTokens())

	// Build admin API router
	adminRouter := api.NewRouter(s, eng, logger, payloadStore, iconFetcher, cfg, Version, BuildTime)

	// Provider catalog: an online index of installable provider profiles, cached
	// beside the DB. There is no compiled-in copy, so the catalog starts empty
	// until the cached index is read or the refresh below lands; that refresh is
	// best-effort and never blocks startup.
	providerCacheDir := cfg.ProviderCacheDir
	if providerCacheDir == "" {
		providerCacheDir = filepath.Join(filepath.Dir(cfg.DBPath), "tresor-providers")
	}
	catalog := providers.NewCatalog(providerCacheDir, proxy.Mode(cfg.ProxyMode),
		jsplugins.SupportedFeatures(), Version, nil)
	adminRouter.SetProviderCatalog(catalog)
	go func() {
		// A short delay keeps a catalog fetch off the startup path entirely.
		select {
		case <-refreshCtx.Done():
			return
		case <-time.After(2 * time.Second):
		}
		// Retried, not attempted once: the catalog has no compiled-in fallback and
		// nothing else refreshes it, so a single transient network failure would
		// leave the provider list empty until the daemon restarted. Backoff keeps a
		// long outage from hammering the host, and a success ends the loop.
		backoff := 30 * time.Second
		for {
			err := catalog.RefreshNow(refreshCtx)
			if err == nil {
				return
			}
			log.Printf("provider catalog: %v (retrying in %s)", err, backoff)
			select {
			case <-refreshCtx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 10*time.Minute {
				backoff *= 2
			}
		}
	}()
	adminRouter.SetOAuthManager(oauthMgr)
	adminRouter.SetPluginManager(pluginManager)

	// Allowance readings. Nothing is fetched at startup: a reading is taken the
	// first time the UI asks and none is fresh, so a daemon nobody is looking at
	// makes no outbound calls. The OAuth manager supplies credentials for a
	// provider that reports usage against a token rather than a key.
	adminRouter.SetQuotaFetcher(quota.New(s, oauthMgr, proxy.Mode(cfg.ProxyMode)))

	webHandler := api.WebHandler()

	// Configure retry-on-empty setting on the engine
	eng.SetRetryOnEmpty(cfg.RetryOnEmpty)

	// Start listening
	errCh := make(chan error, 2)

	// TCP listener
	if cfg.BindAddr != "" {
		tcpListener, err := net.Listen("tcp", cfg.BindAddr)
		if err != nil {
			return fmt.Errorf("failed to bind TCP %s: %w", cfg.BindAddr, err)
		}
		defer tcpListener.Close()

		go func() {
			log.Printf("Tresor gateway listening on http://%s", cfg.BindAddr)
			// The admin router serves both the admin API and the gateway handler
			// For now, we serve the combined router
			if err := engine.ServeProxy(eng, adminRouter.Handler(), webHandler, api.IsWebUIPath, tcpListener); err != nil {
				errCh <- fmt.Errorf("TCP serve error: %w", err)
			}
		}()
	}

	// Unix Domain Socket listener
	if cfg.SocketPath != "" {
		// Remove existing socket file
		os.Remove(cfg.SocketPath)

		udsListener, err := net.Listen("unix", cfg.SocketPath)
		if err != nil {
			return fmt.Errorf("failed to bind UDS %s: %w", cfg.SocketPath, err)
		}
		defer udsListener.Close()
		defer os.Remove(cfg.SocketPath)

		go func() {
			log.Printf("Tresor admin socket listening on %s", cfg.SocketPath)
			// UDS only serves the admin API (no proxy)
			if err := engine.ServeAdminOnly(adminRouter.UDSHandler(), udsListener); err != nil {
				errCh <- fmt.Errorf("UDS serve error: %w", err)
			}
		}()
	}

	// Wait for signal
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Printf("Received signal %v, shutting down", sig)
	case err := <-errCh:
		log.Printf("Server error: %v", err)
		adminRouter.Stop()
		eng.Stop()
		return err
	}

	adminRouter.Stop()
	// Flush any in-memory stats before the daemon exits so the last batch
	// of usage data lands on disk.
	eng.Stop()
	return nil
}

// usageStatsRetentionMonths is the rolling window of history kept in the
// usage_stats table. Rows older than (now − retention) are deleted on every
// daemon startup. 12 months matches a year-on-year comparison horizon and
// bounds the on-disk table size regardless of how long the daemon runs.
const usageStatsRetentionMonths = 12

// purgeOldUsageStats deletes usage_stats rows whose bucket is older than the
// retention window. Runs once at daemon startup. Failures are non-fatal —
// the dashboard will simply show older rows until the next startup.
func purgeOldUsageStats(s *store.Store) error {
	cutoff := time.Now().UTC().AddDate(0, -usageStatsRetentionMonths, 0)
	cutoffKey := cutoff.Format("2006-01-02T15:00:00Z")
	n, err := s.PurgeUsageStatsBefore(cutoffKey)
	if err != nil {
		return err
	}
	if n > 0 {
		log.Printf("usage_stats janitor: deleted %d rows older than %s", n, cutoff.Format("2006-01-02"))
	} else {
		log.Printf("usage_stats janitor: no rows older than %s to delete", cutoff.Format("2006-01-02"))
	}
	return nil
}

// warnWireAdapters reports every downstream whose auth block names a dialect this
// daemon cannot execute. The name is resolved through the registry, so this needs
// no list of its own and a newly installed dialect is accepted automatically.
//
// It warns rather than fails: the fix is installing a package through the
// dashboard, so refusing to start would make the problem unfixable. The request
// path still fails loudly for that downstream (see dialect_adapter), so the
// provider is never sent an unshaped request.
//
// Both the YAML and the stored rows are checked: a provider added through the
// dashboard lives only in the database, and it breaks the same way if the package
// that provides its dialect is later deleted.
func warnWireAdapters(cfg *config.AppConfig, st *store.Store) {
	checked := map[string]bool{}
	for _, ds := range cfg.Downstreams {
		checked[ds.ID] = true
		logMissingWire(ds.ID, ds.Auth)
	}
	if st == nil {
		return
	}
	stored, err := st.ListDownstreams()
	if err != nil {
		log.Printf("warning: could not check stored downstreams for a missing provider dialect: %v", err)
		return
	}
	for _, ds := range stored {
		if checked[ds.ID] {
			continue
		}
		logMissingWire(ds.ID, ds.Auth)
	}
}

// logMissingWire warns about one downstream whose dialect is unavailable.
func logMissingWire(id string, auth *config.DownstreamAuthCfg) {
	if auth == nil || auth.Wire == "" {
		return
	}
	if _, ok := wire.For(auth.Wire); ok {
		return
	}
	available := strings.Join(wire.Names(), ", ")
	if available == "" {
		available = "none installed"
	}
	log.Printf("warning: downstream %s: auth.wire %q is not provided by any installed plugin package "+
		"(available: %s). Requests to this provider will fail until the package is installed "+
		"(Dashboard > Providers > Fetch Providers).", id, auth.Wire, available)
}

// migrateLegacyOAuthProvidersYAML clears the parsed legacy oauth_providers
// list so it is not written back to the YAML. (Downstreams defined in old
// YAML carried only a top-level api_key — no recipe name — so there is
// nothing to fold into them; DB rows bound to a recipe are handled by
// MigrateLegacyOAuthProviders.)
func migrateLegacyOAuthProvidersYAML(cfg *config.AppConfig) {
	cfg.SetLegacyOAuthProviders(nil)
}

// migrateLegacyOAuthProvidersDB delegates to the store so the call site in
// run.go stays readable.
func migrateLegacyOAuthProvidersDB(s *store.Store, legacy []config.OAuthProviderCfg) {
	if err := s.MigrateLegacyOAuthProviders(legacy); err != nil {
		log.Printf("warning: legacy oauth_providers DB migration failed: %v", err)
	}
}
