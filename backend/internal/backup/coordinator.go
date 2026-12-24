// Package backup coordinates Release-1 repository backups in worker processes.
package backup

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"math/big"
	"net"
	"path"
	"strings"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/observability"
	"backend/internal/providerconn"
	"backend/internal/restore"
	"backend/internal/storage"
)

// maintenanceClaimRenewal leaves room for several attempts within the two-minute
// lease that the store grants.
const maintenanceClaimRenewal = 30 * time.Second

// maxFailedClaimRenewals ends the work before the lease can run out: the last
// attempt starts at most 60 seconds after the last successful one and times out
// 30 seconds later.
const maxFailedClaimRenewals = 2

var errMaintenanceClaimLost = errors.New("repository maintenance claim lost")

var errVerifyMoreWork = errors.New("repository check has more bounded work")

// SourceProvider is the read-only storage contract required from a backup source.
type SourceProvider interface {
	Close() error
	Connect(ctx context.Context) (bool, error)
	sourceScanner
	StreamDownload(ctx context.Context, resourceType, path string) (io.ReadCloser, error)
}

// TargetProvider is the storage contract required from a backup repository target.
type TargetProvider interface {
	Close() error
	Connect(ctx context.Context) (bool, error)
	backupTargetLister
	compactionTarget
}

type sourceScanner interface {
	InspectResource(ctx context.Context, resourceType, path string) (storage.CloudResource, error)
	GetDirectoryListing(ctx context.Context, resourceType, path string) ([]storage.CloudResource, error)
}

type fileBackupSource interface {
	InspectResource(ctx context.Context, resourceType, path string) (storage.CloudResource, error)
	StreamDownload(ctx context.Context, resourceType, path string) (io.ReadCloser, error)
}

type backupTargetLister interface {
	GetDirectoryListing(ctx context.Context, resourceType, path string) ([]storage.CloudResource, error)
}

type packVerifierTarget interface {
	FileExists(ctx context.Context, resourceType, path string) (bool, int64, error)
	StreamDownload(ctx context.Context, resourceType, path string) (io.ReadCloser, error)
}

type packDeleterTarget interface {
	FileExists(ctx context.Context, resourceType, path string) (bool, int64, error)
	DeleteFile(ctx context.Context, resourceType, path string) error
}

type packWriterTarget interface {
	CreateParentDirectories(ctx context.Context, resourceType, path string) error
	StreamUpload(ctx context.Context, resourceType, path string, reader io.Reader, size int64) error
	packVerifierTarget
}

type compactionTarget interface {
	packWriterTarget
	DeleteFile(ctx context.Context, resourceType, path string) error
}

// ProviderFactoryFunc constructs the source and target contracts for a backup job run.
type ProviderFactoryFunc func(ctx context.Context, job *db.BackupJob) (SourceProvider, TargetProvider, error)

// Store is the narrow backup persistence seam required by Coordinator.
type Store interface {
	ClaimNextQueuedBackupRunContext(ctx context.Context) (*db.BackupJob, *db.BackupRun, error)
	RecoverStaleBackupRunsContext(ctx context.Context) (int, error)
	TouchBackupRunContext(ctx context.Context, jobID string, generation int, runID string) error
	BackupRunActiveContext(ctx context.Context, jobID string, generation int, runID string) (bool, error)
	TransitionBackupRunContext(ctx context.Context, jobID string, generation int, runID, expectedState, nextState string) (bool, error)
	FinalizeBackupRunContext(ctx context.Context, jobID string, generation int, runID, expectedState, terminalState string, totalFiles int, totalBytes int64, processedFiles int, processedBytes, deduplicatedBytes int64, failedFiles int, errorCode *string) (bool, error)
	FailBackupRunContext(ctx context.Context, jobID string, generation int, runID, expectedState, errorCode string) (bool, error)
	GetBackupJobForOwnerContext(ctx context.Context, jobID, userID string) (*db.BackupJob, error)
	BackupJobTokenSink(backupJobID, role string) db.OAuthTokenSink
	BackupProfilesSameOAuthAccountContext(ctx context.Context, sourceProfileID, targetProfileID sql.NullString) (bool, error)
	RecordBackupAccountContext(ctx context.Context, jobID, role, accountID string) error
	DeleteBackupJobAfterRepositoryCleanupContext(ctx context.Context, jobID string) (bool, error)

	CreateBackupSnapshotDraftContext(ctx context.Context, jobID, runID string, selectedRoots db.StringArray) (string, error)
	DiscardBackupSnapshotDraftContext(ctx context.Context, snapshotID, jobID, runID string) error
	GetLatestValidBackupSnapshotIDContext(ctx context.Context, jobID string) (string, error)
	GetBackupSnapshotFileCatalogContext(ctx context.Context, snapshotID string) (map[string]db.BackupSnapshotCatalogItem, error)
	FindBackupBlockContext(ctx context.Context, jobID string, hash []byte) (string, bool, error)
	CreateBackupDataKeyContext(ctx context.Context, jobID string, generation int, runID, dataKeyID string, wrappedKey []byte) error
	RecordBackupPackAndBlocksContext(ctx context.Context, jobID, remotePath string, packHash []byte, packSize int64, blocks []db.BackupPackBlock) (map[string]string, error)
	BatchCreateBackupSnapshotItemsAndBlocksContext(ctx context.Context, snapshotID string, items []db.BatchSnapshotItem) error
	PublishBackupSnapshotAndFinalizeContext(ctx context.Context, jobID string, generation int, runID, snapshotID, snapshotState, runState string, totalFiles, totalDirs int, totalBytes int64, processedFiles int, processedBytes, deduplicatedBytes int64, unstableFiles, failedFiles int) (bool, error)
	ExpireBackupSnapshotsContext(ctx context.Context, jobID string, keep int) error

	GetBackupKeysContext(ctx context.Context, jobID, userID string) (*db.BackupKeys, error)
	ExportBackupCatalogContext(ctx context.Context, jobID string, emit func(db.BackupCatalogRecord) error) (omittedSnapshots int, err error)
	GetBackupCatalogCopyContext(ctx context.Context, jobID string) (last db.BackupCatalogCopy, restorable bool, err error)
	RecordBackupCatalogCopyContext(ctx context.Context, jobID string, stored db.BackupCatalogCopy) error
	ConfirmBackupCatalogCopiesContext(ctx context.Context, jobID string, privateKey []byte) error
	GetBackupImportCopiesContext(ctx context.Context, jobID string) (db.BackupImportCopies, error)
	ImportBackupCatalogContext(ctx context.Context, lease db.Lease, jobID string, next func(*db.BackupCatalogRecord) error) error
	FailBackupImportContext(ctx context.Context, lease db.Lease, jobID, errorCode string) error

	EnqueueBackupMaintenanceContext(ctx context.Context, jobID, kind string) error
	ClaimNextBackupMaintenanceForWorkerContext(ctx context.Context, workerID string) (*db.BackupMaintenance, error)
	IsBackupMaintenanceCancellingContext(ctx context.Context, maintenanceID string) (bool, error)
	CompleteBackupMaintenanceContext(ctx context.Context, lease db.Lease) error
	RetryBackupMaintenanceContext(ctx context.Context, lease db.Lease, errorCode string) error
	RenewBackupMaintenanceContext(ctx context.Context, lease db.Lease) (bool, error)
	ListBackupSnapshotPacksContext(ctx context.Context, jobID, snapshotID string) ([]db.BackupPack, error)
	ListBackupPacksForDeletionContext(ctx context.Context, jobID string, limit int) ([]db.BackupPack, error)
	HasBackupPacksContext(ctx context.Context, jobID string) (bool, error)
	ListBackupReclaimablePacksContext(ctx context.Context, jobID string, limit int) ([]db.BackupPack, error)
	ListBackupLiveBlocksContext(ctx context.Context, jobID, packID string) ([]db.BackupLiveBlock, error)
	FindBackupCompactionCandidateContext(ctx context.Context, jobID string) (*db.BackupPack, error)
	ReplaceBackupPackLocatorsContext(ctx context.Context, jobID, oldPackID, remotePath string, packHash []byte, packSize int64, blocks []db.BackupPackBlock, blockIDs []string) (string, error)
	MarkBackupPackDeletePendingContext(ctx context.Context, lease db.Lease, jobID, packID string) (bool, error)
	MarkBackupPackDeletedContext(ctx context.Context, jobID, packID string) error
	DeleteUnusedBackupDataKeysContext(ctx context.Context, jobID string) error
	MarkBackupPacksCheckedContext(ctx context.Context, jobID string, packIDs []string) error
	MarkBackupPackDamagedContext(ctx context.Context, jobID, packID string) error
	SnapshotBackupVerifyTargetsContext(ctx context.Context, lease db.Lease, backupJobID string) error
	ClaimNextBackupVerifyTargetContext(ctx context.Context, maintenanceID, workerID string) (*db.BackupVerifyTarget, error)
	ReleaseBackupVerifyTargetClaimContext(ctx context.Context, lease db.Lease) error
	CompleteBackupVerifyTargetContext(ctx context.Context, lease db.Lease, exists bool, expectedSize, actualSize int64) (string, error)
	MarkBackupVerifyTargetReadContext(ctx context.Context, lease db.Lease, bytes int64) error
	MarkBackupVerifyTargetDamagedContext(ctx context.Context, lease db.Lease) error
	AdvanceBackupVerifyCursorContext(ctx context.Context, lease db.Lease, targetID string) error
	AddBackupVerifyProcessedBytesContext(ctx context.Context, lease db.Lease, bytes int64) error
	CompleteBackupVerifyContext(ctx context.Context, lease db.Lease) (bool, error)
}

// AuditStore is the narrow audit-log seam required by Coordinator.
type AuditStore interface {
	WriteAuditLog(e db.AuditEntry)
}

// AdvisoryLocker acquires a distributed advisory lock for a backup repository
// and returns a release function. Production wires PostgreSQL advisory locks
// via NewSQLAdvisoryLocker.
type AdvisoryLocker interface {
	Lock(ctx context.Context, lockID int64) (unlock func(), err error)
}

type sqlAdvisoryLocker struct {
	db *sql.DB
}

// NewSQLAdvisoryLocker returns a PostgreSQL advisory-lock implementation backed by database.
func NewSQLAdvisoryLocker(database *sql.DB) AdvisoryLocker {
	return sqlAdvisoryLocker{db: database}
}

