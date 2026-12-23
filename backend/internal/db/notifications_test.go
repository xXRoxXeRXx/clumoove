package db

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestCreateSyncNotificationEvent_SuccessfulRun(t *testing.T) {
	db := newTestDatabase(t)

	// Create user
	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'test@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}

	// Enable Gotify channel for user
	if err := upsertNotificationChannel(db, testUserUUID, "gotify", true, "enc_config"); err != nil {
		t.Fatalf("upsertNotificationChannel failed: %v", err)
	}

	// Create a completed sync job pass
	syncJobID := "00000000-0000-0000-0000-000000000010"
	runAt := time.Now().Truncate(time.Millisecond)
	if _, err := db.Exec(`INSERT INTO fixture.sync_jobs (id, user_id, status, last_run_status, last_run_at, total_files, processed_files, changed_files)
		VALUES ($1, $2, 'IDLE', 'COMPLETED', $3, 10, 10, 2)`, syncJobID, testUserUUID, runAt); err != nil {
		t.Fatal(err)
	}

	// Invoke createSyncNotificationEvent
	if err := createSyncNotificationEvent(db, syncJobID); err != nil {
		t.Fatalf("createSyncNotificationEvent failed for successful run: %v", err)
	}

	// Verify notification event created
	var eventID string
	var payloadStr string
	err := db.QueryRow(`SELECT id, payload::text FROM notification_events WHERE sync_job_id = $1`, syncJobID).Scan(&eventID, &payloadStr)
	if err != nil {
		t.Fatalf("expected notification event created, got error: %v", err)
	}
	if eventID == "" {
		t.Fatal("expected non-empty eventID")
	}

	// Verify delivery entry created for gotify
	var count int
	var channelType string
	err = db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(d.channel_type), '') FROM notification_deliveries d JOIN notification_events e ON d.event_id = e.id WHERE e.sync_job_id = $1`, syncJobID).Scan(&count, &channelType)
	if err != nil {
		t.Fatalf("error querying notification_deliveries: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 delivery entry, got %d", count)
	}
	if channelType != "gotify" {
		t.Fatalf("expected channel_type 'gotify', got %q", channelType)
	}
}

func TestCreateSyncNotificationEvent_FailedRun(t *testing.T) {
	db := newTestDatabase(t)

	// Create user
	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'test@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}

	// Enable Telegram channel for user
	if err := upsertNotificationChannel(db, testUserUUID, "telegram", true, "enc_telegram_config"); err != nil {
		t.Fatalf("upsertNotificationChannel failed: %v", err)
	}

	// Create a failed sync job pass
	syncJobID := "00000000-0000-0000-0000-000000000011"
	runAt := time.Now().Truncate(time.Millisecond)
	if _, err := db.Exec(`INSERT INTO fixture.sync_jobs (id, user_id, status, last_run_status, last_run_at, total_files, processed_files, failed_files, error_message)
		VALUES ($1, $2, 'FAILED', 'FAILED', $3, 5, 2, 3, 'Network connection reset')`, syncJobID, testUserUUID, runAt); err != nil {
		t.Fatal(err)
	}

	// Invoke createSyncNotificationEvent
	if err := createSyncNotificationEvent(db, syncJobID); err != nil {
		t.Fatalf("createSyncNotificationEvent failed for failed run: %v", err)
	}

	// Verify notification event created with correct payload fields
	var eventID string
	var payloadStr string
	err := db.QueryRow(`SELECT id, payload::text FROM notification_events WHERE sync_job_id = $1`, syncJobID).Scan(&eventID, &payloadStr)
	if err != nil {
		t.Fatalf("expected notification event created for failed run: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(payloadStr), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload["status"] != "FAILED" {
		t.Errorf("payload status = %v, want FAILED", payload["status"])
	}
	if payload["error_message"] != "Network connection reset" {
		t.Errorf("payload error_message = %v, want 'Network connection reset'", payload["error_message"])
	}

	// Verify delivery entry created for telegram
	var count int
	var channelType string
	err = db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(d.channel_type), '') FROM notification_deliveries d JOIN notification_events e ON d.event_id = e.id WHERE e.sync_job_id = $1`, syncJobID).Scan(&count, &channelType)
	if err != nil {
		t.Fatalf("error querying notification_deliveries: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 delivery entry, got %d", count)
	}
	if channelType != "telegram" {
		t.Fatalf("expected channel_type 'telegram', got %q", channelType)
	}
}

