package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/providerconn"
	"backend/internal/queue"
	"backend/internal/sanitize"
	"backend/internal/storage"
)

// PassClient is the metadata, directory listing, and empty-directory cleanup
// contract required from each side of a sync pass.
type PassClient interface {
	Close() error
	Connect(ctx context.Context) (bool, error)
	treeReader
	emptyDirRemover
}

// ProviderFactoryFunc constructs the source and target clients for a sync pass.
type ProviderFactoryFunc func(ctx context.Context, job *db.SyncJob) (PassClient, PassClient, error)

// SyncStore is the narrow sync-job persistence seam required by Engine.
type SyncStore interface {
	GetSyncJob(id string) (*db.SyncJob, error)
	GetSyncJobContext(ctx context.Context, id string) (*db.SyncJob, error)
	GetSyncJobOwnerID(syncJobID string) (string, error)
	GetSyncJobStatusAndGeneration(ctx context.Context, syncJobID string) (string, int, error)
	ClaimSyncJobPass(id string) (generation int, claimed bool, err error)
	ReleaseUnstartedSyncPass(id string, generation int) (bool, error)
	UpdateSyncJobTotals(id string, generation, totalFiles int, totalBytes int64) (bool, error)
	TransitionSyncJobToRunning(id string, generation int) (bool, error)
	TransitionSyncJobToVerifying(id string, generation int) (bool, error)
	AbortSyncJobVerification(id string, generation int) (bool, error)
	FailSyncJobPass(id string, generation int, errMsg string) (bool, error)
	FinalizeSyncJobPassWithStates(id string, generation int, lastRunStatus string, errMsg *string, total, processed, changed, deleted, failed int, upserts []*db.SyncState, deletes []db.SyncStateDelete) (bool, error)
	FinalizeEmptySyncJobPassWithStates(id string, generation int, lastRunStatus string, errMsg *string, total, processed, changed, deleted, failed int, upserts []*db.SyncState, deletes []db.SyncStateDelete) (bool, error)
	PauseSyncJobAndDeactivateSchedules(ctx context.Context, id string, errMsg *string) (generation int, paused bool, err error)
	ResumeSyncJobAndReactivateSchedules(ctx context.Context, id string, errMsg *string, nextRunAt time.Time) (bool, error)
	DeleteSyncJobCascade(syncJobID string) error
	ListSyncStateByJob(syncJobID string) ([]db.SyncState, error)
	BulkCreateSyncTasks(ctx context.Context, tasks []*db.Task) error
	SyncJobTokenSink(id, role string) db.OAuthReauthSink
	RecoverStaleSyncPasses(ctx context.Context) ([]db.RecoveredSyncPass, error)
	AdvanceRecoveredSyncSchedule(ctx context.Context, syncJobID string) error
}

// TaskStore is the narrow task persistence seam required by Engine.
type TaskStore interface {
	NotifyTaskAvailable(ctx context.Context) error
	DeleteNonRunningSyncTasks(ctx context.Context, syncJobID string) error
	CountOpenSyncTasks(ctx context.Context, syncJobID string, generation int) (int, error)
	CountUnverifiedSyncTasks(ctx context.Context, syncJobID string, generation int) (int, error)
	HasRunningSyncTasks(ctx context.Context, syncJobID string) (bool, error)
	HasRunningSyncPassTasks(ctx context.Context, syncJobID string, generation int) (bool, error)
	ListSyncPassTaskOutcomes(ctx context.Context, syncJobID string, generation int) ([]db.SyncTaskOutcome, error)
}

// AuditStore is the narrow audit-log seam required by Engine.
type AuditStore interface {
	WriteAuditLog(e db.AuditEntry)
	WriteAuditLogContext(ctx context.Context, e db.AuditEntry)
}

// PassLocker acquires a distributed lock for a sync job pass and returns a
// release function. Production wires a PostgreSQL advisory lock via
// NewSQLPassLocker.
type PassLocker interface {
	LockPass(ctx context.Context, syncJobID string) (unlock func(), err error)
}

type sqlPassLocker struct {
	db *sql.DB
}

// NewSQLPassLocker returns a PostgreSQL advisory-lock PassLocker backed by database.
func NewSQLPassLocker(database *sql.DB) PassLocker {
	return sqlPassLocker{db: database}
}

func (l sqlPassLocker) LockPass(ctx context.Context, syncJobID string) (func(), error) {
	conn, err := l.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtext('sync-pass:' || $1))`, syncJobID); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return func() {
		_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtext('sync-pass:' || $1))`, syncJobID)
		_ = conn.Close()
	}, nil
}

// Config is the explicit dependency configuration of a sync Engine.
type Config struct {
	Syncs            SyncStore
	Tasks            TaskStore
	AuditLog         AuditStore
	Rotations        db.OAuthRotationStore
	PassLocker       PassLocker
	Queue            *queue.Queue
	EncryptionKey    string
	OAuthCredentials *oauth.CredentialSource
	ProviderFactory  ProviderFactoryFunc
}

type Engine struct {
	syncs            SyncStore
	tasks            TaskStore
	auditLog         AuditStore
	rotations        db.OAuthRotationStore
	passLocker       PassLocker
	queue            *queue.Queue
	encryptionKey    string
	oauthCredentials *oauth.CredentialSource
	oauthRefresher   *oauth.Refresher
	passStore        passStore
	passRunner       passRunner
	passSignals      passSignals
	providerFactory  ProviderFactoryFunc

	// cancelMu guards the activePassCancels map which tracks in-progress
	// sync-pass goroutines. Entries are added just before the goroutine body
	// runs and removed when it returns, allowing CancelPass to interrupt them.
	cancelMu          sync.Mutex
	activePassCancels map[string]activePassCancel
}

