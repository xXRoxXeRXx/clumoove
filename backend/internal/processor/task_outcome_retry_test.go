package processor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"backend/internal/claim"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/queue"
	"backend/internal/storage"

	"github.com/lib/pq"
)

var errDatabaseDown = &net.OpError{Op: "dial", Err: errors.New("connection refused")}

// outageDB is one task row behind a database that can be unreachable. Its writes
// are fenced like the real ones.
type outageDB struct {
	task      db.Task
	jobStatus string
	// loadsFailUntil and writesFailUntil end the outage for GetTask and the writes.
	loadsFailUntil, writesFailUntil time.Time
	// takenOverAt is when another worker claims the task.
	takenOverAt time.Time
	// writeErr is returned instead of errDatabaseDown.
	writeErr error
	// hang makes calls during the outage wait for their context.
	hang bool
	// losesAnswer makes failing job writes take effect all the same.
	losesAnswer bool
	loads       int
	writes      int
	failedCount int
	releasedAt  time.Time
}

func (d *outageDB) outage(ctx context.Context, until time.Time) error {
	if !d.takenOverAt.IsZero() && !time.Now().Before(d.takenOverAt) {
		d.task.ClaimEpoch, d.takenOverAt = d.task.ClaimEpoch+1, time.Time{}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !time.Now().Before(until) {
		return nil
	}
	if d.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	if d.writeErr != nil {
		return d.writeErr
	}
	return errDatabaseDown
}

func (d *outageDB) write(ctx context.Context, t *db.Task) error {
	d.writes++
	if err := d.outage(ctx, d.writesFailUntil); err != nil {
		return err
	}
	if d.task.Status != "RUNNING" || d.task.ClaimEpoch != t.ClaimEpoch {
		return sql.ErrNoRows
	}
	d.task = *t
	d.releasedAt = time.Now()
	return nil
}

func (d *outageDB) heartbeat(ctx context.Context, lease db.Lease) (bool, error) {
	if err := d.outage(ctx, d.writesFailUntil); err != nil {
		return false, err
	}
	return d.task.Status == "RUNNING" && d.task.ClaimEpoch == lease.Epoch, nil
}

func (d *outageDB) setJobStatus(ctx context.Context, status string) error {
	err := d.outage(ctx, d.writesFailUntil)
	if err == nil || d.losesAnswer {
		d.jobStatus = status
	}
	return err
}

type outageTasks struct {
	stubTaskStore
	*outageDB
}

func (s outageTasks) GetTask(ctx context.Context, _ string) (*db.Task, error) {
	s.loads++
	if err := s.outage(ctx, s.loadsFailUntil); err != nil {
		return nil, err
	}
	task := s.task
	return &task, nil
}
func (s outageTasks) UpdateClaimedTaskStatus(ctx context.Context, t *db.Task) error {
	return s.write(ctx, t)
}
func (s outageTasks) HeartbeatTaskClaim(ctx context.Context, lease db.Lease) (bool, error) {
	return s.heartbeat(ctx, lease)
}
func (s outageTasks) HeartbeatSyncTaskClaim(ctx context.Context, lease db.Lease, _ int) (bool, error) {
	return s.heartbeat(ctx, lease)
}

type outageMigrations struct {
	stubMigrationStore
	*outageDB
	provider, refreshToken string
}

func (s outageMigrations) GetMigration(id string) (*db.Migration, error) {
	return &db.Migration{ID: id, Status: s.jobStatus, SourceProvider: "nextcloud", TargetProvider: s.provider,
		TargetRefreshTokenEncrypted: sql.NullString{String: s.refreshToken, Valid: s.refreshToken != ""}}, nil
}
func (s outageMigrations) PauseMigrationForConnectionLoss(ctx context.Context, _ string) (bool, error) {
	if s.jobStatus != "RUNNING" {
		return false, s.outage(ctx, s.writesFailUntil)
	}
	err := s.setJobStatus(ctx, "PAUSED_CONNECTION_LOSS")
	return err == nil, err
}
func (s outageMigrations) UpdateMigrationTaskAndProgress(ctx context.Context, t *db.Task, _ int, _ int64, _, failed int, _ int64) error {
	err := s.write(ctx, t)
	if err == nil {
		s.failedCount += failed
	}
	return err
}

// The refresher loads the job with these. They always fail.
func (outageMigrations) GetMigrationContext(context.Context, string) (*db.Migration, error) {
	return nil, errDatabaseDown
}
func (outageMigrations) TokenSink(string, string) db.OAuthReauthSink { return nil }

type outageSyncs struct {
	stubSyncStore
	*outageDB
}

func (s outageSyncs) GetSyncJob(string) (*db.SyncJob, error) {
	return newSyncFailureJob(s.jobStatus), nil
}
func (s outageSyncs) UpdateClaimedSyncTaskStatus(ctx context.Context, t *db.Task) error {
	return s.write(ctx, t)
}
func (s outageSyncs) UpdateSyncTaskStatusAndIncrementProgress(ctx context.Context, t *db.Task, _, _, _, failed int, _ int64) error {
	err := s.write(ctx, t)
	if err == nil {
		s.failedCount += failed
	}
	return err
}
func (s outageSyncs) UpdateSyncJobStatusForGeneration(ctx context.Context, _ string, _ int, status string, _ *string) error {
	return s.setJobStatus(ctx, status)
}

// forBothTaskKinds runs test in a bubble with a fake clock for a migration task and
// for a sync task. fail runs the failure handler.
func forBothTaskKinds(t *testing.T, test func(t *testing.T, d *outageDB, p *Processor, fail func(context.Context, error))) {
	for _, kind := range []string{"migration", "sync"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := &outageDB{task: *newSyncFailureTask(), jobStatus: "RUNNING"}
				p := mustNewTestProcessor(t, Config{
					Tasks:      outageTasks{outageDB: d},
					Migrations: outageMigrations{outageDB: d, provider: "nextcloud"},
					Syncs:      outageSyncs{outageDB: d},
				})
				test(t, d, p, func(ctx context.Context, err error) {
					if kind == "sync" {
						p.handleSyncTaskFailure(ctx, syncFailurePayload(), err)
						return
					}
					p.handleTaskFailure(ctx, &queue.Payload{MigrationID: "sync-1", TaskID: "task-1", ClaimEpoch: 4}, err)
				})
			})
		})
	}
}

