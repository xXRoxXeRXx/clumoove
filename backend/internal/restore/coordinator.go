// Package restore owns durable restore preview work. File reconstruction is
// deliberately separate so preview workers never mutate a target provider.
package restore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"sort"
	"strings"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/claim"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/observability"
	"backend/internal/providerconn"
	"backend/internal/storage"
	"backend/internal/targetpath"
	"backend/internal/throttle"
	"backend/internal/transfer"
)

type previewTreeReader interface {
	FileExists(ctx context.Context, resourceType, path string) (bool, int64, error)
	GetDirectoryListing(ctx context.Context, resourceType, path string) ([]storage.CloudResource, error)
}

type directoryRestorer interface {
	FileExists(ctx context.Context, resourceType, path string) (bool, int64, error)
	InspectResource(ctx context.Context, resourceType, path string) (storage.CloudResource, error)
	DeleteFile(ctx context.Context, resourceType, path string) error
	CreateParentDirectories(ctx context.Context, resourceType, path string) error
	CreateDirectory(ctx context.Context, resourceType, path string) error
}

// RepositorySource is the read-only storage contract required from a backup repository during restore.
type RepositorySource interface {
	Close() error
	Connect(ctx context.Context) (bool, error)
	StreamDownload(ctx context.Context, resourceType, path string) (io.ReadCloser, error)
}

// PreviewTargetClient is the read-only target contract required by restore previews.
type PreviewTargetClient interface {
	Close() error
	Connect(ctx context.Context) (bool, error)
	previewTreeReader
}

// RestoreTarget is the destination storage contract required to apply restore items.
type RestoreTarget interface {
	Close() error
	Connect(ctx context.Context) (bool, error)
	previewTreeReader
	directoryRestorer
	transfer.Promoter
	transfer.Target
	SupportsAtomicRename() bool
	VerificationMode() storage.VerificationMode
	GetFileHash(ctx context.Context, resourceType, path string) (string, error)
}

// PreviewTargetFactoryFunc constructs the read-only target client for restore previews.
type PreviewTargetFactoryFunc func(ctx context.Context, provider, endpoint, username, password string, opts ...storage.ProviderOption) (PreviewTargetClient, error)

// RepositorySourceFactoryFunc constructs the backup repository reader for restores.
type RepositorySourceFactoryFunc func(ctx context.Context, provider, endpoint, username, password string, opts ...storage.ProviderOption) (RepositorySource, error)

// RestoreTargetFactoryFunc constructs the target client for restore execution.
type RestoreTargetFactoryFunc func(ctx context.Context, provider, endpoint, username, password string, opts ...storage.ProviderOption) (RestoreTarget, error)

// Store is the narrow restore persistence seam required by Coordinator.
type Store interface {
	db.BackupRepositoryCredentials
	ClaimNextQueuedRestoreRunForWorkerContext(ctx context.Context, workerID string) (*db.RestoreJob, *db.RestoreRun, error)
	PlanRestoreRunContext(ctx context.Context, job *db.RestoreJob, run *db.RestoreRun, targets []db.RestoreTargetPath) (bool, error)
	FailRestoreRunPlanningContext(ctx context.Context, run *db.RestoreRun, errorCode string) (bool, error)
	RecoverStaleRestorePlanningContext(ctx context.Context) error
	ClaimNextRestorePreviewForWorkerContext(ctx context.Context, workerID string) (*db.RestorePreview, error)
	RenewRestorePreviewLeaseContext(ctx context.Context, previewID string, generation int, workerID string) (bool, error)
	CompleteRestorePreviewWithStatsFencedContext(ctx context.Context, previewID string, generation int, workerID string, stats db.RestorePreviewStats) (bool, error)
	FailRestorePreviewFencedContext(ctx context.Context, previewID string, generation int, workerID, errorCode string) error
	ExpireRestorePreviewsContext(ctx context.Context) error
	ListRestorePreviewItemsContext(ctx context.Context, preview *db.RestorePreview) ([]db.RestorePreviewItem, error)
	FinalizeCompletedRestoreRunsContext(ctx context.Context) (int, error)
	FinalizeCancellingRestoreRunsContext(ctx context.Context) (int, error)

	ClaimNextRestoreItemForWorkerContext(ctx context.Context, workerID string) (*db.RestoreItem, error)
	HeartbeatRestoreItemContext(ctx context.Context, lease db.Lease, runID, workerID string) (db.RestoreClaimState, error)
	CancelRestoreItemContext(ctx context.Context, lease db.Lease, runID string) error
	RecoverStaleRestoreItemsContext(ctx context.Context) (int64, error)
	SkipBlockedRestoreItemsContext(ctx context.Context) (int64, error)
	ListRestoreItemBlocksContext(ctx context.Context, itemID, runID string) ([]db.RestoreItemBlock, error)
	GetRestoreRunDataKeysContext(ctx context.Context, runID string) (db.RestoreDataKeys, error)
	SetRestoreItemTargetPathContext(ctx context.Context, lease db.Lease, runID, targetPath string) error
	SetRestoreDirectoryTargetPathContext(ctx context.Context, lease db.Lease, runID, snapshotPath, targetPath string) error
	ReserveRestoreTargetPathContext(ctx context.Context, lease db.Lease, runID, targetPath, pathKey string) (bool, error)
	CompleteRestoreItemContext(ctx context.Context, lease db.Lease, runID string, sizeBytes int64, verificationKind string) (bool, error)
	CompleteRestoreDirectoryContext(ctx context.Context, lease db.Lease, runID string) error
	WarnRestoreItemContext(ctx context.Context, lease db.Lease, runID, errorCode string) error
	RetryRestoreItemContext(ctx context.Context, lease db.Lease, runID, errorCode string) (bool, error)
	PauseRestoreRunForRateLimitContext(ctx context.Context, lease db.Lease, runID string, resumeAfter time.Time) (bool, error)
	ResumeDueRateLimitedRestoreRunsContext(ctx context.Context, now time.Time) (int, error)
	FailRestoreItemContext(ctx context.Context, lease db.Lease, runID, errorCode string) error
	FailRestoreRunContext(ctx context.Context, lease db.Lease, runID, errorCode string) error
	SkipRestoreItemContext(ctx context.Context, lease db.Lease, runID, errorCode string) error

	GetRestoreRunTargetConnectionContext(ctx context.Context, runID string) (*db.RestoreRunTargetConnection, error)
	GetRestoreRunCredentialSnapshotContext(ctx context.Context, runID string) (accessEncrypted string, refreshEncrypted sql.NullString, expiresAt sql.NullTime, err error)
	RestoreRunTokenSink(runID string) db.OAuthTokenSink
	UpdateRestoreRunMegaSessionContext(ctx context.Context, runID, sessionIDEncrypted, masterKeyEncrypted string) error
}

// AuditStore is the narrow audit-log seam required by Coordinator.
type AuditStore interface {
	WriteAuditLog(e db.AuditEntry)
}

