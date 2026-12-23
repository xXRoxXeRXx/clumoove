package db

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func TestChecksumMismatchRetryKeepsMigrationRunnableUntilRecopyIsVerified(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx := context.Background()
	if _, err := database.Exec(`INSERT INTO fixture.migrations (id, status) VALUES ($1, 'VERIFYING')`, testMigrationID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO fixture.tasks (id, migration_id, status, file_size) VALUES ($1, $2, 'COMPLETED', 42)`, testTaskID, testMigrationID); err != nil {
		t.Fatal(err)
	}

	generation, claimed, err := claimMigrationVerification(database, ctx, testMigrationID)
	if err != nil || !claimed {
		t.Fatalf("claim = (%d, %v, %v)", generation, claimed, err)
	}
	retryAt := time.Now().Add(time.Minute)
	wrote, err := markMigrationTaskChecksumMismatchWhileVerifying(database, ctx, &Task{
		ID:           testTaskID,
		ErrorMessage: sql.NullString{String: "checksum mismatch", Valid: true},
		NextRetryAt:  sql.NullTime{Time: retryAt, Valid: true},
		TargetHash:   sql.NullString{String: "SHA1:wrong", Valid: true},
	}, generation)
	if err != nil || !wrote {
		t.Fatalf("mark mismatch = (%v, %v), want (true, nil)", wrote, err)
	}

	if got := migrationStatus(t, database, testMigrationID); got != "RUNNING" {
		t.Fatalf("status immediately after scheduling checksum retry = %q, want RUNNING", got)
	}
	if err := reconcileMigrationProgressUnfenced(database, testMigrationID); err != nil {
		t.Fatalf("reconcile scheduled retry: %v", err)
	}
	if got := migrationStatus(t, database, testMigrationID); got != "RUNNING" {
		t.Fatalf("status after reconciling checksum retry = %q, want RUNNING", got)
	}
	var notificationCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM notification_events WHERE migration_id = $1`, testMigrationID).Scan(&notificationCount); err != nil {
		t.Fatal(err)
	}
	if notificationCount != 0 {
		t.Fatalf("notifications after scheduling retry = %d, want 0", notificationCount)
	}

	// This is the retry scheduler's transition, followed by a successful re-copy.
	if _, err := database.Exec(`UPDATE tasks SET status = 'PENDING', next_retry_at = NULL WHERE id = $1`, testTaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE tasks SET status = 'RUNNING' WHERE id = $1`, testTaskID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE tasks SET status = 'COMPLETED', checksum_verified = FALSE WHERE id = $1`, testTaskID); err != nil {
		t.Fatal(err)
	}
	if err := reconcileMigrationProgressUnfenced(database, testMigrationID); err != nil {
		t.Fatal(err)
	}
	if got := migrationStatus(t, database, testMigrationID); got != "VERIFYING" {
		t.Fatalf("status after re-copy = %q, want VERIFYING", got)
	}

	generation, claimed, err = claimMigrationVerification(database, ctx, testMigrationID)
	if err != nil || !claimed {
		t.Fatalf("claim re-copy verification = (%d, %v, %v)", generation, claimed, err)
	}
	if wrote, err := markMigrationTaskChecksumVerifiedWhileVerifying(database, ctx, testTaskID, "SHA1:correct", generation); err != nil || !wrote {
		t.Fatalf("mark re-copy verified = (%v, %v), want (true, nil)", wrote, err)
	}
	if reconciled, err := reconcileMigrationProgressWhileVerifying(database, testMigrationID, generation); err != nil || !reconciled {
		t.Fatalf("reconcile verified re-copy = (%v, %v), want (true, nil)", reconciled, err)
	}
	if got := migrationStatus(t, database, testMigrationID); got != "COMPLETED" {
		t.Fatalf("final status = %q, want COMPLETED", got)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM notification_events WHERE migration_id = $1`, testMigrationID).Scan(&notificationCount); err != nil {
		t.Fatal(err)
	}
	if notificationCount != 1 {
		t.Fatalf("terminal notifications = %d, want 1", notificationCount)
	}
}

func TestChecksumMismatchWithoutRetryStaysVerifyingUntilTerminalReconciliation(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx := context.Background()
	if _, err := database.Exec(`INSERT INTO fixture.migrations (id, status) VALUES ($1, 'VERIFYING')`, testMigrationID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO fixture.tasks (id, migration_id, status, file_size) VALUES ($1, $2, 'COMPLETED', 42)`, testTaskID, testMigrationID); err != nil {
		t.Fatal(err)
	}

	generation, claimed, err := claimMigrationVerification(database, ctx, testMigrationID)
	if err != nil || !claimed {
		t.Fatalf("claim = (%d, %v, %v)", generation, claimed, err)
	}
	wrote, err := markMigrationTaskChecksumMismatchWhileVerifying(database, ctx, &Task{
		ID:           testTaskID,
		ErrorMessage: sql.NullString{String: "permanent checksum mismatch", Valid: true},
		TargetHash:   sql.NullString{String: "SHA1:wrong", Valid: true},
	}, generation)
	if err != nil || !wrote {
		t.Fatalf("mark permanent mismatch = (%v, %v), want (true, nil)", wrote, err)
	}
	if got := migrationStatus(t, database, testMigrationID); got != "VERIFYING" {
		t.Fatalf("status after non-retryable mismatch = %q, want VERIFYING", got)
	}
	if reconciled, err := reconcileMigrationProgressWhileVerifying(database, testMigrationID, generation); err != nil || !reconciled {
		t.Fatalf("reconcile permanent mismatch = (%v, %v), want (true, nil)", reconciled, err)
	}
	if got := migrationStatus(t, database, testMigrationID); got != "COMPLETED_WITH_ERRORS" {
		t.Fatalf("terminal status = %q, want COMPLETED_WITH_ERRORS", got)
	}
}

