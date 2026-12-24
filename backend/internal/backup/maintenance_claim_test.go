package backup

import (
	"context"
	"testing"
	"time"

	"backend/internal/db"
	"backend/internal/restore"
)

// stalledTarget hangs in its first deletion until the caller gives up.
type stalledTarget struct {
	*minimalBackupTarget
	reached chan struct{}
}

func (t *stalledTarget) DeleteFile(ctx context.Context, _, _ string) error {
	close(t.reached)
	<-ctx.Done()
	return ctx.Err()
}

// worker returns a worker that takes the real repository lock.
func (i *restoreTestInstallation) worker(target TargetProvider) *Coordinator {
	i.t.Helper()
	readers, err := restore.NewPackReaderLimiter(1)
	if err != nil {
		i.t.Fatal(err)
	}
	return mustNewTestCoordinator(i.t, Config{Store: db.NewBackupStore(i.DB), Locker: NewSQLAdvisoryLocker(i.DB), PackReaders: readers, ProviderFactory: targetOnly(target)})
}

// startPoll starts one poll of a worker, which ends with the test at the latest.
func (i *restoreTestInstallation) startPoll(worker *Coordinator) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := worker.PollOnce(i.t.Context())
		done <- err
	}()
	return done
}

func (i *restoreTestInstallation) wait(what string, done <-chan error) {
	i.t.Helper()
	select {
	case err := <-done:
		if err != nil {
			i.t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(20 * time.Second):
		i.t.Fatalf("%s did not end", what)
	}
}

func (i *restoreTestInstallation) requestDeletion() {
	i.t.Helper()
	if ok, err := db.NewBackupAPIStore(i.DB).RequestBackupRepositoryDeletionContext(context.Background(), i.jobID, i.userID); err != nil || !ok {
		i.t.Fatalf("request deletion = (%v, %v)", ok, err)
	}
}

func (i *restoreTestInstallation) assertRepositoryGone() {
	i.t.Helper()
	var left int
	i.scan(`SELECT (SELECT COUNT(*) FROM backup_jobs) + (SELECT COUNT(*) FROM backup_packs) + (SELECT COUNT(*) FROM backup_blocks) + (SELECT COUNT(*) FROM backup_data_keys)`, nil, &left)
	if left != 0 || len(i.repository.files) != 0 {
		i.t.Errorf("%d catalog rows and %d files left, want none", left, len(i.repository.files))
	}
}

func TestDeletionIsFinishedByAnotherWorkerWhenTheFirstOneIsKilled(t *testing.T) {
	forEachFormat(t, func(t *testing.T, version int) {
		i := newRestoreTestInstallation(t, version)
		i.backUp("a.txt", []byte("content"))
		i.maintain()
		i.requestDeletion()

		// The first worker takes the task and dies without another word.
		if task, err := db.NewBackupStore(i.DB).ClaimNextBackupMaintenanceForWorkerContext(context.Background(), "killed"); err != nil || task == nil {
			t.Fatalf("claim = (%v, %v)", task, err)
		}
		i.exec(`UPDATE backup_maintenance SET coordinator_lease_until = CURRENT_TIMESTAMP - INTERVAL '1 second' WHERE state = 'RUNNING'`)

		i.wait("second worker", i.startPoll(i.worker(i.repository)))
		i.wait("second worker", i.startPoll(i.worker(i.repository)))
		i.assertRepositoryGone()
	})
}

func TestWorkerStopsWhenItsMaintenanceClaimIsTakenOver(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	i.backUp("a.txt", []byte("content"))
	i.maintain()
	i.requestDeletion()

	target := &stalledTarget{i.repository, make(chan struct{})}
	worker := i.worker(target)
	// Well below the lease of one second set below, but long enough that a slow
	// computer does not miss two renewals in a row and lose the claim.
	worker.maintenanceRenewal = 200 * time.Millisecond
	first := i.startPoll(worker)
	select {
	case <-target.reached:
	case <-time.After(20 * time.Second):
		t.Fatal("the first worker never reached the target")
	}

	// It renews its claim while it works, so nobody else gets the task.
	i.exec(`UPDATE backup_maintenance SET coordinator_lease_until = CURRENT_TIMESTAMP + INTERVAL '1 second' WHERE state = 'RUNNING'`)
	time.Sleep(1500 * time.Millisecond)
	i.wait("idle worker", i.startPoll(i.worker(i.repository)))
	var generation int
	i.scan(`SELECT coordinator_generation FROM backup_maintenance WHERE kind = 'DELETE_REPOSITORY'`, nil, &generation)
	if generation != 1 {
		t.Fatalf("claim generation = %d, want the first worker to keep its claim", generation)
	}

	// Deactivating the user ends the claim, and the worker notices it.
	i.exec(`UPDATE backup_maintenance SET state = 'CANCELLED' WHERE kind = 'DELETE_REPOSITORY'`)
	i.wait("first worker", first)
	if len(i.repository.files) == 0 {
		t.Fatal("the first worker still deleted the repository")
	}

	i.wait("second worker", i.startPoll(i.worker(i.repository)))
	i.wait("second worker", i.startPoll(i.worker(i.repository)))
	i.assertRepositoryGone()
}

// A worker can lose its claim while it waits for the repository lock.
func TestWorkerSkipsMaintenanceItLostWhileWaitingForTheRepository(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	i.backUp("a.txt", []byte("content"))
	i.maintain()
	i.requestDeletion()
	var lockID int64
	i.scan(`SELECT lock_id FROM backup_jobs`, nil, &lockID)
	unlock, err := NewSQLAdvisoryLocker(i.DB).Lock(context.Background(), lockID)
	if err != nil {
		t.Fatal(err)
	}
	worker := i.worker(i.repository)
	worker.maintenanceRenewal = time.Hour
	waiting := i.startPoll(worker)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var blocked bool
		// pg_locks covers the whole server, on which other tests run as well.
		i.scan(`SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`, nil, &blocked)
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker does not wait for the repository lock")
		}
	}
	i.exec(`UPDATE backup_maintenance SET coordinator_generation = coordinator_generation + 1 WHERE state = 'RUNNING'`)
	unlock()
	i.wait("worker", waiting)

	var state string
	i.scan(`SELECT state FROM backup_maintenance WHERE kind = 'DELETE_REPOSITORY'`, nil, &state)
	if state != "RUNNING" || len(i.repository.files) == 0 {
		t.Errorf("task = %s with %d files left, want it untouched for its new owner", state, len(i.repository.files))
	}
}
