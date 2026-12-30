package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"testing/synctest"

	"backend/internal/claim"
	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/queue"
	"backend/internal/storage"
)

// failingCall makes the next call of one store method fail.
type failingCall struct{ name string }

func (f *failingCall) fail(name string) error {
	if f.name != name {
		return nil
	}
	f.name = ""
	return errDatabaseDown
}

type blinkTasks struct {
	outageTasks
	*failingCall
}

func (s blinkTasks) GetTask(ctx context.Context, id string) (*db.Task, error) {
	if err := s.fail("load task"); err != nil {
		return nil, err
	}
	return s.outageTasks.GetTask(ctx, id)
}
func (s blinkTasks) UpdateClaimedTaskStatus(ctx context.Context, t *db.Task) error {
	if err := s.fail("mark running"); err != nil {
		return err
	}
	return s.outageTasks.UpdateClaimedTaskStatus(ctx, t)
}
func (s blinkTasks) ReserveClaimedTaskTargetPath(context.Context, db.Lease, string) (bool, error) {
	err := s.fail("reserve path")
	return err == nil, err
}
func (s blinkTasks) UpdateClaimedTaskResolvedTargetPath(context.Context, db.Lease, string) error {
	return s.fail("store path")
}

type blinkMigrations struct {
	outageMigrations
	*failingCall
}

func (s blinkMigrations) GetMigration(id string) (*db.Migration, error) {
	if err := s.fail("load job"); err != nil {
		return nil, err
	}
	mig, err := s.outageMigrations.GetMigration(id)
	mig.ConflictStrategy = "RENAME"
	return mig, err
}
func (s blinkMigrations) UpdateMigrationTaskAndProgress(ctx context.Context, t *db.Task, files int, bytes int64, skipped, failed int, live int64) error {
	if err := s.fail("record result"); err != nil {
		return err
	}
	return s.outageMigrations.UpdateMigrationTaskAndProgress(ctx, t, files, bytes, skipped, failed, live)
}
func (blinkMigrations) AddLiveBytes(context.Context, string, int64) error { return nil }
func (blinkMigrations) ResetLiveBytes(context.Context, string) error      { return nil }

type blinkSyncs struct {
	outageSyncs
	*failingCall
}

func (s blinkSyncs) GetSyncJob(id string) (*db.SyncJob, error) {
	if err := s.fail("load job"); err != nil {
		return nil, err
	}
	return s.outageSyncs.GetSyncJob(id)
}
func (s blinkSyncs) UpdateSyncTaskStatusAndIncrementProgress(ctx context.Context, t *db.Task, files, changed, deleted, failed int, bytes int64) error {
	if err := s.fail("record result"); err != nil {
		return err
	}
	return s.outageSyncs.UpdateSyncTaskStatusAndIncrementProgress(ctx, t, files, changed, deleted, failed, bytes)
}
func (blinkSyncs) AddSyncJobLiveBytesForGeneration(context.Context, string, int, int64) error {
	return nil
}

type closeCountingProvider struct {
	*connLossProvider
	closed int
}

func (p *closeCountingProvider) Close() error { p.closed++; return nil }

func TestDatabaseOutageDoesNotCountAsConnectionLoss(t *testing.T) {
	for kind, phases := range map[string][]string{
		"migration": {"load job", "load task", "mark running", "reserve path", "store path", "record result"},
		"sync":      {"load job", "load task", "record result"},
	} {
		for _, phase := range phases {
			t.Run(kind+"/"+phase, func(t *testing.T) {
				task := *newSyncFailureTask()
				task.ResourceType, task.FilePath, task.FileSize = "files", "/a.txt", 4
				task.Metadata = json.RawMessage(`{"action":"upload"}`)
				d := &outageDB{task: task, jobStatus: "RUNNING"}
				call := &failingCall{}
				provider := &closeCountingProvider{connLossProvider: &connLossProvider{typedMemoryTransferProvider: newSyncFakeTarget(true)}}
				provider.download = []byte("data")
				p := mustNewTestProcessor(t, Config{
					Tasks:      blinkTasks{outageTasks{outageDB: d}, call},
					Migrations: blinkMigrations{outageMigrations{outageDB: d, provider: "nextcloud"}, call},
					Syncs:      blinkSyncs{outageSyncs{outageDB: d}, call},
					ProviderFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (PooledProvider, error) {
						return provider, nil
					},
				})
				pool := p.newWorkerPool()
				defer pool.Close()
				payload := &queue.Payload{TaskID: "task-1", ClaimEpoch: 4}
				if kind == "sync" {
					payload.SyncJobID = "sync-1"
				} else {
					payload.MigrationID = "sync-1"
				}
				run := func(failing string) {
					clear(provider.files)
					d.task.Status = "RUNNING"
					call.name = failing
					p.dispatchClaimedTask(t.Context(), payload, 0, pool)
					if call.name != "" {
						t.Fatalf("%q was never called", call.name)
					}
				}

				run("record result") // fills the provider pool
				for range connLossEscalationThreshold {
					run(phase)
					if d.jobStatus != "RUNNING" {
						t.Fatalf("job = %s, want it to go on", d.jobStatus)
					}
					if d.task.Status != "FAILED" || !d.task.NextRetryAt.Valid || d.task.Attempts != 0 || d.task.ErrorMessage.String != databaseOutageMessage {
						t.Fatalf("task = %+v, want a retry without a counted attempt", d.task)
					}
				}
				if provider.closed != 0 {
					t.Errorf("%d healthy provider connections were closed", provider.closed)
				}
				run("")
				if d.task.Status != "COMPLETED" {
					t.Errorf("task = %s after the outage, want COMPLETED", d.task.Status)
				}

				// A provider that is really gone still pauses the job.
				pool.Close()
				provider.down = true
				pool = p.newWorkerPool()
				for range connLossEscalationThreshold {
					run("")
				}
				if d.jobStatus != "PAUSED_CONNECTION_LOSS" {
					t.Errorf("job = %s after the provider was lost, want PAUSED_CONNECTION_LOSS", d.jobStatus)
				}
			})
		}
	}
}

