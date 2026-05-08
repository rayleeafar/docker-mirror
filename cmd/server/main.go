package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/harness/docker-mirror/internal/api"
	"github.com/harness/docker-mirror/internal/auth"
	"github.com/harness/docker-mirror/internal/cache"
	"github.com/harness/docker-mirror/internal/config"
	"github.com/harness/docker-mirror/internal/db"
	"github.com/harness/docker-mirror/internal/proxy"
	"github.com/harness/docker-mirror/internal/registry"
	"github.com/harness/docker-mirror/internal/web"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to configuration file")
	flag.Parse()

	cfg, err := config.LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load config: %v\n", err)
		os.Exit(1)
	}

	setupLogging(cfg)

	log.Info().Str("addr", cfg.Server.Addr()).Msg("starting docker mirror server")

	if err := os.MkdirAll(cfg.Storage.Root, 0755); err != nil {
		log.Fatal().Err(err).Str("path", cfg.Storage.Root).Msg("failed to create storage root")
	}

	// Initialize database
	database, err := db.Open(cfg.Database.Path)
	if err != nil {
		log.Fatal().Err(err).Str("path", cfg.Database.Path).Msg("failed to open database")
	}
	defer database.Close()

	log.Info().Msg("database initialized")

	// Initialize user store and bootstrap admin
	userStore := auth.NewUserStore(database.DB, cfg.Auth.CredentialSecret)
	if err := userStore.BootstrapAdmin(cfg.Admin.Username, cfg.Admin.Password); err != nil {
		log.Fatal().Err(err).Msg("failed to bootstrap admin user")
	}

	// Initialize token service
	tokenService := auth.NewTokenService(cfg.Auth.JWTSecret, "docker-mirror", cfg.Auth.TokenExpiry())

	// Initialize upstream registry client
	upstreamClient := registry.NewClient(
		cfg.Upstream.URL,
		cfg.Upstream.Timeout(),
		cfg.Upstream.MaxIdleConns,
	)

	// Initialize cache store
	store, err := cache.NewStore(cfg.Storage.RegistryRoot)
	if err != nil {
		log.Fatal().Err(err).Str("path", cfg.Storage.RegistryRoot).Msg("failed to initialize cache store")
	}

	// Initialize cache manager
	cacheManager := cache.NewManager(store, database.DB, cfg.Cache.DefaultTTL(), cfg.Cache.GCInterval())
	cacheManager.StartGC()
	defer cacheManager.StopGC()

	// Initialize proxy handler
	proxyHandler := proxy.NewHandler(upstreamClient, cacheManager)

	// Initialize auth handler
	baseURL := fmt.Sprintf("http://%s", cfg.Server.Addr())
	authHandler := auth.NewTokenHandler(userStore, tokenService, baseURL)

	// Initialize admin API handler
	adminHandler := api.NewAdminHandler(userStore, cacheManager)

	// Initialize web UI server
	webServer, err := web.NewServer("internal/web/templates", baseURL+"/auth/token", cfg.Auth.JWTSecret, userStore, cacheManager, cfg.Upstream.URL)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to initialize web server")
	}

	// Setup router
	router := chi.NewRouter()
	router.Use(chimw.Logger)
	router.Use(chimw.Recoverer)
	router.Use(chimw.RealIP)

	// Static files
	router.Handle("/static/*", http.StripPrefix("/static/", http.FileServer(http.Dir("internal/web/static"))))

	// Auth token endpoint (public)
	router.Get("/auth/token", authHandler.HandleToken)

	// Web UI login (public)
	router.Get("/admin/login", webServer.LoginPage)
	router.Post("/admin/login", webServer.LoginSubmit)
	router.Get("/admin/logout", webServer.Logout)

	// Protected routes (auth middleware for registry API + admin API)
	router.Group(func(r chi.Router) {
		r.Use(authHandler.Middleware)

		// Registry proxy routes
		proxy.RegisterRoutes(r, proxyHandler)

		// Admin API routes
		api.RegisterRoutes(r, adminHandler)
	})

	// Web UI admin pages (session-based auth via web UI middleware)
	router.Group(func(r chi.Router) {
		r.Use(webServer.AuthMiddleware)
		r.Get("/admin", webServer.DashboardPage)
		r.Get("/admin/", webServer.DashboardPage)
		r.Get("/admin/users", webServer.UsersPage)
		r.Get("/admin/users/list", webServer.UsersListFragment)
		r.Get("/admin/cache", webServer.CachePage)
		r.Get("/admin/cache/policies/list", webServer.CachePoliciesListFragment)
	})

	// Start server
	addr := cfg.Server.Addr()
	srv := &http.Server{
		Addr:    addr,
		Handler: router,
	}

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		log.Info().Msg("shutting down server...")
		srv.Close()
	}()

	log.Info().Str("addr", addr).Msg("server listening")

	var serveErr error
	if cfg.Server.CertFile != "" && cfg.Server.KeyFile != "" {
		serveErr = srv.ListenAndServeTLS(cfg.Server.CertFile, cfg.Server.KeyFile)
	} else {
		serveErr = srv.ListenAndServe()
	}
	if serveErr != nil && serveErr != http.ErrServerClosed {
		log.Fatal().Err(serveErr).Msg("server error")
	}

	log.Info().Msg("server stopped")
}

func setupLogging(cfg *config.Config) {
	level, err := zerolog.ParseLevel(cfg.Log.Level)
	if err != nil {
		level = zerolog.DebugLevel
	}
	zerolog.SetGlobalLevel(level)

	if cfg.Log.Format == "json" {
		log.Logger = zerolog.New(os.Stdout).With().Timestamp().Logger()
	} else {
		log.Logger = log.Output(zerolog.ConsoleWriter{Out: os.Stdout})
	}
}