type Coordinator struct {
	store                   Store
	auditLog                AuditStore
	rotations               db.OAuthRotationStore
	encryptionKey           string
	packReaders             *PackReaderLimiter
	workerID                string
	previewTargetFactory    PreviewTargetFactoryFunc
	repositorySourceFactory RepositorySourceFactoryFunc
	restoreTargetFactory    RestoreTargetFactoryFunc
	oauthLocker             oauth.TokenLocker
	oauthCredentials        *oauth.CredentialSource
	oauthRefresher          *oauth.Refresher
	itemClaimRenewal        time.Duration
	itemLease               time.Duration
}

// codeKeyUnavailable reports a restore without the keys of its encrypted
// backup. It says nothing about the state of the backup.
const codeKeyUnavailable = "RESTORE_KEY_UNAVAILABLE"

var ErrRestoreTypeConflict = errors.New("restore target type conflict")

// Config is the explicit worker-side configuration of a Coordinator.
type Config struct {
	EncryptionKey string
	// WorkerID binds claims and heartbeats to the process liveness identity. A
	// blank value selects "restore-worker" for narrow unit tests.
	WorkerID string
	// OAuthLocker is the distributed OAuth refresh lock backend. It is required.
	OAuthLocker oauth.TokenLocker
	// OAuthCredentials supplies OAuth client IDs, secrets, and token refresh
	// HTTP calls for OAuth-backed storage providers.
	OAuthCredentials *oauth.CredentialSource
	// Store is the required restore persistence seam.
	Store Store
	// AuditLog optionally records restore lifecycle audit events.
	AuditLog AuditStore
	// Rotations optionally supplies OAuth rotation history persistence.
	Rotations db.OAuthRotationStore
	// PackReaders optionally bounds concurrent full-pack memory buffers.
	PackReaders *PackReaderLimiter
	// PreviewTargetFactory optionally overrides preview target creation.
	PreviewTargetFactory PreviewTargetFactoryFunc
	// RepositorySourceFactory optionally overrides backup repository reader creation.
	RepositorySourceFactory RepositorySourceFactoryFunc
	// RestoreTargetFactory optionally overrides restore destination creation.
	RestoreTargetFactory RestoreTargetFactoryFunc
}

func NewCoordinator(cfg Config) (*Coordinator, error) {
	if cfg.Store == nil {
		return nil, errors.New("restore store is required")
	}
	if cfg.EncryptionKey == "" {
		return nil, errors.New("restore encryption key is required")
	}
	if cfg.OAuthLocker == nil {
		return nil, errors.New("restore coordinator: OAuth locker is required")
	}
	workerID := cfg.WorkerID
	if strings.TrimSpace(workerID) == "" {
		workerID = "restore-worker"
	}
	return &Coordinator{
		store:                   cfg.Store,
		auditLog:                cfg.AuditLog,
		rotations:               cfg.Rotations,
		encryptionKey:           cfg.EncryptionKey,
		packReaders:             cfg.PackReaders,
		workerID:                workerID,
		previewTargetFactory:    cfg.PreviewTargetFactory,
		repositorySourceFactory: cfg.RepositorySourceFactory,
		restoreTargetFactory:    cfg.RestoreTargetFactory,
		oauthLocker:             cfg.OAuthLocker,
		oauthCredentials:        cfg.OAuthCredentials,
		itemClaimRenewal:        itemClaimRenewal,
		itemLease:               restoreLease,
		oauthRefresher: oauth.NewRefresher(oauth.RefresherConfig{
			Credentials:   cfg.OAuthCredentials,
			Rotations:     cfg.Rotations,
			Locker:        cfg.OAuthLocker,
			EncryptionKey: cfg.EncryptionKey,
		}),
	}, nil
}

// audit records a preview lifecycle event; it is a no-op for a coordinator
// built without an audit store.
func (c *Coordinator) audit(preview *db.RestorePreview, action db.AuditAction) {
	if c.auditLog == nil {
		return
	}
	c.auditLog.WriteAuditLog(db.AuditEntry{UserID: sql.NullString{String: preview.UserID, Valid: true}, Action: action, Target: preview.ID})
}

// PollOnce claims a single preview. The durable status transition is the
// worker fence; a crash leaves RUNNING work for the upcoming lease recovery.
func (c *Coordinator) PollOnce(ctx context.Context) (bool, error) {
	if recovered, err := c.store.RecoverStaleRestoreItemsContext(ctx); err != nil {
		return false, fmt.Errorf("recover stale restore items: %w", err)
	} else if recovered > 0 {
		return true, nil
	}
	if _, err := c.store.ResumeDueRateLimitedRestoreRunsContext(ctx, time.Now()); err != nil {
		return false, fmt.Errorf("resume due rate-limited restore runs: %w", err)
	}
	if err := c.store.ExpireRestorePreviewsContext(ctx); err != nil {
		return false, fmt.Errorf("expire restore previews: %w", err)
	}
	if err := c.store.RecoverStaleRestorePlanningContext(ctx); err != nil {
		return false, fmt.Errorf("recover stale restore planning: %w", err)
	}
	preview, err := c.store.ClaimNextRestorePreviewForWorkerContext(ctx, c.workerID)
	if err != nil {
		return false, err
	}
	if preview != nil {
		held := c.holdPreviewClaim(ctx, preview)
		defer held.Release()
		stats, err := c.previewTarget(held.Context(), preview)
		if lost := held.Settle(); lost != nil {
			// The preview runs again when its lease has expired.
			slog.Default().Warn("restore_preview_claim_lost", slog.String("restore_preview_id", preview.ID), observability.Error(lost))
			return true, nil
		}
		if err != nil {
			if failErr := c.store.FailRestorePreviewFencedContext(context.Background(), preview.ID, preview.CoordinatorGeneration, c.workerID, "RESTORE_PREVIEW_FAILED"); failErr != nil {
				return true, fmt.Errorf("count restore preview: %w; persist failure: %v", err, failErr)
			}
			c.audit(preview, db.AuditRestorePreviewFailed)
			return true, nil
		}
		if _, err := c.store.CompleteRestorePreviewWithStatsFencedContext(ctx, preview.ID, preview.CoordinatorGeneration, c.workerID, stats); err != nil {
			return true, fmt.Errorf("complete restore preview: %w", err)
		}
		c.audit(preview, db.AuditRestorePreviewReady)
		return true, nil
	}

	job, run, err := c.store.ClaimNextQueuedRestoreRunForWorkerContext(ctx, c.workerID)
	if err != nil {
		return false, err
	}
	if run != nil {
		if err := c.planRun(ctx, job, run); err != nil {
			if ctx.Err() != nil {
				// A shutdown is no reason to fail. The run is planned again when its lease has expired.
				return true, ctx.Err()
			}
			errorCode := "RESTORE_PLANNING_FAILED"
			if errors.Is(err, db.ErrRestoreDataKeysMissing) {
				errorCode = codeKeyUnavailable
			}
			if _, failErr := c.store.FailRestoreRunPlanningContext(context.Background(), run, errorCode); failErr != nil {
				return true, fmt.Errorf("plan restore run: %w; persist failure: %v", err, failErr)
			}
			return true, nil
		}
		return true, nil
	}
	if skipped, err := c.store.SkipBlockedRestoreItemsContext(ctx); err != nil {
		return false, err
	} else if skipped > 0 {
		return true, nil
	}
	item, err := c.store.ClaimNextRestoreItemForWorkerContext(ctx, c.workerID)
	if err != nil {
		return false, err
	}
	if item == nil {
		finalized, err := c.store.FinalizeCompletedRestoreRunsContext(ctx)
		if err != nil {
			return false, err
		}
		cancelled, err := c.store.FinalizeCancellingRestoreRunsContext(ctx)
		return finalized > 0 || cancelled > 0, err
	}
	if err := c.restoreItem(ctx, item); err != nil {
		failureCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if errors.Is(err, claim.ErrLost) {
			slog.Default().Warn("restore_item_claim_lost", slog.String("restore_item_id", item.ID))
			return true, nil
		}
		if errors.Is(err, errRestoreCancelled) {
			if err := c.store.CancelRestoreItemContext(failureCtx, item.Lease(), item.RestoreRunID); err != nil {
				return true, fmt.Errorf("cancel restore item: %w", err)
			}
			return true, nil
		}
		logItemFailure(ctx, item, err)
		if errors.Is(err, storage.ErrIMAPRateLimit) {
			resumeAfter := time.Now().UTC().Add(storage.IMAPRateLimitDelay(err))
			if _, pauseErr := c.store.PauseRestoreRunForRateLimitContext(failureCtx, item.Lease(), item.RestoreRunID, resumeAfter); pauseErr != nil {
				return true, fmt.Errorf("pause restore run for rate limit: %w", pauseErr)
			}
			slog.InfoContext(ctx, "restore_run_waiting_rate_limit", slog.String("restore_run_id", item.RestoreRunID), slog.Time("resume_after", resumeAfter))
			return true, nil
		}
		if errors.Is(err, storage.ErrIMAPMailboxFull) {
			_ = c.store.FailRestoreRunContext(failureCtx, item.Lease(), item.RestoreRunID, "IMAP_MAILBOX_FULL")
			return true, nil
		}
		if errors.Is(err, storage.ErrIMAPAuth) {
			_ = c.store.FailRestoreRunContext(failureCtx, item.Lease(), item.RestoreRunID, "IMAP_AUTH_FAILED")
			return true, nil
		}
		errorCode := "RESTORE_TRANSFER_FAILED"
		if errors.Is(err, storage.ErrIMAPMessageRejected) {
			errorCode = "IMAP_MESSAGE_REJECTED"
		}
		if errors.Is(err, ErrRestoreTypeConflict) {
			errorCode = "RESTORE_TYPE_CONFLICT"
		}
		if errors.Is(err, backuprepo.ErrUnsupportedFormat) {
			errorCode = backuprepo.CodeUnsupportedFormat
		}
		if backuprepo.IsKeyError(err) {
			errorCode = codeKeyUnavailable
		}
		if isPermanentRestoreError(err) {
			_ = c.store.FailRestoreItemContext(failureCtx, item.Lease(), item.RestoreRunID, errorCode)
		} else {
			_, _ = c.store.RetryRestoreItemContext(failureCtx, item.Lease(), item.RestoreRunID, errorCode)
		}
	}
	return true, nil
}

