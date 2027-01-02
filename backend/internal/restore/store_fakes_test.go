package restore

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"backend/internal/db"
)

// stubStore is a compile-time-verified concrete base for restore coordinator
// store test fakes. Any unoverridden method panics explicitly instead of
// dereferencing a nil embedded db.RestoreStore.
type stubStore struct{}

var _ Store = (*stubStore)(nil)

func (stubStore) GetBackupRepositoryConnectionContext(context.Context, string) (*db.BackupRepositoryConnection, error) {
	panic("unexpected call to Store.GetBackupRepositoryConnectionContext")
}
func (stubStore) BackupRepositoryTokenSink(string) db.OAuthTokenSink {
	panic("unexpected call to Store.BackupRepositoryTokenSink")
}
func (stubStore) UpdateBackupRepositoryMegaSessionContext(context.Context, string, string, string) error {
	panic("unexpected call to Store.UpdateBackupRepositoryMegaSessionContext")
}
func (stubStore) ClaimNextQueuedRestoreRunForWorkerContext(context.Context, string) (*db.RestoreJob, *db.RestoreRun, error) {
	panic("unexpected call to Store.ClaimNextQueuedRestoreRunForWorkerContext")
}
func (stubStore) PlanRestoreRunContext(context.Context, *db.RestoreJob, *db.RestoreRun, []db.RestoreTargetPath) (bool, error) {
	panic("unexpected call to Store.PlanRestoreRunContext")
}
func (stubStore) FailRestoreRunPlanningContext(context.Context, *db.RestoreRun, string) (bool, error) {
	panic("unexpected call to Store.FailRestoreRunPlanningContext")
}
func (stubStore) RecoverStaleRestorePlanningContext(context.Context) error {
	panic("unexpected call to Store.RecoverStaleRestorePlanningContext")
}
func (stubStore) ClaimNextRestorePreviewForWorkerContext(context.Context, string) (*db.RestorePreview, error) {
	panic("unexpected call to Store.ClaimNextRestorePreviewForWorkerContext")
}
func (stubStore) RenewRestorePreviewLeaseContext(context.Context, string, int, string) (bool, error) {
	panic("unexpected call to Store.RenewRestorePreviewLeaseContext")
}
func (stubStore) CompleteRestorePreviewWithStatsFencedContext(context.Context, string, int, string, db.RestorePreviewStats) (bool, error) {
	panic("unexpected call to Store.CompleteRestorePreviewWithStatsFencedContext")
}
func (stubStore) FailRestorePreviewFencedContext(context.Context, string, int, string, string) error {
	panic("unexpected call to Store.FailRestorePreviewFencedContext")
}
func (stubStore) ExpireRestorePreviewsContext(context.Context) error {
	panic("unexpected call to Store.ExpireRestorePreviewsContext")
}
func (stubStore) ListRestorePreviewItemsContext(context.Context, *db.RestorePreview) ([]db.RestorePreviewItem, error) {
	panic("unexpected call to Store.ListRestorePreviewItemsContext")
}
func (stubStore) FinalizeCompletedRestoreRunsContext(context.Context) (int, error) {
	panic("unexpected call to Store.FinalizeCompletedRestoreRunsContext")
}
func (stubStore) FinalizeCancellingRestoreRunsContext(context.Context) (int, error) {
	panic("unexpected call to Store.FinalizeCancellingRestoreRunsContext")
}
func (stubStore) ClaimNextRestoreItemForWorkerContext(context.Context, string) (*db.RestoreItem, error) {
	panic("unexpected call to Store.ClaimNextRestoreItemForWorkerContext")
}
func (stubStore) HeartbeatRestoreItemContext(context.Context, db.Lease, string, string) (db.RestoreClaimState, error) {
	panic("unexpected call to Store.HeartbeatRestoreItemContext")
}
func (stubStore) CancelRestoreItemContext(context.Context, db.Lease, string) error {
	panic("unexpected call to Store.CancelRestoreItemContext")
}
func (stubStore) RecoverStaleRestoreItemsContext(context.Context) (int64, error) {
	panic("unexpected call to Store.RecoverStaleRestoreItemsContext")
}
func (stubStore) SkipBlockedRestoreItemsContext(context.Context) (int64, error) {
	panic("unexpected call to Store.SkipBlockedRestoreItemsContext")
}
func (stubStore) ListRestoreItemBlocksContext(context.Context, string, string) ([]db.RestoreItemBlock, error) {
	panic("unexpected call to Store.ListRestoreItemBlocksContext")
}
func (stubStore) GetRestoreRunDataKeysContext(context.Context, string) (db.RestoreDataKeys, error) {
	panic("unexpected call to Store.GetRestoreRunDataKeysContext")
}
func (stubStore) SetRestoreItemTargetPathContext(context.Context, db.Lease, string, string) error {
	panic("unexpected call to Store.SetRestoreItemTargetPathContext")
}
func (stubStore) SetRestoreDirectoryTargetPathContext(context.Context, db.Lease, string, string, string) error {
	panic("unexpected call to Store.SetRestoreDirectoryTargetPathContext")
}
func (stubStore) ReserveRestoreTargetPathContext(context.Context, db.Lease, string, string, string) (bool, error) {
	panic("unexpected call to Store.ReserveRestoreTargetPathContext")
}
func (stubStore) CompleteRestoreItemContext(context.Context, db.Lease, string, int64, string) (bool, error) {
	panic("unexpected call to Store.CompleteRestoreItemContext")
}
func (stubStore) CompleteRestoreDirectoryContext(context.Context, db.Lease, string) error {
	panic("unexpected call to Store.CompleteRestoreDirectoryContext")
}
func (stubStore) WarnRestoreItemContext(context.Context, db.Lease, string, string) error {
	panic("unexpected call to Store.WarnRestoreItemContext")
}
func (stubStore) RetryRestoreItemContext(context.Context, db.Lease, string, string) (bool, error) {
	panic("unexpected call to Store.RetryRestoreItemContext")
}
func (stubStore) PauseRestoreRunForRateLimitContext(context.Context, db.Lease, string, time.Time) (bool, error) {
	panic("unexpected call to Store.PauseRestoreRunForRateLimitContext")
}
func (stubStore) ResumeDueRateLimitedRestoreRunsContext(context.Context, time.Time) (int, error) {
	return 0, nil
}
func (stubStore) FailRestoreItemContext(context.Context, db.Lease, string, string) error {
	panic("unexpected call to Store.FailRestoreItemContext")
}
func (stubStore) FailRestoreRunContext(context.Context, db.Lease, string, string) error {
	panic("unexpected call to Store.FailRestoreRunContext")
}
func (stubStore) SkipRestoreItemContext(context.Context, db.Lease, string, string) error {
	panic("unexpected call to Store.SkipRestoreItemContext")
}
func (stubStore) GetRestoreRunTargetConnectionContext(context.Context, string) (*db.RestoreRunTargetConnection, error) {
	panic("unexpected call to Store.GetRestoreRunTargetConnectionContext")
}
func (stubStore) GetRestoreRunCredentialSnapshotContext(context.Context, string) (string, sql.NullString, sql.NullTime, error) {
	panic("unexpected call to Store.GetRestoreRunCredentialSnapshotContext")
}
func (stubStore) RestoreRunTokenSink(string) db.OAuthTokenSink {
	panic("unexpected call to Store.RestoreRunTokenSink")
}
func (stubStore) UpdateRestoreRunMegaSessionContext(context.Context, string, string, string) error {
	panic("unexpected call to Store.UpdateRestoreRunMegaSessionContext")
}

func mustNewTestCoordinator(t *testing.T, cfg Config) *Coordinator {
	t.Helper()
	if cfg.Store == nil {
		cfg.Store = &stubStore{}
	}
	if cfg.OAuthLocker == nil {
		cfg.OAuthLocker = stubLocker{}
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
