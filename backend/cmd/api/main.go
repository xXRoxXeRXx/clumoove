package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"backend/internal/auth"
	"backend/internal/config"
	"backend/internal/db"
	"backend/internal/indexer"
	"backend/internal/maildiscovery"
	"backend/internal/oauth"
	"backend/internal/observability"
	"backend/internal/queue"
	"backend/internal/scheduler"
	appSync "backend/internal/sync"
)

type rateLimiter interface {
	Allow(context.Context, string, string, int, time.Duration) bool
}

type APIServer struct {
	db *sql.DB
	// audit is built once from db by newAPIGateway. Tests that construct an
	// APIServer directly leave it nil (writeAudit then falls back to a store
	// built from db) or inject a fake to observe audit entries.
	audit         db.AuditStore
	queue         *queue.Queue
	indexer       *indexer.Indexer
	syncPass      appSync.Pass
	encryptionKey string // AES key for credential encryption
	jwtSecret     string // HMAC key for JWT signing (separate from encryptionKey)
	// backgroundCtx owns long-running work started after a request returns.
	// Request handlers use r.Context() for request-scoped operations.
	backgroundCtx     context.Context
	rateLimiter       rateLimiter
	dummyPasswordHash string
	// streams tracks the number of open SSE stream connections per user so we
	// can cap concurrent streams (each polls the DB on an interval) and prevent
	// resource exhaustion via connection flooding.
	streamMu sync.Mutex
	streams  *userStreamPool
	// trustedProxy, when true, lets the server derive the real client IP and
	// HTTPS state from X-Forwarded-For / X-Forwarded-Proto. Only enable this
	// when a trusted reverse proxy (that strips client-supplied copies of these
	// headers) sits in front of the API — otherwise clients can spoof them.
	trustedProxy bool
	// trustedProxyHops is the number of trusted proxies in front of the API.
	trustedProxyHops int
	// allowInsecureHTTPCookies permits non-Secure session cookies on requests
	// that arrive over plain HTTP.
	allowInsecureHTTPCookies bool
	// providerFactory is nil in production, where storage.NewProvider is used.
	// It lets handler tests exercise provider behavior without external egress.
	providerFactory profileProviderFactory
	// authStateLookup is nil in production, where AuthMiddleware queries PostgreSQL.
	// Tests may inject an in-memory lookup to exercise route access contracts.
	authStateLookup  auth.AuthStateLookup
	oauthCredentials *oauth.CredentialSource
	oauthRotations   sharedRotationCache
	mailDiscovery    *maildiscovery.Service
}

// Rate-limit and quota configuration for the public / sensitive endpoints.
const (
	loginRateLimit        = 10
	loginRateWindow       = 1 * time.Minute
	registerRateLimit     = 5
	registerRateWindow    = 5 * time.Minute
	connectRateLimit      = 30
	connectRateWindow     = 1 * time.Minute
	connectTestRateLimit  = 30
	connectTestRateWindow = 1 * time.Minute
	jobMutationRateLimit  = 10
	jobMutationRateWindow = 1 * time.Minute
	totpRateLimit         = 10
	totpRateWindow        = 1 * time.Minute
	streamRateLimit       = 60
	streamRateWindow      = 1 * time.Minute
	maxStreamsPerUser     = 10

	snapshotSearchRateLimit  = 60
	snapshotSearchRateWindow = 1 * time.Minute

	changePasswordRateLimit  = 5
	changePasswordRateWindow = 5 * time.Minute

	mailDiscoverRateLimit  = 30
	mailDiscoverRateWindow = 1 * time.Minute

	maxActiveMigrations = db.MaxActiveMigrationsPerUser
	minPasswordLength   = 12
)

func validatePasswordLength(w http.ResponseWriter, password string) bool {
	if len(password) < minPasswordLength {
		writeError(w, http.StatusBadRequest, ErrPasswordTooShort)
		return false
	}
	if len(password) > auth.MaxPasswordBytes {
		writeError(w, http.StatusBadRequest, ErrPasswordTooLong)
		return false
	}
	return true
}