func (l sqlAdvisoryLocker) Lock(ctx context.Context, lockID int64) (func(), error) {
	conn, err := l.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, lockID); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return func() {
		_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, lockID)
		_ = conn.Close()
	}, nil
}

// Coordinator owns only backup worker execution. Its pack semaphore is process
// scoped, preventing independently claimed jobs from exhausting memory/network.
type Coordinator struct {
	store             Store
	auditLog          AuditStore
	rotations         db.OAuthRotationStore
	locker            AdvisoryLocker
	encryptionKey     string
	packWriterSlots   chan struct{}
	packReaderSlots   *restore.PackReaderLimiter
	workerID          string
	providerFactory   ProviderFactoryFunc
	preferMaintenance bool
	oauthLocker       oauth.TokenLocker
	oauthCredentials  *oauth.CredentialSource
	oauthRefresher    *oauth.Refresher
	// fetchAccount asks an OAuth provider whose account an access token belongs to.
	fetchAccount func(ctx context.Context, provider, token string) (oauth.Account, error)
	// maintenanceRenewal is how often a maintenance claim is renewed.
	maintenanceRenewal time.Duration
}

// backupRunLogger supplies the stable correlation fields used by every
// run-scoped record. Repository paths and credentials deliberately never leave
// the worker through these attributes.
func backupRunLogger(ctx context.Context, job *db.BackupJob, run *db.BackupRun) *slog.Logger {
	return observability.Logger(ctx).With(
		slog.String("component", "backup"),
		slog.String("backup_job_id", job.ID),
		slog.String("backup_run_id", run.ID),
		slog.Int("generation", run.Generation),
	)
}

func backupMaintenanceLogger(ctx context.Context, maintenance *db.BackupMaintenance) *slog.Logger {
	return observability.Logger(ctx).With(
		slog.String("component", "backup"),
		slog.String("backup_job_id", maintenance.BackupJobID),
		slog.String("backup_maintenance_id", maintenance.ID),
		slog.String("maintenance_kind", maintenance.Kind),
	)
}

func backupFailureAttrs(code string, cause error) []slog.Attr {
	attrs := []slog.Attr{slog.String("error_code", code)}
	if cause != nil {
		attrs = append(attrs, observability.Error(cause), slog.String("error_kind", observability.ErrorKind(cause)))
	}
	return attrs
}

// Config is the explicit worker-side configuration of a Coordinator.
type Config struct {
	EncryptionKey string
	// WorkerID binds claims and heartbeats to the process liveness identity. A
	// blank value selects "backup-worker" for narrow unit tests.
	WorkerID string
	// OAuthLocker is the distributed OAuth refresh lock backend. It is required.
	OAuthLocker oauth.TokenLocker
	// OAuthCredentials supplies OAuth client IDs, secrets, and token refresh
	// HTTP calls for OAuth-backed storage providers.
	OAuthCredentials *oauth.CredentialSource
	// Store is the required backup persistence seam.
	Store Store
	// AuditLog optionally records backup lifecycle audit events.
	AuditLog AuditStore
	// Rotations optionally supplies OAuth rotation history persistence.
	Rotations db.OAuthRotationStore
	// Locker acquires per-repository advisory locks for runs and maintenance.
	Locker AdvisoryLocker
	// MaxPackWriters is the validated value of MAX_BACKUP_PACK_WRITERS (1-4).
	MaxPackWriters int
	// PackReaders optionally shares the restore pack reader limiter.
	PackReaders *restore.PackReaderLimiter
	// ProviderFactory optionally overrides source/target provider creation.
	ProviderFactory ProviderFactoryFunc
}

// NewCoordinator configures a worker-side coordinator.
func NewCoordinator(cfg Config) (*Coordinator, error) {
	if cfg.Store == nil {
		return nil, errors.New("backup store is required")
	}
	if cfg.MaxPackWriters < 1 || cfg.MaxPackWriters > 4 {
		return nil, fmt.Errorf("MAX_BACKUP_PACK_WRITERS must be between 1 and 4")
	}
	if cfg.OAuthLocker == nil {
		return nil, errors.New("backup coordinator: OAuth locker is required")
	}
	workerID := cfg.WorkerID
	if strings.TrimSpace(workerID) == "" {
		workerID = "backup-worker"
	}
	fetchAccount := cfg.OAuthCredentials.GetAccount
	if cfg.OAuthCredentials == nil {
		fetchAccount = nil
	}
	return &Coordinator{
		store:           cfg.Store,
		auditLog:        cfg.AuditLog,
		rotations:       cfg.Rotations,
		locker:          cfg.Locker,
		encryptionKey:   cfg.EncryptionKey,
		packWriterSlots: make(chan struct{}, cfg.MaxPackWriters),
		packReaderSlots: cfg.PackReaders,
		workerID:        workerID,
		providerFactory:  cfg.ProviderFactory,
		oauthLocker:      cfg.OAuthLocker,
		oauthCredentials: cfg.OAuthCredentials,
		fetchAccount:     fetchAccount,
		maintenanceRenewal: maintenanceClaimRenewal,
		oauthRefresher: oauth.NewRefresher(oauth.RefresherConfig{
			Credentials:   cfg.OAuthCredentials,
			Rotations:     cfg.Rotations,
			Locker:        cfg.OAuthLocker,
			EncryptionKey: cfg.EncryptionKey,
		}),
	}, nil
}

func (c *Coordinator) lockRepository(ctx context.Context, lockID int64) (func(), error) {
	if c.locker == nil {
		return nil, errors.New("backup advisory locker is required")
	}
	return c.locker.Lock(ctx, lockID)
}

// PollOnce claims and executes at most one queued run. Callers can invoke it
// from their existing worker poll loop without creating another scheduler.
func (c *Coordinator) PollOnce(ctx context.Context) (bool, error) {
	if _, err := c.store.RecoverStaleBackupRunsContext(ctx); err != nil {
		return false, err
	}
	if c.preferMaintenance {
		c.preferMaintenance = false
		if claimed, err := c.pollMaintenance(ctx); err != nil || claimed {
			return claimed, err
		}
	}
	job, run, err := c.store.ClaimNextQueuedBackupRunContext(ctx)
	if err != nil {
		return false, err
	}
	if run == nil {
		c.preferMaintenance = true
		return c.pollMaintenance(ctx)
	}
	c.preferMaintenance = true
	logger := backupRunLogger(ctx, job, run)
	logger.Info("backup_run_claimed", slog.String("trigger", run.Trigger))
	unlock, err := c.lockRepository(ctx, job.LockID)
	if err != nil {
		c.fail(ctx, job, run, "BACKUP_LOCK_UNAVAILABLE", err)
		return true, nil
	}
	defer unlock()
	logger.Info("backup_run_lock_acquired")
	c.execute(ctx, job, run)
	return true, nil
}

func (c *Coordinator) pollMaintenance(ctx context.Context) (bool, error) {
	maintenance, err := c.store.ClaimNextBackupMaintenanceForWorkerContext(ctx, c.workerID)
	if err != nil || maintenance == nil {
		return maintenance != nil, err
	}
	logger := backupMaintenanceLogger(ctx, maintenance)
	logger.Info("backup_maintenance_started")
	// Work ends when the claim does. The outcome is still written with the
	// caller's context, and the store drops it if the claim is lost.
	claimCtx, release := c.holdMaintenanceClaim(ctx, maintenance.Lease())
	defer release()
	unlock, err := c.lockRepository(claimCtx, maintenance.LockID)
	if err != nil {
		if errors.Is(context.Cause(claimCtx), errMaintenanceClaimLost) {
			logger.Warn("backup_maintenance_claim_lost")
			return true, nil
		}
		logger.LogAttrs(ctx, slog.LevelError, "backup_maintenance_lock_failed", backupFailureAttrs("BACKUP_LOCK_UNAVAILABLE", err)...)
		if retryErr := c.store.RetryBackupMaintenanceContext(context.Background(), maintenance.Lease(), "BACKUP_LOCK_UNAVAILABLE"); retryErr != nil {
			logger.Error("backup_maintenance_retry_persist_failed", observability.Error(retryErr), slog.String("error_kind", observability.ErrorKind(retryErr)))
		}
		return true, nil
	}
	defer unlock()
	// The task may have been taken over or cancelled while this worker waited.
	held, err := c.store.RenewBackupMaintenanceContext(ctx, maintenance.Lease())
	if err != nil {
		return true, err
	}
	if !held {
		logger.Warn("backup_maintenance_claim_lost")
		return true, nil
	}
	if err := c.executeMaintenance(claimCtx, maintenance); err != nil {
		if errors.Is(context.Cause(claimCtx), errMaintenanceClaimLost) {
			logger.Warn("backup_maintenance_claim_lost")
			return true, nil
		}
		if errors.Is(err, errVerifyMoreWork) {
			if retryErr := c.store.RetryBackupMaintenanceContext(context.Background(), maintenance.Lease(), "BACKUP_VERIFY_CONTINUING"); retryErr != nil {
				return true, retryErr
			}
			return true, nil
		}
		code := "BACKUP_MAINTENANCE_FAILED"
		if errors.Is(err, backuprepo.ErrUnsupportedFormat) {
			code = backuprepo.CodeUnsupportedFormat
		}
		logger.LogAttrs(ctx, slog.LevelError, "backup_maintenance_failed", backupFailureAttrs(code, err)...)
		if retryErr := c.store.RetryBackupMaintenanceContext(context.Background(), maintenance.Lease(), code); retryErr != nil {
			logger.Error("backup_maintenance_retry_persist_failed", observability.Error(retryErr), slog.String("error_kind", observability.ErrorKind(retryErr)))
		}
		return true, nil
	}
	if err := c.store.CompleteBackupMaintenanceContext(ctx, maintenance.Lease()); err != nil {
		logger.Error("backup_maintenance_completion_persist_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		return true, err
	}
	logger.Info("backup_maintenance_completed")
	return true, nil
}

// holdMaintenanceClaim renews a claim until release is called. The returned
// context ends when the claim is lost, or could have run out because renewing it
// kept failing, so that two workers never process one task.
func (c *Coordinator) holdMaintenanceClaim(ctx context.Context, lease db.Lease) (claimCtx context.Context, release func()) {
	claimCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(c.maintenanceRenewal)
		defer ticker.Stop()
		for failures := 0; ; {
			select {
			case <-claimCtx.Done():
				return
			case <-ticker.C:
			}
			renewCtx, stop := context.WithTimeout(claimCtx, c.maintenanceRenewal)
			held, err := c.store.RenewBackupMaintenanceContext(renewCtx, lease)
			stop()
			switch {
			case err == nil && held:
				failures = 0
				continue
			case err != nil:
				if failures++; failures < maxFailedClaimRenewals {
					continue
				}
			}
			cancel(errMaintenanceClaimLost)
			return
		}
	}()
	return claimCtx, func() {
		cancel(nil)
		<-done
	}
}