func TestCreateSyncNotificationEvent_Idempotency(t *testing.T) {
	db := newTestDatabase(t)

	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'test@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if err := upsertNotificationChannel(db, testUserUUID, "discord", true, "enc_discord_config"); err != nil {
		t.Fatal(err)
	}

	syncJobID := "00000000-0000-0000-0000-000000000012"
	runAt := time.Now().Truncate(time.Millisecond)
	if _, err := db.Exec(`INSERT INTO fixture.sync_jobs (id, user_id, status, last_run_status, last_run_at)
		VALUES ($1, $2, 'IDLE', 'COMPLETED', $3)`, syncJobID, testUserUUID, runAt); err != nil {
		t.Fatal(err)
	}

	// First call
	if err := createSyncNotificationEvent(db, syncJobID); err != nil {
		t.Fatalf("first createSyncNotificationEvent call failed: %v", err)
	}

	// Second call (same run_at) — must be idempotent
	if err := createSyncNotificationEvent(db, syncJobID); err != nil {
		t.Fatalf("second createSyncNotificationEvent call failed: %v", err)
	}

	// Verify only 1 event and 1 delivery exist
	var eventCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notification_events WHERE sync_job_id = $1`, syncJobID).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("expected exactly 1 notification_event, got %d", eventCount)
	}

	var deliveryCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notification_deliveries d JOIN notification_events e ON d.event_id = e.id WHERE e.sync_job_id = $1`, syncJobID).Scan(&deliveryCount); err != nil {
		t.Fatal(err)
	}
	if deliveryCount != 1 {
		t.Fatalf("expected exactly 1 notification_delivery, got %d", deliveryCount)
	}
}

// TestCreateMigrationNotificationEvent_Idempotency verifies that calling
// createMigrationNotificationEvent twice for the same terminal state (same
// notification_generation) produces exactly one event and one delivery row,
// exercising the partial unique index on (migration_id, run_generation).
func TestCreateMigrationNotificationEvent_Idempotency(t *testing.T) {
	db := newTestDatabase(t)

	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'test@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if err := upsertNotificationChannel(db, testUserUUID, "gotify", true, "enc_config"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.migrations (id, user_id, status, notification_generation) VALUES ($1, $2, 'COMPLETED', 1)`, testMigrationID, testUserUUID); err != nil {
		t.Fatal(err)
	}

	// First call
	if err := createMigrationNotificationEvent(db, testMigrationID); err != nil {
		t.Fatalf("first createMigrationNotificationEvent call failed: %v", err)
	}

	// Second call — must not insert a duplicate event (same run_generation)
	if err := createMigrationNotificationEvent(db, testMigrationID); err != nil {
		t.Fatalf("second createMigrationNotificationEvent call failed: %v", err)
	}

	var eventCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notification_events WHERE migration_id = $1`, testMigrationID).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("expected exactly 1 notification_event, got %d", eventCount)
	}

	var deliveryCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notification_deliveries d JOIN notification_events e ON d.event_id = e.id WHERE e.migration_id = $1`, testMigrationID).Scan(&deliveryCount); err != nil {
		t.Fatal(err)
	}
	if deliveryCount != 1 {
		t.Fatalf("expected exactly 1 notification_delivery, got %d", deliveryCount)
	}
}

