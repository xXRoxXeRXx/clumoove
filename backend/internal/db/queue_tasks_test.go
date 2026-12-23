package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"
)

const (
	dequeueMigrationBID = "00000000-0000-0000-0000-000000000002"
	dequeueMigrationID  = "00000000-0000-0000-0000-000000000003"
	dequeueSyncJobID    = "00000000-0000-0000-0000-000000000004"
)

func TestDequeueTaskSkipsSaturatedJobToClaimNext(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	if _, err := database.Exec(`
		INSERT INTO fixture.migrations (id, status, threads) VALUES
			('00000000-0000-0000-0000-000000000001', 'RUNNING', 1),
			('00000000-0000-0000-0000-000000000002', 'RUNNING', 1);
		INSERT INTO fixture.tasks (id, migration_id, status, metadata, created_at) VALUES
			('00000000-0000-0000-0000-000000000101', '00000000-0000-0000-0000-000000000001', 'RUNNING', '{}', '2020-01-01'),
			('00000000-0000-0000-0000-000000000102', '00000000-0000-0000-0000-000000000001', 'PENDING', '{}', '2020-01-02'),
			('00000000-0000-0000-0000-000000000103', '00000000-0000-0000-0000-000000000002', 'PENDING', '{}', '2020-01-03');
	`); err != nil {
		t.Fatalf("create saturated and eligible migrations: %v", err)
	}

	claim, err := NewTaskStore(database).DequeueTask(context.Background(), "worker-1")
	if err != nil {
		t.Fatalf("dequeue after saturated migration: %v", err)
	}
	if claim == nil || claim.TaskID != "00000000-0000-0000-0000-000000000103" || claim.MigrationID != dequeueMigrationBID {
		t.Fatalf("dequeue = %+v, want pending task from migration-b", claim)
	}
}

// TestDequeueTaskSerializesMigrationCapacity uses separate PostgreSQL
// connections. A thread cap of one must permit exactly one concurrent claim.
func TestDequeueTaskSerializesMigrationCapacity(t *testing.T) {
	database := newTestDatabase(t)

	var userID, createdMigrationID string
	if err := database.QueryRow(`
		INSERT INTO fixture.users (email, password_hash, display_name)
		VALUES ('queue@example.test', 'unused', 'Queue test')
		RETURNING id
	`).Scan(&userID); err != nil {
		t.Fatalf("create migration test user: %v", err)
	}
	if err := database.QueryRow(`
		INSERT INTO fixture.migrations (
			user_id, source_url, source_username, source_password_encrypted,
			target_url, target_username, target_password_encrypted, status, threads
		) VALUES ($1, 'https://source.example', 'source', 'secret', 'https://target.example', 'target', 'secret', 'RUNNING', 1)
		RETURNING id
	`, userID).Scan(&createdMigrationID); err != nil {
		t.Fatalf("create migration: %v", err)
	}
	if _, err := database.Exec(`
		INSERT INTO fixture.tasks (migration_id, file_path, file_size, status, metadata)
		VALUES ($1, '/one', 1, 'PENDING', '{}'::jsonb), ($1, '/two', 1, 'PENDING', '{}'::jsonb)
	`, createdMigrationID); err != nil {
		t.Fatalf("create tasks: %v", err)
	}

	start := make(chan struct{})
	results := make(chan *DequeuedTask, 2)
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	for i := 0; i < 2; i++ {
		workers.Add(1)
		go func(workerID string) {
			defer workers.Done()
			<-start
			claim, err := NewTaskStore(database).DequeueTask(context.Background(), workerID)
			if err != nil {
				errs <- err
				return
			}
			results <- claim
		}(fmt.Sprintf("concurrent-migration-worker-%d", i))
	}
	close(start)
	workers.Wait()
	close(errs)
	close(results)
	for err := range errs {
		t.Errorf("concurrent dequeue: %v", err)
	}
	claims := 0
	nilClaims := 0
	for claim := range results {
		if claim != nil {
			claims++
			if claim.MigrationID != createdMigrationID || (claim.TaskID == "" || claim.ClaimEpoch != 1) {
				t.Errorf("migration claim = %+v, want a fresh task for migration %s", claim, createdMigrationID)
			}
		} else {
			nilClaims++
		}
	}
	if claims != 1 || nilClaims != 1 {
		t.Fatalf("concurrent results = %d claims, %d empty, want 1 claim and 1 empty result", claims, nilClaims)
	}
	var running int
	if err := database.QueryRow(`SELECT COUNT(*) FROM tasks WHERE migration_id = $1 AND status = 'RUNNING'`, createdMigrationID).Scan(&running); err != nil {
		t.Fatalf("count running tasks: %v", err)
	}
	if running != 1 {
		t.Fatalf("running tasks = %d, want 1", running)
	}
}