type activePassCancel struct {
	generation int
	cancel     context.CancelFunc
}

func NewEngine(cfg Config) *Engine {
	engine := &Engine{
		syncs:             cfg.Syncs,
		tasks:             cfg.Tasks,
		auditLog:          cfg.AuditLog,
		rotations:         cfg.Rotations,
		passLocker:        cfg.PassLocker,
		queue:            cfg.Queue,
		encryptionKey:    cfg.EncryptionKey,
		oauthCredentials: cfg.OAuthCredentials,
		oauthRefresher: oauth.NewRefresher(oauth.RefresherConfig{
			Credentials:   cfg.OAuthCredentials,
			Syncs:         cfg.Syncs,
			Rotations:     cfg.Rotations,
			Locker:        cfg.Queue,
			EncryptionKey: cfg.EncryptionKey,
		}),
		providerFactory:   cfg.ProviderFactory,
		activePassCancels: make(map[string]activePassCancel),
	}
	engine.passStore = postgresPassStore{syncs: engine.syncs, audit: engine.auditLog}
	engine.passRunner = engine
	engine.passSignals = enginePassSignals{engine: engine, queue: cfg.Queue}
	return engine
}

// Pass exposes the deep Sync Job lifecycle module. HTTP and scheduler callers
// use this interface instead of coordinating pass ordering themselves.
func (e *Engine) Pass() Pass { return e }

func (e *Engine) providers(ctx context.Context, job *db.SyncJob) (PassClient, PassClient, error) {
	if e.providerFactory != nil {
		return e.providerFactory(ctx, job)
	}
	return e.defaultProviders(ctx, job)
}

func (e *Engine) defaultProviders(ctx context.Context, job *db.SyncJob) (PassClient, PassClient, error) {
	conn := providerconn.New(e.encryptionKey, nil)
	sourceClient, err := e.openSyncProvider(ctx, conn, job, "source")
	if err != nil {
		return nil, nil, err
	}
	targetClient, err := e.openSyncProvider(ctx, conn, job, "target")
	if err != nil {
		_ = sourceClient.Close()
		return nil, nil, err
	}
	return sourceClient, targetClient, nil
}

func (e *Engine) openSyncProvider(ctx context.Context, conn *providerconn.Connector, job *db.SyncJob, role string) (PassClient, error) {
	spec := providerconn.Spec{
		Provider:               job.SourceProvider,
		URL:                    job.SourceURL,
		Username:               job.SourceUsername,
		PasswordEncrypted:      job.SourcePasswordEncrypted,
		MegaSessionIDEncrypted: job.SourceMegaSessionIDEncrypted,
		MegaMasterKeyEncrypted: job.SourceMegaMasterKeyEncrypted,
	}
	hasRefresh := job.SourceRefreshTokenEncrypted.Valid && job.SourceRefreshTokenEncrypted.String != ""
	if role == "target" {
		spec = providerconn.Spec{
			Provider:               job.TargetProvider,
			URL:                    job.TargetURL,
			Username:               job.TargetUsername,
			PasswordEncrypted:      job.TargetPasswordEncrypted,
			MegaSessionIDEncrypted: job.TargetMegaSessionIDEncrypted,
			MegaMasterKeyEncrypted: job.TargetMegaMasterKeyEncrypted,
		}
		hasRefresh = job.TargetRefreshTokenEncrypted.Valid && job.TargetRefreshTokenEncrypted.String != ""
	}
	if hasRefresh {
		spec.RefreshOAuth = func(refreshCtx context.Context, currentAccess string) (string, error) {
			return e.refresher().EnsureFreshSyncToken(refreshCtx, job, role, currentAccess)
		}
	}
	client, err := conn.Open(ctx, spec)
	if err != nil {
		switch {
		case errors.Is(err, providerconn.ErrDecryptCredential):
			return nil, fmt.Errorf("Failed to decrypt %s password: %w", role, err)
		case errors.Is(err, providerconn.ErrRefreshOAuth):
			return nil, fmt.Errorf("Failed to refresh %s OAuth token: %w", role, err)
		case errors.Is(err, providerconn.ErrDecodeMegaSession):
			return nil, fmt.Errorf("Failed to decrypt %s connection session.", role)
		default:
			return nil, fmt.Errorf("Failed to connect to %s: %w", role, err)
		}
	}
	return client, nil
}

// CancelPass cancels any in-progress sync pass for the given sync job.
// It is a no-op if no pass is running for the job.
func (e *Engine) CancelPass(syncJobID string) {
	e.cancelMu.Lock()
	cancel, ok := e.activePassCancels[syncJobID]
	e.cancelMu.Unlock()
	if ok {
		cancel.cancel()
	}
}

// CancelPassForGeneration cancels only the pass that was active when a pause
// was committed. It deliberately ignores a successor started by a resume.
func (e *Engine) CancelPassForGeneration(syncJobID string, generation int) {
	e.cancelMu.Lock()
	active, ok := e.activePassCancels[syncJobID]
	e.cancelMu.Unlock()
	if ok && active.generation == generation {
		active.cancel()
	}
}