// planRun fixes the target names of all items before a worker can claim one, so
// that the number of threads does not decide which item keeps a shared name.
func (c *Coordinator) planRun(ctx context.Context, job *db.RestoreJob, run *db.RestoreRun) error {
	items, err := c.store.ListRestorePreviewItemsContext(ctx, &db.RestorePreview{
		BackupJobID: job.BackupJobID.String, BackupSnapshotID: job.BackupSnapshotID.String, SelectedPaths: job.SelectedPaths,
	})
	if err != nil {
		return fmt.Errorf("list restore items: %w", err)
	}
	// The answer comes from the preview. The run can only become more careful.
	if restoreResourceType(job.ResourceType) == db.MailBackupResourceType {
		run.TargetCaseSensitive = true
		targets, err := planMailRestoreTargets(job.TargetRoot, job.MailFolderMapping, items)
		if err != nil {
			return fmt.Errorf("plan mail restore target paths: %w", err)
		}
		_, err = c.store.PlanRestoreRunContext(ctx, job, run, targets)
		return err
	}
	if run.TargetCaseSensitive {
		run.TargetCaseSensitive = c.confirmKeepsCase(ctx, job, run)
		if err := ctx.Err(); err != nil {
			return err // The check was interrupted, so its answer means nothing.
		}
	}
	paths, err := planPaths(ctx, job.TargetProvider, job.TargetRoot, job.ConflictStrategy, run.TargetCaseSensitive, items)
	if err != nil {
		return fmt.Errorf("plan restore target paths: %w", err)
	}
	_, err = c.store.PlanRestoreRunContext(ctx, job, run, paths.targets(items))
	return err
}

// logItemFailure records why an item failed, because the item itself only keeps an
// error code. The error text can contain paths, which the redaction does not remove
// completely, so it appears only at debug level.
func logItemFailure(ctx context.Context, item *db.RestoreItem, err error) {
	itemID := slog.String("restore_item_id", item.ID)
	slog.WarnContext(ctx, "restore_item_failed", itemID, slog.String("error_kind", observability.ErrorKind(err)))
	slog.DebugContext(ctx, "restore_item_failed", itemID, observability.ErrorAttr(err, true))
	var rollback *transfer.RollbackError
	if errors.As(err, &rollback) {
		// The preserved file is next to the target. This suffix finds it.
		suffix := strings.TrimPrefix(rollback.PreservedPath, item.TargetPath)
		slog.ErrorContext(ctx, "restore_original_not_put_back", itemID, slog.String("preserved_file_suffix", suffix))
		slog.DebugContext(ctx, "restore_original_not_put_back", itemID, slog.String("preserved_path", rollback.PreservedPath))
	}
}

// previewTarget enumerates the selected immutable source catalog and the
// target tree without mutating it. The output remains bounded: only aggregate
// counters plus the first 100 deterministic conflict examples are stored.
func (c *Coordinator) previewTarget(ctx context.Context, preview *db.RestorePreview) (db.RestorePreviewStats, error) {
	items, err := c.store.ListRestorePreviewItemsContext(ctx, preview)
	if err != nil {
		return db.RestorePreviewStats{}, err
	}
	return c.previewTargetWithItems(ctx, preview, items)
}

type conflictExample struct {
	Path    string `json:"path"`
	Outcome string `json:"outcome"`
}

func restoreResourceType(resourceType string) string {
	if resourceType == "" {
		return db.DefaultBackupResourceType
	}
	return resourceType
}