// TestDequeueTaskSerializesSyncCapacity verifies that concurrent workers cannot
// exceed a sync pass's thread cap. The generation is part of the capacity key,
// so tasks from a different pass must not affect this assertion.
func TestDequeueTaskSerializesSyncCapacity(t *testing.T) {
	database := newTestDatabase(t)

	var userID, createdSyncJobID string
	if err := database.QueryRow(`
		INSERT INTO fixture.users (email, password_hash, display_name)
		VALUES ('queue@example.test', 'unused', 'Queue test')
		RETURNING id
	`).Scan(&userID); err != nil {
		t.Fatalf("create sync test user: %v", err)
	}
	if err := database.QueryRow(`
		INSERT INTO fixture.sync_jobs (
			user_id, source_url, source_username, source_password_encrypted,
			target_url, target_username, target_password_encrypted, status, threads, run_generation
		) VALUES ($1, 'https://source.example', 'source', 'secret', 'https://target.example', 'target', 'secret', 'RUNNING', 1, 1)
		RETURNING id
	`, userID).Scan(&createdSyncJobID); err != nil {
		t.Fatalf("create sync job: %v", err)
	}
	if _, err := database.Exec(`
		INSERT INTO fixture.tasks (sync_job_id, file_path, file_size, status, metadata, pass_generation)
		VALUES ($1, '/one', 1, 'PENDING', '{}'::jsonb, 1), ($1, '/two', 1, 'PENDING', '{}'::jsonb, 1)
	`, createdSyncJobID); err != nil {
		t.Fatalf("create sync tasks: %v", err)
	}

	start := make(chan struct{})
	results := make(chan *DequeuedTask, 2)
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	for i := 0; i < 2; i++ {
		workers.Add(1)
		go func(workerID string) {
			defer workers.Done()
			<-start
			claim, err := NewTaskStore(database).DequeueTask(context.Background(), workerID)
			if err != nil {
				errs <- err
				return
			}
			results <- claim
		}(fmt.Sprintf("concurrent-sync-worker-%d", i))
	}
	close(start)
	workers.Wait()
	close(errs)
	close(results)
	for err := range errs {
		t.Errorf("concurrent dequeue: %v", err)
	}
	claims := 0
	nilClaims := 0
	for claim := range results {
		if claim != nil {
			claims++
			if claim.SyncJobID != createdSyncJobID || (claim.TaskID == "" || claim.ClaimEpoch != 1) {
				t.Errorf("sync claim = %+v, want a fresh task for sync job %s", claim, createdSyncJobID)
			}
		} else {
			nilClaims++
		}
	}
	if claims != 1 || nilClaims != 1 {
		t.Fatalf("concurrent results = %d claims, %d empty, want 1 claim and 1 empty result", claims, nilClaims)
	}
	var running int
	if err := database.QueryRow(`SELECT COUNT(*) FROM tasks WHERE sync_job_id = $1 AND pass_generation = 1 AND status = 'RUNNING'`, createdSyncJobID).Scan(&running); err != nil {
		t.Fatalf("count running tasks: %v", err)
	}
	if running != 1 {
		t.Fatalf("running tasks = %d, want 1", running)
	}
}