func TestFailMigrationForAuthentication_FinalizesCountersBeforeOutbox(t *testing.T) {
	db := newTestDatabase(t)
	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'test@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if err := upsertNotificationChannel(db, testUserUUID, "gotify", true, "enc"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.migrations (id,user_id,status,total_files) VALUES ($1,$2,'RUNNING',3)`, testMigrationID, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.tasks (id,migration_id,status,claim_epoch,file_size) VALUES
		($1,$2,'RUNNING',7,10), ('00000000-0000-0000-0000-000000000004',$2,'PENDING',0,20), ('00000000-0000-0000-0000-000000000005',$2,'COMPLETED',0,30)`, testTaskID, testMigrationID); err != nil {
		t.Fatal(err)
	}

	finalized, err := failMigrationForAuthentication(db, context.Background(), &Task{ID: testTaskID, MigrationID: testMigrationID, ClaimEpoch: 7}, "authentication failed")
	if err != nil || !finalized {
		t.Fatalf("failMigrationForAuthentication() = (%v, %v)", finalized, err)
	}
	var payloadText string
	if err := db.QueryRow(`SELECT payload::text FROM notification_events WHERE migration_id=$1`, testMigrationID).Scan(&payloadText); err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(payloadText), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["processed"] != float64(3) || payload["failed"] != float64(2) || payload["bytes"] != float64(30) {
		t.Fatalf("payload has stale final counters: %s", payloadText)
	}
}

func TestFailMigrationForAuthentication_DoesNotOverwriteCancellation(t *testing.T) {
	db := newTestDatabase(t)
	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'test@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.migrations (id,user_id,status) VALUES ($1,$2,'CANCELLED')`, testMigrationID, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.tasks (id,migration_id,status,claim_epoch) VALUES ($1,$2,'RUNNING',7)`, testTaskID, testMigrationID); err != nil {
		t.Fatal(err)
	}
	finalized, err := failMigrationForAuthentication(db, context.Background(), &Task{ID: testTaskID, MigrationID: testMigrationID, ClaimEpoch: 7}, "authentication failed")
	if err != nil || finalized {
		t.Fatalf("failMigrationForAuthentication() = (%v, %v), want (false, nil)", finalized, err)
	}
	var migrationStatus, taskStatus string
	if err := db.QueryRow(`SELECT status FROM migrations WHERE id=$1`, testMigrationID).Scan(&migrationStatus); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT status FROM tasks WHERE id=$1`, testTaskID).Scan(&taskStatus); err != nil {
		t.Fatal(err)
	}
	if migrationStatus != "CANCELLED" || taskStatus != "RUNNING" {
		t.Fatalf("rollback failed: migration=%s task=%s", migrationStatus, taskStatus)
	}
}