func main() {
	if len(os.Args) > 1 {
		os.Exit(runCommand(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
	}

	if _, err := observability.Configure("api"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	slog.Info("service_starting", slog.String("component", "api"))

	apiCfg, err := config.LoadAPI(os.Getenv)
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "api"), slog.String("error_kind", "configuration"), slog.String("reason", err.Error()))
		os.Exit(1)
	}
	for _, warning := range config.KeyWarnings(apiCfg.EncryptionKey, apiCfg.JWTSecret) {
		slog.Error("insecure_key_configuration", slog.String("component", "api"), slog.String("reason", warning))
	}
	if apiCfg.DatabaseURLDefaulted {
		slog.Warn("database_url_defaulted", slog.String("component", "api"))
	}

	// Unknown accounts are checked against this bcrypt hash so their login path
	// takes the same password-verification work as an existing account.
	dummyPasswordHash, err := auth.HashPassword("clumoove-login-timing-placeholder")
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "api"), slog.String("reason", "timing_protection_init_failed"), observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		os.Exit(1)
	}

	// 1. Initialize PostgreSQL
	database, err := db.InitDB(apiCfg.DatabaseURL, db.DefaultMaxConns)
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "database"), slog.String("reason", "init_failed"), observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		os.Exit(1)
	}
	defer database.Close()
	slog.Info("database_connected", slog.String("component", "database"))

	// 1b. Construct the administrator-managed OAuth credential source. Credentials
	// live in instance_oauth_providers and are decrypted only when a token is
	// requested; the cache holds ciphertext only.
	oauthCreds := oauth.NewCredentialSource(oauth.NewDBLoader(database), apiCfg.EncryptionKey, oauth.WithMicrosoftTenant(apiCfg.MicrosoftOAuthTenant))

	// 2. Initialize Redis Queue
	q, err := queue.NewQueue(apiCfg.RedisURL, apiCfg.RedisPassword)
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "queue"), slog.String("reason", "init_failed"), observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		os.Exit(1)
	}
	slog.Info("queue_connected", slog.String("component", "queue"))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if !apiCfg.TrustedProxy {
		slog.Warn("trusted_proxy_not_configured", slog.String("component", "api"))
	}
	if apiCfg.AllowInsecureHTTPCookies {
		slog.Warn("insecure_http_cookies_allowed", slog.String("component", "api"))
	}

	migrationsStore := db.NewMigrationStore(database)
	tasksStore := db.NewTaskStore(database)
	syncsStore := db.NewSyncStore(database)
	backupsStore := db.NewBackupStore(database)
	schedulesStore := db.NewScheduleStore(database)
	auditStore := db.NewAuditStore(database)
	rotationsStore := db.NewOAuthRotationStore(database)

	idx, err := indexer.NewIndexer(indexer.Config{
		Migrations:       migrationsStore,
		TaskNotifier:     tasksStore,
		AuditLog:         auditStore,
		Rotations:        rotationsStore,
		Queue:            q,
		EncryptionKey:    apiCfg.EncryptionKey,
		OAuthCredentials: oauthCreds,
		Timeout:          apiCfg.IndexingTimeout,
	})
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "indexer"), observability.Error(err), slog.String("error_kind", "configuration"))
		os.Exit(1)
	}

	syncEng := appSync.NewEngine(appSync.Config{
		Syncs:            syncsStore,
		Tasks:            tasksStore,
		AuditLog:         auditStore,
		Rotations:        rotationsStore,
		PassLocker:       appSync.NewSQLPassLocker(database),
		Queue:            q,
		EncryptionKey:    apiCfg.EncryptionKey,
		OAuthCredentials: oauthCreds,
	})
	go syncEng.SubscribeToCancelEvents(ctx)
	server, err := newAPIGateway(gatewayConfig{
		DB:                       database,
		Queue:                    q,
		Indexer:                  idx,
		SyncPass:                 syncEng.Pass(),
		EncryptionKey:            apiCfg.EncryptionKey,
		JWTSecret:                apiCfg.JWTSecret,
		BackgroundCtx:            ctx,
		RateLimiter:              &distributedRateLimiter{client: q.RedisClient()},
		DummyPasswordHash:        dummyPasswordHash,
		TrustedProxy:             apiCfg.TrustedProxy,
		TrustedProxyHops:         apiCfg.TrustedProxyHops,
		AllowInsecureHTTPCookies: apiCfg.AllowInsecureHTTPCookies,
		OAuthCredentials:         oauthCreds,
	})
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "api"), slog.String("error_kind", "configuration"), slog.String("reason", err.Error()))
		os.Exit(1)
	}
	handler := server.Handler()

	srv := &http.Server{
		Addr:         ":" + apiCfg.Port,
		Handler:      handler,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	for _, daemon := range server.backgroundDaemons() {
		go daemon.Run(ctx)
	}

	sched := scheduler.NewScheduler(scheduler.Config{
		Backups:    backupsStore,
		Migrations: migrationsStore,
		Schedules:  schedulesStore,
		Syncs:      syncsStore,
		AuditLog:   auditStore,
		Queue:      q,
		Indexer:    server.indexer,
		SyncPass:   syncEng.Pass(),
	})
	go sched.Run(ctx)
	go sched.RunOrphanedSyncJobRecovery(ctx)
	go sched.RunOrphanedMigrationIndexingRecovery(ctx)

	go func() {
		slog.Info("http_server_listening", slog.String("component", "api"))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("http_server_failed", slog.String("component", "api"), observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		}
	}()

	sig := <-sigChan
	slog.Info("shutdown_requested", slog.String("component", "api"), slog.String("signal", sig.String()))

	cancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Error("shutdown_failed", slog.String("component", "api"), observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		return
	}
	slog.Info("service_stopped", slog.String("component", "api"))
}