func TestDatabaseErrorDecisions(t *testing.T) {
	retry := failureDecision{Action: actionRetryTask, RetryAfter: retryBackoff(1), DatabaseOutage: true}
	for name, tc := range map[string]struct {
		err  error
		want failureDecision
	}{
		"outage":                       {fmt.Errorf("load: %w", markDatabaseError(errDatabaseDown)), retry},
		"outage during token refresh":  {fmt.Errorf("refresh: %w: %w", oauth.ErrOwnerReload, errDatabaseDown), retry},
		"error of one row":             {markDatabaseError(errors.New("sql: Scan error")), failureDecision{Action: actionFailTask}},
		"provider lost during refresh": {fmt.Errorf("%w: %w", oauth.ErrProviderRefresh, errTestConnectionLost), failureDecision{Action: actionRetryTask, RetryAfter: retryBackoff(1), ConnectionLost: true}},
	} {
		t.Run(name, func(t *testing.T) {
			var failures taskFailures
			got := failures.decide(taskFailure{JobID: "job", TaskID: "task", Attempt: maxTaskAttempts, Err: tc.err})
			if got != tc.want {
				t.Errorf("decide() = %+v, want %+v", got, tc.want)
			}
			if invalidate := shouldInvalidateProviderPool(tc.err); invalidate != tc.want.ConnectionLost {
				t.Errorf("shouldInvalidateProviderPool() = %v", invalidate)
			}
		})
	}
}

func TestOutagesInARowEventuallyCountAsAttempts(t *testing.T) {
	var failures taskFailures
	outage := func(attempt int) failureDecision {
		return failures.decide(taskFailure{JobID: "job", TaskID: "task", Attempt: attempt, Err: markDatabaseError(errDatabaseDown)})
	}
	for i := 1; i <= maxUncountedOutages; i++ {
		want := failureDecision{Action: actionRetryTask, RetryAfter: retryBackoff(i), DatabaseOutage: true}
		if got := outage(1); got != want {
			t.Fatalf("outage %d: decide() = %+v, want %+v", i, got, want)
		}
	}
	if got := outage(1); got.Action != actionRetryTask || got.DatabaseOutage || got.ConnectionLost {
		t.Errorf("decide() = %+v, want a retry with a counted attempt", got)
	}
	if got := outage(maxTaskAttempts); got.Action != actionFailTask {
		t.Errorf("decide() = %+v, want the task to fail after its last attempt", got)
	}
	if got := outage(1); !got.DatabaseOutage {
		t.Errorf("decide() = %+v, want a new count after the task ended", got)
	}
}

// The renewal error is part of the lost claim and must not close the connections,
// but a provider connection that broke at the same time must.
func TestLostClaimAfterAnOutageKeepsHealthyProviderConnections(t *testing.T) {
	for name, tc := range map[string]struct {
		work           error
		wantInvalidate bool
	}{
		"cancelled work":                      {context.Canceled, false},
		"cancelled HTTP request":              {&url.Error{Op: "Put", URL: "https://cloud.example", Err: context.Canceled}, false},
		"HTTP request that reports the cause": {&url.Error{Op: "Put", URL: "https://cloud.example", Err: claim.ErrLost}, false},
		"failing database call":               {markDatabaseError(errDatabaseDown), false},
		"lost provider":                       {fmt.Errorf("upload: %w", errTestConnectionLost), true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := mustNewTestProcessor(t, Config{})
				held := p.holdTaskClaim(t.Context(), "task-1", func(context.Context) (bool, error) { return false, errDatabaseDown })
				defer held.Release()
				<-held.Context().Done()
				err := held.Explain(tc.work)
				if !errors.Is(err, claim.ErrLost) {
					t.Errorf("error = %v, want a lost claim", err)
				}
				if got := shouldInvalidateProviderPool(err); got != tc.wantInvalidate {
					t.Errorf("shouldInvalidateProviderPool() = %v, want %v", got, tc.wantInvalidate)
				}
			})
		})
	}
}
