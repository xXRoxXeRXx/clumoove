package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"backend/internal/backup"
	"backend/internal/config"
	"backend/internal/coordcfg"
	"backend/internal/db"
	"backend/internal/indexer"
	"backend/internal/oauth"
	"backend/internal/observability"
	"backend/internal/processor"
	"backend/internal/queue"
	"backend/internal/restore"
)

type workerConfig struct {
	databaseURL           string
	databaseURLDefaulted  bool
	redisURL              string
	redisPassword         string
	encryptionKey         string
	maxThreads            int
	indexingTimeout       time.Duration
	dbMaxConns            int
	maxBackupPackWriters  int
	maxRestorePackReaders int
}

// maxThreadsCeiling bounds MAX_THREADS so a typo cannot size huge channels.
const maxThreadsCeiling = 256

// defaultMaxThreads matches the maximum selectable threads per migration in
// the UI slider; per-migration concurrency is still limited by its own setting.
const defaultMaxThreads = 16

func loadWorkerConfig(getenv func(string) string) (workerConfig, error) {
	databaseURL, databaseURLDefaulted := config.DatabaseURL(getenv("DATABASE_URL"))
	redisURL, _ := config.RedisURL(getenv("REDIS_URL"))
	workerCfg := workerConfig{
		databaseURL:           databaseURL,
		databaseURLDefaulted:  databaseURLDefaulted,
		redisURL:              redisURL,
		redisPassword:         getenv("REDIS_PASSWORD"),
		encryptionKey:         getenv("ENCRYPTION_SECRET_KEY"),
		maxThreads:            defaultMaxThreads,
		maxBackupPackWriters:  1,
		maxRestorePackReaders: 1,
	}
	if workerCfg.encryptionKey == "" {
		return workerConfig{}, errors.New("ENCRYPTION_SECRET_KEY is required")
	}
	var err error
	if workerCfg.maxThreads, err = intSetting(getenv, "MAX_THREADS", defaultMaxThreads, 1, maxThreadsCeiling); err != nil {
		return workerConfig{}, err
	}
	if workerCfg.indexingTimeout, err = config.IndexingTimeout(getenv("INDEXING_TIMEOUT_MINUTES")); err != nil {
		return workerConfig{}, err
	}
	workerCfg.dbMaxConns = db.MaxConnsForThreads(workerCfg.maxThreads)
	if workerCfg.maxBackupPackWriters, err = intSetting(getenv, "MAX_BACKUP_PACK_WRITERS", 1, 1, 4); err != nil {
		return workerConfig{}, err
	}
	if workerCfg.maxRestorePackReaders, err = intSetting(getenv, "MAX_RESTORE_PACK_READERS", 1, 1, 4); err != nil {
		return workerConfig{}, err
	}
	return workerCfg, nil
}