// SubscribeToCancelEvents stops locally owned sync-pass coordinators when a
// pause or deletion was requested through another API/worker process.
func (e *Engine) SubscribeToCancelEvents(ctx context.Context) {
	e.queue.SubscribeToSyncCancelEvents(ctx, func(event queue.SyncCancelEvent) {
		if event.AllGenerations {
			e.CancelPass(event.SyncJobID)
			return
		}
		e.CancelPassForGeneration(event.SyncJobID, event.PassGeneration)
	})
}

type fileState struct {
	Path         string
	Size         int64
	LastModified time.Time
	Hash         string
	ETag         string
}

// startSyncPass claims a runnable sync job and, if successful, starts exactly
// one asynchronous pass. The public Pass interface owns callers' lifecycle
// semantics; this is an internal runner adapter.
func (e *Engine) startSyncPass(serverCtx context.Context, syncJobID string) (bool, error) {
	generation, claimed, err := e.syncs.ClaimSyncJobPass(syncJobID)
	if err != nil || !claimed {
		return claimed, err
	}
	go e.runSyncPass(serverCtx, syncJobID, generation)
	return true, nil
}

// waitForPassDrain serializes a resume with a cancelled predecessor on every
// API instance. A PostgreSQL advisory lock is used rather than a local mutex
// because the predecessor may be running in another process.
func (e *Engine) waitForPassDrain(ctx context.Context, syncJobID string) error {
	unlock, err := e.lockPass(ctx, syncJobID)
	if err != nil {
		return err
	}
	unlock()
	return nil
}

func (e *Engine) lockPass(ctx context.Context, syncJobID string) (func(), error) {
	if e.passLocker == nil {
		return nil, errors.New("sync pass locker is required")
	}
	return e.passLocker.LockPass(ctx, syncJobID)
}