// previewTargetWithItems expects the items in the order of the run, as
// ListRestorePreviewItemsContext returns them.
func (c *Coordinator) previewTargetWithItems(ctx context.Context, preview *db.RestorePreview, items []db.RestorePreviewItem) (db.RestorePreviewStats, error) {
	resourceType := restoreResourceType(preview.ResourceType)
	if preview.TargetPasswordEncrypted.String == "" && preview.TargetProvider != "local" {
		return db.RestorePreviewStats{}, errors.New("restore preview target credential is unavailable")
	}
	providerCtx := storage.WithLocalUserScope(ctx, preview.UserID)
	target, err := c.newPreviewTarget(providerCtx, preview.TargetProvider, preview.TargetURL, preview.TargetUsername, preview.TargetPasswordEncrypted.String, encryptedMegaSession{
		id:        preview.TargetMegaSessionIDEncrypted.String,
		masterKey: preview.TargetMegaMasterKeyEncrypted.String,
	})
	if err != nil {
		return db.RestorePreviewStats{}, err
	}
	defer target.Close()
	if ok, err := target.Connect(ctx); err != nil || !ok {
		return db.RestorePreviewStats{}, errors.New("restore preview target connection failed")
	}
	if resourceType == db.MailBackupResourceType {
		return previewMailTarget(ctx, target, preview, items)
	}

	targetTree, err := enumeratePreviewTargetTree(ctx, target, resourceType, preview.TargetRoot)
	if err != nil {
		return db.RestorePreviewStats{}, err
	}
	caseSensitive, err := previewKeepsCase(ctx, target, resourceType, preview, items, targetTree)
	if err != nil {
		return db.RestorePreviewStats{}, err
	}
	paths, err := planPaths(ctx, preview.TargetProvider, preview.TargetRoot, preview.ConflictStrategy, caseSensitive, items)
	if err != nil {
		return db.RestorePreviewStats{}, err
	}
	paths.useTarget(targetTree)
	stats := db.RestorePreviewStats{TargetCaseSensitive: caseSensitive}
	examples := make([]conflictExample, 0)
	metadataSupported := storage.SupportsMetadata(target)
	for _, item := range items {
		if item.IsDir {
			stats.Directories++
		} else {
			stats.Files++
			stats.Bytes += item.SizeBytes
		}
		if unavailable(item) {
			stats.UnavailableItems++
			continue
		}
		resolved, err := paths.resolve(ctx, item)
		if err != nil {
			return db.RestorePreviewStats{}, err
		}
		if resolved.parentSkipped {
			// Only the directory gets an example, so that it does not fill the list.
			stats.ExpectedSkips++
			continue
		}
		if !metadataSupported && (item.SourceMTime.Valid || len(item.Metadata) > 0 && string(item.Metadata) != "null") {
			stats.MetadataWarnings++
		}
		outcome := ""
		if resolved.renamed {
			outcome = "RENAME"
		}
		switch occupant := resolved.occupant; {
		case occupant == nil:
			if resolved.skipped { // The target reserves the path.
				outcome = "SKIP"
			}
		case item.IsDir && occupant.IsDir:
			stats.MergeableDirectories++
		case item.IsDir != occupant.IsDir:
			stats.TypeConflicts++
			outcome = "TYPE_" + preview.ConflictStrategy
		default:
			stats.ExistingFiles++
			if preview.ConflictStrategy != "OVERWRITE" {
				outcome = preview.ConflictStrategy
			}
		}
		switch outcome {
		case "":
			continue
		case "SKIP", "TYPE_SKIP":
			stats.ExpectedSkips++
		case "RENAME", "TYPE_RENAME":
			stats.ExpectedRenames++
		}
		examples = append(examples, conflictExample{Path: strings.TrimPrefix(resolved.path, "/"), Outcome: outcome})
	}
	sort.SliceStable(examples, func(i, j int) bool { return examples[i].Path < examples[j].Path })
	examples = examples[:min(len(examples), 100)]
	encoded, err := json.Marshal(examples)
	if err != nil {
		return db.RestorePreviewStats{}, err
	}
	stats.ConflictExamples = encoded
	return stats, nil
}

func resolveWithinRoot(root, relative string) (string, error) {
	root = path.Clean(root)
	if root == "." || root == "" {
		root = "/"
	}
	if relative == "" {
		return root, nil
	}
	relative = strings.ReplaceAll(relative, "\\", "/")
	joined := path.Clean(path.Join(root, relative))
	if root == "/" {
		if !strings.HasPrefix(joined, "/") {
			return "", storage.ErrPathEscapesRoot
		}
		return joined, nil
	}
	if joined != root && !strings.HasPrefix(joined, root+"/") {
		return "", storage.ErrPathEscapesRoot
	}
	return joined, nil
}

// previewTargetPath returns the path the run plans for an item. A backslash is
// part of the name there, but the check for paths outside root is stricter.
func previewTargetPath(root, relative string) (string, error) {
	if _, err := resolveWithinRoot(root, relative); err != nil {
		return "", err
	}
	return path.Join("/", root, relative), nil
}

func enumeratePreviewTargetTree(ctx context.Context, target previewTreeReader, resourceType, root string) (map[string]storage.CloudResource, error) {
	resourceType = restoreResourceType(resourceType)
	result := make(map[string]storage.CloudResource)
	root = path.Clean(root)
	if root == "." {
		root = "/"
	}
	if root != "/" {
		exists, _, err := target.FileExists(ctx, resourceType, root)
		if err != nil {
			return nil, err
		}
		if !exists {
			return result, nil
		}
	}
	queue := []string{root}
	visited := make(map[string]struct{}, 16)
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if _, seen := visited[current]; seen {
			continue
		}
		visited[current] = struct{}{}
		entries, err := target.GetDirectoryListing(ctx, resourceType, current)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			clean := path.Clean(entry.Path)
			if !strings.HasPrefix(clean, "/") {
				clean = "/" + clean
			}
			result[clean] = entry
			if entry.IsDir {
				queue = append(queue, clean)
			}
		}
	}
	return result, nil
}

func (c *Coordinator) holdPreviewClaim(ctx context.Context, preview *db.RestorePreview) *claim.Claim {
	return claim.Hold(ctx, claim.Config{
		Lease:    restoreLease,
		Interval: previewClaimRenewal,
		Renew: func(ctx context.Context) (bool, error) {
			return c.store.RenewRestorePreviewLeaseContext(ctx, preview.ID, preview.CoordinatorGeneration, c.workerID)
		},
		OnError: func(err error) {
			slog.Default().Warn("restore_preview_renewal_failed", slog.String("restore_preview_id", preview.ID), observability.Error(err))
		},
	})
}

func isPermanentRestoreError(err error) bool {
	return errors.Is(err, ErrRepositoryCorrupt) ||
		errors.Is(err, ErrRestoreTypeConflict) ||
		errors.Is(err, backuprepo.ErrUnsupportedFormat) ||
		backuprepo.IsKeyError(err) ||
		errors.Is(err, storage.ErrAuth) ||
		errors.Is(err, storage.ErrPermanentTransfer) ||
		errors.Is(err, storage.ErrUnsupportedResourceType) ||
		errors.Is(err, storage.ErrPathEscapesRoot) ||
		errors.Is(err, storage.ErrUnsupportedOnPlatform)
}

// ensureFreshRestoreTargetOAuthToken refreshes only the active run's snapshot.
// A retry always receives a fresh preview, and terminalization clears this
// snapshot, so neither a profile nor a historical restore job retains a
// runnable direct credential.
func (c *Coordinator) ensureFreshRestoreTargetOAuthToken(ctx context.Context, userID, runID, provider, targetURL string, current oauth.StoredToken) (string, error) {
	if !oauth.UsesOAuth(provider, targetURL) {
		return current.Access, nil
	}
	fresh, err := c.refresher().EnsureFresh(ctx, oauth.TokenOwner{
		UserID:   userID,
		Provider: provider,
		Label:    "restore run " + runID + " target",
		Current:  current,
		Load: func(loadCtx context.Context) (oauth.StoredToken, error) {
			access, refresh, expiresAt, err := c.store.GetRestoreRunCredentialSnapshotContext(loadCtx, runID)
			return oauth.StoredToken{Access: access, Refresh: refresh, ExpiresAt: expiresAt}, err
		},
		Sink: func() db.OAuthTokenSink { return c.store.RestoreRunTokenSink(runID) },
	}, oauth.FreshOptions{})
	if err != nil {
		return "", fmt.Errorf("refresh restore OAuth token: %w", err)
	}
	return fresh.Stored.Access, nil
}

