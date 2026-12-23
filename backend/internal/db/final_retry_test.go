package db

import (
	"context"
	"testing"
)

func TestMaybeRetryFailedMigrationTasks(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx := context.Background()

	var migID string
	err := database.QueryRow(`
		INSERT INTO fixture.migrations (status, failed_retry_done)
		VALUES ('RUNNING', FALSE)
		RETURNING id::text
	`).Scan(&migID)
	if err != nil {
		t.Fatalf("failed to insert test migration: %v", err)
	}

	// Insert tasks: 1 COMPLETED, 2 terminally FAILED (next_retry_at NULL), 1 retryable FAILED (next_retry_at NOT NULL)
	_, err = database.Exec(`
		INSERT INTO fixture.tasks (migration_id, status, attempts, error_message, next_retry_at) VALUES
		($1, 'COMPLETED', 1, NULL, NULL),
		($1, 'FAILED', 3, 'network error', NULL),
		($1, 'FAILED', 3, 'timeout error', NULL),
		($1, 'FAILED', 1, 'temporary error', NOW() + INTERVAL '10 seconds')
	`, migID)
	if err != nil {
		t.Fatalf("failed to insert test tasks: %v", err)
	}

	// First call: while an active task (next_retry_at IS NOT NULL) exists,
	// maybeRetryFailedMigrationTasks MUST NOT claim final retry.
	requeuedActive, err := maybeRetryFailedMigrationTasks(database, ctx, migID)
	if err != nil {
		t.Fatalf("maybeRetryFailedMigrationTasks call with active task returned error: %v", err)
	}
	if requeuedActive {
		t.Fatalf("expected requeuedActive=false while active task exists, got true")
	}

	var flagDoneBefore bool
	if err := database.QueryRow(`SELECT failed_retry_done FROM migrations WHERE id = $1`, migID).Scan(&flagDoneBefore); err != nil {
		t.Fatalf("failed to read failed_retry_done: %v", err)
	}
	if flagDoneBefore {
		t.Fatalf("expected failed_retry_done=false while active task exists")
	}

	// Mark the active task as COMPLETED so no active tasks remain.
	_, err = database.Exec(`UPDATE tasks SET status = 'COMPLETED', next_retry_at = NULL WHERE migration_id = $1 AND error_message = 'temporary error'`, migID)
	if err != nil {
		t.Fatalf("failed to complete active task: %v", err)
	}

	// Second call: no active tasks remain -> should claim final retry and requeue 2 terminal failed tasks
	requeued, err := maybeRetryFailedMigrationTasks(database, ctx, migID)
	if err != nil {
		t.Fatalf("maybeRetryFailedMigrationTasks call returned error: %v", err)
	}
	if !requeued {
		t.Fatalf("expected requeued=true, got false")
	}

	// Verify migration flag failed_retry_done is now true
	var flagDone bool
	if err := database.QueryRow(`SELECT failed_retry_done FROM migrations WHERE id = $1`, migID).Scan(&flagDone); err != nil {
		t.Fatalf("failed to read failed_retry_done: %v", err)
	}
	if !flagDone {
		t.Fatalf("expected failed_retry_done=true")
	}

	// Verify task statuses
	var pendingCount, failedCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM tasks WHERE migration_id = $1 AND status = 'PENDING' AND attempts = 0`, migID).Scan(&pendingCount); err != nil {
		t.Fatalf("failed to count PENDING tasks: %v", err)
	}
	if pendingCount != 2 {
		t.Fatalf("expected 2 PENDING tasks with attempts=0, got %d", pendingCount)
	}

	if err := database.QueryRow(`SELECT COUNT(*) FROM tasks WHERE migration_id = $1 AND status = 'FAILED'`, migID).Scan(&failedCount); err != nil {
		t.Fatalf("failed to count FAILED tasks: %v", err)
	}
	if failedCount != 0 {
		t.Fatalf("expected 0 remaining FAILED tasks, got %d", failedCount)
	}

	// Third call: should return requeued=false (already claimed, no infinite loop)
	requeuedAgain, err := maybeRetryFailedMigrationTasks(database, ctx, migID)
	if err != nil {
		t.Fatalf("maybeRetryFailedMigrationTasks subsequent call returned error: %v", err)
	}
	if requeuedAgain {
		t.Fatalf("expected requeuedAgain=false, got true")
	}
}

func TestTransitionResetsFailedRetryDoneFlag(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx := context.Background()

	var migID string
	err := database.QueryRow(`
		INSERT INTO fixture.migrations (status, failed_retry_done)
		VALUES ('INDEXING', TRUE)
		RETURNING id::text
	`).Scan(&migID)
	if err != nil {
		t.Fatalf("failed to insert test migration: %v", err)
	}

	// Transition INDEXING -> RUNNING should reset failed_retry_done to false
	if err := transitionMigrationIndexingToRunning(database, migID); err != nil {
		t.Fatalf("transitionMigrationIndexingToRunning error: %v", err)
	}

	var flagDone bool
	if err := database.QueryRow(`SELECT failed_retry_done FROM migrations WHERE id = $1`, migID).Scan(&flagDone); err != nil {
		t.Fatalf("failed to read failed_retry_done: %v", err)
	}
	if flagDone {
		t.Fatalf("expected failed_retry_done=false after transition to RUNNING")
	}

	// Now set status to COMPLETED and failed_retry_done to true
	_, err = database.Exec(`UPDATE migrations SET status = 'COMPLETED', failed_retry_done = TRUE WHERE id = $1`, migID)
	if err != nil {
		t.Fatalf("failed to update migration status: %v", err)
	}

	// resetFailedTasksForRetry should also reset failed_retry_done to false
	_, err = database.Exec(`INSERT INTO fixture.tasks (migration_id, status) VALUES ($1, 'FAILED')`, migID)
	if err != nil {
		t.Fatalf("failed to insert task: %v", err)
	}

	if _, err := resetFailedTasksForRetry(database, ctx, migID); err != nil {
		t.Fatalf("resetFailedTasksForRetry error: %v", err)
	}

	if err := database.QueryRow(`SELECT failed_retry_done FROM migrations WHERE id = $1`, migID).Scan(&flagDone); err != nil {
		t.Fatalf("failed to read failed_retry_done: %v", err)
	}
	if flagDone {
		t.Fatalf("expected failed_retry_done=false after resetFailedTasksForRetry")
	}
}