// runSyncPass performs a previously claimed sync pass: scans, computes delta,
// enqueues tasks, waits, and updates state.
func (e *Engine) runSyncPass(serverCtx context.Context, syncJobID string, generation int) {
	slog.Info("sync pass started", "sync_job_id", syncJobID, "generation", generation)

	ctx, cancel := context.WithCancel(serverCtx)
	defer cancel()

	// Hold the lock through coordinator completion. A resume waits here until a
	// cancelled predecessor and every worker it owns have acknowledged drain.
	unlockPass, err := e.lockPass(ctx, syncJobID)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("failed to lock sync pass", "sync_job_id", syncJobID, "error", err)
			if released, releaseErr := e.syncs.ReleaseUnstartedSyncPass(syncJobID, generation); releaseErr != nil {
				slog.Error("failed to release unstarted sync pass", "sync_job_id", syncJobID, "error", releaseErr)
			} else if !released {
				slog.Warn("sync pass changed state before lock failure recovery", "sync_job_id", syncJobID)
			}
		}
		return
	}
	defer unlockPass()

	// Register only after acquiring the cross-instance pass lock. This avoids a
	// successor overwriting the predecessor's cancel entry while it is draining.
	e.cancelMu.Lock()
	e.activePassCancels[syncJobID] = activePassCancel{generation: generation, cancel: cancel}
	e.cancelMu.Unlock()
	defer func() {
		e.cancelMu.Lock()
		delete(e.activePassCancels, syncJobID)
		e.cancelMu.Unlock()
	}()

	// Bound the indexing/listing/delta phase so a stalled provider call cannot
	// wedge the job in INDEXING forever (which the scheduler's overlap
	// protection would then skip indefinitely). Transfers run on the worker;
	// once the pass transitions to RUNNING the original ctx (without this
	// timeout) takes over, so legitimately long syncs are not cut short.
	indexCtx, indexCancel := context.WithTimeout(ctx, 30*time.Minute)
	defer indexCancel()

	// Refuse to run if the claim was superseded (for example by deletion or an
	// administrative status transition) before this goroutine was scheduled.
	// Only the engine's Start* methods can reach this private method.
	job, err := e.syncs.GetSyncJob(syncJobID)
	if err != nil {
		slog.Error("failed to load claimed sync job", "sync_job_id", syncJobID, "error", err)
		return
	}
	indexCtx = storage.WithLocalUserScope(indexCtx, job.UserID)
	if job.Status != "INDEXING" || job.RunGeneration != generation {
		slog.Warn("refusing stale sync pass", "sync_job_id", syncJobID, "generation", generation, "status", job.Status, "run_generation", job.RunGeneration)
		return
	}

	// A predecessor can outlive its cancelled coordinator while it is blocked in
	// provider I/O. Drain before decrypting credentials or rotating OAuth tokens:
	// a long drain must neither retain plaintext secrets nor rotate credentials
	// for a pass that cannot proceed. It must also precede both provider scans so
	// the predecessor cannot change the target after this pass observes it.
	if err := e.drainRemainingTasks(indexCtx, job.ID); err != nil {
		if indexCtx.Err() != nil {
			// A cancelled coordinator must preserve a concurrent pause or deletion.
			if errors.Is(indexCtx.Err(), context.DeadlineExceeded) {
				e.failSync(syncJobID, generation, fmt.Sprintf("Indexing phase timed out while draining previous tasks: %v", err))
			} else {
				slog.Warn("sync pass drain interrupted", "sync_job_id", syncJobID, "error", err)
			}
			return
		}
		// The database could not establish that no prior worker owns a task.
		e.failSync(syncJobID, generation, fmt.Sprintf("Failed to determine whether previous tasks drained: %v", err))
		return
	}

	// 3. Construct source and target storage clients
	sourceClient, targetClient, err := e.providers(indexCtx, job)
	if err != nil {
		e.failSync(syncJobID, generation, err.Error())
		return
	}
	defer sourceClient.Close()
	defer targetClient.Close()

	// Each provider gets its own connection budget; a slow source must not
	// consume the target's deadline.
	if err := func() error {
		sourceConnCtx, sourceConnCancel := context.WithTimeout(indexCtx, 15*time.Second)
		defer sourceConnCancel()
		ok, err := sourceClient.Connect(sourceConnCtx)
		if !ok {
			if err == nil {
				return errors.New("source provider rejected connection")
			}
			return err
		}
		return nil
	}(); err != nil {
		e.failSync(syncJobID, generation, fmt.Sprintf("Source connection failed: %v", err))
		return
	}
	if err := func() error {
		targetConnCtx, targetConnCancel := context.WithTimeout(indexCtx, 15*time.Second)
		defer targetConnCancel()
		ok, err := targetClient.Connect(targetConnCtx)
		if !ok {
			if err == nil {
				return errors.New("target provider rejected connection")
			}
			return err
		}
		return nil
	}(); err != nil {
		e.failSync(syncJobID, generation, fmt.Sprintf("Target connection failed: %v", err))
		return
	}

	// 5. Load previous state from DB to enable ETag folder skipping and fast delta checks
	prevStates, err := e.syncs.ListSyncStateByJob(job.ID)
	if err != nil {
		e.failSync(syncJobID, generation, fmt.Sprintf("Failed to load sync state: %v", err))
		return
	}

	prevSource := make(map[string]db.SyncState)
	prevTarget := make(map[string]db.SyncState)
	prevSourceDirETags := make(map[string]string)
	prevTargetDirETags := make(map[string]string)
	prevSourceFiles := make(map[string]fileState)
	prevTargetFiles := make(map[string]fileState)
	prevSourceDirs := make(map[string]bool)    // directories seen in previous source pass (Size == -1)
	prevTargetDirs := make(map[string]bool)    // directories seen in previous target pass (Size == -1)
	prevTargetNames := make(map[string]string) // differing target paths of the previous pass

	for _, state := range prevStates {
		cPath := cleanRelPath(state.RelPath)
		if state.Side == "target" && state.TargetPath != "" {
			prevTargetNames[cPath] = previousTargetRel(state)
		}
		if state.Size == -1 {
			if state.Side == "source" {
				prevSourceDirETags[cPath] = state.ETag
				prevSourceDirs[cPath] = true
			} else {
				prevTargetDirETags[cPath] = state.ETag
				prevTargetDirs[cPath] = true
			}
		} else {
			stateHash := state.SourceHash
			if state.Side == "target" {
				stateHash = state.TargetHash
			}
			fs := fileState{
				Path:         cPath,
				Size:         state.Size,
				LastModified: state.Mtime.Time,
				Hash:         stateHash,
				ETag:         state.ETag,
			}
			if state.Side == "source" {
				prevSource[cPath] = state
				prevSourceFiles[cPath] = fs
			} else {
				prevTarget[cPath] = state
				prevTargetFiles[cPath] = fs
			}
		}
	}

	// 6. Enumerate Source and Target files (using parallel worker pool + ETag skipping)
	slog.Info("listing sync source", "sync_job_id", syncJobID)
	var sourceStartPaths []string
	if len(job.SelectedPaths) > 0 {
		for _, sp := range job.SelectedPaths {
			csp := cleanRelPath(sp)
			if csp != "" {
				sourceStartPaths = append(sourceStartPaths, csp)
			}
		}
	}
	if len(sourceStartPaths) == 0 {
		sourceStartPaths = []string{"/"}
	}

	sourceMap, sourceDirMap, sourceDirETags, srcErrors, err := e.listFiles(indexCtx, sourceClient, sourceStartPaths, prevSourceDirETags, prevSourceFiles)
	if err != nil {
		// Parent cancel (pause/delete/shutdown) shares indexCtx; only hard-fail on the 30m deadline.
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(indexCtx.Err(), context.DeadlineExceeded) {
			e.failSync(syncJobID, generation, fmt.Sprintf("Source file listing timed out: %v", err))
			return
		}
		if ctx.Err() != nil {
			slog.Info("sync source listing interrupted", "sync_job_id", syncJobID)
			return
		}
		e.failSync(syncJobID, generation, fmt.Sprintf("Source file listing failed: %v", err))
		return
	}
	if len(srcErrors) > 0 {
		// listFiles returns the successfully enumerated portion of a tree along
		// with per-directory failures. That portion is not an authoritative
		// snapshot: treating missing entries as deletions could delete valid
		// target files or overwrite a changed target. Do not continue to delta
		// calculation or state persistence from an incomplete source scan.
		e.failSync(syncJobID, generation, fmt.Sprintf("Source file listing incomplete: %d traversal errors (first: %s)", len(srcErrors), srcErrors[0].ErrorMessage))
		return
	}

	slog.Info("listing sync target", "sync_job_id", syncJobID)
	cleanTargetDir := cleanRelPath(job.TargetDir)
	targetScanPaths := []string{cleanTargetDir}

	// prevTargetDirETags and prevTargetFiles are loaded from sync_state with
	// source-relative paths (e.g. "/foto.jpg"), but listFiles operates with
	// raw target paths (e.g. "/backup/foto.jpg"). Remap them before the call
	// so that copyPreviousSubtree can prefix-match correctly and ETag skipping
	// fires as expected.
	prevTargetPath := func(relPath string) string {
		if target, ok := prevTargetNames[relPath]; ok {
			return target
		}
		return relPath
	}
	prevTargetDirETagsRaw := make(map[string]string, len(prevTargetDirETags))
	for relDir, etag := range prevTargetDirETags {
		prevTargetDirETagsRaw[getTargetAbsPath(prevTargetPath(relDir), job.TargetDir)] = etag
	}
	prevTargetFilesRaw := make(map[string]fileState, len(prevTargetFiles))
	for relPath, fs := range prevTargetFiles {
		rawPath := getTargetAbsPath(prevTargetPath(relPath), job.TargetDir)
		fs.Path = rawPath
		prevTargetFilesRaw[rawPath] = fs
	}

	targetRawMap, targetDirMap, targetDirETags, tgtErrors, err := e.listFiles(indexCtx, targetClient, targetScanPaths, prevTargetDirETagsRaw, prevTargetFilesRaw)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(indexCtx.Err(), context.DeadlineExceeded) {
			e.failSync(syncJobID, generation, fmt.Sprintf("Target file listing timed out: %v", err))
			return
		}
		if ctx.Err() != nil {
			slog.Info("sync target listing interrupted", "sync_job_id", syncJobID)
			return
		}
		e.failSync(syncJobID, generation, fmt.Sprintf("Target file listing failed: %v", err))
		return
	}
	if len(tgtErrors) > 0 {
		// As above, an incomplete target scan must not be used to infer that a
		// target file disappeared. In particular, doing so can enqueue uploads
		// that overwrite a target-side change and can erase durable sync state.
		e.failSync(syncJobID, generation, fmt.Sprintf("Target file listing incomplete: %d traversal errors (first: %s)", len(tgtErrors), tgtErrors[0].ErrorMessage))
		return
	}
	slog.Info("sync target listed", "sync_job_id", syncJobID, "file_count", len(targetRawMap))

	// Map target paths to source-side relative paths and ensure cleanRelPath
	targetMap := make(map[string]fileState)
	for targetPath, file := range targetRawMap {
		relPath := cleanRelPath(getSourceRelPath(targetPath, job.TargetDir))
		file.Path = relPath
		targetMap[relPath] = file
	}

	// Remap targetDirMap from raw target paths to source-relative paths for consistent
	// comparison against sourceDirMap during the directory delta step.
	srcRelTargetDirMap := make(map[string]bool, len(targetDirMap))
	for rawDir := range targetDirMap {
		relDir := cleanRelPath(getSourceRelPath(rawDir, job.TargetDir))
		srcRelTargetDirMap[relDir] = true
	}

	// Remap targetDirETags from raw target paths to source-relative paths so
	// that all sync_state entries (files and directory ETags alike) are stored
	// with a uniform coordinate system. Without this remap, dir ETags would be
	// persisted as raw target paths ("/backup/subdir") while file entries use
	// source-relative paths ("/subdir"), causing a mismatch on the next pass.
	srcRelTargetDirETags := make(map[string]string, len(targetDirETags))
	for rawDir, etag := range targetDirETags {
		relDir := cleanRelPath(getSourceRelPath(rawDir, job.TargetDir))
		srcRelTargetDirETags[relDir] = etag
	}

	// Pair entries whose names differ because one side does not allow the
	// other's. From here on, target entries are keyed by their source path.
	matched := matchNames(job.SourceProvider, job.TargetProvider, job.TargetDir, job.Direction == "two_way",
		sourceMap, targetMap, sourceDirMap, srcRelTargetDirMap, prevStates)
	names := matched.names
	targetMap, srcRelTargetDirMap, srcRelTargetDirETags = matched.apply(
		sourceMap, targetMap, sourceDirMap, srcRelTargetDirMap, sourceDirETags, srcRelTargetDirETags)

	// Paths that the other side hides as system content must not enter the delta
	// or the baseline: once copied they would look deleted on the next pass.
	dropReservedCounterparts(job.ID, "source", job.TargetProvider, sourceMap, sourceDirMap, sourceDirETags, names.targetAbs)
	dropReservedCounterparts(job.ID, "target", job.SourceProvider, targetMap, srcRelTargetDirMap, srcRelTargetDirETags, cleanRelPath)

	// Only delete terminal tasks from the previous pass. PENDING tasks that
	// survived the drain (e.g. from a prior incomplete pass) are also cleared
	// now since we are about to re-enqueue a fresh delta.
	err = e.tasks.DeleteNonRunningSyncTasks(ctx, job.ID)
	if err != nil {
		e.failSync(syncJobID, generation, fmt.Sprintf("Failed to clear old tasks: %v", err))
		return
	}

	// 7. Delta Calculation and Task Creation
	slog.Info("computing sync delta", "sync_job_id", syncJobID)
	slog.Info("sync delta input", "sync_job_id", syncJobID, "source_files", len(sourceMap), "target_files", len(targetMap), "previous_source_files", len(prevSource), "previous_target_files", len(prevTarget), "first_pass", len(prevStates) == 0)

	// Directory removal is deliberately not a task. A number of providers treat
	// DeleteFile on a collection as a recursive delete, so it must wait until
	// every file operation in this pass has reached a terminal state.
	var directoryCleanupCandidates []directoryCleanupCandidate

	renameTasks, tasks := calculateFileDelta(
		syncJobID, job.Direction, job.ConflictStrategy, job.DeletePropagation,
		sourceMap, targetMap, prevSource, prevTarget,
		contentRewriters{source: job.SourceProvider, target: job.TargetProvider},
	)

	directoryTasks, directoryCleanup := calculateDirectoryDelta(
		job.Direction, job.DeletePropagation,
		sourceDirMap, srcRelTargetDirMap, prevSourceDirs, prevTargetDirs,
	)
	tasks = append(tasks, directoryTasks...)
	for _, skip := range matched.skips {
		tasks = append(tasks, taskToCreate{
			filePath:     skip.relPath,
			resourceType: "files",
			action:       actionSkipName,
			side:         skip.side,
			skipReason:   skip.reason,
		})
	}
	directoryCleanupCandidates = append(directoryCleanupCandidates, directoryCleanup...)

	totalCreatedTasks := len(renameTasks) + len(tasks)
	slog.Info("sync tasks calculated", "sync_job_id", syncJobID, "task_count", totalCreatedTasks)

	if totalCreatedTasks == 0 {
		// Empty-only cleanup is also safe for an otherwise empty pass because its
		// live listing is the final authority before any provider delete.
		applyDirectoryCleanupResults(
			cleanupEmptyDirectories(ctx, names, sourceClient, targetClient, directoryCleanupCandidates),
			sourceDirMap, srcRelTargetDirMap, sourceDirETags, srcRelTargetDirETags,
		)
		// The baseline and lifecycle result must commit together. Otherwise a
		// successful empty pass can lose deletion/conflict history.
		upserts, deletes := syncStateChanges(job.ID, sourceMap, targetMap, prevSource, prevTarget, sourceDirETags, srcRelTargetDirETags, sourceDirMap, srcRelTargetDirMap, prevSourceDirs, prevTargetDirs, nil)
		names.storeTargetPaths(upserts)
		finalized, err := e.Finalize(Finalization{JobID: job.ID, Generation: generation, Status: "SUCCESS", StateUpserts: upserts, StateDeletes: deletes, Empty: true})
		if err != nil {
			slog.Error("failed to finalize empty sync pass", "sync_job_id", syncJobID, "error", err)
			e.failSync(syncJobID, generation, "Failed to persist sync state")
			return
		}
		if !finalized {
			slog.Warn("empty sync pass status changed before finalization", "sync_job_id", syncJobID)
			return
		}
		return
	}

	// Insert tasks into database — use bulk insert to reduce DB round-trips from
	// N (one per task) to ceil(N/500) (one batch statement per 500 rows).
	allTasksToEnqueue := make([]taskToCreate, 0, len(renameTasks)+len(tasks))
	allTasksToEnqueue = append(allTasksToEnqueue, renameTasks...)
	allTasksToEnqueue = append(allTasksToEnqueue, tasks...)
	dbTasks := make([]*db.Task, 0, len(allTasksToEnqueue))
	var totalBytes int64
	for _, tc := range allTasksToEnqueue {
		totalBytes += tc.fileSize
		meta := map[string]interface{}{
			"action": tc.action,
		}
		if tc.side != "" {
			meta["side"] = tc.side
		}
		metaJSON, _ := json.Marshal(meta)
		if tc.id == "" {
			tc.id = uuid.NewString()
		}

		status, resolvedTargetPath := "PENDING", names.targetAbs(tc.filePath)
		if tc.skipReason != "" {
			status, resolvedTargetPath = "SKIPPED", ""
		}

		dbTasks = append(dbTasks, &db.Task{
			ID:                 tc.id,
			SyncJobID:          job.ID,
			PrerequisiteTaskID: tc.prerequisiteTaskID,
			PassGeneration:     generation,
			FilePath:           tc.filePath,
			FileSize:           tc.fileSize,
			SourceHash:         sql.NullString{String: tc.sourceHash, Valid: tc.sourceHash != ""},
			Status:             status,
			ErrorMessage:       sql.NullString{String: tc.skipReason, Valid: tc.skipReason != ""},
			ResolvedTargetPath: resolvedTargetPath,
			ResourceType:       tc.resourceType,
			Metadata:           metaJSON,
		})
	}
	if err := e.syncs.BulkCreateSyncTasks(ctx, dbTasks); err != nil {
		e.failSync(syncJobID, generation, fmt.Sprintf("Failed to create tasks in DB: %v", err))
		return
	}
	// Update totals
	updated, err := e.syncs.UpdateSyncJobTotals(job.ID, generation, totalCreatedTasks, totalBytes)
	if err != nil {
		slog.Error("failed to update sync totals", "sync_job_id", syncJobID, "error", err)
		return
	}
	if !updated {
		slog.Warn("sync pass superseded before totals update", "sync_job_id", syncJobID)
		return
	}

	// Transition to RUNNING
	running, err := e.syncs.TransitionSyncJobToRunning(job.ID, generation)
	if err != nil {
		slog.Error("failed to set sync job running", "sync_job_id", syncJobID, "error", err)
		return
	}
	if !running {
		slog.Warn("sync job status changed during indexing", "sync_job_id", syncJobID)
		return
	}
	// Keep the cross-instance lock while workers drain. Releasing it here would
	// let a resume start a successor while this coordinator still owns live
	// transfers.
	// Wake idle worker threads only after the queue predicate permits them to
	// claim this pass's tasks, avoiding a fallback-poll delay after indexing.
	if e.tasks != nil {
		if err := e.tasks.NotifyTaskAvailable(ctx); err != nil {
			slog.Warn("pg_notify task_available failed (non-fatal)", "sync_job_id", syncJobID, "error", err)
		}
	}

	// 8. Poll database until all tasks finish (or context is cancelled)
	// Poll every 1s: tight enough to react quickly when the last task finishes
	// without adding noticeable DB load (only runs while the job is RUNNING).
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