func (c *Coordinator) executeMaintenance(ctx context.Context, maintenance *db.BackupMaintenance) error {
	job, err := c.store.GetBackupJobForOwnerContext(ctx, maintenance.BackupJobID, maintenance.UserID)
	if err != nil {
		return err
	}
	format, err := backuprepo.FormatForVersion(job.FormatVersion)
	if err != nil {
		return err
	}
	ctx = storage.WithLocalUserScope(ctx, job.UserID)
	if job.Imported {
		// The repository may belong to another installation, so nothing here may
		// change it.
		switch maintenance.Kind {
		case "IMPORT":
			return c.runImport(ctx, maintenance, job)
		case "DELETE_REPOSITORY":
			return c.removeImport(ctx, maintenance, job)
		case "VERIFY":
		default:
			return nil
		}
	}
	target, err := c.connectTarget(ctx, job)
	if err != nil {
		return err
	}
	defer target.Close()
	switch maintenance.Kind {
	case "RETENTION":
		if err := c.applyRetention(ctx, maintenance.Lease(), job, format, target); err != nil {
			return err
		}
		return c.deleteUnusedDataKeys(ctx, job, format)
	case "COMPACTION":
		if err := c.compactOnePack(ctx, maintenance.Lease(), job, format, target); err != nil {
			return err
		}
		return c.deleteUnusedDataKeys(ctx, job, format)
	case "DELETE_REPOSITORY":
		return c.deleteRepository(ctx, maintenance, job, target)
	case "VERIFY":
		return c.verifyRepositoryMetadata(ctx, maintenance, job, format, target)
	default:
		return fmt.Errorf("unsupported backup maintenance %q", maintenance.Kind)
	}
}

// connectTarget opens the repository of a job for maintenance. It leaves the
// source alone, so that unusable source credentials do not prevent a check or
// the deletion.
func (c *Coordinator) connectTarget(ctx context.Context, job *db.BackupJob) (TargetProvider, error) {
	var target TargetProvider
	var err error
	if c.providerFactory != nil {
		var source SourceProvider
		if source, target, err = c.providerFactory(ctx, job); source != nil {
			defer source.Close()
		}
	} else {
		target, err = c.openTarget(ctx, job)
	}
	if err != nil {
		return nil, err
	}
	if ok, err := target.Connect(ctx); err != nil || !ok {
		_ = target.Close()
		return nil, errors.New("backup maintenance connection failed")
	}
	return target, nil
}

func (c *Coordinator) verifyRepositoryMetadata(ctx context.Context, maintenance *db.BackupMaintenance, job *db.BackupJob, format backuprepo.Format, target packVerifierTarget) error {
	if maintenance.VerifyMode.String != db.BackupVerifyMetadata && maintenance.VerifyMode.String != db.BackupVerifyFull && maintenance.VerifyMode.String != db.BackupVerifyBudgeted {
		return errors.New("invalid repository check mode")
	}
	if err := c.store.SnapshotBackupVerifyTargetsContext(ctx, maintenance.Lease(), job.ID); err != nil {
		return err
	}
	const maxVerifyClaimBytes int64 = 512 << 20
	deadline := time.Now().Add(10 * time.Minute)
	claimRead := int64(0)
	totalRead := maintenance.ProcessedBytes
	for {
		verifyTarget, err := c.store.ClaimNextBackupVerifyTargetContext(ctx, maintenance.ID, c.workerID)
		if err != nil {
			return err
		}
		if verifyTarget == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = c.store.ReleaseBackupVerifyTargetClaimContext(ctx, verifyTarget.Lease())
			return errVerifyMoreWork
		}
		cancelling, err := c.store.IsBackupMaintenanceCancellingContext(ctx, maintenance.ID)
		if err != nil {
			return err
		}
		if cancelling {
			_ = c.store.ReleaseBackupVerifyTargetClaimContext(ctx, verifyTarget.Lease())
			return nil
		}
		exists, size, err := target.FileExists(ctx, "files", verifyTarget.RemotePath)
		if err != nil {
			_ = c.store.ReleaseBackupVerifyTargetClaimContext(context.Background(), verifyTarget.Lease())
			return err
		}
		state := "COMPLETED"
		if !exists || size != verifyTarget.SizeBytes {
			state, err = c.store.CompleteBackupVerifyTargetContext(ctx, verifyTarget.Lease(), exists, verifyTarget.SizeBytes, size)
			if err != nil {
				return err
			}
		} else if maintenance.VerifyMode.String == db.BackupVerifyFull || (maintenance.VerifyMode.String == db.BackupVerifyBudgeted && totalRead < maintenance.ByteBudget.Int64) {
			if claimRead > 0 && claimRead+verifyTarget.SizeBytes > maxVerifyClaimBytes {
				_ = c.store.ReleaseBackupVerifyTargetClaimContext(ctx, verifyTarget.Lease())
				return errVerifyMoreWork
			}
			if err := c.packReaderSlots.Acquire(ctx); err != nil {
				_ = c.store.ReleaseBackupVerifyTargetClaimContext(context.Background(), verifyTarget.Lease())
				return err
			}
			reader, err := target.StreamDownload(ctx, "files", verifyTarget.RemotePath)
			if err != nil {
				c.packReaderSlots.Release()
				_ = c.store.ReleaseBackupVerifyTargetClaimContext(context.Background(), verifyTarget.Lease())
				// A provider/network failure is retryable maintenance work, not
				// evidence that an immutable repository pack is damaged.
				return err
			}
			var expected [sha256.Size]byte
			if len(verifyTarget.SHA256) != sha256.Size {
				_ = reader.Close()
				c.packReaderSlots.Release()
				return errors.New("invalid backup verify pack hash")
			}
			copy(expected[:], verifyTarget.SHA256)
			download := &packDownload{source: reader, hash: sha256.New()}
			validationErr := func() error {
				defer reader.Close()
				_, err := format.ValidatePack(download, expected, nil)
				return err
			}()
			c.packReaderSlots.Release()
			if validationErr != nil {
				// A changed length inside an encrypted pack also ends in EOF. The
				// checksum of a complete download tells it from a lost connection.
				changed := format.Encrypted() && download.size == verifyTarget.SizeBytes && !bytes.Equal(download.hash.Sum(nil), expected[:])
				if !changed && isRetryableVerifyReadError(validationErr) {
					_ = c.store.ReleaseBackupVerifyTargetClaimContext(context.Background(), verifyTarget.Lease())
					return validationErr
				}
				state = "DAMAGED"
				if err := c.store.MarkBackupVerifyTargetDamagedContext(ctx, verifyTarget.Lease()); err != nil {
					return err
				}
			} else {
				claimRead += verifyTarget.SizeBytes
				totalRead += verifyTarget.SizeBytes
				if err := c.store.AddBackupVerifyProcessedBytesContext(ctx, maintenance.Lease(), verifyTarget.SizeBytes); err != nil {
					return err
				}
				if err := c.store.MarkBackupVerifyTargetReadContext(ctx, verifyTarget.Lease(), verifyTarget.SizeBytes); err != nil {
					return err
				}
				if verifyTarget.PackID.Valid {
					if err := c.store.MarkBackupPacksCheckedContext(ctx, job.ID, []string{verifyTarget.PackID.String}); err != nil {
						return err
					}
				}
				state, err = c.store.CompleteBackupVerifyTargetContext(ctx, verifyTarget.Lease(), true, verifyTarget.SizeBytes, size)
				if err != nil {
					return err
				}
			}
		} else {
			state, err = c.store.CompleteBackupVerifyTargetContext(ctx, verifyTarget.Lease(), true, verifyTarget.SizeBytes, size)
			if err != nil {
				return err
			}
		}
		if state != "COMPLETED" && verifyTarget.PackID.Valid {
			if err := c.store.MarkBackupPackDamagedContext(ctx, job.ID, verifyTarget.PackID.String); err != nil {
				return err
			}
		}
		if err := c.store.AdvanceBackupVerifyCursorContext(ctx, maintenance.Lease(), verifyTarget.ID); err != nil {
			return err
		}
	}
	completed, err := c.store.CompleteBackupVerifyContext(ctx, maintenance.Lease())
	if err == nil && !completed {
		return errVerifyMoreWork
	}
	return err
}

// packDownload records the size and checksum of what was read from a pack.
type packDownload struct {
	source io.Reader
	hash   hash.Hash
	size   int64
}

func (d *packDownload) Read(p []byte) (int, error) {
	n, err := d.source.Read(p)
	_, _ = d.hash.Write(p[:n])
	d.size += int64(n)
	return n, err
}

func isRetryableVerifyReadError(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var networkErr net.Error
	return errors.As(err, &networkErr)
}

func deleteRemotePack(ctx context.Context, target packDeleterTarget, pack db.BackupPack) error {
	exists, _, err := target.FileExists(ctx, "files", pack.RemotePath)
	if err != nil {
		return err
	}
	if exists {
		return target.DeleteFile(ctx, "files", pack.RemotePath)
	}
	return nil
}

// deleteUnusedDataKeys removes wrapped data keys that no block and no active
// restore needs. The caller must hold the repository lock: a running backup
// stores its key before the first block that uses it.
func (c *Coordinator) deleteUnusedDataKeys(ctx context.Context, job *db.BackupJob, format backuprepo.Format) error {
	if !format.Encrypted() {
		return nil
	}
	return c.store.DeleteUnusedBackupDataKeysContext(ctx, job.ID)
}

// reclaimPacks deletes packs that no visible snapshot, active restore or active
// check needs. It reports whether there may be more of them. Each pack is
// reserved in the catalog first: backups no longer reuse its blocks then, and a
// later task finishes a deletion that was interrupted.
func (c *Coordinator) reclaimPacks(ctx context.Context, lease db.Lease, job *db.BackupJob, target packDeleterTarget) (bool, error) {
	const limit = 1000
	packs, err := c.store.ListBackupReclaimablePacksContext(ctx, job.ID, limit)
	if err != nil {
		return false, err
	}
	for _, pack := range packs {
		reserved, err := c.store.MarkBackupPackDeletePendingContext(ctx, lease, job.ID, pack.ID)
		if err != nil {
			return false, err
		}
		if !reserved {
			continue
		}
		if err := deleteRemotePack(ctx, target, pack); err != nil {
			return false, err
		}
		if err := c.store.MarkBackupPackDeletedContext(ctx, job.ID, pack.ID); err != nil {
			return false, err
		}
	}
	return len(packs) == limit, nil
}

