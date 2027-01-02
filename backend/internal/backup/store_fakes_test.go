package backup

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"backend/internal/db"
)

type noopAdvisoryLocker struct{}

func (noopAdvisoryLocker) Lock(context.Context, int64) (func(), error) {
	return func() {}, nil
}

// stubStore is a compile-time-verified concrete base for backup coordinator
// store test fakes. Any unoverridden method panics explicitly instead of
// dereferencing a nil embedded db.BackupStore.
type stubStore struct{}

var _ Store = (*stubStore)(nil)

func (stubStore) ClaimNextQueuedBackupRunContext(context.Context) (*db.BackupJob, *db.BackupRun, error) {
	panic("unexpected call to Store.ClaimNextQueuedBackupRunContext")
}
func (stubStore) RecoverStaleBackupRunsContext(context.Context) (int, error) {
	panic("unexpected call to Store.RecoverStaleBackupRunsContext")
}
func (stubStore) TouchBackupRunContext(context.Context, string, int, string) (bool, error) {
	panic("unexpected call to Store.TouchBackupRunContext")
}
func (stubStore) BackupRunActiveContext(context.Context, string, int, string) (bool, error) {
	panic("unexpected call to Store.BackupRunActiveContext")
}
func (stubStore) TransitionBackupRunContext(context.Context, string, int, string, string, string) (bool, error) {
	panic("unexpected call to Store.TransitionBackupRunContext")
}
func (stubStore) PauseBackupRunForRateLimitContext(context.Context, string, int, string, string, time.Time, int, int64, int, int64, int64, int) (bool, error) {
	panic("unexpected call to Store.PauseBackupRunForRateLimitContext")
}
func (stubStore) ResumeDueRateLimitedBackupRunsContext(context.Context, time.Time) (int, error) {
	return 0, nil
}
func (stubStore) FinalizeBackupRunContext(context.Context, string, int, string, string, string, int, int64, int, int64, int64, int, *string) (bool, error) {
	panic("unexpected call to Store.FinalizeBackupRunContext")
}
func (stubStore) FailBackupRunContext(context.Context, string, int, string, string, string) (bool, error) {
	panic("unexpected call to Store.FailBackupRunContext")
}
func (stubStore) GetBackupJobForOwnerContext(context.Context, string, string) (*db.BackupJob, error) {
	panic("unexpected call to Store.GetBackupJobForOwnerContext")
}
func (stubStore) BackupJobTokenSink(string, string) db.OAuthTokenSink {
	panic("unexpected call to Store.BackupJobTokenSink")
}
func (stubStore) BackupProfilesSameOAuthAccountContext(context.Context, sql.NullString, sql.NullString) (bool, error) {
	panic("unexpected call to Store.BackupProfilesSameOAuthAccountContext")
}
func (stubStore) RecordBackupAccountContext(context.Context, string, string, string) error {
	panic("unexpected call to Store.RecordBackupAccountContext")
}
func (stubStore) DeleteBackupJobAfterRepositoryCleanupContext(context.Context, string) (bool, error) {
	panic("unexpected call to Store.DeleteBackupJobAfterRepositoryCleanupContext")
}
func (stubStore) CreateBackupSnapshotDraftContext(context.Context, string, string, db.StringArray) (string, error) {
	panic("unexpected call to Store.CreateBackupSnapshotDraftContext")
}
func (stubStore) DiscardBackupSnapshotDraftContext(context.Context, string, string, string) error {
	panic("unexpected call to Store.DiscardBackupSnapshotDraftContext")
}
func (stubStore) GetLatestValidBackupSnapshotIDContext(context.Context, string) (string, error) {
	panic("unexpected call to Store.GetLatestValidBackupSnapshotIDContext")
}
func (stubStore) GetBackupSnapshotFileCatalogContext(context.Context, string) (map[string]db.BackupSnapshotCatalogItem, error) {
	panic("unexpected call to Store.GetBackupSnapshotFileCatalogContext")
}
func (stubStore) FindBackupBlockContext(context.Context, string, []byte) (string, bool, error) {
	panic("unexpected call to Store.FindBackupBlockContext")
}
func (stubStore) CreateBackupDataKeyContext(context.Context, string, int, string, string, []byte) error {
	panic("unexpected call to Store.CreateBackupDataKeyContext")
}
func (stubStore) RecordBackupPackAndBlocksContext(context.Context, string, string, []byte, int64, []db.BackupPackBlock) (map[string]string, error) {
	panic("unexpected call to Store.RecordBackupPackAndBlocksContext")
}
func (stubStore) BatchCreateBackupSnapshotItemsAndBlocksContext(context.Context, string, []db.BatchSnapshotItem) error {
	panic("unexpected call to Store.BatchCreateBackupSnapshotItemsAndBlocksContext")
}
func (stubStore) PublishBackupSnapshotAndFinalizeContext(context.Context, string, int, string, string, string, string, int, int, int64, int, int64, int64, int, int) (bool, error) {
	panic("unexpected call to Store.PublishBackupSnapshotAndFinalizeContext")
}
func (stubStore) ExpireBackupSnapshotsContext(context.Context, string, int) error {
	panic("unexpected call to Store.ExpireBackupSnapshotsContext")
}
func (stubStore) GetBackupKeysContext(context.Context, string, string) (*db.BackupKeys, error) {
	panic("unexpected call to Store.GetBackupKeysContext")
}
func (stubStore) ExportBackupCatalogContext(context.Context, string, func(db.BackupCatalogRecord) error) (int, error) {
	panic("unexpected call to Store.ExportBackupCatalogContext")
}
func (stubStore) GetBackupCatalogCopyContext(context.Context, string) (db.BackupCatalogCopy, bool, error) {
	return db.BackupCatalogCopy{}, false, nil
}
func (stubStore) ConfirmBackupCatalogCopiesContext(context.Context, string, []byte) error {
	panic("unexpected call to Store.ConfirmBackupCatalogCopiesContext")
}
func (stubStore) RecordBackupCatalogCopyContext(context.Context, string, db.BackupCatalogCopy) error {
	panic("unexpected call to Store.RecordBackupCatalogCopyContext")
}
func (stubStore) GetBackupImportCopiesContext(context.Context, string) (db.BackupImportCopies, error) {
	panic("unexpected call to Store.GetBackupImportCopiesContext")
}
func (stubStore) ImportBackupCatalogContext(context.Context, db.Lease, string, func(*db.BackupCatalogRecord) error) error {
	panic("unexpected call to Store.ImportBackupCatalogContext")
}
func (stubStore) FailBackupImportContext(context.Context, db.Lease, string, string) error {
	panic("unexpected call to Store.FailBackupImportContext")
}
func (stubStore) EnqueueBackupMaintenanceContext(context.Context, string, string) error {
	panic("unexpected call to Store.EnqueueBackupMaintenanceContext")
}
func (stubStore) ClaimNextBackupMaintenanceForWorkerContext(context.Context, string) (*db.BackupMaintenance, error) {
	panic("unexpected call to Store.ClaimNextBackupMaintenanceForWorkerContext")
}
func (stubStore) RenewBackupMaintenanceContext(context.Context, db.Lease) (bool, error) {
	panic("unexpected call to Store.RenewBackupMaintenanceContext")
}
func (stubStore) IsBackupMaintenanceCancellingContext(context.Context, string) (bool, error) {
	panic("unexpected call to Store.IsBackupMaintenanceCancellingContext")
}
func (stubStore) CompleteBackupMaintenanceContext(context.Context, db.Lease) error {
	panic("unexpected call to Store.CompleteBackupMaintenanceContext")
}
func (stubStore) RetryBackupMaintenanceContext(context.Context, db.Lease, string) error {
	panic("unexpected call to Store.RetryBackupMaintenanceContext")
}
func (stubStore) ListBackupSnapshotPacksContext(context.Context, string, string) ([]db.BackupPack, error) {
	panic("unexpected call to Store.ListBackupSnapshotPacksContext")
}
func (stubStore) ListBackupPacksForDeletionContext(context.Context, string, int) ([]db.BackupPack, error) {
	panic("unexpected call to Store.ListBackupPacksForDeletionContext")
}
func (stubStore) HasBackupPacksContext(context.Context, string) (bool, error) {
	panic("unexpected call to Store.HasBackupPacksContext")
}
func (stubStore) ListBackupReclaimablePacksContext(context.Context, string, int) ([]db.BackupPack, error) {
	panic("unexpected call to Store.ListBackupReclaimablePacksContext")
}
func (stubStore) ListBackupLiveBlocksContext(context.Context, string, string) ([]db.BackupLiveBlock, error) {
	panic("unexpected call to Store.ListBackupLiveBlocksContext")
}
func (stubStore) FindBackupCompactionCandidateContext(context.Context, string) (*db.BackupPack, error) {
	panic("unexpected call to Store.FindBackupCompactionCandidateContext")
}
func (stubStore) ReplaceBackupPackLocatorsContext(context.Context, string, string, string, []byte, int64, []db.BackupPackBlock, []string) (string, error) {
	panic("unexpected call to Store.ReplaceBackupPackLocatorsContext")
}
func (stubStore) MarkBackupPackDeletePendingContext(context.Context, db.Lease, string, string) (bool, error) {
	panic("unexpected call to Store.MarkBackupPackDeletePendingContext")
}
func (stubStore) MarkBackupPackDeletedContext(context.Context, string, string) error {
	panic("unexpected call to Store.MarkBackupPackDeletedContext")
}
func (stubStore) DeleteUnusedBackupDataKeysContext(context.Context, string) error {
	panic("unexpected call to Store.DeleteUnusedBackupDataKeysContext")
}
func (stubStore) MarkBackupPacksCheckedContext(context.Context, string, []string) error {
	panic("unexpected call to Store.MarkBackupPacksCheckedContext")
}
func (stubStore) MarkBackupPackDamagedContext(context.Context, string, string) error {
	panic("unexpected call to Store.MarkBackupPackDamagedContext")
}
func (stubStore) SnapshotBackupVerifyTargetsContext(context.Context, db.Lease, string) error {
	panic("unexpected call to Store.SnapshotBackupVerifyTargetsContext")
}
func (stubStore) ClaimNextBackupVerifyTargetContext(context.Context, string, string) (*db.BackupVerifyTarget, error) {
	panic("unexpected call to Store.ClaimNextBackupVerifyTargetContext")
}
func (stubStore) ReleaseBackupVerifyTargetClaimContext(context.Context, db.Lease) error {
	panic("unexpected call to Store.ReleaseBackupVerifyTargetClaimContext")
}
func (stubStore) CompleteBackupVerifyTargetContext(context.Context, db.Lease, bool, int64, int64) (string, error) {
	panic("unexpected call to Store.CompleteBackupVerifyTargetContext")
}
func (stubStore) MarkBackupVerifyTargetReadContext(context.Context, db.Lease, int64) error {
	panic("unexpected call to Store.MarkBackupVerifyTargetReadContext")
}
func (stubStore) MarkBackupVerifyTargetDamagedContext(context.Context, db.Lease) error {
	panic("unexpected call to Store.MarkBackupVerifyTargetDamagedContext")
}
func (stubStore) AdvanceBackupVerifyCursorContext(context.Context, db.Lease, string) error {
	panic("unexpected call to Store.AdvanceBackupVerifyCursorContext")
}
func (stubStore) AddBackupVerifyProcessedBytesContext(context.Context, db.Lease, int64) error {
	panic("unexpected call to Store.AddBackupVerifyProcessedBytesContext")
}
func (stubStore) CompleteBackupVerifyContext(context.Context, db.Lease) (bool, error) {
	panic("unexpected call to Store.CompleteBackupVerifyContext")
}

func mustNewTestCoordinator(t *testing.T, cfg Config) *Coordinator {
	t.Helper()
	if cfg.Store == nil {
		cfg.Store = &stubStore{}
	}
	if cfg.OAuthLocker == nil {
		cfg.OAuthLocker = stubLocker{}
	}
	if cfg.MaxPackWriters == 0 {
		cfg.MaxPackWriters = 1
	}
	if cfg.Locker == nil {
		cfg.Locker = noopAdvisoryLocker{}
	}
	if cfg.EncryptionKey == "" {
		cfg.EncryptionKey = "test-key"
	}
	c, err := NewCoordinator(cfg)
	if err != nil {
		t.Fatalf("NewCoordinator() error = %v", err)
	}
	return c
}