SyncTaskPoll:
	for {
		select {
		case <-ctx.Done():
			// Context was cancelled (server shutdown or explicit cancel from delete/pause).
			// Do not mark as FAILED — leave status to the caller (delete removes the row;
			// pause has already set the status via handlePauseSync).
			// Pause leaves RUNNING task rows in place until their worker reaches a
			// terminal state. Give cancellation a bounded grace period so a crashed
			// worker or unresponsive provider cannot indefinitely hold the pass lock
			// or prevent API shutdown.
			drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(serverCtx), 30*time.Second)
			if err := e.drainGenerationTasks(drainCtx, job.ID, generation); err != nil {
				slog.Warn("timed out draining cancelled sync pass", "sync_job_id", syncJobID, "error", err)
			}
			drainCancel()
			slog.Info("sync pass interrupted", "sync_job_id", syncJobID)
			return
		case <-ticker.C:
			openCount, err := e.tasks.CountOpenSyncTasks(ctx, job.ID, generation)
			if err != nil {
				slog.Warn("failed to query sync task progress", "sync_job_id", syncJobID, "error", err)
				continue
			}

			if openCount == 0 {
				break SyncTaskPoll
			}
		}
	}

	slog.Info("sync tasks finished; checking verification", "sync_job_id", syncJobID)

	unverifiedCount, err := e.tasks.CountUnverifiedSyncTasks(ctx, job.ID, generation)
	if err != nil {
		e.failSync(syncJobID, generation, "Failed to determine checksum verification requirements")
		return
	}
	if unverifiedCount > 0 {
		slog.Info("transitioning sync job to verification", "sync_job_id", syncJobID, "unverified_tasks", unverifiedCount)
		verifying, err := e.syncs.TransitionSyncJobToVerifying(job.ID, generation)
		if err != nil {
			slog.Error("failed to set sync job verifying", "sync_job_id", syncJobID, "error", err)
			return
		}
		if !verifying {
			slog.Warn("sync job status changed before verification", "sync_job_id", syncJobID)
			return
		}

		verifyTicker := time.NewTicker(1 * time.Second)
		defer verifyTicker.Stop()

		for verifying := true; verifying; {
			select {
			case <-ctx.Done():
				_, _ = e.syncs.AbortSyncJobVerification(job.ID, generation)
				verifying = false
			case <-verifyTicker.C:
				if currentStatus, currentGeneration, err := e.syncs.GetSyncJobStatusAndGeneration(ctx, job.ID); err == nil {
					if currentStatus != "VERIFYING" || currentGeneration != generation {
						verifying = false
						continue
					}
					if remaining, err := e.tasks.CountUnverifiedSyncTasks(ctx, job.ID, generation); err == nil && remaining == 0 {
						slog.Info("sync verification completed", "sync_job_id", syncJobID)
						verifying = false
					}
				}
			}
		}
	}

	// A task worker may have stopped this pass while the engine was polling or
	// verifying (for example after an authentication failure). Do not derive
	// outcomes or update sync state for an interrupted pass.
	currentJob, err := e.syncs.GetSyncJob(job.ID)
	if err != nil {
		slog.Error("failed to read final sync job status", "sync_job_id", syncJobID, "error", err)
		return
	}
	if currentJob.RunGeneration != generation || (currentJob.Status != "RUNNING" && currentJob.Status != "VERIFYING") {
		slog.Warn("stopping sync completion after status change", "sync_job_id", syncJobID, "status", currentJob.Status)
		return
	}

	slog.Info("writing sync outcomes", "sync_job_id", syncJobID)

	// 9. The baseline must only advance from a complete task snapshot.
	stats, err := e.readFinalTaskOutcomes(ctx, job.ID, generation)
	if err != nil {
		e.failSync(syncJobID, generation, "Failed to read final task outcomes")
		return
	}
	total, completed, skipped, failed := stats.total, stats.completed, stats.skipped, stats.failed
	changedCount, deletedCount := stats.changed, stats.deleted

	// Determine final outcome status
	finalRunStatus := "SUCCESS"
	var finalErr *string
	if failed > 0 {
		if failed == total {
			finalRunStatus = "FAILED"
			msg := "All file transfer tasks failed"
			finalErr = &msg
		} else {
			finalRunStatus = "PARTIAL"
			msg := fmt.Sprintf("%d of %d tasks failed", failed, total)
			finalErr = &msg
		}
	}

	// Reconcile the pre-transfer scans with every verified destination before
	// making them durable. Failed and unreconciled paths remain protected so a
	// later pass can retry from their prior baseline.
	reconcileSuccessfulOperations(ctx, names, sourceClient, targetClient,
		sourceMap, targetMap, sourceDirMap, srcRelTargetDirMap,
		sourceDirETags, srcRelTargetDirETags, stats.completedOperations, stats.protectedPaths)
	// A protected path deliberately retains its old file baseline. Do not retain
	// a newer directory ETag around it: that ETag would make the next pass copy
	// the incomplete old subtree instead of discovering the unresolved change.
	invalidateProtectedPathDirectoryETags(sourceDirETags, srcRelTargetDirETags, stats.protectedPaths)
	// All file tasks, including target-to-source downloads, have now completed
	// and verification has finished. This also applies to PARTIAL passes: the
	// live listing remains the authority, so failed work retains any surviving
	// descendant and blocks cleanup. Remove only empty deleted-source dirs.
	applyDirectoryCleanupResults(
		cleanupEmptyDirectories(ctx, names, sourceClient, targetClient, directoryCleanupCandidates),
		sourceDirMap, srcRelTargetDirMap, sourceDirETags, srcRelTargetDirETags,
	)

	// Persist the durable post-operation baseline and return to IDLE in one transaction.
	// The predicate excludes FAILED/PAUSED_*, so a concurrent task-worker
	// failure is not overwritten.
	upserts, deletes := syncStateChanges(job.ID, sourceMap, targetMap, prevSource, prevTarget, sourceDirETags, srcRelTargetDirETags, sourceDirMap, srcRelTargetDirMap, prevSourceDirs, prevTargetDirs, stats.protectedPaths)
	names.storeTargetPaths(upserts)
	finalized, err := e.Finalize(Finalization{JobID: job.ID, Generation: generation, Status: finalRunStatus, Error: finalErr, Total: total, Processed: completed + skipped, Changed: changedCount, Deleted: deletedCount, Failed: failed, StateUpserts: upserts, StateDeletes: deletes})
	if err != nil {
		slog.Error("failed to finalize sync pass", "sync_job_id", syncJobID, "outcome", finalRunStatus, "total", total, "processed", completed+skipped, "changed", changedCount, "deleted", deletedCount, "failed", failed, "error", err)
		e.failSync(syncJobID, generation, "Failed to persist sync state")
		return
	}
	if !finalized {
		slog.Warn("sync job status changed before finalization", "sync_job_id", syncJobID)
		return
	}

	auditAction := db.AuditSyncCompleted
	if finalRunStatus == "FAILED" {
		auditAction = db.AuditSyncFailed
	}
	e.audit(db.AuditEntry{
		UserID: sql.NullString{String: job.UserID, Valid: job.UserID != ""},
		Action: auditAction,
		Target: job.ID,
	})

	slog.Info("sync pass completed", "sync_job_id", syncJobID, "status", finalRunStatus, "processed", completed+skipped, "changed", changedCount, "deleted", deletedCount, "failed", failed)
}