func (c *Coordinator) applyRetention(ctx context.Context, lease db.Lease, job *db.BackupJob, format backuprepo.Format, target maintenanceTarget) error {
	if err := c.store.ExpireBackupSnapshotsContext(ctx, job.ID, job.RetentionCount); err != nil {
		return err
	}
	if err := c.storeCatalogCopy(ctx, job, format, target); err != nil {
		return err
	}
	more, err := c.reclaimPacks(ctx, lease, job, target)
	if err != nil {
		return err
	}
	if more {
		return c.store.EnqueueBackupMaintenanceContext(ctx, job.ID, "RETENTION")
	}
	candidate, err := c.store.FindBackupCompactionCandidateContext(ctx, job.ID)
	if err != nil {
		return err
	}
	if candidate != nil {
		// This maintenance claim holds the job advisory lock. The queued claim
		// runs only after this lock is released, so it cannot overlap retention.
		return c.store.EnqueueBackupMaintenanceContext(ctx, job.ID, "COMPACTION")
	}
	return nil
}

// packBlockRef returns the identity a pack of this format reports for a
// catalogued block: the random ID if encrypted, otherwise the content hash.
func packBlockRef(format backuprepo.Format, block db.BackupLiveBlock) (backuprepo.BlockRef, error) {
	var ref backuprepo.BlockRef
	identity, stored := ref.Hash[:], block.Hash
	if format.Encrypted() {
		identity, stored = ref.ID[:], block.PackBlockID
	}
	if copy(identity, stored) != len(identity) || len(stored) != len(identity) {
		return backuprepo.BlockRef{}, errors.New("backup live block identity is invalid")
	}
	return ref, nil
}

// compactOnePack rewrites a pack without its dead blocks. Encrypted blocks are
// copied as they are, so no key is needed, and the catalog keeps their ID and
// data key reference.
func (c *Coordinator) compactOnePack(ctx context.Context, lease db.Lease, job *db.BackupJob, format backuprepo.Format, target maintenanceTarget) error {
	pack, err := c.store.FindBackupCompactionCandidateContext(ctx, job.ID)
	if err != nil || pack == nil {
		return err
	}
	liveBlocks, err := c.store.ListBackupLiveBlocksContext(ctx, job.ID, pack.ID)
	if err != nil {
		return err
	}
	live := make(map[backuprepo.BlockRef]db.BackupLiveBlock, len(liveBlocks))
	for _, block := range liveBlocks {
		ref, err := packBlockRef(format, block)
		if err != nil {
			return err
		}
		live[ref] = block
	}
	select {
	case c.packWriterSlots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-c.packWriterSlots }()
	reader, err := target.StreamDownload(ctx, "files", pack.RemotePath)
	if err != nil {
		return err
	}
	defer reader.Close()
	var expected [sha256.Size]byte
	if len(pack.SHA256) != sha256.Size {
		return errors.New("invalid compacted pack hash")
	}
	copy(expected[:], pack.SHA256)
	entries := make([]backuprepo.StoredBlock, 0, len(liveBlocks))
	blockIDs := make([]string, 0, len(liveBlocks))
	_, err = format.ValidatePack(reader, expected, func(_ int64, entry backuprepo.StoredBlock) error {
		if block, ok := live[entry.BlockRef]; ok {
			if format.PayloadLength(block.Size) != len(entry.Payload) {
				return errors.New("backup live block size mismatch")
			}
			entries = append(entries, entry)
			blockIDs = append(blockIDs, block.ID)
		}
		return nil
	})
	if err != nil || len(entries) != len(liveBlocks) {
		return errors.New("backup compaction source pack validation failed")
	}
	var encoded bytes.Buffer
	replacement, err := format.EncodePack(&encoded, entries)
	if err != nil {
		return err
	}
	remotePath, err := repositoryPath(job.RepositoryRoot, "packs", hex.EncodeToString(replacement.ID[:])+".pack")
	if err != nil {
		return err
	}
	if err := target.CreateParentDirectories(ctx, "files", remotePath); err != nil {
		return err
	}
	if err := target.StreamUpload(ctx, "files", remotePath, bytes.NewReader(encoded.Bytes()), replacement.Size); err != nil {
		return err
	}
	exists, size, err := target.FileExists(ctx, "files", remotePath)
	if err != nil || !exists || size != replacement.Size {
		return errors.New("replacement backup pack size confirmation failed")
	}
	verified, err := target.StreamDownload(ctx, "files", remotePath)
	if err != nil {
		return err
	}
	_, validationErr := format.ValidatePack(verified, replacement.ID, nil)
	closeErr := verified.Close()
	if validationErr != nil {
		return validationErr
	}
	if closeErr != nil {
		return closeErr
	}
	locators := make([]db.BackupPackBlock, 0, len(entries))
	entryIndex := 0
	_, err = format.ValidatePack(bytes.NewReader(encoded.Bytes()), replacement.ID, func(offset int64, entry backuprepo.StoredBlock) error {
		if entryIndex >= len(entries) || entry.BlockRef != entries[entryIndex].BlockRef || !bytes.Equal(entry.Payload, entries[entryIndex].Payload) {
			return errors.New("replacement backup pack catalog mismatch")
		}
		block := live[entry.BlockRef]
		locators = append(locators, db.BackupPackBlock{Hash: block.Hash, PlaintextSize: block.Size, PayloadOffset: offset, PayloadLength: len(entry.Payload)})
		entryIndex++
		return nil
	})
	if err != nil || entryIndex != len(entries) {
		return errors.New("replacement backup pack validation failed")
	}
	if _, err := c.store.ReplaceBackupPackLocatorsContext(ctx, job.ID, pack.ID, remotePath, replacement.ID[:], replacement.Size, locators, blockIDs); err != nil {
		return err
	}
	if format.Encrypted() {
		// The old packs are deleted only after a catalog copy that no longer needs
		// them. One copy for all of them is enough, so they wait for the last.
		next, err := c.store.FindBackupCompactionCandidateContext(ctx, job.ID)
		if err != nil {
			return err
		}
		if next != nil {
			return c.store.EnqueueBackupMaintenanceContext(ctx, job.ID, "COMPACTION")
		}
		if err := c.storeCatalogCopy(ctx, job, format, target); err != nil {
			return err
		}
	}
	// An active restore or check may still read the old pack. It then stays
	// DELETE_PENDING, and the store queues RETENTION once nothing protects it.
	if _, err := c.reclaimPacks(ctx, lease, job, target); err != nil {
		return err
	}
	if next, err := c.store.FindBackupCompactionCandidateContext(ctx, job.ID); err != nil {
		return err
	} else if next != nil {
		return c.store.EnqueueBackupMaintenanceContext(ctx, job.ID, "COMPACTION")
	}
	return nil
}

func (c *Coordinator) deleteRepository(ctx context.Context, maintenance *db.BackupMaintenance, job *db.BackupJob, target catalogDeleterTarget) error {
	packs, err := c.store.ListBackupPacksForDeletionContext(ctx, job.ID, 1000)
	if err != nil {
		return err
	}
	for _, pack := range packs {
		if err := deleteRemotePack(ctx, target, pack); err != nil {
			return err
		}
		if err := c.store.MarkBackupPackDeletedContext(ctx, job.ID, pack.ID); err != nil {
			return err
		}
	}
	if len(packs) == 1000 {
		// The claim's object budget is complete. A subsequent request resumes
		// from catalog state instead of relying on a remote directory listing.
		return c.store.RetryBackupMaintenanceContext(ctx, maintenance.Lease(), "")
	}
	// Packs that a restore from an import still reads are left. The rest of the
	// repository stays until they can go as well.
	if left, err := c.store.HasBackupPacksContext(ctx, job.ID); err != nil {
		return err
	} else if left {
		return c.store.RetryBackupMaintenanceContext(ctx, maintenance.Lease(), "")
	}
	formatPath, err := repositoryPath(job.RepositoryRoot, backuprepo.MarkerName)
	if err != nil {
		return err
	}
	exists, _, err := target.FileExists(ctx, "files", formatPath)
	if err != nil {
		return err
	}
	if exists {
		// The marker goes last, so that a repeated attempt still finds the copies.
		if err := deleteCatalogCopies(ctx, target, job.RepositoryRoot); err != nil {
			return err
		}
		if err := target.DeleteFile(ctx, "files", formatPath); err != nil {
			return err
		}
	}
	deleted, err := c.store.DeleteBackupJobAfterRepositoryCleanupContext(ctx, job.ID)
	if err != nil {
		return err
	}
	if !deleted {
		return errors.New("backup repository cleanup did not finalize")
	}
	return nil
}

// Run polls until ctx is cancelled. It deliberately uses a caller-owned
// context, so stopping a worker stops both polling and any active transfer.
func (c *Coordinator) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		return errors.New("backup poll interval must be positive")
	}
	retryDelay := interval
	if retryDelay > time.Second {
		retryDelay = time.Second
	}
	for {
		if _, err := c.PollOnce(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			slog.Default().Warn("backup_poll_failed", slog.Any("error", err), slog.Duration("retry_delay", retryDelay))
			if !waitForBackupPoll(ctx, retryDelay) {
				return ctx.Err()
			}
			if retryDelay < 30*time.Second {
				retryDelay *= 2
				if retryDelay > 30*time.Second {
					retryDelay = 30 * time.Second
				}
			}
			continue
		}
		retryDelay = interval
		if retryDelay > time.Second {
			retryDelay = time.Second
		}
		if !waitForBackupPoll(ctx, interval) {
			return ctx.Err()
		}
	}
}