func TestReconcileMigrationProgress_TerminalStateIsSticky(t *testing.T) {
	db := newTestDatabase(t)
	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'test@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.migrations (id,user_id,status) VALUES ($1,$2,'FAILED')`, testMigrationID, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.tasks (migration_id,status,file_size,checksum_verified) VALUES ($1,'COMPLETED',10,FALSE)`, testMigrationID); err != nil {
		t.Fatal(err)
	}
	if err := reconcileMigrationProgressUnfenced(db, testMigrationID); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM migrations WHERE id=$1`, testMigrationID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "FAILED" {
		t.Fatalf("status=%s, want FAILED", status)
	}
}

func TestRepairMissingMigrationNotificationEvents(t *testing.T) {
	db := newTestDatabase(t)
	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'test@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.migrations (id,user_id,status,notification_generation) VALUES ($1,$2,'COMPLETED',4)`, testMigrationID, testUserUUID); err != nil {
		t.Fatal(err)
	}
	count, err := repairMissingMigrationNotificationEvents(db, 10)
	if err != nil || count != 1 {
		t.Fatalf("repairMissingMigrationNotificationEvents() = (%d, %v)", count, err)
	}
	var events int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notification_events WHERE migration_id=$1 AND run_generation=4`, testMigrationID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("events = %d, want 1", events)
	}
}

func TestFinalizeAndFailSyncJobPass_NotificationEvents(t *testing.T) {
	// Each sub-test gets its own isolated DB connection and temp tables so
	// state from one scenario cannot bleed into the other.
	t.Run("FinalizeSyncJobPass", func(t *testing.T) {
		db := newTestDatabase(t)

		if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'test@example.com')`, testUserUUID); err != nil {
			t.Fatal(err)
		}
		if err := upsertNotificationChannel(db, testUserUUID, "ntfy", true, "enc_ntfy_config"); err != nil {
			t.Fatal(err)
		}

		syncJob1 := "00000000-0000-0000-0000-000000000021"
		if _, err := db.Exec(`INSERT INTO fixture.sync_jobs (id, user_id, status, run_generation) VALUES ($1, $2, 'RUNNING', 1)`, syncJob1, testUserUUID); err != nil {
			t.Fatal(err)
		}

		finalized, err := finalizeRunningSyncPassWithStates(db, syncJob1, 1, "COMPLETED", nil, 5, 5, 1, 0, 0, nil, nil)
		if err != nil || !finalized {
			t.Fatalf("FinalizeSyncJobPass failed = (%v, %v), want (true, nil)", finalized, err)
		}

		var eventCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM notification_events WHERE sync_job_id = $1`, syncJob1).Scan(&eventCount); err != nil {
			t.Fatal(err)
		}
		if eventCount != 1 {
			t.Fatalf("expected 1 notification_event after FinalizeSyncJobPass, got %d", eventCount)
		}

		var deliveryCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM notification_deliveries d JOIN notification_events e ON d.event_id = e.id WHERE e.sync_job_id = $1`, syncJob1).Scan(&deliveryCount); err != nil {
			t.Fatal(err)
		}
		if deliveryCount != 1 {
			t.Fatalf("expected 1 notification_delivery after FinalizeSyncJobPass, got %d", deliveryCount)
		}
	})

	t.Run("FailSyncJobPass", func(t *testing.T) {
		db := newTestDatabase(t)

		if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'test@example.com')`, testUserUUID); err != nil {
			t.Fatal(err)
		}
		if err := upsertNotificationChannel(db, testUserUUID, "ntfy", true, "enc_ntfy_config"); err != nil {
			t.Fatal(err)
		}

		syncJob2 := "00000000-0000-0000-0000-000000000022"
		if _, err := db.Exec(`INSERT INTO fixture.sync_jobs (id, user_id, status, run_generation) VALUES ($1, $2, 'RUNNING', 1)`, syncJob2, testUserUUID); err != nil {
			t.Fatal(err)
		}

		failed, err := failSyncJobPass(db, syncJob2, 1, "disk quota exceeded")
		if err != nil || !failed {
			t.Fatalf("FailSyncJobPass failed = (%v, %v), want (true, nil)", failed, err)
		}

		var eventCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM notification_events WHERE sync_job_id = $1`, syncJob2).Scan(&eventCount); err != nil {
			t.Fatal(err)
		}
		if eventCount != 1 {
			t.Fatalf("expected 1 notification_event after FailSyncJobPass, got %d", eventCount)
		}

		var deliveryCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM notification_deliveries d JOIN notification_events e ON d.event_id = e.id WHERE e.sync_job_id = $1`, syncJob2).Scan(&deliveryCount); err != nil {
			t.Fatal(err)
		}
		if deliveryCount != 1 {
			t.Fatalf("expected 1 notification_delivery after FailSyncJobPass, got %d", deliveryCount)
		}
	})
}

func TestCreateBackupNotificationEvent_SuccessfulRun(t *testing.T) {
	db := newTestDatabase(t)

	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'backup-user@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if err := upsertNotificationChannel(db, testUserUUID, "gotify", true, "enc_gotify"); err != nil {
		t.Fatalf("upsertNotificationChannel failed: %v", err)
	}

	backupJobID := "00000000-0000-0000-0000-000000000030"
	backupRunID := "00000000-0000-0000-0000-000000000031"
	if _, err := db.Exec(`INSERT INTO fixture.backup_jobs (id, user_id, status, run_generation) VALUES ($1, $2, 'IDLE', 1)`, backupJobID, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.backup_runs (id, backup_job_id, generation, state, total_files, total_bytes, processed_files, processed_bytes, deduplicated_bytes, failed_files)
		VALUES ($1, $2, 1, 'COMPLETED', 100, 1048576, 100, 1048576, 524288, 0)`, backupRunID, backupJobID); err != nil {
		t.Fatal(err)
	}

	if err := createBackupNotificationEvent(db, backupRunID); err != nil {
		t.Fatalf("createBackupNotificationEvent failed: %v", err)
	}

	var eventID string
	var payloadStr string
	err := db.QueryRow(`SELECT id, payload::text FROM notification_events WHERE backup_run_id = $1`, backupRunID).Scan(&eventID, &payloadStr)
	if err != nil {
		t.Fatalf("expected notification event created for backup run, got: %v", err)
	}
	if eventID == "" {
		t.Fatal("expected non-empty eventID")
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(payloadStr), &payload); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if payload["kind"] != "backup" {
		t.Errorf("payload kind = %v, want backup", payload["kind"])
	}
	if payload["status"] != "COMPLETED" {
		t.Errorf("payload status = %v, want COMPLETED", payload["status"])
	}
	if payload["processed"] != float64(100) || payload["total"] != float64(100) {
		t.Errorf("payload counts = processed:%v total:%v", payload["processed"], payload["total"])
	}

	var count int
	err = db.QueryRow(`SELECT COUNT(*) FROM notification_deliveries WHERE event_id = $1`, eventID).Scan(&count)
	if err != nil {
		t.Fatalf("error querying deliveries: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 delivery entry, got %d", count)
	}
}