func (c *Coordinator) ensureFreshRepositoryOAuthToken(ctx context.Context, connection *db.BackupRepositoryConnection) (string, error) {
	fresh, err := c.refresher().EnsureFresh(ctx, oauth.TokenOwner{
		UserID:   connection.UserID,
		Provider: connection.Provider,
		Label:    "backup repository " + connection.BackupJobID,
		Current:  repositoryToken(connection),
		Load: func(loadCtx context.Context) (oauth.StoredToken, error) {
			latest, err := c.store.GetBackupRepositoryConnectionContext(loadCtx, connection.BackupJobID)
			if err != nil {
				return oauth.StoredToken{}, err
			}
			return repositoryToken(latest), nil
		},
		Sink: func() db.OAuthTokenSink { return c.store.BackupRepositoryTokenSink(connection.BackupJobID) },
	}, oauth.FreshOptions{})
	if err != nil {
		return "", fmt.Errorf("refresh backup repository OAuth token: %w", err)
	}
	return fresh.Stored.Access, nil
}

func repositoryToken(connection *db.BackupRepositoryConnection) oauth.StoredToken {
	return oauth.StoredToken{Access: connection.PasswordEncrypted, Refresh: connection.RefreshTokenEncrypted, ExpiresAt: connection.TokenExpiresAt}
}

// refresher returns the coordinator's shared OAuth refresher.
func (c *Coordinator) refresher() *oauth.Refresher {
	if c.oauthRefresher != nil {
		return c.oauthRefresher
	}
	return oauth.NewRefresher(oauth.RefresherConfig{
		Credentials:   c.oauthCredentials,
		Rotations:     c.rotations,
		Locker:        c.oauthLocker,
		EncryptionKey: c.encryptionKey,
	})
}

func (c *Coordinator) restoreItem(ctx context.Context, item *db.RestoreItem) error {
	held := c.holdItemClaim(ctx, item)
	defer held.Release()
	if err := c.transferItem(ctx, held, item); err != nil {
		return held.failure(err)
	}
	return nil
}

