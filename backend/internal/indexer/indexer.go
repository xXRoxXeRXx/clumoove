package indexer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/observability"
	"backend/internal/providerconn"
	"backend/internal/queue"
	"backend/internal/sanitize"
	"backend/internal/storage"
)

type folderLister interface {
	GetDirectoryListing(ctx context.Context, resourceType, dirPath string) ([]storage.CloudResource, error)
}

// IndexSource is the read-only storage contract required to index a migration source.
type IndexSource interface {
	Close() error
	Connect(ctx context.Context) (bool, error)
	InspectResource(ctx context.Context, resourceType, path string) (storage.CloudResource, error)
	GetDirectoryListing(ctx context.Context, resourceType, dirPath string) ([]storage.CloudResource, error)
}

// SourceFactoryFunc constructs the source client used by an indexing pass.
type SourceFactoryFunc func(ctx context.Context, providerType, urlStr, username, password string, opts ...storage.ProviderOption) (IndexSource, error)

// MigrationStore is the narrow migration persistence seam required by Indexer.
type MigrationStore interface {
	GetMigration(id string) (*db.Migration, error)
	GetMigrationContext(ctx context.Context, id string) (*db.Migration, error)
	GetMigrationOwnerID(id string) (string, error)
	RenewMigrationIndexingLease(ctx context.Context, id string, generation int64, duration time.Duration) (bool, error)
	MigrationIndexedTaskKeys(id string) (map[string]bool, error)
	CreateMigrationTaskWhileIndexingClaim(t *db.Task, generation int64) (string, error)
	BulkCreateMigrationTasksWhileIndexing(ctx context.Context, id string, tasks []*db.Task) (bool, error)
	BulkCreateMigrationTasksWhileIndexingClaim(ctx context.Context, id string, generation int64, tasks []*db.Task) (bool, error)
	RecordIndexingErrors(ctx context.Context, migrationID string, errs []db.IndexingErrorInput) error
	MigrationTaskTotals(id string) (int, int64, error)
	UpdateMigrationTotalsWhileIndexingClaim(id string, generation int64, totalFiles int, totalBytes int64) error
	TransitionMigrationIndexingToCompletedClaim(id string, generation int64) error
	TransitionMigrationIndexingToRunningClaim(id string, generation int64) error
	FailMigrationWhileIndexingClaim(id string, generation int64, errMsg *string) (bool, error)
	ReconcileMigrationProgress(id string) error
	TokenSink(id, role string) db.OAuthReauthSink
}

// AuditStore is the narrow audit-log seam required by Indexer.
type AuditStore interface {
	WriteAuditLog(e db.AuditEntry)
}

// TaskNotifier is the narrow persistence seam required to publish PostgreSQL
// task_available notifications after indexing finishes.
type TaskNotifier interface {
	NotifyTaskAvailable(ctx context.Context) error
}

// Config is the explicit dependency and execution configuration of an Indexer.
type Config struct {
	Migrations       MigrationStore
	TaskNotifier     TaskNotifier
	AuditLog         AuditStore
	Rotations        db.OAuthRotationStore
	Queue            *queue.Queue
	EncryptionKey    string
	OAuthCredentials *oauth.CredentialSource
	Timeout          time.Duration
	SourceFactory    SourceFactoryFunc
}

// Indexer performs the indexing phase of a migration: it connects to the source,
// walks the selected paths/calendars/contacts, and creates PENDING tasks in the DB.
// It is safe to call from both the API (immediate start) and the scheduler (deferred start).
type Indexer struct {
	migrations       MigrationStore
	tasks            TaskNotifier
	auditLog         AuditStore
	rotations        db.OAuthRotationStore
	encryptionKey    string
	queue            *queue.Queue
	oauthCredentials *oauth.CredentialSource
	oauthRefresher   *oauth.Refresher
	sourceFactory    SourceFactoryFunc
	timeout          time.Duration
}

// NewIndexer creates a new Indexer instance. cfg.Timeout bounds one indexing run;
// callers pass the validated INDEXING_TIMEOUT_MINUTES value (see
// config.IndexingTimeout). A non-positive timeout is a wiring mistake and is
// rejected rather than silently defaulted.
func NewIndexer(cfg Config) (*Indexer, error) {
	if cfg.Timeout <= 0 {
		return nil, errors.New("indexer timeout must be positive")
	}
	return &Indexer{
		migrations:       cfg.Migrations,
		tasks:            cfg.TaskNotifier,
		auditLog:         cfg.AuditLog,
		rotations:        cfg.Rotations,
		encryptionKey:    cfg.EncryptionKey,
		queue:            cfg.Queue,
		oauthCredentials: cfg.OAuthCredentials,
		oauthRefresher: oauth.NewRefresher(oauth.RefresherConfig{
			Credentials:   cfg.OAuthCredentials,
			Rotations:     cfg.Rotations,
			Locker:        cfg.Queue,
			EncryptionKey: cfg.EncryptionKey,
		}),
		sourceFactory: cfg.SourceFactory,
		timeout:       cfg.Timeout,
	}, nil
}