func waitForBackupPoll(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

type scannedFile struct {
	sourcePath   string
	relativePath string
	size         int64
	mtime        time.Time
}

type scannedDirectory struct {
	relativePath string
	mtime        time.Time
}

type pendingFile struct {
	file     scannedFile
	fileHash [sha256.Size]byte
	blockIDs []string
}

type runStats struct {
	totalFiles, totalDirs, processedFiles, failedFiles, unstableFiles int
	totalBytes, processedBytes, deduplicatedBytes                     int64
}

func (c *Coordinator) execute(ctx context.Context, job *db.BackupJob, run *db.BackupRun) {
	heartbeatCtx, cancelHeartbeat := context.WithCancel(ctx)
	heartbeatDone := make(chan struct{})
	go c.heartbeatRun(heartbeatCtx, job, run, heartbeatDone)
	defer func() {
		cancelHeartbeat()
		<-heartbeatDone
	}()
	logger := backupRunLogger(ctx, job, run)
	logger.Info("backup_run_started",
		slog.String("source_provider", job.SourceProvider),
		slog.String("target_provider", job.TargetProvider),
		slog.Int("selected_path_count", len(job.SelectedPaths)),
	)
	if job.SourceProvider == "immich" || job.TargetProvider == "immich" ||
		!storage.ProviderSupportsResourceType(job.SourceProvider, "files") ||
		!storage.ProviderSupportsResourceType(job.TargetProvider, "files") || len(job.SelectedPaths) == 0 {
		c.fail(ctx, job, run, "BACKUP_FILES_UNSUPPORTED", nil)
		return
	}
	format, err := backuprepo.FormatForVersion(job.FormatVersion)
	if err != nil {
		c.fail(ctx, job, run, backuprepo.CodeUnsupportedFormat, err)
		return
	}
	ctx = storage.WithLocalUserScope(ctx, job.UserID)
	source, target, err := c.providers(ctx, job)
	if err != nil {
		c.fail(ctx, job, run, "BACKUP_CONNECTION_FAILED", err)
		return
	}
	defer source.Close()
	defer target.Close()
	if ok, err := source.Connect(ctx); err != nil || !ok {
		if err == nil {
			err = errors.New("source connection returned unsuccessful")
		}
		c.fail(ctx, job, run, "BACKUP_CONNECTION_FAILED", err)
		return
	}
	logger.Info("backup_source_connected")
	if ok, err := target.Connect(ctx); err != nil || !ok {
		if err == nil {
			err = errors.New("target connection returned unsuccessful")
		}
		c.fail(ctx, job, run, "BACKUP_CONNECTION_FAILED", err)
		return
	}
	logger.Info("backup_target_connected")
	c.recordAccounts(ctx, job)
	if err := ensureDedicatedTarget(ctx, target, job.TargetDir, job.RepositoryID); err != nil {
		c.fail(ctx, job, run, "BACKUP_TARGET_NOT_EMPTY", err)
		return
	}
	if err := ensureFormat(ctx, format, target, job.RepositoryRoot, job.RepositoryID); err != nil {
		c.fail(ctx, job, run, "BACKUP_REPOSITORY_FORMAT_INVALID", err)
		return
	}
	logger.Info("backup_repository_validated")
	excludedRoot := ""
	sameConnection, err := c.sameBackupConnection(ctx, job)
	if err != nil {
		c.fail(ctx, job, run, "BACKUP_CONNECTION_FAILED", err)
		return
	}
	if sameConnection {
		excludedRoot = job.RepositoryRoot
	}
	files, directories, stats, err := scanFiles(ctx, source, job.SelectedPaths, excludedRoot)
	if err != nil {
		c.finishOrFail(ctx, job, run, "SCANNING", err, stats)
		return
	}
	logger.Info("backup_scan_completed",
		slog.Int("total_files", stats.totalFiles),
		slog.Int("total_directories", stats.totalDirs),
		slog.Int64("total_bytes", stats.totalBytes),
	)
	// Hold this permit from the first source read through the final flush. This
	// bounds an admitted job's pack buffer rather than merely serializing upload.
	select {
	case c.packWriterSlots <- struct{}{}:
	case <-ctx.Done():
		c.finishOrFail(ctx, job, run, "SCANNING", ctx.Err(), stats)
		return
	}
	defer func() { <-c.packWriterSlots }()
	if ok, err := c.store.TransitionBackupRunContext(ctx, job.ID, run.Generation, run.ID, "SCANNING", "RUNNING"); err != nil || !ok {
		if err == nil {
			err = errors.New("backup run changed state before transfer start")
		}
		c.fail(ctx, job, run, "BACKUP_TRANSITION_FAILED", err)
		return
	}
	run.State = "RUNNING"
	logger.Info("backup_transfer_started")
	snapshotID, err := c.store.CreateBackupSnapshotDraftContext(ctx, job.ID, run.ID, job.SelectedPaths)
	if err != nil {
		c.fail(ctx, job, run, "BACKUP_CATALOG_FAILED", err)
		return
	}

	var previousCatalog map[string]db.BackupSnapshotCatalogItem
	previousSnapshotID, err := c.store.GetLatestValidBackupSnapshotIDContext(ctx, job.ID)
	if err != nil {
		c.fail(ctx, job, run, "BACKUP_CATALOG_FAILED", err)
		return
	}
	if previousSnapshotID != "" {
		catalog, err := c.store.GetBackupSnapshotFileCatalogContext(ctx, previousSnapshotID)
		if err != nil {
			c.fail(ctx, job, run, "BACKUP_CATALOG_FAILED", err)
			return
		}
		previousCatalog = catalog
		logger.Info("backup_incremental_catalog_loaded", slog.String("snapshot_id", previousSnapshotID), slog.Int("items_count", len(catalog)))
	}

	builder := newPackBuilder(c, job, run, format, target)
	defer builder.close()
	pending := make([]pendingFile, 0, len(files))
	for _, file := range files {
		if !c.runActive(ctx, job, run, snapshotID) {
			return
		}

		// previousCatalog is nil on first-run backups; nil map lookups return false, so
		// this branch is simply skipped and every file is downloaded fresh.
		if prev, ok := previousCatalog[file.relativePath]; ok &&
			!file.mtime.IsZero() &&
			!prev.Mtime.IsZero() &&
			prev.Mtime.Equal(file.mtime) &&
			prev.SizeBytes == file.size &&
			(file.size == 0 || len(prev.BlockIDs) > 0) &&
			prev.FileSHA256 != [sha256.Size]byte{} {
			// Note: InspectResource is called per reusable file to prevent TOCTOU mutations between
			// scan/listing and reuse. For large snapshots with many unchanged files, this incurs O(N)
			// lightweight provider round-trips. Future optimization: batch-stat or conditional bypass
			// when providers guarantee stable mtimes/ETags.
			current, err := source.InspectResource(ctx, "files", file.sourcePath)
			if err == nil && sameSource(file, current) {
				pending = append(pending, pendingFile{
					file:     file,
					fileHash: prev.FileSHA256,
					blockIDs: prev.BlockIDs,
				})
				stats.deduplicatedBytes += file.size
				continue
			}
		}

		item, unstable, err := c.backupFile(ctx, job, source, file, &stats, builder)
		if err != nil {
			c.finishOrFail(ctx, job, run, "RUNNING", err, stats)
			return
		}
		if unstable {
			stats.unstableFiles++
			continue
		}
		pending = append(pending, item)
	}
	if !c.runActive(ctx, job, run, snapshotID) {
		return
	}
	if err := builder.flush(ctx); err != nil {
		c.finishOrFail(ctx, job, run, "RUNNING", err, stats)
		return
	}
	if !c.runActive(ctx, job, run, snapshotID) {
		return
	}

	batchItems := make([]db.BatchSnapshotItem, 0, len(directories)+len(pending))
	for _, directory := range directories {
		batchItems = append(batchItems, db.BatchSnapshotItem{
			RelativePath: directory.relativePath,
			IsDir:        true,
			SizeBytes:    0,
			Mtime:        directory.mtime,
			State:        "AVAILABLE",
		})
	}
	for _, item := range pending {
		resolvedBlockIDs := make([]string, len(item.blockIDs))
		for i, id := range item.blockIDs {
			resolvedBlockIDs[i] = builder.resolveBlockID(id)
		}
		batchItems = append(batchItems, db.BatchSnapshotItem{
			RelativePath: item.file.relativePath,
			IsDir:        false,
			SizeBytes:    item.file.size,
			Mtime:        item.file.mtime,
			FileSHA256:   item.fileHash[:],
			State:        "AVAILABLE",
			BlockIDs:     resolvedBlockIDs,
		})
		stats.processedFiles++
		stats.processedBytes += item.file.size
	}
	if err := c.store.BatchCreateBackupSnapshotItemsAndBlocksContext(ctx, snapshotID, batchItems); err != nil {
		c.finishOrFail(ctx, job, run, "RUNNING", errors.New("backup catalog write failed"), stats)
		return
	}
	if !c.runActive(ctx, job, run, snapshotID) {
		return
	}
	if ok, err := c.store.TransitionBackupRunContext(ctx, job.ID, run.Generation, run.ID, "RUNNING", "VERIFYING"); err != nil || !ok {
		if err == nil {
			err = errors.New("backup run changed state before verification")
		}
		c.fail(ctx, job, run, "BACKUP_TRANSITION_FAILED", err)
		return
	}
	run.State = "VERIFYING"
	logger.Info("backup_verification_started")
	if err := c.verifySnapshotSample(ctx, job, snapshotID, format, target); err != nil {
		c.fail(ctx, job, run, "BACKUP_VERIFICATION_FAILED", err)
		return
	}
	snapshotState, runState := "READY", "COMPLETED"
	if stats.unstableFiles > 0 {
		snapshotState, runState = "PARTIAL", "PARTIAL"
	}
	published, err := c.store.PublishBackupSnapshotAndFinalizeContext(ctx, job.ID, run.Generation, run.ID, snapshotID, snapshotState, runState, stats.totalFiles, stats.totalDirs, stats.totalBytes, stats.processedFiles, stats.processedBytes, stats.deduplicatedBytes, stats.unstableFiles, stats.failedFiles)
	if err != nil || !published {
		if err == nil {
			err = errors.New("backup snapshot publication lost its state claim")
		}
		c.fail(ctx, job, run, "BACKUP_PUBLICATION_FAILED", err)
		return
	}
	if runState == "PARTIAL" {
		c.audit(job, db.AuditBackupPartial)
	} else {
		c.audit(job, db.AuditBackupCompleted)
	}
	logger.Info("backup_run_completed",
		slog.String("status", runState),
		slog.Int("total_files", stats.totalFiles),
		slog.Int("processed_files", stats.processedFiles),
		slog.Int64("total_bytes", stats.totalBytes),
		slog.Int64("processed_bytes", stats.processedBytes),
		slog.Int64("deduplicated_bytes", stats.deduplicatedBytes),
		slog.Int("unstable_files", stats.unstableFiles),
	)
}

// verifySnapshotSample checks a cryptographically selected subset of packs
// before publication. Each selected pack is fully parsed, which validates its
// framing, pack ID, and every block without requiring range-read support.
func (c *Coordinator) verifySnapshotSample(ctx context.Context, job *db.BackupJob, snapshotID string, format backuprepo.Format, target packVerifierTarget) error {
	packs, err := c.store.ListBackupSnapshotPacksContext(ctx, job.ID, snapshotID)
	if err != nil {
		return err
	}
	const sampleBudget int64 = 64 * 1024 * 1024
	if len(packs) == 0 {
		return nil
	}
	start, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(len(packs))))
	if err != nil {
		return fmt.Errorf("choose backup verification sample: %w", err)
	}
	remaining := sampleBudget
	checked := make([]string, 0, len(packs))
	for step := 0; step < len(packs); step++ {
		pack := packs[(int(start.Int64())+step)%len(packs)]
		if pack.SizeBytes > remaining {
			continue
		}
		if len(pack.SHA256) != sha256.Size || pack.State != "READY" {
			c.markPackDamaged(job, pack.ID)
			return errors.New("backup pack catalog is invalid")
		}
		exists, size, err := target.FileExists(ctx, "files", pack.RemotePath)
		if err != nil || !exists || size != pack.SizeBytes {
			c.markPackDamaged(job, pack.ID)
			return errors.New("backup pack size verification failed")
		}
		reader, err := target.StreamDownload(ctx, "files", pack.RemotePath)
		if err != nil {
			c.markPackDamaged(job, pack.ID)
			return err
		}
		var expected [sha256.Size]byte
		copy(expected[:], pack.SHA256)
		_, validateErr := format.ValidatePack(reader, expected, nil)
		closeErr := reader.Close()
		if validateErr != nil || closeErr != nil {
			c.markPackDamaged(job, pack.ID)
			if validateErr != nil {
				return validateErr
			}
			return closeErr
		}
		checked = append(checked, pack.ID)
		remaining -= pack.SizeBytes
		if remaining == 0 {
			break
		}
	}
	return c.store.MarkBackupPacksCheckedContext(ctx, job.ID, checked)
}