// drainRemainingTasks waits for any RUNNING tasks from a previous pass to reach
// a terminal state before their rows are deleted. It deliberately has no
// independent success deadline: a worker still in provider I/O owns the task
// and may mutate the target, so starting a successor pass would allow two
// passes to write, rename, or delete the same path concurrently. The caller's
// indexing context supplies the bounded failure path. On its deadline the pass
// fails without changing the old RUNNING task; its worker retains ownership and
// must reach a terminal state before a later pass can begin.
func (e *Engine) drainRemainingTasks(ctx context.Context, jobID string) error {
	return waitForNoRunningTasks(ctx, 3*time.Second, func() (int, error) {
		running, err := e.tasks.HasRunningSyncTasks(ctx, jobID)
		if err != nil {
			return 0, fmt.Errorf("check running tasks for sync job %s: %w", jobID, err)
		}
		if running {
			return 1, nil
		}
		return 0, nil
	})
}

func (e *Engine) drainGenerationTasks(ctx context.Context, jobID string, generation int) error {
	return waitForNoRunningTasks(ctx, 3*time.Second, func() (int, error) {
		running, err := e.tasks.HasRunningSyncPassTasks(ctx, jobID, generation)
		if err != nil {
			return 0, fmt.Errorf("check running tasks for sync job %s generation %d: %w", jobID, generation, err)
		}
		if running {
			return 1, nil
		}
		return 0, nil
	})
}

