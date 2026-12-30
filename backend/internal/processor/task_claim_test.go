package processor

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"backend/internal/claim"
	"backend/internal/db"
)

func TestTaskRenewalPausesWhileNoBytesMove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		renewals := 0
		held := (&Processor{}).holdTaskClaim(t.Context(), "task-1", func(context.Context) (bool, error) {
			renewals++
			return true, nil
		})
		defer held.Release()

		time.Sleep(taskHeartbeatGrace + time.Second)
		synctest.Wait()
		if want := int(taskHeartbeatGrace / taskClaimRenewal); renewals != want {
			t.Fatalf("renewals within the grace period = %d, want %d", renewals, want)
		}
		before := renewals
		time.Sleep(time.Hour)
		synctest.Wait()
		if renewals != before || held.Context().Err() != nil {
			t.Fatalf("stalled transfer: %d further renewals, cause %v", renewals-before, context.Cause(held.Context()))
		}
		held.bytesMoved()
		time.Sleep(taskClaimRenewal)
		synctest.Wait()
		if renewals != before+1 {
			t.Errorf("renewals after bytes moved = %d, want 1", renewals-before)
		}
	})
}

func TestTaskStopsBeforeRecoveryCanTakeIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held := (&Processor{}).holdTaskClaim(t.Context(), "task-1", func(context.Context) (bool, error) {
			return false, errors.New("database down")
		})
		defer held.Release()
		start := time.Now()
		<-held.Context().Done()
		if stopped := time.Since(start); stopped < time.Minute || stopped >= taskLease || !claim.Lost(held.Context()) {
			t.Errorf("stopped after %v with cause %v", stopped, context.Cause(held.Context()))
		}
	})
}

type lostTaskStore struct{ transferTestTaskStore }

func (*lostTaskStore) HeartbeatTaskClaim(context.Context, db.Lease) (bool, error) { return false, nil }

func TestMigrationTransferReportsALostClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newTransferHarness([]byte("payload"), "nextcloud", "nextcloud")
		h.proc.tasks = &lostTaskStore{}
		// A provider error that would otherwise count as a failed attempt.
		h.tgt.beforeUpload = func(string) error {
			time.Sleep(taskClaimRenewal + time.Second)
			return errors.New("connection reset by peer")
		}
		if err := h.run(); !errors.Is(err, claim.ErrLost) {
			t.Fatalf("executeMigrationTransfer() error = %v, want the lost claim", err)
		}
		if len(h.migrations.updates) != 0 {
			t.Errorf("progress updates = %v, want none", h.migrations.updates)
		}
	})
}

type lostClaimMigrations struct{ stubMigrationStore }

func (lostClaimMigrations) GetMigration(string) (*db.Migration, error) {
	return &db.Migration{ID: "mig-1", Status: "RUNNING"}, nil
}

type lostClaimTasks struct {
	failureFakeTasks
	written []db.Task
}

func (s *lostClaimTasks) UpdateClaimedTaskStatus(_ context.Context, task *db.Task) error {
	s.written = append(s.written, *task)
	return nil
}

func TestALostClaimIsNotCountedAsAFailedAttempt(t *testing.T) {
	syncs := &failureFakeSyncs{job: newSyncFailureJob("RUNNING")}
	syncFailureProcessor(syncs, newSyncFailureTask()).handleSyncTaskFailure(t.Context(), syncFailurePayload(), claim.ErrLost)
	requireCalls(t, syncs.calls, "claimed:PENDING")
	if syncs.claimed[0].Attempts != 0 || syncs.claimed[0].ClaimEpoch != 4 {
		t.Errorf("sync task = %+v, want no attempt and the claim epoch of the payload", syncs.claimed[0])
	}

	tasks := &lostClaimTasks{failureFakeTasks: failureFakeTasks{task: &db.Task{ID: "task-1", Status: "RUNNING", ClaimEpoch: 7}}}
	p := mustNewTestProcessor(t, Config{Tasks: tasks, Migrations: lostClaimMigrations{}})
	p.handleTaskFailure(t.Context(), claimPayload(), claim.ErrLost)
	if len(tasks.written) != 1 || tasks.written[0].Status != "PENDING" || tasks.written[0].Attempts != 0 || tasks.written[0].ClaimEpoch != 7 {
		t.Errorf("migration task writes = %+v, want one fenced requeue", tasks.written)
	}
}
