package sync

import (
	"context"
	"time"

	"backend/internal/db"
)

type stubSyncStore struct{}

var _ SyncStore = (*stubSyncStore)(nil)

func (stubSyncStore) GetSyncJob(string) (*db.SyncJob, error) {
	panic("unexpected call to SyncStore.GetSyncJob")
}

func (stubSyncStore) GetSyncJobContext(context.Context, string) (*db.SyncJob, error) {
	panic("unexpected call to SyncStore.GetSyncJobContext")
}

func (stubSyncStore) GetSyncJobOwnerID(string) (string, error) {
	panic("unexpected call to SyncStore.GetSyncJobOwnerID")
}

func (stubSyncStore) GetSyncJobStatusAndGeneration(context.Context, string) (string, int, error) {
	panic("unexpected call to SyncStore.GetSyncJobStatusAndGeneration")
}

func (stubSyncStore) ClaimSyncJobPass(string) (int, bool, error) {
	panic("unexpected call to SyncStore.ClaimSyncJobPass")
}

func (stubSyncStore) ReleaseUnstartedSyncPass(string, int) (bool, error) {
	panic("unexpected call to SyncStore.ReleaseUnstartedSyncPass")
}

func (stubSyncStore) UpdateSyncJobTotals(string, int, int, int64) (bool, error) {
	panic("unexpected call to SyncStore.UpdateSyncJobTotals")
}

func (stubSyncStore) TransitionSyncJobToRunning(string, int) (bool, error) {
	panic("unexpected call to SyncStore.TransitionSyncJobToRunning")
}

func (stubSyncStore) TransitionSyncJobToVerifying(string, int) (bool, error) {
	panic("unexpected call to SyncStore.TransitionSyncJobToVerifying")
}

func (stubSyncStore) AbortSyncJobVerification(string, int) (bool, error) {
	panic("unexpected call to SyncStore.AbortSyncJobVerification")
}

func (stubSyncStore) FailSyncJobPass(string, int, string) (bool, error) {
	panic("unexpected call to SyncStore.FailSyncJobPass")
}

func (stubSyncStore) FinalizeSyncJobPassWithStates(string, int, string, *string, int, int, int, int, int, []*db.SyncState, []db.SyncStateDelete) (bool, error) {
	panic("unexpected call to SyncStore.FinalizeSyncJobPassWithStates")
}

func (stubSyncStore) FinalizeEmptySyncJobPassWithStates(string, int, string, *string, int, int, int, int, int, []*db.SyncState, []db.SyncStateDelete) (bool, error) {
	panic("unexpected call to SyncStore.FinalizeEmptySyncJobPassWithStates")
}

func (stubSyncStore) PauseSyncJobAndDeactivateSchedules(context.Context, string, *string) (int, bool, error) {
	panic("unexpected call to SyncStore.PauseSyncJobAndDeactivateSchedules")
}

func (stubSyncStore) ResumeSyncJobAndReactivateSchedules(context.Context, string, *string, time.Time) (bool, error) {
	panic("unexpected call to SyncStore.ResumeSyncJobAndReactivateSchedules")
}

func (stubSyncStore) DeleteSyncJobCascade(string) error {
	panic("unexpected call to SyncStore.DeleteSyncJobCascade")
}

func (stubSyncStore) ListSyncStateByJob(string) ([]db.SyncState, error) {
	panic("unexpected call to SyncStore.ListSyncStateByJob")
}

func (stubSyncStore) BulkCreateSyncTasks(context.Context, []*db.Task) error {
	panic("unexpected call to SyncStore.BulkCreateSyncTasks")
}

func (stubSyncStore) SyncJobTokenSink(string, string) db.OAuthReauthSink {
	panic("unexpected call to SyncStore.SyncJobTokenSink")
}

func (stubSyncStore) RecoverStaleSyncPasses(context.Context) ([]db.RecoveredSyncPass, error) {
	panic("unexpected call to SyncStore.RecoverStaleSyncPasses")
}

func (stubSyncStore) AdvanceRecoveredSyncSchedule(context.Context, string) error {
	panic("unexpected call to SyncStore.AdvanceRecoveredSyncSchedule")
}

type stubTaskStore struct{}

var _ TaskStore = (*stubTaskStore)(nil)

func (stubTaskStore) NotifyTaskAvailable(context.Context) error {
	panic("unexpected call to TaskStore.NotifyTaskAvailable")
}

func (stubTaskStore) DeleteNonRunningSyncTasks(context.Context, string) error {
	panic("unexpected call to TaskStore.DeleteNonRunningSyncTasks")
}

func (stubTaskStore) CountOpenSyncTasks(context.Context, string, int) (int, error) {
	panic("unexpected call to TaskStore.CountOpenSyncTasks")
}

func (stubTaskStore) CountUnverifiedSyncTasks(context.Context, string, int) (int, error) {
	panic("unexpected call to TaskStore.CountUnverifiedSyncTasks")
}

func (stubTaskStore) HasRunningSyncTasks(context.Context, string) (bool, error) {
	panic("unexpected call to TaskStore.HasRunningSyncTasks")
}

func (stubTaskStore) HasRunningSyncPassTasks(context.Context, string, int) (bool, error) {
	panic("unexpected call to TaskStore.HasRunningSyncPassTasks")
}

func (stubTaskStore) ListSyncPassTaskOutcomes(context.Context, string, int) ([]db.SyncTaskOutcome, error) {
	panic("unexpected call to TaskStore.ListSyncPassTaskOutcomes")
}