func TestTaskIsReleasedSoonAfterAnOutage(t *testing.T) {
	const outage = 3 * time.Minute
	for name, tc := range map[string]struct {
		load, hang   bool
		err          error
		attempts     int
		wantStatus   string
		wantAttempts int
		wantFailed   int
	}{
		"failing GetTask, lost claim":          {load: true, err: claim.ErrLost, wantStatus: "PENDING"},
		"failing status update, lost claim":    {err: claim.ErrLost, wantStatus: "PENDING"},
		"hanging GetTask, lost claim":          {load: true, hang: true, err: claim.ErrLost, wantStatus: "PENDING"},
		"hanging status update, lost claim":    {hang: true, err: claim.ErrLost, wantStatus: "PENDING"},
		"failing GetTask, other failure":       {load: true, err: errors.New("hiccup"), wantStatus: "FAILED", wantAttempts: 1},
		"failing status update, other failure": {err: errors.New("hiccup"), wantStatus: "FAILED", wantAttempts: 1},
		"failing status update, last attempt":  {err: errors.New("hiccup"), attempts: 2, wantStatus: "FAILED", wantAttempts: 3, wantFailed: 1},
	} {
		t.Run(name, func(t *testing.T) {
			forBothTaskKinds(t, func(t *testing.T, d *outageDB, _ *Processor, fail func(context.Context, error)) {
				over := time.Now().Add(outage)
				if tc.load {
					d.loadsFailUntil = over
				} else {
					d.writesFailUntil = over
				}
				d.hang, d.task.Attempts = tc.hang, tc.attempts

				fail(t.Context(), tc.err)

				if d.task.Status != tc.wantStatus || d.task.Attempts != tc.wantAttempts || d.failedCount != tc.wantFailed {
					t.Errorf("task = %s after %d attempts, %d counted as failed; want %s, %d, %d",
						d.task.Status, d.task.Attempts, d.failedCount, tc.wantStatus, tc.wantAttempts, tc.wantFailed)
				}
				if late := d.releasedAt.Sub(over); late < 0 || late > outcomeRetryMaxDelay+outcomeAttemptTimeout {
					t.Errorf("released %v after the outage", late)
				}
			})
		})
	}
}

func TestOutcomeRetriesEndAfterTheirPeriod(t *testing.T) {
	forBothTaskKinds(t, func(t *testing.T, d *outageDB, _ *Processor, fail func(context.Context, error)) {
		start := time.Now()
		d.writesFailUntil = start.Add(time.Hour)
		fail(t.Context(), claim.ErrLost)
		if took := time.Since(start); took < outcomeRetryPeriod-outcomeRetryMaxDelay || took > outcomeRetryPeriod {
			t.Errorf("gave up after %v", took)
		}
	})
}

func TestOutcomeOfATaskTakenOverIsNotRecorded(t *testing.T) {
	for _, phase := range []string{"load", "status update", "job pause"} {
		t.Run(phase, func(t *testing.T) {
			forBothTaskKinds(t, func(t *testing.T, d *outageDB, p *Processor, fail func(context.Context, error)) {
				over := time.Now().Add(time.Minute)
				err := errors.New("hiccup")
				if phase == "load" {
					d.loadsFailUntil = over
				} else {
					d.writesFailUntil = over
				}
				if phase == "job pause" {
					err = errTestConnectionLost
					for i := 1; i < connLossEscalationThreshold; i++ {
						p.failures.recordConnectionLoss("sync-1", "other-task")
					}
				}
				d.takenOverAt = time.Now().Add(30 * time.Second)

				fail(t.Context(), err)

				if d.task.Status != "RUNNING" || d.task.ClaimEpoch != 5 || d.task.Attempts != 0 || d.jobStatus != "RUNNING" {
					t.Errorf("the task of the other worker or its job was changed: %+v, job %s", d.task, d.jobStatus)
				}
			})
		})
	}
}

