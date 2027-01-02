package db

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestActiveMigrationLimitHoldsForEveryActivation(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	store, ctx := NewMigrationStore(database), context.Background()
	create := func() error {
		_, err := store.CreateMigrationWithinLimit(ctx, &Migration{
			UserID: sql.NullString{String: testUserUUID, Valid: true}, SourceProvider: "imap", TargetProvider: "imap",
			TargetDir: "/", Status: "INDEXING", ConflictStrategy: "SKIP", Threads: 1, SelectedMails: StringArray{"/INBOX"},
		})
		return err
	}
	var wg sync.WaitGroup
	results := make([]error, MaxActiveMigrationsPerUser+5)
	for i := range results {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = create() }()
	}
	wg.Wait()
	refused := 0
	for _, err := range results {
		if errors.Is(err, ErrTooManyActiveMigrations) {
			refused++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if active, err := store.CountActiveMigrationsForUser(testUserUUID); err != nil || active != MaxActiveMigrationsPerUser || refused != 5 {
		t.Fatalf("%d active, %d refused, %v", active, refused, err)
	}

	id := testID("finished")
	if _, err := database.Exec(`INSERT INTO fixture.migrations (id, user_id, status, selected_mails) VALUES ($1, $2, 'COMPLETED_WITH_ERRORS', '["/INBOX"]')`, id, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO fixture.tasks (id, migration_id, status) VALUES ($1, $2, 'FAILED')`, testTaskID, id); err != nil {
		t.Fatal(err)
	}
	actions := map[string]func() error{
		"retry":    func() error { _, err := store.ResetFailedTasksForRetry(ctx, id); return err },
		"reindex":  func() error { return store.ResetMigrationForReindex(ctx, id) },
		"catch-up": func() error { return store.StartMigrationCatchUp(ctx, id) },
	}
	for name, action := range actions {
		if err := action(); !errors.Is(err, ErrTooManyActiveMigrations) {
			t.Errorf("%s: error = %v, want ErrTooManyActiveMigrations", name, err)
		}
		var status, task string
		if err := database.QueryRow(`SELECT m.status, t.status FROM migrations m JOIN tasks t ON t.migration_id = m.id WHERE m.id = $1`, id).Scan(&status, &task); err != nil || status != "COMPLETED_WITH_ERRORS" || task != "FAILED" {
			t.Errorf("%s changed the migration: %s, %s, %v", name, status, task, err)
		}
	}
	if _, err := database.Exec(`UPDATE migrations SET status = 'COMPLETED' WHERE id = (SELECT id FROM migrations WHERE status = 'INDEXING' LIMIT 1)`); err != nil {
		t.Fatal(err)
	}
	if err := actions["catch-up"](); err != nil {
		t.Errorf("catch-up below the limit: %v", err)
	}
}

func TestLostRestoreItemCannotEndOrPauseTheRun(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx, store := context.Background(), NewRestoreStore(database)
	runID := setupRestoreRunForLeaseTest(t, database)
	stale, current, itemID := claimAndReclaimRestoreItem(t, ctx, database, store, runID, "INBOX/1", false)
	status := func() (run, item string) {
		t.Helper()
		if err := database.QueryRow(`SELECT r.status, i.status FROM restore_runs r JOIN restore_items i ON i.restore_run_id = r.id WHERE i.id = $1`, itemID).Scan(&run, &item); err != nil {
			t.Fatal(err)
		}
		return run, item
	}
	if err := store.FailRestoreRunContext(ctx, stale, runID, "IMAP_AUTH_FAILED"); err != nil {
		t.Fatal(err)
	}
	if paused, err := store.PauseRestoreRunForRateLimitContext(ctx, stale, runID, time.Now().Add(time.Hour)); err != nil || paused {
		t.Errorf("stale pause = %v, %v", paused, err)
	}
	if run, item := status(); run != "RUNNING" || item != "RUNNING" {
		t.Errorf("after stale calls: run %s, item %s", run, item)
	}
	if paused, err := store.PauseRestoreRunForRateLimitContext(ctx, current, runID, time.Now().Add(time.Hour)); err != nil || !paused {
		t.Errorf("current pause = %v, %v", paused, err)
	}
	if run, item := status(); run != "WAITING_RATE_LIMIT" || item != "PENDING" {
		t.Errorf("after the pause: run %s, item %s", run, item)
	}
}

func TestFailedRestoreKeepsPinsUntilItsItemsEnd(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	ctx, store := context.Background(), NewRestoreStore(database)
	runID := setupRestoreRunForLeaseTest(t, database)
	_, lease, _ := claimAndReclaimRestoreItem(t, ctx, database, store, runID, "INBOX/1", false)
	sibling := testID("sibling")
	if _, err := database.Exec(`INSERT INTO fixture.restore_items (id, restore_run_id, snapshot_relative_path, is_dir, source_metadata, target_path, status, claim_epoch, claim_deadline)
		VALUES ($1, $2, 'INBOX/2', false, '{}', '/target2', 'RUNNING', 1, now() + interval '2 minutes')`, sibling, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`WITH job AS (INSERT INTO fixture.backup_jobs DEFAULT VALUES RETURNING id),
		pack AS (INSERT INTO fixture.backup_packs (backup_job_id, remote_rel_path, sha256, size_bytes) SELECT id, 'packs/a', decode(repeat('00', 32), 'hex'), 1 FROM job RETURNING id)
		INSERT INTO restore_pack_pins (restore_run_id, backup_pack_id) SELECT $1, id FROM pack`, runID); err != nil {
		t.Fatal(err)
	}
	wantPins := func(when string, want int) {
		t.Helper()
		if _, err := store.FinalizeCancellingRestoreRunsContext(ctx); err != nil {
			t.Fatal(err)
		}
		var pins int
		if err := database.QueryRow(`SELECT COUNT(*) FROM restore_pack_pins WHERE restore_run_id = $1`, runID).Scan(&pins); err != nil || pins != want {
			t.Errorf("%s: %d pins, %v; want %d", when, pins, err, want)
		}
	}
	if err := store.FailRestoreRunContext(ctx, lease, runID, "IMAP_MAILBOX_FULL"); err != nil {
		t.Fatal(err)
	}
	wantPins("while another item runs", 1)

	// The worker of the other item crashes.
	if _, err := database.Exec(`UPDATE restore_items SET claim_deadline = now() - interval '1 minute' WHERE id = $1`, sibling); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecoverStaleRestoreItemsContext(ctx); err != nil {
		t.Fatal(err)
	}
	var status, code string
	if err := database.QueryRow(`SELECT status, error_code FROM restore_items WHERE id = $1`, sibling).Scan(&status, &code); err != nil || status != "CANCELLED" || code != "IMAP_MAILBOX_FULL" {
		t.Errorf("crashed item = %s, %s, %v", status, code, err)
	}
	wantPins("after the last item", 0)
}

func TestRestoreTokensRotateWhileWaitingForAProviderLimit(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	runID := setupRestoreRunForLeaseTest(t, database)
	if _, err := database.Exec(`UPDATE restore_runs SET status = 'WAITING_RATE_LIMIT', target_refresh_token_encrypted = 'old' WHERE id = $1`, runID); err != nil {
		t.Fatal(err)
	}
	if err := NewRestoreRunTokenSink(database, runID).Persist(context.Background(), rotated("access", "new"), "old"); err != nil {
		t.Fatalf("Persist: %v", err)
	}
}