// transferItem restores one item under its claim. shutdown is the context of the
// worker; everything up to the promotion runs under the context of its claim instead.
func (c *Coordinator) transferItem(shutdown context.Context, held itemClaim, item *db.RestoreItem) error {
	ctx := held.Context()
	runTarget, err := c.store.GetRestoreRunTargetConnectionContext(ctx, item.RestoreRunID)
	if err != nil {
		return fmt.Errorf("load restore connections: %w", err)
	}
	targetPasswordEncrypted := runTarget.TargetPasswordEncrypted
	repository, err := c.store.GetBackupRepositoryConnectionContext(ctx, runTarget.BackupJobID)
	if err != nil {
		return err
	}
	format, err := backuprepo.FormatForVersion(repository.FormatVersion)
	if err != nil {
		return err
	}
	var dataKeys map[string]*backuprepo.DataKey
	if format.Encrypted() && !item.IsDir {
		if dataKeys, err = c.openDataKeys(ctx, item.RestoreRunID, repository.RepositoryID); err != nil {
			return err
		}
		defer destroyDataKeys(dataKeys)
	}
	repository.PasswordEncrypted, err = c.ensureFreshRepositoryOAuthToken(ctx, repository)
	if err != nil {
		return err
	}
	if targetPasswordEncrypted == "" && runTarget.TargetProvider != "local" {
		return errors.New("restore target credential snapshot is unavailable")
	}
	targetPasswordEncrypted, err = c.ensureFreshRestoreTargetOAuthToken(ctx, repository.UserID, item.RestoreRunID, runTarget.TargetProvider, runTarget.TargetURL, oauth.StoredToken{
		Access: targetPasswordEncrypted, Refresh: runTarget.TargetRefreshEncrypted, ExpiresAt: runTarget.TargetTokenExpiresAt,
	})
	if err != nil {
		return err
	}
	ctx = storage.WithLocalUserScope(ctx, repository.UserID)
	heldCtx := storage.WithLocalUserScope(held.Held(), repository.UserID)
	repositoryProvider, err := c.newRepositorySource(ctx, repository.Provider, repository.URL, repository.Username, repository.PasswordEncrypted, encryptedMegaSession{
		id:        repository.MegaSessionIDEncrypted.String,
		masterKey: repository.MegaMasterKeyEncrypted.String,
		errLabel:  "load repository mega session",
	}, c.repositorySessionTokenRefresher(repository))
	if err != nil {
		return err
	}
	defer repositoryProvider.Close()
	targetProvider, err := c.newRestoreTarget(ctx, runTarget.TargetProvider, runTarget.TargetURL, runTarget.TargetUsername, targetPasswordEncrypted, encryptedMegaSession{
		id:        runTarget.TargetMegaSessionEncrypted.String,
		masterKey: runTarget.TargetMegaMasterKeyEncrypted.String,
		errLabel:  "load restore target mega session",
	}, c.restoreTargetSessionTokenRefresher(repository.UserID, item.RestoreRunID, runTarget.TargetProvider, runTarget.TargetURL, runTarget.TargetRefreshEncrypted))
	if err != nil {
		return err
	}
	defer targetProvider.Close()
	if ok, err := repositoryProvider.Connect(ctx); err != nil || !ok {
		return errors.New("restore repository connection failed")
	}
	if megaProvider, ok := repositoryProvider.(*storage.MegaProvider); ok {
		session := megaProvider.Session()
		if session.ID != "" && len(session.MasterKey) > 0 {
			sessionIDEncrypted, encryptErr := crypto.EncryptWithDomain(session.ID, c.encryptionKey, crypto.DomainMegaSessionID)
			masterKeyEncrypted := ""
			if encryptErr == nil {
				masterKeyEncrypted, encryptErr = crypto.EncryptWithDomain(base64.StdEncoding.EncodeToString(session.MasterKey), c.encryptionKey, crypto.DomainMegaMasterKey)
			}
			for i := range session.MasterKey {
				session.MasterKey[i] = 0
			}
			crypto.ZeroString(&session.ID)
			if encryptErr != nil {
				return fmt.Errorf("encrypt backup repository mega session: %w", encryptErr)
			}
			if err := c.store.UpdateBackupRepositoryMegaSessionContext(ctx, repository.BackupJobID, sessionIDEncrypted, masterKeyEncrypted); err != nil {
				return fmt.Errorf("persist backup repository mega session: %w", err)
			}
		}
	}
	if ok, err := targetProvider.Connect(ctx); err != nil || !ok {
		return errors.New("restore target connection failed")
	}
	if megaProvider, ok := targetProvider.(*storage.MegaProvider); ok {
		session := megaProvider.Session()
		if session.ID != "" && len(session.MasterKey) > 0 {
			sessionIDEncrypted, encryptErr := crypto.EncryptWithDomain(session.ID, c.encryptionKey, crypto.DomainMegaSessionID)
			masterKeyEncrypted := ""
			if encryptErr == nil {
				masterKeyEncrypted, encryptErr = crypto.EncryptWithDomain(base64.StdEncoding.EncodeToString(session.MasterKey), c.encryptionKey, crypto.DomainMegaMasterKey)
			}
			for i := range session.MasterKey {
				session.MasterKey[i] = 0
			}
			crypto.ZeroString(&session.ID)
			if encryptErr != nil {
				return fmt.Errorf("encrypt restore mega session: %w", encryptErr)
			}
			if err := c.store.UpdateRestoreRunMegaSessionContext(ctx, item.RestoreRunID, sessionIDEncrypted, masterKeyEncrypted); err != nil {
				return fmt.Errorf("persist restore mega session: %w", err)
			}
		}
	}
	resourceType := restoreResourceType(runTarget.ResourceType)
	throttler := throttle.NewMigrationThrottler(runTarget.BandwidthMbps)
	if resourceType == db.MailBackupResourceType {
		return c.transferMailItem(ctx, shutdown, held, heldCtx, item, runTarget, repositoryProvider, targetProvider, format, dataKeys, throttler)
	}
	if !item.IsDir && item.ClaimEpoch > 1 && targetProvider.SupportsAtomicRename() {
		// Before the conflict check, which may choose another target path.
		if err := recoverInterruptedPromotion(ctx, targetProvider, resourceType, item); err != nil {
			return err
		}
	}
	pathRequest := restorePathRequest(runTarget.TargetProvider, runTarget.TargetRoot, runTarget.ConflictStrategy, item.TargetPath, item.IsDir)
	pathRequest.ResourceType = resourceType
	pathRequest.Target, pathRequest.Inspector = targetProvider, targetProvider
	pathRequest.Reservations = itemReservations{coordinator: c, item: item, provider: runTarget.TargetProvider, caseSensitive: runTarget.TargetCaseSensitive}
	res, err := targetpath.Resolve(ctx, pathRequest)
	if err != nil {
		if errors.Is(err, targetpath.ErrTypeConflict) {
			return ErrRestoreTypeConflict
		}
		return err
	}
	if res.Skipped() {
		return c.skipResolvedRestoreItem(ctx, item, res.SkipKind)
	}
	if item.IsDir {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return c.applyRestoreDirectory(heldCtx, targetProvider, resourceType, item, res)
	}
	if err := targetProvider.CreateParentDirectories(ctx, resourceType, item.TargetPath); err != nil {
		return err
	}
	blocks, err := c.store.ListRestoreItemBlocksContext(ctx, item.ID, item.RestoreRunID)
	if err != nil {
		return err
	}
	recipes := make([]BlockRecipe, len(blocks))
	for i, block := range blocks {
		if len(block.PackSHA256) != sha256.Size || len(block.BlockSHA256) != sha256.Size {
			return errors.New("invalid restore block hash")
		}
		copy(recipes[i].PackSHA256[:], block.PackSHA256)
		copy(recipes[i].BlockSHA256[:], block.BlockSHA256)
		recipes[i].PackPath, recipes[i].PayloadOffset, recipes[i].PayloadLength, recipes[i].PlaintextSize = block.PackPath, block.PayloadOffset, block.PayloadLength, block.PlaintextSize
		if !format.Encrypted() {
			continue
		}
		if len(block.PackBlockID) != len(recipes[i].BlockID) {
			return errors.New("invalid restore block ID")
		}
		copy(recipes[i].BlockID[:], block.PackBlockID)
		// Fail before the upload starts, because it may replace a file.
		if recipes[i].Key = dataKeys[block.DataKeyID]; recipes[i].Key == nil {
			return backuprepo.ErrDataKeyUnavailable
		}
	}
	var expected [sha256.Size]byte
	if len(item.FileSHA256) != sha256.Size {
		return errors.New("invalid restore file hash")
	}
	copy(expected[:], item.FileSHA256)
	// Once the file is in place, a cancelled run still verifies and records it.
	// Only a lost claim or a shutdown stops that.
	finishing, stopFinishing := context.WithCancel(heldCtx)
	defer stopFinishing()
	defer context.AfterFunc(shutdown, stopFinishing)()

	source := c.newBackupSource(repositoryProvider, format, recipes, item.SizeBytes, expected, throttler)
	opts := storage.UploadOptions{Overwrite: res.OverwriteExisting}
	if item.SourceMTime.Valid {
		opts.Metadata.ModifiedTime = item.SourceMTime.Time
	}
	req := transfer.Request{
		Context:         ctx,
		FinishContext:   finishing,
		Source:          source,
		Target:          targetProvider,
		TargetProvider:  runTarget.TargetProvider,
		ResourceType:    resourceType,
		TargetPath:      item.TargetPath,
		UploadOptions:   opts,
		FileSize:        item.SizeBytes,
		Throttler:       throttler,
		SourceThrottled: true,
		SourceBytes:     repositoryBytes(recipes, storage.SupportsRangeDownload(repositoryProvider)),
		Clock:           source.clock,
		NeverResume:     true, // The partial data may come from another snapshot.
	}
	if targetProvider.SupportsAtomicRename() {
		req = transfer.WithStaging(req, targetProvider, transfer.Promotion{
			FinalPath:  item.TargetPath,
			UploadPath: restoreStagingPath(item, item.ClaimEpoch),
			BackupPath: restoreBackupPath(item),
			Replace:    res.OverwriteExisting,
		}, &transfer.Guard{Held: heldCtx, Renew: held.Renew})
	}
	result, err := transfer.Run(req)
	if source.err != nil {
		return source.err
	}
	if err != nil {
		return err
	}
	ctx = finishing
	verificationKind := "SIZE_VERIFIED"
	if targetProvider.VerificationMode() == storage.VerificationCryptographicHash {
		targetHash, err := targetProvider.GetFileHash(ctx, resourceType, item.TargetPath)
		if err != nil && !errors.Is(err, storage.ErrHashNotSupported) && !errors.Is(err, storage.ErrChecksumNotAvailable) {
			return fmt.Errorf("verify restore target hash: %w", err)
		}
		if err == nil && targetHash != "" {
			algorithm, actual := storage.ParseHashString(targetHash)
			switch algorithm {
			case "SHA256":
				if !strings.EqualFold(actual, fmt.Sprintf("%x", expected)) {
					return errors.New("restore target hash verification failed")
				}
				verificationKind = "HASH_VERIFIED"
			case result.SourceAlgorithm: // SHA-1
				if !strings.EqualFold(actual, hex.EncodeToString(result.SourceHasher.Sum(nil))) {
					return errors.New("restore target hash verification failed")
				}
				verificationKind = "HASH_VERIFIED"
			}
		}
	}
	if err := held.Settle(); err != nil {
		return err
	}
	completed, err := c.store.CompleteRestoreItemContext(ctx, item.Lease(), item.RestoreRunID, item.SizeBytes, verificationKind)
	if err != nil {
		return err
	}
	if !completed {
		return claim.ErrLost
	}
	return c.applyItemMetadata(ctx, targetProvider, resourceType, item)
}