func TestCreateBackupNotificationEvent_FailedRun(t *testing.T) {
	db := newTestDatabase(t)

	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'backup-user@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if err := upsertNotificationChannel(db, testUserUUID, "discord", true, "enc_discord"); err != nil {
		t.Fatalf("upsertNotificationChannel failed: %v", err)
	}

	backupJobID := "00000000-0000-0000-0000-000000000032"
	backupRunID := "00000000-0000-0000-0000-000000000033"
	if _, err := db.Exec(`INSERT INTO fixture.backup_jobs (id, user_id, status, run_generation) VALUES ($1, $2, 'FAILED', 2)`, backupJobID, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.backup_runs (id, backup_job_id, generation, state, total_files, processed_files, failed_files, error_code)
		VALUES ($1, $2, 2, 'FAILED', 50, 10, 5, 'BACKUP_TARGET_UNAVAILABLE')`, backupRunID, backupJobID); err != nil {
		t.Fatal(err)
	}

	if err := createBackupNotificationEvent(db, backupRunID); err != nil {
		t.Fatalf("createBackupNotificationEvent failed: %v", err)
	}

	var payloadStr string
	err := db.QueryRow(`SELECT payload::text FROM notification_events WHERE backup_run_id = $1`, backupRunID).Scan(&payloadStr)
	if err != nil {
		t.Fatalf("query event: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(payloadStr), &payload); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if payload["status"] != "FAILED" {
		t.Errorf("status = %v, want FAILED", payload["status"])
	}
	if payload["error_message"] != "BACKUP_TARGET_UNAVAILABLE" {
		t.Errorf("error_message = %v, want BACKUP_TARGET_UNAVAILABLE", payload["error_message"])
	}
}

func TestCreateBackupNotificationEvent_Idempotency(t *testing.T) {
	db := newTestDatabase(t)

	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'backup-user@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if err := upsertNotificationChannel(db, testUserUUID, "telegram", true, "enc_tg"); err != nil {
		t.Fatal(err)
	}

	backupJobID := "00000000-0000-0000-0000-000000000034"
	backupRunID := "00000000-0000-0000-0000-000000000035"
	if _, err := db.Exec(`INSERT INTO fixture.backup_jobs (id, user_id, status, run_generation) VALUES ($1, $2, 'IDLE', 1)`, backupJobID, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.backup_runs (id, backup_job_id, generation, state) VALUES ($1, $2, 1, 'COMPLETED')`, backupRunID, backupJobID); err != nil {
		t.Fatal(err)
	}

	if err := createBackupNotificationEvent(db, backupRunID); err != nil {
		t.Fatalf("first call failed: %v", err)
	}
	if err := createBackupNotificationEvent(db, backupRunID); err != nil {
		t.Fatalf("second call failed: %v", err)
	}

	var eventCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notification_events WHERE backup_run_id = $1`, backupRunID).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("expected 1 event, got %d", eventCount)
	}
}

func TestPublishBackupSnapshotAndFinalizeContext_CreatesNotification(t *testing.T) {
	db := newTestDatabase(t)

	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'backup-user@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if err := upsertNotificationChannel(db, testUserUUID, "gotify", true, "enc_gotify"); err != nil {
		t.Fatal(err)
	}

	jobID := "00000000-0000-0000-0000-000000000036"
	runID := "00000000-0000-0000-0000-000000000037"
	snapID := "00000000-0000-0000-0000-000000000038"

	if _, err := db.Exec(`INSERT INTO fixture.backup_jobs (id, user_id, status, run_generation) VALUES ($1, $2, 'VERIFYING', 1)`, jobID, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.backup_runs (id, backup_job_id, generation, state) VALUES ($1, $2, 1, 'VERIFYING')`, runID, jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.backup_snapshots (id, backup_job_id, backup_run_id, state) VALUES ($1, $2, $3, 'PUBLISHING')`, snapID, jobID, runID); err != nil {
		t.Fatal(err)
	}

	ok, err := publishBackupSnapshotAndFinalizeContext(context.Background(), db, jobID, 1, runID, snapID, "READY", "COMPLETED", 10, 2, 1024, 10, 1024, 0, 0, 0)
	if err != nil || !ok {
		t.Fatalf("PublishBackupSnapshotAndFinalizeContext = (%v, %v), want (true, nil)", ok, err)
	}

	var eventCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notification_events WHERE backup_run_id = $1`, runID).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("expected 1 notification_event after PublishBackupSnapshotAndFinalizeContext, got %d", eventCount)
	}
}