// intSetting reads an optional integer setting, returning def when unset and
// an error naming the setting when it is not an integer within [min, max].
func intSetting(getenv func(string) string, name string, def, min, max int) (int, error) {
	value := getenv(name)
	if value == "" {
		return def, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < min || parsed > max {
		return 0, fmt.Errorf("%s must be an integer between %d and %d", name, min, max)
	}
	return parsed, nil
}

// processorConfig is the explicit execution configuration handed to the
// processor; the database DSN doubles as the pg_notify LISTEN connection.
func (c workerConfig) processorConfig(workerID string, providerSlots chan struct{}, tokenRefresher *oauth.Refresher) processor.Config {
	return processor.Config{
		WorkerID:       workerID,
		SecretKey:      c.encryptionKey,
		MaxThreads:     c.maxThreads,
		NotifyDSN:      c.databaseURL,
		ProviderSlots:  providerSlots,
		TokenRefresher: tokenRefresher,
	}
}

func workerBackgroundLoops(q *queue.Queue, proc *processor.Processor, maint *workerMaintenance, notif *notifier, verifier *checksumVerifier) []backgroundLoop {
	loops := maint.Loops()
	loops = append(loops, controlLoops(q, proc)...)
	loops = append(loops,
		backgroundLoop{Name: "notifier", Run: notif.Run},
		backgroundLoop{Name: "checksum_verifier", Run: verifier.Run},
	)
	return loops
}

func watchShutdownSignals(sigChan <-chan os.Signal, cancel context.CancelFunc, exit func(int)) {
	sig := <-sigChan
	slog.Info("shutdown_requested", slog.String("component", "worker"), slog.String("signal", sig.String()))
	cancel()

	sig = <-sigChan
	slog.Warn("shutdown_forced", slog.String("component", "worker"), slog.String("signal", sig.String()))
	exit(1)
}

func main() {
	if _, err := observability.Configure("worker"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	slog.Info("service_starting", slog.String("component", "worker"))

	// Registered first so it runs after every other deferred cleanup (database
	// close, signal teardown) when the worker stops because of a failure.
	exitCode := 0
	defer func() {
		if exitCode != 0 {
			os.Exit(exitCode)
		}
	}()

	// Load and validate all worker settings once, before any component starts.
	config, err := loadWorkerConfig(os.Getenv)
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "worker"), slog.String("reason", "invalid_configuration"), slog.String("error_kind", "configuration"), observability.Error(err))
		os.Exit(1)
	}
	if config.databaseURLDefaulted {
		// No explicit DATABASE_URL: default to TLS-required rather than
		// silently falling back to an unencrypted connection.
		slog.Warn("database_url_defaulted", slog.String("component", "worker"))
	}

	// 1. Initialize PostgreSQL
	database, err := db.InitDB(config.databaseURL, config.dbMaxConns)
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "database"), slog.String("reason", "init_failed"), observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		os.Exit(1)
	}
	defer database.Close()
	slog.Info("database_connected", slog.String("component", "database"))

	// 1b. Construct the administrator-managed OAuth credential source so any
	// inline token refresh has an explicit, injected credential cache instead of
	// relying on process-global state. The cache holds ciphertext only and is
	// decrypted at the moment a token request is made.
	oauthCreds := oauth.NewCredentialSource(oauth.NewDBLoader(database), config.encryptionKey)

	// 2. Initialize Redis Queue
	q, err := queue.NewQueue(config.redisURL, config.redisPassword)
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "queue"), slog.String("reason", "init_failed"), observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		os.Exit(1)
	}
	slog.Info("queue_connected", slog.String("component", "queue"))

	// Generate worker ID
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown-host"
	}
	workerID := fmt.Sprintf("worker-%s-%d", hostname, os.Getpid())

	// The worker only processes queued tasks. Sync-pass coordinators are owned
	// by API instances and started exclusively by the API scheduler.
	migrationsStore := db.NewMigrationStore(database)
	tasksStore := db.NewTaskStore(database)
	syncsStore := db.NewSyncStore(database)
	backupsStore := db.NewBackupStore(database)
	restoresStore := db.NewRestoreStore(database)
	auditStore := db.NewAuditStore(database)
	rotationsStore := db.NewOAuthRotationStore(database)

	providerSlots := make(chan struct{}, config.maxThreads)
	tokenRefresher := oauth.NewRefresher(oauth.RefresherConfig{
		Credentials:   oauthCreds,
		Migrations:    migrationsStore,
		Syncs:         syncsStore,
		Rotations:     rotationsStore,
		EncryptionKey: config.encryptionKey,
		Locker:        q,
	})
	procCfg := config.processorConfig(workerID, providerSlots, tokenRefresher)
	procCfg.Migrations = migrationsStore
	procCfg.Tasks = tasksStore
	procCfg.Syncs = syncsStore
	procCfg.AuditLog = auditStore
	procCfg.Queue = q
	procCfg.OAuthCredentials = oauthCreds
	proc, err := processor.NewProcessor(procCfg)
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "processor"), observability.Error(err), slog.String("error_kind", "configuration"))
		os.Exit(1)
	}
	idx, err := indexer.NewIndexer(indexer.Config{
		Migrations:       migrationsStore,
		TaskNotifier:     tasksStore,
		AuditLog:         auditStore,
		Rotations:        rotationsStore,
		Queue:            q,
		EncryptionKey:    config.encryptionKey,
		OAuthCredentials: oauthCreds,
		Timeout:          config.indexingTimeout,
	})
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "indexer"), observability.Error(err), slog.String("error_kind", "configuration"))
		os.Exit(1)
	}
	maint := newWorkerMaintenance(database, q, idx, workerID, config.encryptionKey)
	notif := newNotifier(database, config.encryptionKey)
	verifier := newChecksumVerifier(database, config.encryptionKey, config.maxThreads, providerSlots, tokenRefresher)
	packReaders, err := restore.NewPackReaderLimiter(config.maxRestorePackReaders)
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "restore"), observability.Error(err), slog.String("error_kind", "configuration"))
		os.Exit(1)
	}
	backupCoordinator, err := backup.NewCoordinator(backup.Config{
		Common:         coordcfg.Common{EncryptionKey: config.encryptionKey, WorkerID: workerID, OAuthLocker: q, OAuthCredentials: oauthCreds},
		Store:          backupsStore,
		AuditLog:       auditStore,
		Rotations:      rotationsStore,
		Locker:         backup.NewSQLAdvisoryLocker(database),
		MaxPackWriters: config.maxBackupPackWriters,
		PackReaders:    packReaders,
	})
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "backup"), slog.String("reason", "invalid_pack_writer_limit"), observability.Error(err), slog.String("error_kind", "configuration"))
		os.Exit(1)
	}
	restoreCoordinator, err := restore.NewCoordinator(restore.Config{
		Common:      coordcfg.Common{EncryptionKey: config.encryptionKey, WorkerID: workerID, OAuthLocker: q, OAuthCredentials: oauthCreds},
		Store:       restoresStore,
		AuditLog:    auditStore,
		Rotations:   rotationsStore,
		PackReaders: packReaders,
	})
	if err != nil {
		slog.Error("startup_failed", slog.String("component", "restore"), observability.Error(err), slog.String("error_kind", "configuration"))
		os.Exit(1)
	}

	// Context for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Wait for termination signals
	sigChan := make(chan os.Signal, 2)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigChan)

	// A second signal lets an operator abort a potentially long task drain.
	go watchShutdownSignals(sigChan, cancel, os.Exit)

	// The runtime owns startup recovery, every long-running loop, and the final
	// lease release. A loop that stops before shutdown is a terminal failure
	// (exit non-zero for a platform restart). Blocks until the context is
	// cancelled AND all in-flight tasks and background loops have finished.
	exitCode = runWorker(ctx, cancel, workerRuntime{
		WorkerID:       workerID,
		RecoverStartup: maint.RecoverStartupTasks,
		Processor:      proc,
		Backup:         backupCoordinator,
		Restore:        restoreCoordinator,
		Loops:          workerBackgroundLoops(q, proc, maint, notif, verifier),
		Leases:         q,
	})
}