// Start indexes the migration identified by migID. It reads the persisted
// selected_paths/calendars/contacts from the migration row, decrypts the source
// credentials at the last moment, and creates PENDING tasks. On any failure it
// marks the migration FAILED with a descriptive error message.
func (idx *Indexer) Start(serverCtx context.Context, migID string) {
	ctx, cancel := context.WithTimeout(serverCtx, idx.timeout)
	defer cancel()
	logger := observability.Logger(ctx).With(
		slog.String("component", "indexer"),
		slog.String("migration_id", migID),
	)
	ctx = observability.WithLogger(ctx, logger)
	// The generation is captured after loading the row and fences this indexer
	// from a pause/resume successor. Losing it is a normal hand-off: never
	// cancel pending tasks, because they belong to the migration (and possibly
	// its successor), not to this traversal goroutine.
	var discoveryGeneration int64
	claimLost := func(err error) bool {
		if !errors.Is(err, db.ErrMigrationIndexingClaimLost) {
			return false
		}
		logger.Info("indexing_claim_lost")
		return true
	}

	// Both callers establish INDEXING before starting this goroutine: immediate
	// migrations are created in INDEXING, and the scheduler atomically claims
	// SCHEDULED migrations first. Keeping that claim outside the goroutine makes
	// a lost scheduled claim observable before its one-shot schedule is retired.

	// Load migration from DB (includes persisted selected paths).
	mig, err := idx.migrations.GetMigration(migID)
	if err != nil {
		logger.Error("indexing_migration_load_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		idx.failMigration(ctx, migID, 0, "Unable to load migration details.")
		return
	}
	if mig.Status != "INDEXING" || mig.DiscoveryComplete {
		logger.Info("indexing_claim_not_active")
		return
	}
	discoveryGeneration = mig.DiscoveryGeneration
	leaseDuration, leaseRenewal := indexingLeaseSettings(idx.timeout)
	leaseCtx, leaseCancel := context.WithTimeout(context.WithoutCancel(serverCtx), 5*time.Second)
	owned, leaseErr := idx.migrations.RenewMigrationIndexingLease(leaseCtx, migID, discoveryGeneration, leaseDuration)
	leaseCancel()
	if leaseErr != nil || !owned {
		logger.Info("indexing_claim_not_active")
		return
	}
	leaseStop := make(chan struct{})
	leaseDone := make(chan struct{})
	defer func() { close(leaseStop); <-leaseDone }()
	go func() {
		defer close(leaseDone)
		ticker := time.NewTicker(leaseRenewal)
		defer ticker.Stop()
		for {
			select {
			case <-leaseStop:
				return
			case <-serverCtx.Done():
				return
			case <-ticker.C:
				heartbeatCtx, heartbeatCancel := context.WithTimeout(context.WithoutCancel(serverCtx), 5*time.Second)
				owned, err := idx.migrations.RenewMigrationIndexingLease(heartbeatCtx, migID, discoveryGeneration, leaseDuration)
				heartbeatCancel()
				if err != nil {
					logger.Warn("indexing_lease_renew_failed", observability.Error(err))
					continue
				}
				if !owned {
					logger.Info("indexing_claim_lost")
					cancel()
					return
				}
			}
		}
	}()
	ctx = storage.WithLocalUserScope(ctx, mig.UserID.String)

	spec := providerconn.Spec{
		Provider:               mig.SourceProvider,
		URL:                    mig.SourceURL,
		Username:               mig.SourceUsername,
		PasswordEncrypted:      mig.SourcePasswordEncrypted,
		MegaSessionIDEncrypted: mig.SourceMegaSessionIDEncrypted,
		MegaMasterKeyEncrypted: mig.SourceMegaMasterKeyEncrypted,
	}
	// For OAuth providers (e.g. googlephotos) the access token may have expired
	// by the time indexing runs (especially for scheduled migrations). Refresh it
	// now so the provider can authenticate at index time. The refreshed token is
	// persisted so the worker does not need to refresh again.
	if mig.SourceRefreshTokenEncrypted.Valid && mig.SourceRefreshTokenEncrypted.String != "" {
		spec.RefreshOAuth = func(refreshCtx context.Context, currentAccess string) (string, error) {
			return idx.ensureFreshSourceToken(refreshCtx, migID, mig, currentAccess)
		}
	}
	conn := providerconn.New(idx.encryptionKey, nil)
	sourceClient, err := providerconn.OpenWith[IndexSource](ctx, conn, spec, providerconn.TypedProviderFactory[IndexSource](idx.sourceFactory))
	if err != nil {
		switch {
		case errors.Is(err, providerconn.ErrDecryptCredential):
			logger.Error("indexing_source_credential_decrypt_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
			idx.failMigration(ctx, migID, discoveryGeneration, "Unable to decrypt source credentials.")
		case errors.Is(err, providerconn.ErrRefreshOAuth):
			logger.Error("indexing_source_token_refresh_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
			idx.failMigration(ctx, migID, discoveryGeneration, "Unable to refresh source credentials.")
		case errors.Is(err, providerconn.ErrDecodeMegaSession):
			logger.Error("indexing_source_session_decrypt_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
			idx.failMigration(ctx, migID, discoveryGeneration, "Failed to decrypt source connection session.")
		default:
			// Log the detailed (sanitized) error server-side for diagnostics, but do
			// not persist/leak the raw Go error string to the client (Security ->
			// Error messages). Surface a neutral, user-safe message instead.
			logger.Error("indexing_source_provider_create_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
			idx.failMigration(ctx, migID, discoveryGeneration, "Failed to connect to the source. Please verify the source connection settings.")
		}
		return
	}
	defer sourceClient.Close()
	// Providers whose resource APIs depend on a session-backed filesystem tree
	// (notably MEGA) must be connected before any InspectResource or directory
	// listing call. Some HTTP providers can perform those calls lazily, which
	// previously hid this missing lifecycle step until MEGA was used as source.
	connected, err := sourceClient.Connect(ctx)
	if err != nil || !connected {
		if err != nil {
			logger.Error("indexing_source_connect_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		} else {
			logger.Warn("indexing_source_connect_unsuccessful")
		}
		idx.failMigration(ctx, migID, discoveryGeneration, "Failed to connect to the source. Please verify the source connection settings.")
		return
	}
	var totalFiles int
	var totalDirs int
	var totalBytes int64
	indexErrors := make([]db.IndexingErrorInput, 0)
	indexedPaths, err := idx.migrations.MigrationIndexedTaskKeys(migID)
	if err != nil {
		logger.Error("indexing_existing_tasks_load_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		idx.failMigration(ctx, migID, discoveryGeneration, "Unable to resume indexing tasks.")
		return
	}

	paths := deduplicateSelectedPaths(mig.SelectedPaths)
	if len(paths) != len(mig.SelectedPaths) {
		logger.Debug("indexing_overlapping_paths_deduplicated", slog.Int("selected_paths", len(mig.SelectedPaths)), slog.Int("paths_to_index", len(paths)))
	}
	calendars := mig.SelectedCalendars
	contacts := mig.SelectedContacts

	// 1. Index files
	for _, p := range paths {
		res, err := sourceClient.InspectResource(ctx, "files", p)
		if err != nil {
			// A single bad file path must not abort the whole migration.
			// Record it as a skipped indexing error and continue, consistent
			// with the resilient-indexing philosophy used in indexFolder.
			indexErrors = append(indexErrors, db.IndexingErrorInput{
				Path:         p,
				ResourceType: "files",
				ErrorMessage: "Unable to inspect selected path.",
			})
			logger.Debug("indexing_path_inspection_skipped", slog.String("path", p), observability.ErrorAttr(err, true), slog.String("error_kind", observability.ErrorKind(err)))
			continue
		}
		if reason, skip := res.NonTransferableReason(); skip {
			indexErrors = append(indexErrors, db.IndexingErrorInput{Path: p, ResourceType: "files", ErrorMessage: reason})
			continue
		}

		if res.IsDir {
			// Emit a mkdir task for the root selected directory itself (unless it
			// is the root "/", which every provider already has). This ensures
			// the directory is created on the target even when it is empty.
			if p != "/" && mig.TargetProvider != "immich" && !storage.IsVirtualProvider(mig.SourceProvider) {
				dirKey := fmt.Sprintf("dir:files:%s", p)
				if !indexedPaths[dirKey] {
					indexedPaths[dirKey] = true
					mkdirMeta, _ := json.Marshal(directoryTaskMetadata())
					mkdirTask := &db.Task{
						MigrationID:  migID,
						ResourceType: "files",
						FilePath:     p,
						FileSize:     0,
						Status:       "PENDING",
						Metadata:     mkdirMeta,
					}
					if _, err := idx.migrations.CreateMigrationTaskWhileIndexingClaim(mkdirTask, discoveryGeneration); err != nil {
						if claimLost(err) {
							return
						}
						logger.Error("indexing_directory_task_create_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
						idx.failMigration(ctx, migID, discoveryGeneration, "Unable to create indexing tasks.")
						return
					}
					totalDirs++
				}
			}
			err = indexFolderClaim(ctx, idx.migrations, sourceClient, "files", p, migID, mig.SourceProvider, mig.TargetProvider, &totalFiles, &totalDirs, &totalBytes, indexedPaths, &indexErrors, discoveryGeneration)
			if err != nil {
				if claimLost(err) {
					return
				}
				logger.Error("indexing_folder_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
				idx.failMigration(ctx, migID, discoveryGeneration, "Unable to index selected resources.")
				return
			}
		} else {
			// Single file
			if mig.TargetProvider == "immich" && !isImmichMedia(res.Name) {
				continue
			}
			key := resourceIndexKey("files", p)
			if indexedPaths[key] {
				continue
			}
			indexedPaths[key] = true
			hashVal := res.Hash
			meta := res.Metadata
			fileSize, err := resolveIndexedFileSize(ctx, sourceClient, "files", p, res)
			if err != nil {
				indexErrors = append(indexErrors, db.IndexingErrorInput{Path: p, ResourceType: "files", ErrorMessage: "Unable to determine file size."})
				logger.Debug("indexing_file_size_skipped", slog.String("path", p), observability.ErrorAttr(err, true), slog.String("error_kind", observability.ErrorKind(err)))
				continue
			}
			if meta.ModifiedTime.IsZero() {
				meta.ModifiedTime = res.LastModified
			}
			metaJSON, err := json.Marshal(meta)
			if err != nil {
				metaJSON = []byte("{}")
			}
			task := &db.Task{
				MigrationID:  migID,
				ResourceType: "files",
				FilePath:     p,
				FileSize:     fileSize,
				SourceHash:   sql.NullString{String: hashVal, Valid: hashVal != ""},
				Status:       "PENDING",
				Metadata:     metaJSON,
			}
			if _, err := idx.migrations.CreateMigrationTaskWhileIndexingClaim(task, discoveryGeneration); err != nil {
				if claimLost(err) {
					return
				}
				logger.Error("indexing_task_create_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
				idx.failMigration(ctx, migID, discoveryGeneration, "Unable to create indexing tasks.")
				return
			}
			totalFiles++
			totalBytes += res.Size
		}
	}

	// 2. Index calendars
	if len(calendars) > 0 && storage.ProviderSupportsResourceTypeAsSource(mig.SourceProvider, "calendars") && storage.ProviderSupportsResourceTypeAsTarget(mig.TargetProvider, "calendars") {
		for _, p := range calendars {
			err = indexFolderClaim(ctx, idx.migrations, sourceClient, "calendars", p, migID, mig.SourceProvider, mig.TargetProvider, &totalFiles, &totalDirs, &totalBytes, indexedPaths, &indexErrors, discoveryGeneration)
			if err != nil {
				if claimLost(err) {
					return
				}
				logger.Error("indexing_calendar_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
				idx.failMigration(ctx, migID, discoveryGeneration, "Unable to index selected resources.")
				return
			}
		}
	} else if len(calendars) > 0 {
		logger.Info("indexing_calendars_skipped_unsupported", slog.String("source_provider", mig.SourceProvider), slog.String("target_provider", mig.TargetProvider))
		for _, p := range calendars {
			indexErrors = append(indexErrors, db.IndexingErrorInput{
				Path:         p,
				ResourceType: "calendars",
				ErrorMessage: fmt.Sprintf("resource type calendars not supported by source %s or target %s", mig.SourceProvider, mig.TargetProvider),
			})
		}
	}

	// 3. Index contacts
	if len(contacts) > 0 && storage.ProviderSupportsResourceTypeAsSource(mig.SourceProvider, "contacts") && storage.ProviderSupportsResourceTypeAsTarget(mig.TargetProvider, "contacts") {
		for _, p := range contacts {
			err = indexFolderClaim(ctx, idx.migrations, sourceClient, "contacts", p, migID, mig.SourceProvider, mig.TargetProvider, &totalFiles, &totalDirs, &totalBytes, indexedPaths, &indexErrors, discoveryGeneration)
			if err != nil {
				if claimLost(err) {
					return
				}
				logger.Error("indexing_contacts_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
				idx.failMigration(ctx, migID, discoveryGeneration, "Unable to index selected resources.")
				return
			}
		}
	} else if len(contacts) > 0 {
		logger.Info("indexing_contacts_skipped_unsupported", slog.String("source_provider", mig.SourceProvider), slog.String("target_provider", mig.TargetProvider))
		for _, p := range contacts {
			indexErrors = append(indexErrors, db.IndexingErrorInput{
				Path:         p,
				ResourceType: "contacts",
				ErrorMessage: fmt.Sprintf("resource type contacts not supported by source %s or target %s", mig.SourceProvider, mig.TargetProvider),
			})
		}
	}

	// Persist any per-folder indexing errors that were skipped during traversal.
	// Resilient indexing keeps the migration running (partial success) instead of
	// failing the whole migration on a single bad folder.
	if len(indexErrors) > 0 {
		if err := idx.migrations.RecordIndexingErrors(ctx, migID, indexErrors); err != nil {
			logger.Warn("indexing_errors_record_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		}
	}

	// Terminal decision: write totals, then decide the final outcome in one place.
	// total_files includes both file tasks AND mkdir tasks so the progress bar
	// correctly counts directory creation as work items.
	// A resumed generation starts with persisted work from its predecessor.
	// Recalculate from the durable task set so totals cannot shrink or count a
	// duplicated traversal twice.
	totalItems, totalBytes, err := idx.migrations.MigrationTaskTotals(migID)
	if err != nil {
		logger.Error("indexing_task_totals_load_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		idx.failMigration(ctx, migID, discoveryGeneration, "Unable to finalize indexing totals.")
		return
	}
	if err := idx.migrations.UpdateMigrationTotalsWhileIndexingClaim(migID, discoveryGeneration, totalItems, totalBytes); err != nil {
		logger.Error("indexing_totals_update_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		idx.failMigration(ctx, migID, discoveryGeneration, "Unable to finalize indexing totals.")
		return
	}

	switch {
	case totalItems == 0 && len(indexErrors) > 0:
		// Nothing was indexed but some folders/paths failed: mark FAILED so the
		// user can re-index (orphaned PENDING tasks are not possible here since
		// none were created; the worker dequeue also filters on migration status).
		idx.failMigration(ctx, migID, discoveryGeneration, "No selected resources could be indexed.")
		return
	case totalItems == 0:
		// Every selected path was an empty folder / empty calendar / skipped file
		// AND no mkdir tasks were created (e.g. root "/" was the only selection).
		if err := idx.migrations.TransitionMigrationIndexingToCompletedClaim(migID, discoveryGeneration); err != nil {
			if claimLost(err) {
				return
			}
			logger.Error("indexing_completion_transition_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
			idx.failMigration(ctx, migID, discoveryGeneration, "Unable to finalize migration.")
			return
		}
		if owner, oerr := idx.migrations.GetMigrationOwnerID(migID); oerr == nil {
			idx.audit(db.AuditEntry{
				UserID:  sql.NullString{String: owner, Valid: true},
				Action:  db.AuditMigrationCompleted,
				Target:  migID,
				Details: json.RawMessage(`{"phase":"indexing","files":0}`),
			})
		} else {
			logger.Warn("indexing_completion_audit_owner_load_failed", observability.Error(oerr), slog.String("error_kind", observability.ErrorKind(oerr)))
		}
		logger.Info("indexing_completed_empty")
		return
	}

	err = idx.migrations.TransitionMigrationIndexingToRunningClaim(migID, discoveryGeneration)
	if err != nil {
		if claimLost(err) {
			return
		}
		logger.Error("indexing_running_transition_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		idx.failMigration(ctx, migID, discoveryGeneration, "Unable to finalize migration.")
		return
	}
	// Workers may have completed every task while indexing was still producing
	// the migration's task list. Reconcile only after the guarded transition so
	// that this final check may safely advance RUNNING to a terminal state.
	if err := idx.migrations.ReconcileMigrationProgress(migID); err != nil {
		logger.Warn("indexing_progress_reconcile_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
	}

	// Wake idle worker threads immediately so they start picking up the freshly
	// created PENDING tasks without waiting for the fallback poll cycle.
	if idx.tasks != nil {
		if err := idx.tasks.NotifyTaskAvailable(ctx); err != nil {
			logger.Warn("task_available_notify_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		}
	}

	logger.Info("indexing_completed", slog.Int("total_files", totalFiles), slog.Int("total_directories", totalDirs), slog.Int64("total_bytes", totalBytes))
	if len(indexErrors) > 0 {
		logger.Info("indexing_completed_with_skips", slog.Int("skipped_resources", len(indexErrors)))
	}
}

func directoryTaskMetadata() map[string]interface{} {
	return map[string]interface{}{"action": "mkdir"}
}

// ensureFreshSourceToken refreshes an OAuth source access token if it is expired
// or near expiry (mirroring the worker's inline refresh). It returns the freshly
// decrypted access token and persists the new token pair atomically under a
// per-migration distributed lock with CAS update validation.
func (idx *Indexer) ensureFreshSourceToken(parentCtx context.Context, migID string, mig *db.Migration, accessToken string) (string, error) {
	if !mig.SourceTokenExpiresAt.Valid || time.Now().Before(mig.SourceTokenExpiresAt.Time.Add(-2*time.Minute)) {
		return accessToken, nil
	}
	if !mig.SourceRefreshTokenEncrypted.Valid || mig.SourceRefreshTokenEncrypted.String == "" {
		return accessToken, nil
	}

	ctx, cancel := context.WithTimeout(parentCtx, 30*time.Second)
	defer cancel()
	logger := observability.Logger(ctx)

	expectedRefreshEnc := mig.SourceRefreshTokenEncrypted.String
	refreshToken, err := crypto.DecryptWithDomain(expectedRefreshEnc, idx.encryptionKey, crypto.DomainOAuthRefreshToken)
	if err != nil {
		return "", fmt.Errorf("failed to decrypt source refresh token: %w", err)
	}
	defer crypto.ZeroString(&refreshToken)

	var emptyRefresh bool
	refresher := idx.refresher()
	res, err := refresher.Refresh(ctx, oauth.OwnerRefresh{
		UserID:          mig.UserID.String,
		Provider:        mig.SourceProvider,
		RefreshToken:    refreshToken,
		Label:           "migration " + migID + " source",
		Sink:            idx.migrations.TokenSink(migID, "source"),
		ExpectedRefresh: expectedRefreshEnc,
		OnWait: func(context.Context) (string, bool) {
			if latestMig, lerr := idx.migrations.GetMigration(migID); lerr == nil {
				if latestMig.SourceTokenExpiresAt.Valid && time.Now().Before(latestMig.SourceTokenExpiresAt.Time.Add(-2*time.Minute)) {
					if latestAccess, derr := crypto.DecryptWithDomain(latestMig.SourcePasswordEncrypted, idx.encryptionKey, crypto.DomainOAuthAccessToken); derr == nil {
						return latestAccess, true
					}
				}
			}
			return "", false
		},
		OnLocked: func(_ context.Context, target string) (oauth.LockedState, error) {
			latestMig, lerr := idx.migrations.GetMigration(migID)
			if lerr != nil {
				return oauth.LockedState{}, nil
			}
			mig = latestMig
			if latestMig.SourceTokenExpiresAt.Valid && time.Now().Before(latestMig.SourceTokenExpiresAt.Time.Add(-2*time.Minute)) {
				if latestAccess, derr := crypto.DecryptWithDomain(latestMig.SourcePasswordEncrypted, idx.encryptionKey, crypto.DomainOAuthAccessToken); derr == nil {
					return oauth.LockedState{Adopt: true, AdoptedAccess: latestAccess}, nil
				}
			}
			if !latestMig.SourceRefreshTokenEncrypted.Valid || latestMig.SourceRefreshTokenEncrypted.String == "" {
				emptyRefresh = true
				return oauth.LockedState{Adopt: true, AdoptedAccess: accessToken}, nil
			}
			if latestMig.SourceRefreshTokenEncrypted.String != expectedRefreshEnc {
				expectedRefreshEnc = latestMig.SourceRefreshTokenEncrypted.String
				updatedPlain, decErr := crypto.DecryptWithDomain(expectedRefreshEnc, idx.encryptionKey, crypto.DomainOAuthRefreshToken)
				if decErr != nil {
					return oauth.LockedState{}, fmt.Errorf("failed to decrypt source refresh token: %w", decErr)
				}
				if updatedPlain != "" && updatedPlain != target {
					refreshToken = updatedPlain
					return oauth.LockedState{UpdatedRefreshToken: updatedPlain, ExpectedRefresh: expectedRefreshEnc}, nil
				}
				return oauth.LockedState{ExpectedRefresh: expectedRefreshEnc}, nil
			}
			return oauth.LockedState{}, nil
		},
		AdoptSuperseded: refresher.AdoptDecryptedWinner(func(persistCtx context.Context) (string, error) {
			logger.Info("indexing_source_token_update_conflict")
			latestMig, lerr := idx.migrations.GetMigrationContext(persistCtx, migID)
			if lerr != nil {
				return "", lerr
			}
			return latestMig.SourcePasswordEncrypted, nil
		}),
	})
	if err != nil {
		return "", fmt.Errorf("oauth refresh failed for source (%s): %w", mig.SourceProvider, err)
	}
	if emptyRefresh {
		return accessToken, nil
	}
	if res.Adopted {
		return res.AdoptedAccess, nil
	}
	return res.Token.AccessToken, nil
}

// refresher returns the indexer's shared OAuth refresher.
func (idx *Indexer) refresher() *oauth.Refresher {
	if idx.oauthRefresher != nil {
		return idx.oauthRefresher
	}
	return oauth.NewRefresher(oauth.RefresherConfig{
		Credentials:   idx.oauthCredentials,
		Rotations:     idx.rotations,
		Locker:        idx.queue,
		EncryptionKey: idx.encryptionKey,
	})
}

func (idx *Indexer) newSource(ctx context.Context, providerType, urlStr, username, password string, opts ...storage.ProviderOption) (IndexSource, error) {
	conn := providerconn.New(idx.encryptionKey, nil)
	return providerconn.OpenWith[IndexSource](ctx, conn, providerconn.Spec{
		Provider:          providerType,
		URL:               urlStr,
		Username:          username,
		PlaintextPassword: password,
		Options:           opts,
	}, providerconn.TypedProviderFactory[IndexSource](idx.sourceFactory))
}

const indexFolderListingWorkers = 4

type folderListingResult struct {
	path  string
	files []storage.CloudResource
	err   error
}

// Resilient indexing: a failure to list a single folder (e.g. a slow/stalled
// WebDAV PROPFIND that hits the per-request timeout) is recorded in indexErrors
// and skipped, so the rest of the tree keeps being indexed instead of aborting
// the whole migration. Database insertion failures are not recoverable partial
// successes: they are returned so the migration is failed rather than receiving
// totals for tasks that were never committed.
// indexFolder is retained for unit tests of traversal mechanics. Production
// indexing must use indexFolderClaim with its explicit discovery generation.
func indexFolder(ctx context.Context, migrations MigrationStore, client folderLister, resourceType string, startPath string, migID, sourceProvider, targetProvider string, totalFiles *int, totalDirs *int, totalBytes *int64, indexedPaths map[string]bool, indexErrors *[]db.IndexingErrorInput) error {
	return indexFolderWithClaim(ctx, migrations, client, resourceType, startPath, migID, sourceProvider, targetProvider, totalFiles, totalDirs, totalBytes, indexedPaths, indexErrors, 0, false)
}

func indexFolderClaim(ctx context.Context, migrations MigrationStore, client folderLister, resourceType string, startPath string, migID, sourceProvider, targetProvider string, totalFiles *int, totalDirs *int, totalBytes *int64, indexedPaths map[string]bool, indexErrors *[]db.IndexingErrorInput, discoveryGeneration int64) error {
	return indexFolderWithClaim(ctx, migrations, client, resourceType, startPath, migID, sourceProvider, targetProvider, totalFiles, totalDirs, totalBytes, indexedPaths, indexErrors, discoveryGeneration, true)
}

func indexFolderWithClaim(ctx context.Context, migrations MigrationStore, client folderLister, resourceType string, startPath string, migID, sourceProvider, targetProvider string, totalFiles *int, totalDirs *int, totalBytes *int64, indexedPaths map[string]bool, indexErrors *[]db.IndexingErrorInput, discoveryGeneration int64, fenced bool) error {
	queue := []string{startPath}
	head := 0
	visited := make(map[string]bool)
	visited[startPath] = true

	// Directory listings are network-bound and benefit from limited parallelism.
	// The coordinator remains the sole owner of the traversal and task state so
	// deduplication, batches, counters, and indexing errors stay race-free.
	listingCtx, cancelListings := context.WithCancel(ctx)
	defer cancelListings()
	listingJobs := make(chan string)
	listingResults := make(chan folderListingResult, indexFolderListingWorkers)
	var listingWorkers sync.WaitGroup
	for range indexFolderListingWorkers {
		listingWorkers.Add(1)
		go func() {
			defer listingWorkers.Done()
			for folderPath := range listingJobs {
				files, err := client.GetDirectoryListing(listingCtx, resourceType, folderPath)
				// The buffer holds at most one result per worker, allowing an early
				// return after a fatal database error to cancel and join workers
				// without leaving a worker blocked on its result send.
				listingResults <- folderListingResult{path: folderPath, files: files, err: err}
			}
		}()
	}
	defer func() {
		cancelListings()
		close(listingJobs)
		listingWorkers.Wait()
	}()

	var taskBatch []*db.Task
	var batchFiles, batchDirs int
	var batchBytes int64
	flushBatch := func() error {
		if len(taskBatch) == 0 {
			return nil
		}
		var created bool
		var err error
		if !fenced {
			created, err = migrations.BulkCreateMigrationTasksWhileIndexing(ctx, migID, taskBatch)
		} else {
			created, err = migrations.BulkCreateMigrationTasksWhileIndexingClaim(ctx, migID, discoveryGeneration, taskBatch)
		}
		if err != nil {
			return fmt.Errorf("create task batch: %w", err)
		}
		if !created {
			return db.ErrMigrationIndexingClaimLost
		}
		*totalFiles += batchFiles
		*totalDirs += batchDirs
		*totalBytes += batchBytes
		clear(taskBatch)
		taskBatch = taskBatch[:0]
		batchFiles = 0
		batchDirs = 0
		batchBytes = 0
		return nil
	}
	enqueueTask := func(task *db.Task, isDir bool) error {
		taskBatch = append(taskBatch, task)
		if isDir {
			batchDirs++
		} else {
			batchFiles++
			batchBytes += task.FileSize
		}
		if len(taskBatch) >= 500 {
			return flushBatch()
		}
		return nil
	}

	inFlight := 0
	interrupted := false
	discardPending := func(currentPath string) {
		*indexErrors = append(*indexErrors, db.IndexingErrorInput{
			Path:         currentPath,
			ResourceType: resourceType,
			ErrorMessage: "Indexing interrupted before the folder could be listed.",
		})
		for head < len(queue) {
			queue[head] = ""
			head++
		}
		interrupted = true
	}
	for head < len(queue) || inFlight > 0 {
		// Stop scheduling new listings after cancellation, but drain started
		// listings so their completed work can still become a partial success.
		// As before, attribute the interruption to the next unlisted folder.
		if !interrupted && ctx.Err() != nil && head < len(queue) {
			discardPending(queue[head])
		}

		for !interrupted && ctx.Err() == nil && head < len(queue) && inFlight < indexFolderListingWorkers {
			currentPath := queue[head]
			queue[head] = ""
			head++
			select {
			case listingJobs <- currentPath:
				inFlight++
			case <-ctx.Done():
				discardPending(currentPath)
			}
		}

		if inFlight == 0 {
			// Cancellation can discard the remaining queue before any listing is
			// started; continue once so the loop condition can observe it is empty.
			continue
		}

		result := <-listingResults
		inFlight--
		if result.err != nil {
			// Skip this folder (and its subtree) but keep indexing siblings.
			// Persist a neutral, user-safe message. Provider errors can contain
			// credentials or implementation details, so they stay in logs only.
			*indexErrors = append(*indexErrors, db.IndexingErrorInput{
				Path:         result.path,
				ResourceType: resourceType,
				ErrorMessage: "Unable to list folder.",
			})
			observability.Logger(ctx).Debug("indexing_folder_skipped", slog.String("component", "indexer"), slog.String("migration_id", migID), slog.String("path", result.path), slog.String("resource_type", resourceType), observability.ErrorAttr(result.err, true), slog.String("error_kind", observability.ErrorKind(result.err)))
			continue
		}

		for _, file := range result.files {
			if file.IsPersonalVault() {
				// A vault found while traversing a selected parent is expected and
				// intentionally excluded. Only an explicitly selected vault is
				// reported above, so ordinary root migrations stay clean.
				continue
			}
			if reason, skip := file.NonTransferableReason(); skip {
				key := resourceIndexKey(resourceType, file.Path)
				if indexedPaths[key] {
					continue
				}
				indexedPaths[key] = true
				if err := enqueueTask(&db.Task{
					MigrationID:  migID,
					ResourceType: resourceType,
					FilePath:     file.Path,
					FileSize:     0,
					Status:       "SKIPPED",
					ErrorMessage: sql.NullString{String: reason, Valid: true},
					Metadata:     marshalIndexedResourceMetadata(file),
				}, false); err != nil {
					return err
				}
				continue
			}
			if file.IsDir {
				// Emit a mkdir task for every sub-directory encountered so that
				// empty directories (no files inside) are created on the target.
				dirKey := fmt.Sprintf("dir:%s:%s", resourceType, file.Path)
				if targetProvider != "immich" && !storage.IsVirtualProvider(sourceProvider) && !indexedPaths[dirKey] {
					indexedPaths[dirKey] = true
					mkdirMeta, _ := json.Marshal(directoryTaskMetadata())
					if err := enqueueTask(&db.Task{
						MigrationID:  migID,
						ResourceType: resourceType,
						FilePath:     file.Path,
						FileSize:     0,
						Status:       "PENDING",
						Metadata:     mkdirMeta,
					}, true); err != nil {
						return err
					}
				}
				if !visited[file.Path] {
					visited[file.Path] = true
					queue = append(queue, file.Path)
				}
			} else {
				if targetProvider == "immich" && resourceType == "files" && !isImmichMedia(file.Name) {
					continue
				}
				key := resourceIndexKey(resourceType, file.Path)
				if indexedPaths[key] {
					continue
				}
				indexedPaths[key] = true
				fileSize, err := resolveIndexedFileSize(ctx, client, resourceType, file.Path, file)
				if err != nil {
					*indexErrors = append(*indexErrors, db.IndexingErrorInput{Path: file.Path, ResourceType: resourceType, ErrorMessage: "Unable to determine file size."})
					observability.Logger(ctx).Debug("indexing_file_size_skipped", slog.String("component", "indexer"), slog.String("path", file.Path), observability.ErrorAttr(err, true), slog.String("error_kind", observability.ErrorKind(err)))
					continue
				}
				if note, hasDropped := file.DroppedPropertiesNote(); hasDropped {
					*indexErrors = append(*indexErrors, db.IndexingErrorInput{
						Path:         file.Path,
						ResourceType: resourceType,
						ErrorMessage: note,
					})
				}
				if err := enqueueTask(&db.Task{
					MigrationID:  migID,
					ResourceType: resourceType,
					FilePath:     file.Path,
					FileSize:     fileSize,
					SourceHash:   sql.NullString{String: file.Hash, Valid: file.Hash != ""},
					Status:       "PENDING",
					Metadata:     marshalIndexedResourceMetadata(file),
				}, false); err != nil {
					return err
				}
			}
		}
	}
	// BulkCreateMigrationTasksWhileIndexing deliberately detaches cancellation
	// while applying this final batch, preserving the partial work accumulated
	// before the traversal deadline was reached.
	return flushBatch()
}

func marshalIndexedResourceMetadata(file storage.CloudResource) []byte {
	meta := file.Metadata
	if meta.ModifiedTime.IsZero() {
		meta.ModifiedTime = file.LastModified
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return []byte("{}")
	}
	return metaJSON
}

// resourceIndexKey returns a unique key for deduplicating resources during indexing.
// Keying by resourceType and filePath ensures each selected virtual folder/album gets its files.
func resourceIndexKey(resourceType, filePath string) string {
	return fmt.Sprintf("%s:%s", resourceType, filePath)
}

// deduplicateSelectedPaths removes repeated and nested file selections before
// traversal. It applies only to files: calendar and contact selections are
// provider-specific collections rather than hierarchical filesystem paths. A
// parent walk already indexes every descendant, so retaining both causes
// avoidable provider listing calls without adding work items.
func deduplicateSelectedPaths(paths []string) []string {
	selected := make([]string, 0, len(paths))
	for _, candidate := range paths {
		candidate = path.Clean(candidate)
		if candidate == "." {
			candidate = "/"
		}

		covered := false
		filtered := selected[:0]
		for _, existing := range selected {
			switch {
			case isSameOrDescendantPath(candidate, existing):
				covered = true
				filtered = append(filtered, existing)
			case isSameOrDescendantPath(existing, candidate):
				// The new parent selection subsumes an earlier child selection.
			default:
				filtered = append(filtered, existing)
			}
		}
		if covered {
			selected = filtered
			continue
		}
		selected = append(filtered, candidate)
	}
	return selected
}

func isSameOrDescendantPath(candidate, parent string) bool {
	if candidate == parent || parent == "/" {
		return true
	}
	return strings.HasPrefix(candidate, strings.TrimSuffix(parent, "/")+"/")
}

func resolveIndexedFileSize(ctx context.Context, provider any, resourceType, resourcePath string, resource storage.CloudResource) (int64, error) {
	if resource.Metadata.CustomProps == nil || resource.Metadata.CustomProps["google_workspace_export"] != "true" {
		return resource.Size, nil
	}
	size, err := storage.ResolveResourceSize(ctx, provider, resourceType, resourcePath)
	if errors.Is(err, storage.ErrCapabilityUnsupported) {
		return 0, fmt.Errorf("provider does not resolve Google Workspace export sizes")
	}
	return size, err
}

// Immich accepts media formats supported by its current MIME registry, including
// common RAW camera formats, but intentionally excludes sidecars and documents.
func isImmichMedia(name string) bool {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
	switch ext {
	case "3fr", "3g2", "3gp", "ari", "arw", "avif", "avi", "bay", "bmp", "cap", "cine", "cr2", "cr3", "crw", "dcr", "dcs", "dng", "drf", "eip", "erf", "fff", "flv", "gif", "heic", "heif", "iiq", "jpeg", "jpg", "k25", "kdc", "m4v", "mef", "mjpeg", "mkv", "mos", "mov", "mp4", "mpeg", "mpg", "mrw", "nef", "nrw", "orf", "ori", "pef", "png", "ptx", "pxn", "raf", "raw", "rwl", "rw2", "r3d", "sr2", "srf", "srw", "tif", "tiff", "vob", "webm", "webp", "wmv", "x3f":
		return true
	}
	return false
}

func indexingLeaseSettings(timeout time.Duration) (time.Duration, time.Duration) {
	lease := timeout / 3
	if lease < 2*time.Minute {
		lease = 2 * time.Minute
	}
	if lease > 20*time.Minute {
		lease = 20 * time.Minute
	}
	renewal := lease / 3
	if renewal < 30*time.Second {
		renewal = 30 * time.Second
	}
	return lease, renewal
}

// failMigration marks a migration as FAILED with the given error message.
// The message is sanitized so connection failures cannot leak URLs with embedded
// credentials into the persisted migration state (AGENTS.md: never forward raw
// err.Error() strings for connection failures to API responses).
func (idx *Indexer) failMigration(ctx context.Context, migID string, generation int64, errMsg string) {
	safe := sanitize.SanitizeError(errMsg)
	logger := observability.Logger(ctx)
	logger.Error("indexing_failed", slog.String("reason", safe))
	failed, err := idx.migrations.FailMigrationWhileIndexingClaim(migID, generation, &safe)
	if err != nil {
		logger.Error("indexing_failure_persist_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		return
	}
	if !failed {
		logger.Info("indexing_failure_claim_lost")
		return
	}
	if owner, oerr := idx.migrations.GetMigrationOwnerID(migID); oerr == nil {
		idx.audit(db.AuditEntry{
			UserID:  sql.NullString{String: owner, Valid: true},
			Action:  db.AuditMigrationFailed,
			Target:  migID,
			Details: indexingAuditDetails(safe),
		})
	} else {
		logger.Warn("indexing_failure_audit_owner_load_failed", observability.Error(oerr), slog.String("error_kind", observability.ErrorKind(oerr)))
	}
}

func indexingAuditDetails(errMsg string) json.RawMessage {
	details, err := json.Marshal(struct {
		Phase string `json:"phase"`
		Error string `json:"error"`
	}{
		Phase: "indexing",
		Error: errMsg,
	})
	if err != nil {
		return json.RawMessage(`{"phase":"indexing"}`)
	}
	return details
}

// audit records an audit entry; it is a no-op for an indexer built without a
// database (tests).
func (idx *Indexer) audit(e db.AuditEntry) {
	if idx.auditLog == nil {
		return
	}
	idx.auditLog.WriteAuditLog(e)
}
