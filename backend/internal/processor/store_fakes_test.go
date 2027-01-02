package processor

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"backend/internal/db"
)

// stubMigrationStore is a compile-time-verified concrete base for processor
// migration store test fakes. Any unoverridden method panics explicitly instead
// of dereferencing a nil embedded db.MigrationStore.
type stubMigrationStore struct{}

var _ MigrationStore = (*stubMigrationStore)(nil)

func (stubMigrationStore) GetMigration(string) (*db.Migration, error) {
	panic("unexpected call to MigrationStore.GetMigration")
}

func (stubMigrationStore) GetMigrationOwnerID(string) (string, error) {
	panic("unexpected call to MigrationStore.GetMigrationOwnerID")
}

func (stubMigrationStore) PauseMigrationForConnectionLoss(context.Context, string) (bool, error) {
	panic("unexpected call to MigrationStore.PauseMigrationForConnectionLoss")
}

func (stubMigrationStore) PauseMigrationForRateLimit(context.Context, string, time.Time) (bool, error) {
	panic("unexpected call to MigrationStore.PauseMigrationForRateLimit")
}

func (stubMigrationStore) AddLiveBytes(context.Context, string, int64) error {
	panic("unexpected call to MigrationStore.AddLiveBytes")
}

func (stubMigrationStore) ResetLiveBytes(context.Context, string) error {
	panic("unexpected call to MigrationStore.ResetLiveBytes")
}

func (stubMigrationStore) ReconcileMigrationProgress(string) error {
	panic("unexpected call to MigrationStore.ReconcileMigrationProgress")
}

func (stubMigrationStore) UpdateMigrationTaskAndProgress(context.Context, *db.Task, int, int64, int, int, int64) error {
	panic("unexpected call to MigrationStore.UpdateMigrationTaskAndProgress")
}

func (stubMigrationStore) FailMigrationForAuthentication(context.Context, *db.Task, string) (bool, error) {
	panic("unexpected call to MigrationStore.FailMigrationForAuthentication")
}

// stubTaskStore is a compile-time-verified concrete base for processor task
// store test fakes.
type stubTaskStore struct{}

var _ TaskStore = (*stubTaskStore)(nil)

func (stubTaskStore) GetTask(context.Context, string) (*db.Task, error) {
	panic("unexpected call to TaskStore.GetTask")
}

func (stubTaskStore) UpdateClaimedTaskStatus(context.Context, *db.Task) error {
	panic("unexpected call to TaskStore.UpdateClaimedTaskStatus")
}

func (stubTaskStore) TransitionClaimedTask(context.Context, db.Lease, string) error {
	panic("unexpected call to TaskStore.TransitionClaimedTask")
}

func (stubTaskStore) UpdateClaimedTaskResolvedTargetPath(context.Context, db.Lease, string) error {
	panic("unexpected call to TaskStore.UpdateClaimedTaskResolvedTargetPath")
}

func (stubTaskStore) ReserveClaimedTaskTargetPath(context.Context, db.Lease, string) (bool, error) {
	panic("unexpected call to TaskStore.ReserveClaimedTaskTargetPath")
}

func (stubTaskStore) UpdateClaimedTaskMetadata(context.Context, db.Lease, json.RawMessage) error {
	panic("unexpected call to TaskStore.UpdateClaimedTaskMetadata")
}

func (stubTaskStore) HeartbeatTaskClaim(context.Context, db.Lease) (bool, error) {
	panic("unexpected call to TaskStore.HeartbeatTaskClaim")
}

func (stubTaskStore) HeartbeatSyncTaskClaim(context.Context, db.Lease, int) (bool, error) {
	panic("unexpected call to TaskStore.HeartbeatSyncTaskClaim")
}

func (stubTaskStore) DequeueTask(context.Context, string) (*db.DequeuedTask, error) {
	panic("unexpected call to TaskStore.DequeueTask")
}

func (stubTaskStore) HasCompletedMailDuplicate(context.Context, string, string, string) (bool, error) {
	panic("unexpected call to TaskStore.HasCompletedMailDuplicate")
}

// stubSyncStore is a compile-time-verified concrete base for processor sync
// store test fakes.
type stubSyncStore struct{}

var _ SyncStore = (*stubSyncStore)(nil)

func (stubSyncStore) GetSyncJob(string) (*db.SyncJob, error) {
	panic("unexpected call to SyncStore.GetSyncJob")
}

func (stubSyncStore) UpdateSyncJobStatusForGeneration(context.Context, string, int, string, *string) error {
	panic("unexpected call to SyncStore.UpdateSyncJobStatusForGeneration")
}

func (stubSyncStore) AddSyncJobLiveBytesForGeneration(context.Context, string, int, int64) error {
	panic("unexpected call to SyncStore.AddSyncJobLiveBytesForGeneration")
}

func (stubSyncStore) IncrementSyncJobProgressForGeneration(context.Context, string, int, int, int, int, int, int64) error {
	panic("unexpected call to SyncStore.IncrementSyncJobProgressForGeneration")
}

func (stubSyncStore) UpdateClaimedSyncTaskStatus(context.Context, *db.Task) error {
	panic("unexpected call to SyncStore.UpdateClaimedSyncTaskStatus")
}

func (stubSyncStore) UpdateSyncTaskStatusAndIncrementProgress(context.Context, *db.Task, int, int, int, int, int64) error {
	panic("unexpected call to SyncStore.UpdateSyncTaskStatusAndIncrementProgress")
}

func (stubSyncStore) CancelRemainingPendingSyncTasksForGeneration(string, int) (int, error) {
	panic("unexpected call to SyncStore.CancelRemainingPendingSyncTasksForGeneration")
}

func mustNewTestProcessor(t *testing.T, cfg Config) *Processor {
	t.Helper()
	if cfg.MaxThreads == 0 {
		cfg.MaxThreads = 1
	}
	if cfg.ProviderSlots == nil {
		cfg.ProviderSlots = make(chan struct{}, cfg.MaxThreads)
	}
	p, err := NewProcessor(cfg)
	if err != nil {
		t.Fatalf("NewProcessor() error = %v", err)
	}
	return p
}