func (c *Coordinator) applyItemMetadata(ctx context.Context, target any, resourceType string, item *db.RestoreItem) error {
	if !item.SourceMTime.Valid && len(item.SourceMetadata) == 0 {
		return nil
	}
	metadata := storage.FileMetadata{}
	if len(item.SourceMetadata) > 0 && string(item.SourceMetadata) != "null" {
		if err := json.Unmarshal(item.SourceMetadata, &metadata); err != nil {
			return c.store.WarnRestoreItemContext(ctx, item.Lease(), item.RestoreRunID, "RESTORE_METADATA_INVALID")
		}
	}
	if item.SourceMTime.Valid {
		metadata.ModifiedTime = item.SourceMTime.Time
	}
	if err := storage.ApplyMetadata(ctx, target, resourceType, item.TargetPath, metadata); err != nil {
		if errors.Is(err, storage.ErrCapabilityUnsupported) {
			return c.store.WarnRestoreItemContext(ctx, item.Lease(), item.RestoreRunID, "RESTORE_METADATA_UNSUPPORTED")
		}
		return c.store.WarnRestoreItemContext(ctx, item.Lease(), item.RestoreRunID, "RESTORE_METADATA_FAILED")
	}
	return nil
}

func shortRestoreID(value string) string {
	if len(value) > 8 {
		return value[:8]
	}
	return value
}

// splitRestoreTarget separates the folder the user selected from the path below
// it. The folder must be used exactly as selected; only names that come from the
// backup are cleaned up for the target.
func splitRestoreTarget(root, targetPath string) (string, string) {
	root = path.Clean("/" + root)
	if relativePath, ok := strings.CutPrefix(targetPath, root+"/"); ok {
		return root, relativePath
	}
	return "", targetPath
}

// itemReservations stores every reserved path in the item right away. An item
// owns only one reservation, so a retry has to start from that same path. It
// usually has one from planning, and only moves away from files at the target.
//
// targetpath.ReservationKey decides whether names that differ only in case are the
// same, here and in the preview.
type itemReservations struct {
	coordinator *Coordinator
	item        *db.RestoreItem
	provider    string
	// caseSensitive is the answer that planning stored with the run.
	caseSensitive bool
}

func (r itemReservations) Reserve(ctx context.Context, targetPath string) (bool, error) {
	reserved, err := r.coordinator.store.ReserveRestoreTargetPathContext(ctx, r.item.Lease(), r.item.RestoreRunID, targetPath, targetpath.ReservationKey(targetPath, r.provider, r.caseSensitive))
	if errors.Is(err, db.ErrRestoreItemClaimLost) {
		return false, claim.ErrLost
	}
	if err != nil || !reserved || targetPath == r.item.TargetPath {
		return reserved, err
	}
	if err := r.coordinator.setItemTargetPath(ctx, r.item, targetPath); err != nil {
		return false, err
	}
	return true, nil
}

// Move is the same as Reserve, because a new reservation replaces the old one.
func (r itemReservations) Move(ctx context.Context, targetPath string) (bool, error) {
	return r.Reserve(ctx, targetPath)
}

func (c *Coordinator) skipResolvedRestoreItem(ctx context.Context, item *db.RestoreItem, kind targetpath.SkipKind) error {
	code := "RESTORE_TARGET_EXISTS"
	switch kind {
	case targetpath.SkipReserved:
		code = "RESTORE_TARGET_RESERVED"
	case targetpath.SkipTargetFileConflict:
		code = "RESTORE_TARGET_FILE_CONFLICT"
	}
	return c.store.SkipRestoreItemContext(ctx, item.Lease(), item.RestoreRunID, code)
}

func (c *Coordinator) setItemTargetPath(ctx context.Context, item *db.RestoreItem, targetPath string) error {
	var err error
	if item.IsDir {
		err = c.store.SetRestoreDirectoryTargetPathContext(ctx, item.Lease(), item.RestoreRunID, item.SnapshotRelativePath, targetPath)
	} else {
		err = c.store.SetRestoreItemTargetPathContext(ctx, item.Lease(), item.RestoreRunID, targetPath)
	}
	if err != nil {
		return err
	}
	item.TargetPath = targetPath
	return nil
}

func restoreStagingPath(item *db.RestoreItem, epoch int64) string {
	return fmt.Sprintf("%s.clumoove-restore-%s-%d", item.TargetPath, shortRestoreID(item.ID), epoch)
}

func restoreBackupPath(item *db.RestoreItem) string {
	return fmt.Sprintf("%s.clumoove-restore-backup-%s", item.TargetPath, shortRestoreID(item.ID))
}

// recoverInterruptedPromotion cleans up after earlier claims on the item. An
// original that was moved aside but not replaced goes back to its place, so that
// it is neither lost nor missed by the conflict check. Old staging files are only
// clutter, because every claim uses its own name.
func recoverInterruptedPromotion(ctx context.Context, target transfer.Promoter, resourceType string, item *db.RestoreItem) error {
	backupPath := restoreBackupPath(item)
	backupExists, _, err := target.FileExists(ctx, resourceType, backupPath)
	if err != nil {
		return fmt.Errorf("look for an interrupted restore: %w", err)
	}
	if backupExists {
		targetExists, _, err := target.FileExists(ctx, resourceType, item.TargetPath)
		if err != nil {
			return fmt.Errorf("look for an interrupted restore: %w", err)
		}
		if !targetExists {
			if err := target.RenameFile(ctx, resourceType, backupPath, item.TargetPath); err != nil {
				return fmt.Errorf("put the original file back: %w", err)
			}
		}
	}
	for epoch := int64(1); epoch < item.ClaimEpoch; epoch++ {
		stale := restoreStagingPath(item, epoch)
		if exists, _, err := target.FileExists(ctx, resourceType, stale); err == nil && exists {
			_ = target.DeleteFile(ctx, resourceType, stale)
		}
	}
	return nil
}

func (c *Coordinator) applyRestoreDirectory(ctx context.Context, target directoryRestorer, resourceType string, item *db.RestoreItem, res targetpath.Result) error {
	if res.ExistingDirectory {
		return c.store.CompleteRestoreDirectoryContext(ctx, item.Lease(), item.RestoreRunID)
	}
	if res.OverwriteExisting {
		if err := target.DeleteFile(ctx, resourceType, item.TargetPath); err != nil {
			return err
		}
	}
	if err := target.CreateParentDirectories(ctx, resourceType, item.TargetPath); err != nil {
		return err
	}
	if err := target.CreateDirectory(ctx, resourceType, item.TargetPath); err != nil {
		return err
	}
	return c.store.CompleteRestoreDirectoryContext(ctx, item.Lease(), item.RestoreRunID)
}

func (c *Coordinator) restoreDirectory(ctx context.Context, target directoryRestorer, item *db.RestoreItem, conflictStrategy string) error {
	res, err := targetpath.Resolve(ctx, targetpath.Request{
		SourcePath:       item.TargetPath,
		ConflictStrategy: conflictStrategy,
		IsDir:            true,
		Target:           target,
		Inspector:        target,
	})
	if err != nil {
		return err
	}
	if res.Skipped() {
		return c.skipResolvedRestoreItem(ctx, item, res.SkipKind)
	}
	if res.TargetPath != item.TargetPath {
		if err := c.setItemTargetPath(ctx, item, res.TargetPath); err != nil {
			return err
		}
	}
	return c.applyRestoreDirectory(ctx, target, db.DefaultBackupResourceType, item, res)
}