func TestFailBackupRunContext_CreatesNotification(t *testing.T) {
	db := newTestDatabase(t)

	if _, err := db.Exec(`INSERT INTO fixture.users (id, email) VALUES ($1, 'backup-user@example.com')`, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if err := upsertNotificationChannel(db, testUserUUID, "ntfy", true, "enc_ntfy"); err != nil {
		t.Fatal(err)
	}

	jobID := "00000000-0000-0000-0000-000000000039"
	runID := "00000000-0000-0000-0000-000000000040"

	if _, err := db.Exec(`INSERT INTO fixture.backup_jobs (id, user_id, status, run_generation) VALUES ($1, $2, 'RUNNING', 1)`, jobID, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fixture.backup_runs (id, backup_job_id, generation, state) VALUES ($1, $2, 1, 'RUNNING')`, runID, jobID); err != nil {
		t.Fatal(err)
	}

	ok, err := failBackupRunContext(context.Background(), db, jobID, 1, runID, "RUNNING", "BACKUP_SCAN_FAILED")
	if err != nil || !ok {
		t.Fatalf("FailBackupRunContext = (%v, %v), want (true, nil)", ok, err)
	}

	var eventCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notification_events WHERE backup_run_id = $1`, runID).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("expected 1 notification_event after FailBackupRunContext, got %d", eventCount)
	}
}