// waitForNoRunningTasks checks immediately, then polls until task ownership
// ends or the caller's context expires. Keeping the polling mechanics separate
// makes the safety behavior testable without a database.
func waitForNoRunningTasks(ctx context.Context, interval time.Duration, countRunning func() (int, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	count, err := countRunning()
	if err != nil {
		return err
	}
	if count == 0 {
		return nil
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			count, err := countRunning()
			if err != nil {
				return err
			}
			if count == 0 {
				return nil
			}
		}
	}
}

func (e *Engine) failSync(id string, generation int, errMsg string) {
	errMsg = sanitize.SanitizeError(errMsg)
	slog.Error("sync pass failed", "sync_job_id", id, "error", errMsg)
	failed, err := e.syncs.FailSyncJobPass(id, generation, errMsg)
	if err != nil {
		slog.Error("failed to record failed sync pass", "sync_job_id", id, "error", err)
		return
	}
	if !failed {
		slog.Warn("sync job status changed before failure recording", "sync_job_id", id)
		return
	}
	if ownerID, err := e.syncs.GetSyncJobOwnerID(id); err == nil {
		e.audit(db.AuditEntry{
			UserID: sql.NullString{String: ownerID, Valid: ownerID != ""},
			Action: db.AuditSyncFailed,
			Target: id,
		})
	}
}

// Delta calculation, state update, and listing helpers (updateSyncStates, listFiles,
// isFileModified, isFileMatchingTarget) are located in delta.go.

// audit records an audit entry; it is a no-op for an engine built without a
// database (tests).
func (e *Engine) audit(entry db.AuditEntry) {
	if e.auditLog == nil {
		return
	}
	e.auditLog.WriteAuditLog(entry)
}