// TestDequeueTaskCommitsEmptyWhenCapacitySaturatesAfterCandidateLock forces a
// candidate to pass the optimistic filter, then reduces its parent capacity
// while DequeueTask waits to acquire the authoritative parent lock.
func TestDequeueTaskCommitsEmptyWhenCapacitySaturatesAfterCandidateLock(t *testing.T) {
	database := newTestDatabase(t)

	var userID, createdMigrationID, taskID string
	if err := database.QueryRow(`
		INSERT INTO fixture.users (email, password_hash, display_name)
		VALUES ('queue@example.test', 'unused', 'Queue test')
		RETURNING id
	`).Scan(&userID); err != nil {
		t.Fatalf("create capacity test user: %v", err)
	}
	if err := database.QueryRow(`
		INSERT INTO fixture.migrations (
			user_id, source_url, source_username, source_password_encrypted,
			target_url, target_username, target_password_encrypted, status, threads
		) VALUES ($1, 'https://source.example', 'source', 'secret', 'https://target.example', 'target', 'secret', 'RUNNING', 1)
		RETURNING id
	`, userID).Scan(&createdMigrationID); err != nil {
		t.Fatalf("create capacity test migration: %v", err)
	}
	if err := database.QueryRow(`
		INSERT INTO fixture.tasks (migration_id, file_path, file_size, status, metadata)
		VALUES ($1, '/capacity-race', 1, 'PENDING', '{}'::jsonb)
		RETURNING id
	`, createdMigrationID).Scan(&taskID); err != nil {
		t.Fatalf("create capacity test task: %v", err)
	}

	parentTx, err := database.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("begin parent lock transaction: %v", err)
	}
	defer func() { _ = parentTx.Rollback() }()
	var lockedMigrationID string
	if err := parentTx.QueryRow(`SELECT id FROM migrations WHERE id = $1 FOR UPDATE`, createdMigrationID).Scan(&lockedMigrationID); err != nil {
		t.Fatalf("lock migration parent: %v", err)
	}

	type dequeueResult struct {
		claim *DequeuedTask
		err   error
	}
	result := make(chan dequeueResult, 1)
	go func() {
		claim, err := NewTaskStore(database).DequeueTask(context.Background(), "capacity-race-worker")
		result <- dequeueResult{claim: claim, err: err}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		lockTx, err := database.BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatalf("begin task lock probe: %v", err)
		}
		var lockedTaskID string
		err = lockTx.QueryRow(`SELECT id FROM tasks WHERE id = $1 FOR UPDATE NOWAIT`, taskID).Scan(&lockedTaskID)
		_ = lockTx.Rollback()
		if err != nil {
			var pqErr *pq.Error
			if errors.As(err, &pqErr) && pqErr.Code == "55P03" {
				break
			}
			t.Fatalf("probe candidate task lock: %v", err)
		}
		select {
		case outcome := <-result:
			t.Fatalf("dequeue returned before parent capacity changed: claim=%+v err=%v", outcome.claim, outcome.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("dequeue did not lock the candidate task before the timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := parentTx.Exec(`UPDATE migrations SET threads = 0 WHERE id = $1`, createdMigrationID); err != nil {
		t.Fatalf("saturate migration while parent is locked: %v", err)
	}
	if err := parentTx.Commit(); err != nil {
		t.Fatalf("commit saturated migration: %v", err)
	}

	outcome := <-result
	if outcome.err != nil {
		t.Fatalf("dequeue after capacity saturation: %v", outcome.err)
	}
	if outcome.claim != nil {
		t.Fatalf("dequeue after capacity saturation = %+v, want nil", outcome.claim)
	}
	var status string
	var claimEpoch int64
	if err := database.QueryRow(`SELECT status, claim_epoch FROM tasks WHERE id = $1`, taskID).Scan(&status, &claimEpoch); err != nil {
		t.Fatalf("read unclaimed task: %v", err)
	}
	if status != "PENDING" || claimEpoch != 0 {
		t.Fatalf("task after empty dequeue = (%q, %d), want (PENDING, 0)", status, claimEpoch)
	}
}

func TestDequeueTaskConflictCopyDependency(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	if _, err := database.Exec(`
		INSERT INTO fixture.sync_jobs (id, status, threads) VALUES ('00000000-0000-0000-0000-000000000004', 'RUNNING', 1);
		INSERT INTO fixture.tasks (id, sync_job_id, file_path, resource_type, status, metadata, created_at)
		VALUES ('00000000-0000-0000-0000-000000000104', '00000000-0000-0000-0000-000000000004', '/file.txt', 'files', 'PENDING', '{"action":"conflict_copy"}', '2020-01-01');
		INSERT INTO fixture.tasks (id, sync_job_id, prerequisite_task_id, file_path, resource_type, status, metadata, created_at)
		VALUES ('00000000-0000-0000-0000-000000000105', '00000000-0000-0000-0000-000000000004', '00000000-0000-0000-0000-000000000104', '/file.txt', 'files', 'PENDING', '{"action":"upload"}', '2020-01-02');
	`); err != nil {
		t.Fatalf("insert conflict dependency tasks: %v", err)
	}

	store := NewTaskStore(database)
	claim, err := store.DequeueTask(context.Background(), "worker-1")
	if err != nil {
		t.Fatalf("dequeue conflict copy: %v", err)
	}
	if claim == nil || claim.TaskID != "00000000-0000-0000-0000-000000000104" {
		t.Fatalf("first dequeue = %+v, want conflict copy", claim)
	}

	claim, err = store.DequeueTask(context.Background(), "worker-2")
	if err != nil {
		t.Fatalf("dequeue while conflict copy running: %v", err)
	}
	if claim != nil {
		t.Fatalf("dequeue while conflict copy running = %+v, want nil", claim)
	}

	if _, err := database.Exec(`UPDATE tasks SET status = 'COMPLETED' WHERE id = '00000000-0000-0000-0000-000000000104'`); err != nil {
		t.Fatalf("complete conflict copy: %v", err)
	}
	claim, err = store.DequeueTask(context.Background(), "worker-2")
	if err != nil {
		t.Fatalf("dequeue after conflict copy completion: %v", err)
	}
	if claim == nil || claim.TaskID != "00000000-0000-0000-0000-000000000105" {
		t.Fatalf("dequeue after conflict copy completion = %+v, want upload", claim)
	}
}

func TestDequeueTaskSkipsUploadWhenConflictCopyFails(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	if _, err := database.Exec(`
		INSERT INTO fixture.sync_jobs (id, status, threads) VALUES ('00000000-0000-0000-0000-000000000004', 'RUNNING', 1);
		INSERT INTO fixture.tasks (id, sync_job_id, file_path, resource_type, status, metadata)
		VALUES ('00000000-0000-0000-0000-000000000104', '00000000-0000-0000-0000-000000000004', '/file.txt', 'files', 'FAILED', '{"action":"conflict_copy"}');
		INSERT INTO fixture.tasks (id, sync_job_id, prerequisite_task_id, file_path, resource_type, status, metadata)
		VALUES ('00000000-0000-0000-0000-000000000105', '00000000-0000-0000-0000-000000000004', '00000000-0000-0000-0000-000000000104', '/file.txt', 'files', 'PENDING', '{"action":"upload"}');
	`); err != nil {
		t.Fatalf("insert failed conflict dependency tasks: %v", err)
	}

	claim, err := NewTaskStore(database).DequeueTask(context.Background(), "worker-1")
	if err != nil {
		t.Fatalf("dequeue failed conflict dependency: %v", err)
	}
	if claim != nil {
		t.Fatalf("dequeue failed conflict dependency = %+v, want nil", claim)
	}

	var status, errorMessage string
	if err := database.QueryRow(`SELECT status, error_message FROM tasks WHERE id = '00000000-0000-0000-0000-000000000105'`).Scan(&status, &errorMessage); err != nil {
		t.Fatalf("read skipped upload: %v", err)
	}
	if status != "SKIPPED" || errorMessage != "conflict_copy prerequisite failed; upload skipped" {
		t.Fatalf("skipped upload = (%q, %q), want auditable skipped status", status, errorMessage)
	}
}

func TestDequeueTaskWaitsForRetryableConflictCopy(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	if _, err := database.Exec(`
		INSERT INTO fixture.sync_jobs (id, status, threads) VALUES ('00000000-0000-0000-0000-000000000004', 'RUNNING', 1);
		INSERT INTO fixture.tasks (id, sync_job_id, file_path, resource_type, status, metadata, next_retry_at)
		VALUES ('00000000-0000-0000-0000-000000000104', '00000000-0000-0000-0000-000000000004', '/file.txt', 'files', 'FAILED', '{"action":"conflict_copy"}', CURRENT_TIMESTAMP + INTERVAL '1 hour');
		INSERT INTO fixture.tasks (id, sync_job_id, prerequisite_task_id, file_path, resource_type, status, metadata)
		VALUES ('00000000-0000-0000-0000-000000000105', '00000000-0000-0000-0000-000000000004', '00000000-0000-0000-0000-000000000104', '/file.txt', 'files', 'PENDING', '{"action":"upload"}');
	`); err != nil {
		t.Fatalf("insert retryable conflict dependency tasks: %v", err)
	}

	store := NewTaskStore(database)
	claim, err := store.DequeueTask(context.Background(), "worker-1")
	if err != nil {
		t.Fatalf("dequeue retryable conflict dependency: %v", err)
	}
	if claim != nil {
		t.Fatalf("dequeue retryable conflict dependency = %+v, want nil", claim)
	}

	var status string
	var errorMessage sql.NullString
	if err := database.QueryRow(`SELECT status, error_message FROM tasks WHERE id = '00000000-0000-0000-0000-000000000105'`).Scan(&status, &errorMessage); err != nil {
		t.Fatalf("read pending upload: %v", err)
	}
	if status != "PENDING" || errorMessage.Valid {
		t.Fatalf("upload during prerequisite retry = (%q, %+v), want pending without skip error", status, errorMessage)
	}

	if _, err := database.Exec(`UPDATE tasks SET next_retry_at = CURRENT_TIMESTAMP - INTERVAL '1 minute' WHERE id = '00000000-0000-0000-0000-000000000104'`); err != nil {
		t.Fatalf("make conflict copy retry overdue: %v", err)
	}
	claim, err = store.DequeueTask(context.Background(), "worker-1")
	if err != nil {
		t.Fatalf("dequeue overdue retryable conflict dependency: %v", err)
	}
	if claim != nil {
		t.Fatalf("dequeue overdue retryable conflict dependency = %+v, want nil", claim)
	}
	if err := database.QueryRow(`SELECT status, error_message FROM tasks WHERE id = '00000000-0000-0000-0000-000000000105'`).Scan(&status, &errorMessage); err != nil {
		t.Fatalf("read pending upload after retry is overdue: %v", err)
	}
	if status != "PENDING" || errorMessage.Valid {
		t.Fatalf("upload after prerequisite retry is overdue = (%q, %+v), want pending without skip error", status, errorMessage)
	}

	if _, err := database.Exec(`UPDATE tasks SET status = 'COMPLETED', next_retry_at = NULL WHERE id = '00000000-0000-0000-0000-000000000104'`); err != nil {
		t.Fatalf("complete retried conflict copy: %v", err)
	}
	claim, err = store.DequeueTask(context.Background(), "worker-2")
	if err != nil {
		t.Fatalf("dequeue after retried conflict copy completion: %v", err)
	}
	if claim == nil || claim.TaskID != "00000000-0000-0000-0000-000000000105" {
		t.Fatalf("dequeue after retried conflict copy completion = %+v, want upload", claim)
	}
}

func TestDequeueTaskUsesOnlyDirectPrerequisite(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	if _, err := database.Exec(`
		INSERT INTO fixture.sync_jobs (id, status, threads) VALUES ('00000000-0000-0000-0000-000000000004', 'RUNNING', 1);
		INSERT INTO fixture.tasks (id, sync_job_id, file_path, resource_type, status, metadata) VALUES
			('00000000-0000-0000-0000-000000000104', '00000000-0000-0000-0000-000000000004', '/file.txt', 'files', 'COMPLETED', '{"action":"conflict_copy"}'),
			('00000000-0000-0000-0000-000000000106', '00000000-0000-0000-0000-000000000004', '/file.txt', 'files', 'PENDING', '{"action":"conflict_copy"}');
		INSERT INTO fixture.tasks (id, sync_job_id, prerequisite_task_id, file_path, resource_type, status, metadata)
		VALUES ('00000000-0000-0000-0000-000000000105', '00000000-0000-0000-0000-000000000004', '00000000-0000-0000-0000-000000000106', '/file.txt', 'files', 'PENDING', '{"action":"upload"}');
	`); err != nil {
		t.Fatalf("insert direct prerequisite tasks: %v", err)
	}

	claim, err := NewTaskStore(database).DequeueTask(context.Background(), "worker-1")
	if err != nil {
		t.Fatalf("dequeue direct prerequisite: %v", err)
	}
	if claim == nil || claim.TaskID != "00000000-0000-0000-0000-000000000106" {
		t.Fatalf("dequeue = %+v, want the pending direct prerequisite", claim)
	}
}

func TestDequeueTaskClaimsTaskWithoutConflictDependency(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	if _, err := database.Exec(`
		INSERT INTO fixture.migrations (id, status, threads) VALUES ('00000000-0000-0000-0000-000000000003', 'RUNNING', 1);
		INSERT INTO fixture.tasks (id, migration_id, status, metadata)
		VALUES ('00000000-0000-0000-0000-000000000106', '00000000-0000-0000-0000-000000000003', 'PENDING', '{"action":"upload"}');
	`); err != nil {
		t.Fatalf("insert ordinary upload task: %v", err)
	}

	store := NewTaskStore(database)
	claim, err := store.DequeueTask(context.Background(), "worker-1")
	if err != nil {
		t.Fatalf("dequeue ordinary upload: %v", err)
	}
	if claim == nil || claim.TaskID != "00000000-0000-0000-0000-000000000106" || claim.ClaimEpoch != 1 {
		t.Fatalf("dequeue ordinary upload = %+v, want ordinary-upload", claim)
	}
	if _, err := database.Exec(`UPDATE tasks SET status = 'PENDING', worker_hash = NULL WHERE id = '00000000-0000-0000-0000-000000000106'`); err != nil {
		t.Fatalf("reset task for reclaim: %v", err)
	}
	claim, err = store.DequeueTask(context.Background(), "worker-2")
	if err != nil {
		t.Fatalf("reclaim ordinary upload: %v", err)
	}
	if claim == nil || claim.TaskID != "00000000-0000-0000-0000-000000000106" || claim.ClaimEpoch != 2 {
		t.Fatalf("reclaimed ordinary upload = %+v, want claim epoch 2", claim)
	}
}

func TestDequeueTaskSyncTasksWaitForRunning(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	if _, err := database.Exec(`
		INSERT INTO fixture.sync_jobs (id, status, threads) VALUES ('00000000-0000-0000-0000-000000000004', 'INDEXING', 1);
		INSERT INTO fixture.tasks (id, sync_job_id, status) VALUES ('00000000-0000-0000-0000-000000000107', '00000000-0000-0000-0000-000000000004', 'PENDING');
	`); err != nil {
		t.Fatalf("insert indexing sync task: %v", err)
	}

	store := NewTaskStore(database)
	claim, err := store.DequeueTask(context.Background(), "worker-1")
	if err != nil {
		t.Fatalf("dequeue while indexing: %v", err)
	}
	if claim != nil {
		t.Fatalf("dequeue while indexing = %+v, want nil", claim)
	}

	var status string
	if err := database.QueryRow(`SELECT status FROM tasks WHERE id = '00000000-0000-0000-0000-000000000107'`).Scan(&status); err != nil {
		t.Fatalf("read task status: %v", err)
	}
	if status != "PENDING" {
		t.Fatalf("task status while indexing = %q, want PENDING", status)
	}

	if _, err := database.Exec(`UPDATE sync_jobs SET status = 'RUNNING' WHERE id = '00000000-0000-0000-0000-000000000004'`); err != nil {
		t.Fatalf("set sync job running: %v", err)
	}
	claim, err = store.DequeueTask(context.Background(), "worker-1")
	if err != nil {
		t.Fatalf("dequeue while running: %v", err)
	}
	if claim == nil || claim.TaskID != "00000000-0000-0000-0000-000000000107" || claim.SyncJobID != dequeueSyncJobID {
		t.Fatalf("dequeue while running = %+v, want sync task", claim)
	}
}

func TestDequeueTaskMigrationTasksMayRunWhileIndexing(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	if _, err := database.Exec(`
		INSERT INTO fixture.migrations (id, status, threads) VALUES ('00000000-0000-0000-0000-000000000003', 'INDEXING', 1);
		INSERT INTO fixture.tasks (id, migration_id, status) VALUES ('00000000-0000-0000-0000-000000000108', '00000000-0000-0000-0000-000000000003', 'PENDING');
	`); err != nil {
		t.Fatalf("insert indexing migration task: %v", err)
	}

	claim, err := NewTaskStore(database).DequeueTask(context.Background(), "worker-1")
	if err != nil {
		t.Fatalf("dequeue while indexing: %v", err)
	}
	if claim == nil || claim.TaskID != "00000000-0000-0000-0000-000000000108" || claim.MigrationID != dequeueMigrationID {
		t.Fatalf("dequeue while indexing = %+v, want migration task", claim)
	}
}