type encryptedMegaSession struct {
	id        string
	masterKey string
	errLabel  string
}

func (c *Coordinator) newRepositorySource(ctx context.Context, provider, endpoint, username, encryptedPassword string, mega encryptedMegaSession, tokenRefresher ...func(context.Context, bool) (string, error)) (RepositorySource, error) {
	var ref func(context.Context, bool) (string, error)
	if len(tokenRefresher) > 0 {
		ref = tokenRefresher[0]
	}
	return openWithDecryptedCredentials(c, ctx, provider, endpoint, username, encryptedPassword, mega, ref,
		c.repositorySourceFactory)
}

func (c *Coordinator) newPreviewTarget(ctx context.Context, provider, endpoint, username, encryptedPassword string, mega encryptedMegaSession) (PreviewTargetClient, error) {
	return openWithDecryptedCredentials(c, ctx, provider, endpoint, username, encryptedPassword, mega, nil,
		c.previewTargetFactory)
}

func (c *Coordinator) newRestoreTarget(ctx context.Context, provider, endpoint, username, encryptedPassword string, mega encryptedMegaSession, tokenRefresher ...func(context.Context, bool) (string, error)) (RestoreTarget, error) {
	var ref func(context.Context, bool) (string, error)
	if len(tokenRefresher) > 0 {
		ref = tokenRefresher[0]
	}
	return openWithDecryptedCredentials(c, ctx, provider, endpoint, username, encryptedPassword, mega, ref,
		c.restoreTargetFactory)
}

func (c *Coordinator) restoreTargetSessionTokenRefresher(userID, runID, provider, targetURL string, refreshEncrypted sql.NullString) func(context.Context, bool) (string, error) {
	if !oauth.UsesOAuth(provider, targetURL) || !refreshEncrypted.Valid || refreshEncrypted.String == "" {
		return nil
	}
	return func(ctx context.Context, force bool) (string, error) {
		access, refresh, expiresAt, err := c.store.GetRestoreRunCredentialSnapshotContext(ctx, runID)
		if err != nil {
			return "", err
		}
		refresher := c.refresher()
		fresh, err := refresher.EnsureFresh(ctx, oauth.TokenOwner{
			UserID:   userID,
			Provider: provider,
			Label:    "restore run " + runID + " target",
			Current:  oauth.StoredToken{Access: access, Refresh: refresh, ExpiresAt: expiresAt},
			Load: func(loadCtx context.Context) (oauth.StoredToken, error) {
				a, r, e, err := c.store.GetRestoreRunCredentialSnapshotContext(loadCtx, runID)
				return oauth.StoredToken{Access: a, Refresh: r, ExpiresAt: e}, err
			},
			Sink: func() db.OAuthTokenSink { return c.store.RestoreRunTokenSink(runID) },
		}, oauth.FreshOptions{Force: force})
		if err != nil {
			return "", fmt.Errorf("refresh restore OAuth token: %w", err)
		}
		return refresher.PlainAccessToken(fresh)
	}
}

func (c *Coordinator) repositorySessionTokenRefresher(connection *db.BackupRepositoryConnection) func(context.Context, bool) (string, error) {
	if connection == nil || !oauth.UsesOAuth(connection.Provider, connection.URL) || !connection.RefreshTokenEncrypted.Valid || connection.RefreshTokenEncrypted.String == "" {
		return nil
	}
	userID, backupJobID, provider := connection.UserID, connection.BackupJobID, connection.Provider
	return func(ctx context.Context, force bool) (string, error) {
		latest, err := c.store.GetBackupRepositoryConnectionContext(ctx, backupJobID)
		if err != nil {
			return "", err
		}
		refresher := c.refresher()
		fresh, err := refresher.EnsureFresh(ctx, oauth.TokenOwner{
			UserID:   userID,
			Provider: provider,
			Label:    "backup repository " + backupJobID,
			Current:  repositoryToken(latest),
			Load: func(loadCtx context.Context) (oauth.StoredToken, error) {
				reloaded, err := c.store.GetBackupRepositoryConnectionContext(loadCtx, backupJobID)
				if err != nil {
					return oauth.StoredToken{}, err
				}
				return repositoryToken(reloaded), nil
			},
			Sink: func() db.OAuthTokenSink { return c.store.BackupRepositoryTokenSink(backupJobID) },
		}, oauth.FreshOptions{Force: force})
		if err != nil {
			return "", fmt.Errorf("refresh backup repository OAuth token: %w", err)
		}
		return refresher.PlainAccessToken(fresh)
	}
}

func openWithDecryptedCredentials[T any](
	c *Coordinator,
	ctx context.Context,
	provider, endpoint, username, encryptedPassword string,
	mega encryptedMegaSession,
	sessionTokenRefresher func(context.Context, bool) (string, error),
	factory func(ctx context.Context, provider, endpoint, username, password string, opts ...storage.ProviderOption) (T, error),
) (T, error) {
	conn := providerconn.New(c.encryptionKey, nil)
	result, err := providerconn.OpenWith[T](ctx, conn, providerconn.Spec{
		Provider:               provider,
		URL:                    endpoint,
		Username:               username,
		PasswordEncrypted:      encryptedPassword,
		MegaSessionIDEncrypted: mega.id,
		MegaMasterKeyEncrypted: mega.masterKey,
		SessionTokenRefresher:  sessionTokenRefresher,
	}, factory)
	if err != nil {
		var zero T
		if errors.Is(err, providerconn.ErrDecodeMegaSession) && mega.errLabel != "" {
			return zero, fmt.Errorf("%s: %w", mega.errLabel, err)
		}
		if errors.Is(err, providerconn.ErrUnsupportedProvider) {
			return zero, fmt.Errorf("provider %q does not support the requested restore operations", provider)
		}
		return zero, err
	}
	return result, nil
}

// Run polls until ctx is cancelled. Poll errors are treated as transient and
// retried with capped exponential backoff, so a brief database outage does not
// end the loop (an exit before shutdown is a terminal worker failure).
func (c *Coordinator) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		return errors.New("restore poll interval must be positive")
	}
	const maxRetryDelay = 30 * time.Second
	baseDelay := interval
	if baseDelay > time.Second {
		baseDelay = time.Second
	}
	retryDelay := baseDelay
	timer := time.NewTimer(0)
	defer timer.Stop()
	<-timer.C
	wait := func(delay time.Duration) error {
		timer.Reset(delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	}
	for {
		processed, err := c.PollOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.Default().Warn("restore_poll_failed", slog.Any("error", err), slog.Duration("retry_delay", retryDelay))
			if werr := wait(retryDelay); werr != nil {
				return werr
			}
			if retryDelay *= 2; retryDelay > maxRetryDelay {
				retryDelay = maxRetryDelay
			}
			continue
		}
		retryDelay = baseDelay
		if processed {
			continue
		}
		if werr := wait(interval); werr != nil {
			return werr
		}
	}
}