func TestJobIsPausedAfterAnOutage(t *testing.T) {
	for _, losesAnswer := range []bool{false, true} {
		t.Run(fmt.Sprintf("answer lost %v", losesAnswer), func(t *testing.T) {
			forBothTaskKinds(t, func(t *testing.T, d *outageDB, p *Processor, fail func(context.Context, error)) {
				d.writesFailUntil = time.Now().Add(time.Minute)
				d.losesAnswer = losesAnswer
				for i := 1; i < connLossEscalationThreshold; i++ {
					p.failures.recordConnectionLoss("sync-1", "other-task")
				}
				fail(t.Context(), errTestConnectionLost)
				if d.jobStatus != "PAUSED_CONNECTION_LOSS" || d.task.Status != "PENDING" {
					t.Errorf("job = %s, task = %s; want a paused job and a released task", d.jobStatus, d.task.Status)
				}
			})
		})
	}
}

func TestShutdownEndsOutcomeRetries(t *testing.T) {
	for name, tc := range map[string]struct{ load, hang bool }{
		"failing GetTask":       {load: true},
		"failing status update": {},
		"hanging GetTask":       {load: true, hang: true},
		"hanging status update": {hang: true},
	} {
		t.Run(name, func(t *testing.T) {
			forBothTaskKinds(t, func(t *testing.T, d *outageDB, _ *Processor, fail func(context.Context, error)) {
				d.hang = tc.hang
				if tc.load {
					d.loadsFailUntil = time.Now().Add(time.Hour)
				} else {
					d.writesFailUntil = time.Now().Add(time.Hour)
				}
				ctx, cancel := context.WithCancel(t.Context())
				var stopped time.Time
				time.AfterFunc(45*time.Second, func() { stopped = time.Now(); cancel() })

				fail(ctx, errors.New("hiccup"))

				if stopped.IsZero() {
					t.Fatal("gave up before the shutdown")
				}
				if took := time.Since(stopped); took > outcomeShutdownTimeout {
					t.Errorf("the shutdown was delayed by %v", took)
				}
			})
		})
	}
}

// The context of the worker is already cancelled when an interrupted task fails.
func TestTaskIsReleasedDuringAShutdown(t *testing.T) {
	forBothTaskKinds(t, func(t *testing.T, d *outageDB, _ *Processor, fail func(context.Context, error)) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		fail(ctx, context.Canceled)
		if d.task.Status != "PENDING" || d.task.Attempts != 0 {
			t.Errorf("task = %s after %d attempts, want PENDING after 0", d.task.Status, d.task.Attempts)
		}
	})
}

func TestRejectedOutcomeIsNotRepeated(t *testing.T) {
	forBothTaskKinds(t, func(t *testing.T, d *outageDB, _ *Processor, fail func(context.Context, error)) {
		d.writesFailUntil = time.Now().Add(time.Hour)
		d.writeErr = &pq.Error{Code: "22021"}
		start := time.Now()
		fail(t.Context(), errors.New("hiccup"))
		if d.writes != 1 || time.Since(start) != 0 {
			t.Errorf("%d writes in %v, want one", d.writes, time.Since(start))
		}
	})
}

// The stub store panics if the handler fails the migration.
func TestTokenRefreshThatFailsInTheDatabaseDoesNotFailTheMigration(t *testing.T) {
	const key = "01234567890123456789012345678901"
	refreshToken, err := crypto.EncryptWithDomain("refresh", key, crypto.DomainOAuthRefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	d := &outageDB{task: *newSyncFailureTask(), jobStatus: "RUNNING"}
	migrations := outageMigrations{outageDB: d, provider: "onedrive", refreshToken: refreshToken}
	p := mustNewTestProcessor(t, Config{
		Tasks: outageTasks{outageDB: d}, Migrations: migrations,
		TokenRefresher: oauth.NewRefresher(oauth.RefresherConfig{
			Migrations: migrations, EncryptionKey: key,
			Refresh: func(context.Context, string, string) (*oauth.TokenResponse, error) {
				return nil, errors.New("unexpected refresh")
			},
		}),
	})
	p.handleTaskFailure(t.Context(), &queue.Payload{MigrationID: "mig-1", TaskID: "task-1", ClaimEpoch: 4},
		fmt.Errorf("upload to target failed: %w", storage.ErrAuth))
	if d.task.Status != "FAILED" || !d.task.NextRetryAt.Valid {
		t.Errorf("task = %+v, want a scheduled retry", d.task)
	}
}