func (c *Coordinator) runActive(ctx context.Context, job *db.BackupJob, run *db.BackupRun, snapshotID string) bool {
	active, err := c.store.BackupRunActiveContext(ctx, job.ID, run.Generation, run.ID)
	if err != nil {
		c.fail(ctx, job, run, "BACKUP_CATALOG_FAILED", err)
		return false
	}
	if !active {
		logger := backupRunLogger(ctx, job, run)
		logger.Info("backup_run_no_longer_active")
		if err := c.store.DiscardBackupSnapshotDraftContext(context.Background(), snapshotID, job.ID, run.ID); err != nil {
			logger.Warn("backup_snapshot_draft_discard_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		}
		return false
	}
	return true
}

func (c *Coordinator) heartbeatRun(ctx context.Context, job *db.BackupJob, run *db.BackupRun, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.store.TouchBackupRunContext(ctx, job.ID, run.Generation, run.ID); err != nil && ctx.Err() == nil {
				backupRunLogger(ctx, job, run).Warn("backup_run_heartbeat_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
			}
		}
	}
}

func ensureDedicatedTarget(ctx context.Context, target backupTargetLister, targetDir, repositoryID string) error {
	entries, err := target.GetDirectoryListing(ctx, "files", targetDir)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	container, err := repositoryPath(targetDir, repositoryContainer)
	if err != nil {
		return err
	}
	// Only the names count: local storage lists paths without the leading slash,
	// and Dropbox may spell the parent directories differently.
	if len(entries) != 1 || path.Base(entries[0].Path) != repositoryContainer || !entries[0].IsDir {
		return errors.New("backup target directory is not empty")
	}
	entries, err = target.GetDirectoryListing(ctx, "files", container)
	if err != nil || len(entries) != 1 {
		return errors.New("backup target directory is not dedicated")
	}
	if path.Base(entries[0].Path) != repositoryID || !entries[0].IsDir {
		return errors.New("backup target directory belongs to another repository")
	}
	return nil
}

func (c *Coordinator) providers(ctx context.Context, job *db.BackupJob) (SourceProvider, TargetProvider, error) {
	if c.providerFactory != nil {
		return c.providerFactory(ctx, job)
	}
	return c.defaultProviders(ctx, job)
}

func (c *Coordinator) defaultProviders(ctx context.Context, job *db.BackupJob) (SourceProvider, TargetProvider, error) {
	if err := c.ensureFreshOAuthToken(ctx, job, "source"); err != nil {
		return nil, nil, err
	}
	source, err := providerconn.New(c.encryptionKey, nil).Open(ctx, providerconn.Spec{
		Provider:               job.SourceProvider,
		URL:                    job.SourceURL,
		Username:               job.SourceUsername,
		PasswordEncrypted:      job.SourcePasswordEncrypted,
		MegaSessionIDEncrypted: job.SourceMegaSessionIDEncrypted.String,
		MegaMasterKeyEncrypted: job.SourceMegaMasterKeyEncrypted.String,
	})
	if err != nil {
		return nil, nil, err
	}
	target, err := c.openTarget(ctx, job)
	if err != nil {
		_ = source.Close()
		return nil, nil, err
	}
	return source, target, nil
}

func (c *Coordinator) openTarget(ctx context.Context, job *db.BackupJob) (TargetProvider, error) {
	if err := c.ensureFreshOAuthToken(ctx, job, "target"); err != nil {
		return nil, err
	}
	target, err := providerconn.New(c.encryptionKey, nil).Open(ctx, providerconn.Spec{
		Provider:               job.TargetProvider,
		URL:                    job.TargetURL,
		Username:               job.TargetUsername,
		PasswordEncrypted:      job.TargetPasswordEncrypted,
		MegaSessionIDEncrypted: job.TargetMegaSessionIDEncrypted.String,
		MegaMasterKeyEncrypted: job.TargetMegaMasterKeyEncrypted.String,
	})
	if err != nil {
		return nil, err
	}
	return target, nil
}

// recordAccounts remembers which OAuth accounts a job uses, so that credentials
// entered later can be compared with them. A run does not depend on it; the next
// one tries again.
func (c *Coordinator) recordAccounts(ctx context.Context, job *db.BackupJob) {
	if c.fetchAccount == nil {
		return
	}
	for _, side := range []struct {
		role, provider, accessEncrypted string
		recorded                        bool
	}{
		{"source", job.SourceProvider, job.SourcePasswordEncrypted, job.SourceAccountID.Valid},
		{"target", job.TargetProvider, job.TargetPasswordEncrypted, job.TargetAccountID.Valid},
	} {
		if side.recorded || !oauth.IsProvider(side.provider) {
			continue
		}
		if err := c.recordAccount(ctx, job.ID, side.role, side.provider, side.accessEncrypted); err != nil {
			observability.Logger(ctx).Warn("backup_account_not_recorded", slog.String("component", "backup"), slog.String("backup_job_id", job.ID),
				slog.String("role", side.role), observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		}
	}
}

func (c *Coordinator) recordAccount(ctx context.Context, jobID, role, provider, accessEncrypted string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	token, err := crypto.DecryptWithDomain(accessEncrypted, c.encryptionKey, crypto.DomainOAuthAccessToken)
	if err != nil {
		return err
	}
	defer crypto.ZeroString(&token)
	account, err := c.fetchAccount(ctx, provider, token)
	if err != nil {
		return err
	}
	if account.ID == "" {
		return errors.New("provider did not report an account ID")
	}
	return c.store.RecordBackupAccountContext(ctx, jobID, role, account.ID)
}

func (c *Coordinator) ensureFreshOAuthToken(ctx context.Context, job *db.BackupJob, role string) error {
	provider := job.SourceProvider
	accessEncrypted := &job.SourcePasswordEncrypted
	refreshEncrypted := &job.SourceRefreshTokenEncrypted
	expiresAt := &job.SourceTokenExpiresAt
	if role == "target" {
		provider = job.TargetProvider
		accessEncrypted = &job.TargetPasswordEncrypted
		refreshEncrypted = &job.TargetRefreshTokenEncrypted
		expiresAt = &job.TargetTokenExpiresAt
	}
	if !oauth.IsProvider(provider) || (expiresAt.Valid && time.Now().Before(expiresAt.Time.Add(-2*time.Minute))) {
		return nil
	}
	if !refreshEncrypted.Valid || refreshEncrypted.String == "" {
		return errors.New("backup OAuth refresh credential is unavailable")
	}
	expectedRefreshEnc := refreshEncrypted.String
	refresh, err := crypto.DecryptWithDomain(expectedRefreshEnc, c.encryptionKey, crypto.DomainOAuthRefreshToken)
	if err != nil {
		return fmt.Errorf("decrypt backup OAuth refresh token: %w", err)
	}
	defer crypto.ZeroString(&refresh)

	res, err := c.refresher().Refresh(ctx, oauth.OwnerRefresh{
		UserID:          job.UserID,
		Provider:        provider,
		RefreshToken:    refresh,
		Label:           "backup job " + job.ID + " " + role,
		Sink:            c.store.BackupJobTokenSink(job.ID, role),
		ExpectedRefresh: expectedRefreshEnc,
		OnLocked: func(lockCtx context.Context, target string) (oauth.LockedState, error) {
			latestJob, lerr := c.store.GetBackupJobForOwnerContext(lockCtx, job.ID, job.UserID)
			if lerr != nil || latestJob == nil {
				return oauth.LockedState{}, nil
			}
			*job = *latestJob
			if expiresAt.Valid && time.Now().Before(expiresAt.Time.Add(-2*time.Minute)) {
				return oauth.LockedState{Adopt: true, AdoptedAccess: *accessEncrypted}, nil
			}
			if refreshEncrypted.Valid && refreshEncrypted.String != "" && refreshEncrypted.String != expectedRefreshEnc {
				expectedRefreshEnc = refreshEncrypted.String
				updatedPlain, decErr := crypto.DecryptWithDomain(expectedRefreshEnc, c.encryptionKey, crypto.DomainOAuthRefreshToken)
				if decErr != nil {
					return oauth.LockedState{}, fmt.Errorf("decrypt backup OAuth refresh token: %w", decErr)
				}
				if updatedPlain != "" && updatedPlain != target {
					refresh = updatedPlain
					return oauth.LockedState{UpdatedRefreshToken: updatedPlain, ExpectedRefresh: expectedRefreshEnc}, nil
				}
				return oauth.LockedState{ExpectedRefresh: expectedRefreshEnc}, nil
			}
			return oauth.LockedState{}, nil
		},
	})
	if err != nil {
		return fmt.Errorf("refresh backup OAuth token: %w", err)
	}
	if res.Persisted != nil {
		*accessEncrypted = res.Persisted.Access
		*refreshEncrypted = res.Persisted.NullRefresh()
		*expiresAt = res.Persisted.NullExpiresAt()
	}
	if res.Adopted {
		*accessEncrypted = res.AdoptedAccess
	}
	return nil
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

func (c *Coordinator) backupFile(ctx context.Context, job *db.BackupJob, source fileBackupSource, file scannedFile, stats *runStats, builder *packBuilder) (pendingFile, bool, error) {
	// A file that changes during both attempts is deliberately omitted, rather
	// than publishing content whose recorded metadata is no longer truthful.
	for attempt := 0; attempt < 2; attempt++ {
		current, err := source.InspectResource(ctx, "files", file.sourcePath)
		if err != nil {
			return pendingFile{}, false, err
		}
		if !sameSource(file, current) {
			continue
		}
		reader, err := source.StreamDownload(ctx, "files", file.sourcePath)
		if err != nil {
			return pendingFile{}, false, err
		}
		var sha1Hasher hash.Hash
		var expectedSHA1 string
		var splitReader io.Reader = reader
		if algo, val := storage.ParseHashString(current.Hash); algo == "SHA1" && val != "" {
			sha1Hasher = sha1.New()
			expectedSHA1 = val
			splitReader = io.TeeReader(reader, sha1Hasher)
		}
		blockIDs := make([]string, 0)
		fileHash, err := backuprepo.SplitBlocks(ctx, splitReader, func(entry backuprepo.Entry) error {
			hashKey := string(entry.Hash[:])
			if blockID, found := builder.catalogBlockID(hashKey); found {
				blockIDs = append(blockIDs, blockID)
				stats.deduplicatedBytes += int64(len(entry.Data))
				return nil
			}
			if builder.hasPendingBlock(hashKey) {
				// A block can recur in a file or in another file before the
				// current pack is flushed. Keep its placeholder so every
				// ordinal can reference the one catalog entry after the flush.
				blockIDs = append(blockIDs, hashKey)
				stats.deduplicatedBytes += int64(len(entry.Data))
				return nil
			}
			blockID, found, err := c.store.FindBackupBlockContext(ctx, job.ID, entry.Hash[:])
			if err != nil {
				return err
			}
			if found {
				blockIDs = append(blockIDs, blockID)
				stats.deduplicatedBytes += int64(len(entry.Data))
				return nil
			}
			if err := builder.add(ctx, entry); err != nil {
				return err
			}
			blockIDs = append(blockIDs, hashKey)
			return nil
		})
		closeErr := reader.Close()
		if err != nil {
			return pendingFile{}, false, err
		}
		if closeErr != nil {
			return pendingFile{}, false, closeErr
		}
		if sha1Hasher != nil && !strings.EqualFold(hex.EncodeToString(sha1Hasher.Sum(nil)), expectedSHA1) {
			return pendingFile{}, false, fmt.Errorf("backup source sha1 mismatch for %s", file.relativePath)
		}
		after, err := source.InspectResource(ctx, "files", file.sourcePath)
		if err != nil {
			return pendingFile{}, false, err
		}
		if sameSource(file, after) {
			return pendingFile{file: file, fileHash: fileHash, blockIDs: blockIDs}, false, nil
		}
	}
	return pendingFile{}, true, nil
}

func sameSource(file scannedFile, resource storage.CloudResource) bool {
	return !resource.IsDir && resource.Size == file.size && resource.LastModified.Equal(file.mtime) && resource.Path == file.sourcePath
}

type packBuilder struct {
	coordinator *Coordinator
	job         *db.BackupJob
	run         *db.BackupRun
	format      backuprepo.Format
	target      packWriterTarget
	// dataKey is the run's key for an encrypted format. It is created with the
	// first new block, so a run without one leaves no unused key behind.
	dataKey     *backuprepo.DataKey
	entries     []packEntry
	encodedSize int64
	ids         map[string]string
	pending     map[string]struct{}
}

// packEntry is a block waiting for the next flush.
type packEntry struct {
	backuprepo.StoredBlock
	plaintextSize int
}

func newPackBuilder(coordinator *Coordinator, job *db.BackupJob, run *db.BackupRun, format backuprepo.Format, target packWriterTarget) *packBuilder {
	return &packBuilder{
		coordinator: coordinator,
		job:         job,
		run:         run,
		format:      format,
		target:      target,
		encodedSize: format.EmptyPackSize(),
		ids:         make(map[string]string),
		pending:     make(map[string]struct{}),
	}
}

// close drops the plaintext data key when the run ends.
func (b *packBuilder) close() { b.dataKey.Destroy() }

// ensureDataKey stores the run's wrapped data key before the key is used. The
// plaintext key never leaves this worker's memory.
func (b *packBuilder) ensureDataKey(ctx context.Context) error {
	if !b.format.Encrypted() || b.dataKey != nil {
		return nil
	}
	key, wrapped, err := backuprepo.NewDataKey(b.job.RepositoryID, b.job.EncryptionPublicKey)
	if err != nil {
		return err
	}
	if err := b.coordinator.store.CreateBackupDataKeyContext(ctx, b.job.ID, b.run.Generation, b.run.ID, key.ID(), wrapped); err != nil {
		key.Destroy()
		return fmt.Errorf("store wrapped data key: %w", err)
	}
	b.dataKey = key
	return nil
}

func (b *packBuilder) add(ctx context.Context, entry backuprepo.Entry) error {
	hashKey := string(entry.Hash[:])
	if _, found := b.pending[hashKey]; found {
		return nil
	}
	entrySize := b.format.EntrySize(entry)
	if b.encodedSize+entrySize > backuprepo.MaxPackSize && len(b.entries) > 0 {
		if err := b.flush(ctx); err != nil {
			return err
		}
	}
	if err := b.ensureDataKey(ctx); err != nil {
		return err
	}
	stored, err := b.format.SealBlock(entry, b.dataKey)
	if err != nil {
		return err
	}
	b.entries = append(b.entries, packEntry{StoredBlock: stored, plaintextSize: len(entry.Data)})
	b.pending[hashKey] = struct{}{}
	b.encodedSize += entrySize
	return nil
}

func (b *packBuilder) catalogBlockID(key string) (string, bool) {
	id, found := b.ids[key]
	return id, found
}

func (b *packBuilder) hasPendingBlock(key string) bool {
	_, found := b.pending[key]
	return found
}

// resolveBlockID replaces an unflushed block-hash placeholder with its catalog
// ID. Existing catalog IDs must pass through unchanged.
func (b *packBuilder) resolveBlockID(reference string) string {
	if id, found := b.catalogBlockID(reference); found {
		return id
	}
	return reference
}

func (b *packBuilder) flush(ctx context.Context) error {
	if len(b.entries) == 0 {
		return nil
	}
	var encoded bytes.Buffer
	stored := make([]backuprepo.StoredBlock, len(b.entries))
	for i, entry := range b.entries {
		stored[i] = entry.StoredBlock
	}
	pack, err := b.format.EncodePack(&encoded, stored)
	if err != nil {
		return err
	}
	remotePath, err := repositoryPath(b.job.RepositoryRoot, "packs", hex.EncodeToString(pack.ID[:])+".pack")
	if err != nil {
		return err
	}
	if err := b.target.CreateParentDirectories(ctx, "files", remotePath); err != nil {
		return err
	}
	if err := b.target.StreamUpload(ctx, "files", remotePath, bytes.NewReader(encoded.Bytes()), pack.Size); err != nil {
		return err
	}
	exists, size, err := b.target.FileExists(ctx, "files", remotePath)
	if err != nil || !exists || size != pack.Size {
		return errors.New("remote pack size confirmation failed")
	}
	remote, err := b.target.StreamDownload(ctx, "files", remotePath)
	if err != nil {
		return err
	}
	defer remote.Close()
	blocks := make([]db.BackupPackBlock, 0, len(b.entries))
	entryIndex := 0
	validated, err := b.format.ValidatePack(remote, pack.ID, func(offset int64, uploaded backuprepo.StoredBlock) error {
		if entryIndex >= len(b.entries) {
			return errors.New("remote pack catalog mismatch")
		}
		entry := b.entries[entryIndex]
		// Opening against the catalogued identity also compares the content hash.
		// For an encrypted format this is the last read with the data key.
		plaintext, err := b.format.OpenBlock(entry.BlockRef, uploaded.Payload, b.dataKey)
		if err != nil || len(plaintext) != entry.plaintextSize {
			return errors.New("remote pack catalog mismatch")
		}
		block := db.BackupPackBlock{Hash: entry.Hash[:], PlaintextSize: entry.plaintextSize, PayloadOffset: offset, PayloadLength: len(uploaded.Payload)}
		if b.format.Encrypted() {
			block.PackBlockID, block.DataKeyID = entry.ID[:], b.dataKey.ID()
		}
		blocks = append(blocks, block)
		entryIndex++
		return nil
	})
	if err != nil || validated.Size != pack.Size || entryIndex != len(b.entries) {
		return errors.New("remote pack validation failed")
	}
	ids, err := b.coordinator.store.RecordBackupPackAndBlocksContext(ctx, b.job.ID, remotePath, pack.ID[:], pack.Size, blocks)
	if err != nil {
		return err
	}
	for hash, id := range ids {
		b.ids[hash] = id
		delete(b.pending, hash)
	}
	b.entries = nil
	b.encodedSize = b.format.EmptyPackSize()
	return nil
}

func ensureFormat(ctx context.Context, format backuprepo.Format, target packWriterTarget, root, repositoryID string) error {
	exists, err := findMarker(ctx, format, target, root, repositoryID)
	if err != nil || exists {
		return err
	}
	marker := format.Marker(repositoryID)
	formatPath, err := repositoryPath(root, backuprepo.MarkerName)
	if err != nil {
		return err
	}
	if err := target.CreateParentDirectories(ctx, "files", formatPath); err != nil {
		return err
	}
	return target.StreamUpload(ctx, "files", formatPath, bytes.NewReader(marker), int64(len(marker)))
}

// ErrOtherRepository reports a marker that does not belong to the repository.
var ErrOtherRepository = errors.New("backup repository marker does not match")

// RepositoryReader is what FindRepository needs from a target.
type RepositoryReader = packVerifierTarget

// FindRepository reports whether the target holds the repository of a job. It
// only reads, and returns ErrOtherRepository for a marker of something else.
func FindRepository(ctx context.Context, target RepositoryReader, job *db.BackupJob) (bool, error) {
	format, err := backuprepo.FormatForVersion(job.FormatVersion)
	if err != nil {
		return false, err
	}
	return findMarker(ctx, format, target, job.RepositoryRoot, job.RepositoryID)
}

func findMarker(ctx context.Context, format backuprepo.Format, target packVerifierTarget, root, repositoryID string) (bool, error) {
	marker := format.Marker(repositoryID)
	formatPath, err := repositoryPath(root, backuprepo.MarkerName)
	if err != nil {
		return false, err
	}
	exists, size, err := target.FileExists(ctx, "files", formatPath)
	if err != nil || !exists {
		return false, err
	}
	if size != int64(len(marker)) {
		return false, ErrOtherRepository
	}
	reader, err := target.StreamDownload(ctx, "files", formatPath)
	if err != nil {
		return false, err
	}
	defer reader.Close()
	content, err := io.ReadAll(io.LimitReader(reader, int64(len(marker))+1))
	if err != nil {
		return false, fmt.Errorf("read backup repository marker: %w", err)
	}
	if !bytes.Equal(content, marker) {
		return false, ErrOtherRepository
	}
	return true, nil
}

func scanFiles(ctx context.Context, source sourceScanner, selected []string, excludedRoot string) ([]scannedFile, []scannedDirectory, runStats, error) {
	files := make([]scannedFile, 0)
	directories := make([]scannedDirectory, 0)
	seen := make(map[string]struct{})
	var dirQueue []string

	for _, root := range selected {
		if err := ctx.Err(); err != nil {
			return nil, nil, runStats{}, err
		}
		if err := safeRemotePath(root); err != nil {
			return nil, nil, runStats{}, err
		}
		if isBackupPathWithin(excludedRoot, root) {
			continue
		}
		resource, err := source.InspectResource(ctx, "files", root)
		if err != nil {
			return nil, nil, runStats{}, err
		}
		if err := safeRemotePath(resource.Path); err != nil {
			return nil, nil, runStats{}, err
		}
		if isBackupPathWithin(excludedRoot, resource.Path) {
			continue
		}
		if _, skip := resource.NonTransferableReason(); skip {
			continue
		}
		if resource.IsDir {
			if _, ok := seen["d:"+resource.Path]; !ok {
				seen["d:"+resource.Path] = struct{}{}
				relative := strings.TrimPrefix(resource.Path, "/")
				if relative != "" {
					normRel, err := backuprepo.NormalizeRelativePath(relative)
					if err != nil {
						return nil, nil, runStats{}, err
					}
					directories = append(directories, scannedDirectory{relativePath: normRel, mtime: resource.LastModified})
				}
				dirQueue = append(dirQueue, resource.Path)
			}
			continue
		}
		relative, err := backuprepo.NormalizeRelativePath(strings.TrimPrefix(resource.Path, "/"))
		if err != nil {
			return nil, nil, runStats{}, err
		}
		if _, ok := seen["f:"+relative]; ok {
			continue
		}
		seen["f:"+relative] = struct{}{}
		files = append(files, scannedFile{
			sourcePath:   resource.Path,
			relativePath: relative,
			size:         resource.Size,
			mtime:        resource.LastModified,
		})
	}

	for len(dirQueue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, runStats{}, err
		}
		currentDir := dirQueue[0]
		dirQueue = dirQueue[1:]

		children, err := source.GetDirectoryListing(ctx, "files", currentDir)
		if err != nil {
			return nil, nil, runStats{}, err
		}
		canonicalCurrentDir := canonicalBackupScanPath(currentDir)
		for _, child := range children {
			if err := safeRemotePath(child.Path); err != nil {
				return nil, nil, runStats{}, err
			}
			canonicalChildPath := canonicalBackupScanPath(child.Path)
			// A DAV Depth:1 response may include the requested collection itself,
			// sometimes with a trailing slash. It is not a descendant and must not
			// be queued again.
			if canonicalChildPath == canonicalCurrentDir {
				continue
			}
			if !isBackupPathWithin(canonicalCurrentDir, canonicalChildPath) {
				return nil, nil, runStats{}, errors.New("backup listing returned a non-child path")
			}
			if isBackupPathWithin(excludedRoot, child.Path) {
				continue
			}
			if _, skip := child.NonTransferableReason(); skip {
				continue
			}
			if child.IsDir {
				if _, ok := seen["d:"+child.Path]; ok {
					continue
				}
				seen["d:"+child.Path] = struct{}{}
				relative := strings.TrimPrefix(child.Path, "/")
				if relative != "" {
					normRel, err := backuprepo.NormalizeRelativePath(relative)
					if err != nil {
						return nil, nil, runStats{}, err
					}
					directories = append(directories, scannedDirectory{relativePath: normRel, mtime: child.LastModified})
				}
				dirQueue = append(dirQueue, child.Path)
				continue
			}
			relative, err := backuprepo.NormalizeRelativePath(strings.TrimPrefix(child.Path, "/"))
			if err != nil {
				return nil, nil, runStats{}, err
			}
			if _, ok := seen["f:"+relative]; ok {
				continue
			}
			seen["f:"+relative] = struct{}{}
			files = append(files, scannedFile{
				sourcePath:   child.Path,
				relativePath: relative,
				size:         child.Size,
				mtime:        child.LastModified,
			})
		}
	}

	stats := runStats{totalFiles: len(files), totalDirs: len(directories)}
	for _, file := range files {
		stats.totalBytes += file.size
	}
	return files, directories, stats, nil
}

func (c *Coordinator) sameBackupConnection(ctx context.Context, job *db.BackupJob) (bool, error) {
	if job.SourceProfileID.Valid && job.TargetProfileID.Valid && job.SourceProfileID.String == job.TargetProfileID.String {
		return true, nil
	}
	if oauth.IsProvider(job.SourceProvider) || oauth.IsProvider(job.TargetProvider) {
		same, err := c.store.BackupProfilesSameOAuthAccountContext(ctx, job.SourceProfileID, job.TargetProfileID)
		if err != nil || same {
			return same, err
		}
	}
	// Two access keys can lead to the same bucket.
	if job.SourceProvider == "s3" && storage.SameLocation(job.SourceProvider, job.SourceURL, "", job.TargetProvider, job.TargetURL, "") {
		return true, nil
	}
	return strings.EqualFold(job.SourceProvider, job.TargetProvider) &&
		strings.EqualFold(strings.TrimRight(job.SourceURL, "/"), strings.TrimRight(job.TargetURL, "/")) &&
		strings.EqualFold(strings.TrimSpace(job.SourceUsername), strings.TrimSpace(job.TargetUsername)), nil
}

func isBackupPathWithin(root, candidate string) bool {
	if root == "" {
		return false
	}
	return root == "/" || candidate == root || strings.HasPrefix(candidate, root+"/")
}

// canonicalBackupScanPath keeps listing validation stable across providers that
// represent collections with or without a trailing slash. It is used only for
// comparisons; the provider-supplied path is retained for subsequent I/O.
func canonicalBackupScanPath(value string) string {
	return path.Clean(value)
}

func repositoryPath(root string, parts ...string) (string, error) {
	if err := safeRemotePath(root); err != nil {
		return "", err
	}
	joined := path.Join(append([]string{root}, parts...)...)
	if err := safeRemotePath(joined); err != nil {
		return "", err
	}
	return joined, nil
}

func safeRemotePath(value string) error {
	if strings.TrimSpace(value) == "" || strings.Contains(value, "\\") {
		return errors.New("invalid backup repository path")
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == ".." {
			return errors.New("backup path escapes repository")
		}
	}
	return nil
}

func (c *Coordinator) finishOrFail(ctx context.Context, job *db.BackupJob, run *db.BackupRun, state string, err error, stats runStats) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		logger := backupRunLogger(ctx, job, run)
		logger.LogAttrs(ctx, slog.LevelInfo, "backup_run_cancelled",
			slog.String("state", state),
			observability.Error(err),
			slog.String("error_kind", observability.ErrorKind(err)),
		)
		finalized, finalizeErr := c.store.FinalizeBackupRunContext(context.Background(), job.ID, run.Generation, run.ID, state, "CANCELLED", stats.totalFiles, stats.totalBytes, stats.processedFiles, stats.processedBytes, stats.deduplicatedBytes, stats.failedFiles, nil)
		if finalizeErr != nil {
			logger.Error("backup_cancellation_persist_failed", observability.Error(finalizeErr), slog.String("error_kind", observability.ErrorKind(finalizeErr)))
		} else if !finalized {
			logger.Warn("backup_cancellation_claim_lost")
		}
		return
	}
	c.fail(ctx, job, run, failureCodeForState(state), err)
}