func TestMigrationVerificationClaimFencesStaleTaskWrites(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx := context.Background()
	if _, err := database.Exec(`INSERT INTO fixture.migrations (id, status) VALUES ($1, 'VERIFYING')`, testMigrationID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO fixture.tasks (id, migration_id, status) VALUES ($1, $2, 'COMPLETED')`, testTaskID, testMigrationID); err != nil {
		t.Fatal(err)
	}

	first, claimed, err := claimMigrationVerification(database, ctx, testMigrationID)
	if err != nil || !claimed || first != 1 {
		t.Fatalf("first claim = (%d, %v, %v), want (1, true, nil)", first, claimed, err)
	}
	if _, err := database.Exec(`UPDATE migrations SET verification_lease_until = NOW() - INTERVAL '1 second' WHERE id = $1`, testMigrationID); err != nil {
		t.Fatal(err)
	}
	second, claimed, err := claimMigrationVerification(database, ctx, testMigrationID)
	if err != nil || !claimed || second != 2 {
		t.Fatalf("second claim = (%d, %v, %v), want (2, true, nil)", second, claimed, err)
	}

	if wrote, err := markMigrationTaskChecksumVerifiedWhileVerifying(database, ctx, testTaskID, "SHA1:stale", first); err != nil || wrote {
		t.Fatalf("stale verifier write = (%v, %v), want (false, nil)", wrote, err)
	}
	if wrote, err := markMigrationTaskChecksumVerifiedWhileVerifying(database, ctx, testTaskID, "SHA1:current", second); err != nil || !wrote {
		t.Fatalf("current verifier write = (%v, %v), want (true, nil)", wrote, err)
	}
}

func TestMigrationVerificationWriteRejectsStateChange(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx := context.Background()
	if _, err := database.Exec(`INSERT INTO fixture.migrations (id, status) VALUES ($1, 'VERIFYING')`, testMigrationID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO fixture.tasks (id, migration_id, status) VALUES ($1, $2, 'COMPLETED')`, testTaskID, testMigrationID); err != nil {
		t.Fatal(err)
	}
	generation, claimed, err := claimMigrationVerification(database, ctx, testMigrationID)
	if err != nil || !claimed {
		t.Fatalf("claim = (%d, %v, %v)", generation, claimed, err)
	}
	if _, err := database.Exec(`UPDATE migrations SET status = 'CANCELLED' WHERE id = $1`, testMigrationID); err != nil {
		t.Fatal(err)
	}
	if wrote, err := markMigrationTaskChecksumVerifiedWhileVerifying(database, ctx, testTaskID, "SHA1:late", generation); err != nil || wrote {
		t.Fatalf("write after cancellation = (%v, %v), want (false, nil)", wrote, err)
	}
}