func (c *Coordinator) fail(ctx context.Context, job *db.BackupJob, run *db.BackupRun, code string, cause error) {
	logger := backupRunLogger(ctx, job, run)
	attrs := backupFailureAttrs(code, cause)
	attrs = append(attrs, slog.String("state", run.State))
	logger.LogAttrs(ctx, slog.LevelError, "backup_run_failed", attrs...)
	failed, err := c.store.FailBackupRunContext(context.Background(), job.ID, run.Generation, run.ID, run.State, code)
	if err != nil {
		logger.Error("backup_failure_persist_failed", observability.Error(err), slog.String("error_kind", observability.ErrorKind(err)))
		return
	}
	if !failed {
		logger.Warn("backup_failure_claim_lost")
		return
	}
	c.audit(job, db.AuditBackupFailed)
}

func failureCodeForState(state string) string {
	switch state {
	case "SCANNING":
		return "BACKUP_SCAN_FAILED"
	case "VERIFYING":
		return "BACKUP_VERIFICATION_FAILED"
	default:
		return "BACKUP_RUN_FAILED"
	}
}

func (c *Coordinator) markPackDamaged(job *db.BackupJob, packID string) {
	if err := c.store.MarkBackupPackDamagedContext(context.Background(), job.ID, packID); err == nil {
		c.audit(job, db.AuditBackupSnapshotDamaged)
	}
}

func (c *Coordinator) audit(job *db.BackupJob, action db.AuditAction) {
	if c.auditLog == nil {
		return
	}
	c.auditLog.WriteAuditLog(db.AuditEntry{
		UserID: sql.NullString{String: job.UserID, Valid: job.UserID != ""},
		Action: action,
		Target: job.ID,
	})
}
