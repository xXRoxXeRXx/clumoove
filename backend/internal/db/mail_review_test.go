package db

import (
	"context"
	"database/sql"
	"math/rand"
	"strings"
	"testing"
	"time"
)

// pause lets a running backup wait for a provider limit.
func (c *encryptedCatalog) pause(run *BackupRun) {
	c.t.Helper()
	if ok, err := pauseBackupRunForRateLimitContext(context.Background(), c.DB, c.jobID, run.Generation, run.ID, "RUNNING", time.Now().Add(time.Hour), BackupRunProgress{}); err != nil || !ok {
		c.t.Fatalf("pause = (%v, %v)", ok, err)
	}
}

func TestMaintenanceKeepsPacksOfAWaitingBackup(t *testing.T) {
	c := newEncryptedCatalog(t)
	ctx := context.Background()
	run := c.start()
	blocks := c.record(1, "stored")
	snapshotID, err := c.store.CreateBackupSnapshotDraftContext(ctx, c.jobID, run.ID, StringArray{"/INBOX"})
	c.must(err)
	c.must(c.store.BatchCreateBackupSnapshotItemsAndBlocksContext(ctx, snapshotID, []BatchSnapshotItem{{
		RelativePath: "INBOX/1", SizeBytes: 1, FileSHA256: make([]byte, 32), State: "AVAILABLE", BlockIDs: []string{blocks["stored"]},
	}}))
	c.pause(run)

	var packID string
	c.must(c.QueryRow(`SELECT backup_pack_id FROM backup_blocks WHERE id = $1`, blocks["stored"]).Scan(&packID))
	packs, err := c.store.ListBackupReclaimablePacksContext(ctx, c.jobID, 10)
	c.must(err)
	if len(packs) != 0 {
		t.Errorf("%d reclaimable packs while the backup waits, want none", len(packs))
	}
	live, err := c.store.ListBackupLiveBlocksContext(ctx, c.jobID, packID)
	c.must(err)
	if len(live) != 1 {
		t.Errorf("%d live blocks while the backup waits, want 1", len(live))
	}
	c.assertKeys("waiting backup", 1)

	// The draft of a failed run needs nothing.
	_, err = c.Exec(`UPDATE backup_runs SET state = 'FAILED' WHERE id = $1`, run.ID)
	c.must(err)
	packs, err = c.store.ListBackupReclaimablePacksContext(ctx, c.jobID, 10)
	c.must(err)
	if len(packs) != 1 {
		t.Errorf("%d reclaimable packs after the run failed, want 1", len(packs))
	}
}

// A resumed run can store a message again that it has already recorded.
func TestRecordingASnapshotItemAgainReplacesItsBlocks(t *testing.T) {
	c := newEncryptedCatalog(t)
	ctx := context.Background()
	run := c.start()
	blocks := c.record(1, "old one", "old two", "new")
	snapshotID, err := c.store.CreateBackupSnapshotDraftContext(ctx, c.jobID, run.ID, StringArray{"/INBOX"})
	c.must(err)
	for _, ids := range [][]string{{blocks["old one"], blocks["old two"]}, {blocks["new"]}} {
		c.must(c.store.BatchCreateBackupSnapshotItemsAndBlocksContext(ctx, snapshotID, []BatchSnapshotItem{{
			RelativePath: "INBOX/1", SizeBytes: int64(len(ids)), FileSHA256: make([]byte, 32), State: "AVAILABLE", BlockIDs: ids,
		}}))
	}
	var items, size int
	var ids string
	c.must(c.QueryRow(`SELECT COUNT(DISTINCT i.id), MAX(i.size_bytes), string_agg(b.backup_block_id::text, ',')
		FROM backup_snapshot_items i JOIN backup_snapshot_item_blocks b ON b.backup_snapshot_item_id = i.id WHERE i.backup_snapshot_id = $1`, snapshotID).Scan(&items, &size, &ids))
	if items != 1 || size != 1 || ids != blocks["new"] {
		t.Errorf("%d items with size %d and blocks %s, want the new version only", items, size, ids)
	}
}

func TestSnapshotItemsTakeVeryLongMailHeaders(t *testing.T) {
	c := newEncryptedCatalog(t)
	ctx := context.Background()
	run := c.start()
	snapshotID, err := c.store.CreateBackupSnapshotDraftContext(ctx, c.jobID, run.ID, StringArray{"/INBOX"})
	c.must(err)
	// Random text, because an index stores repeated text compressed.
	var long strings.Builder
	random := rand.New(rand.NewSource(1))
	for range 20000 {
		long.WriteByte(byte('a' + random.Intn(26)))
	}
	c.must(c.store.BatchCreateBackupSnapshotItemsAndBlocksContext(ctx, snapshotID, []BatchSnapshotItem{{
		RelativePath: "INBOX/1", SizeBytes: 1, FileSHA256: make([]byte, 32), State: "AVAILABLE",
		Metadata: []byte(`{"subject":"` + long.String() + `","sender":"` + long.String() + `"}`),
	}}))
}

func TestFatalFailureEndsARunThatIsWaitingForAProviderLimit(t *testing.T) {
	t.Run("restore", func(t *testing.T) {
		database := newTestDatabaseWithUser(t)
		ctx, store := context.Background(), NewRestoreStore(database)
		runID := setupRestoreRunForLeaseTest(t, database)
		_, lease, _ := claimAndReclaimRestoreItem(t, ctx, database, store, runID, "INBOX/1", false)
		if _, err := database.Exec(`UPDATE restore_runs SET status = 'WAITING_RATE_LIMIT', resume_after = now() + interval '1 hour' WHERE id = $1`, runID); err != nil {
			t.Fatal(err)
		}
		if err := store.FailRestoreRunContext(ctx, lease, runID, "IMAP_MAILBOX_FULL"); err != nil {
			t.Fatal(err)
		}
		assertFailed(t, database, `SELECT status, resume_after FROM restore_runs WHERE id = $1`, runID)
	})
	t.Run("migration", func(t *testing.T) {
		database := newTestDatabaseWithUser(t)
		if _, err := database.Exec(`INSERT INTO fixture.migrations (id, user_id, status, resume_after) VALUES ($1, $2, 'WAITING_RATE_LIMIT', now() + interval '1 hour')`, testMigrationID, testUserUUID); err != nil {
			t.Fatal(err)
		}
		if _, err := database.Exec(`INSERT INTO fixture.tasks (id, migration_id, status, claim_epoch) VALUES ($1, $2, 'RUNNING', 7)`, testTaskID, testMigrationID); err != nil {
			t.Fatal(err)
		}
		task := &Task{ID: testTaskID, MigrationID: testMigrationID, ClaimEpoch: 7}
		if ok, err := failMigrationForAuthentication(database, context.Background(), task, "authentication failed"); err != nil || !ok {
			t.Fatalf("failMigrationForAuthentication() = (%v, %v)", ok, err)
		}
		assertFailed(t, database, `SELECT status, resume_after FROM migrations WHERE id = $1`, testMigrationID)
	})
}

func assertFailed(t *testing.T, database *sql.DB, query, id string) {
	t.Helper()
	var status string
	var resume sql.NullTime
	if err := database.QueryRow(query, id).Scan(&status, &resume); err != nil {
		t.Fatal(err)
	}
	if status != "FAILED" || resume.Valid {
		t.Errorf("state = %s, resume after %v; want FAILED and no resume time", status, resume)
	}
}

func TestFinishedTaskRecordsTheRealSize(t *testing.T) {
	database := newTestDatabaseWithUser(t)
	if _, err := database.Exec(`INSERT INTO fixture.migrations (id, user_id, status) VALUES ($1, $2, 'RUNNING')`, testMigrationID, testUserUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO fixture.tasks (id, migration_id, status, claim_epoch, file_size) VALUES ($1, $2, 'RUNNING', 7, 100)`, testTaskID, testMigrationID); err != nil {
		t.Fatal(err)
	}
	task := &Task{ID: testTaskID, MigrationID: testMigrationID, ClaimEpoch: 7, Status: "COMPLETED", FileSize: 93}
	if err := updateMigrationTaskAndProgress(database, context.Background(), task, 1, 93, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	var size int64
	if err := database.QueryRow(`SELECT file_size FROM tasks WHERE id = $1`, testTaskID).Scan(&size); err != nil {
		t.Fatal(err)
	}
	if size != 93 {
		t.Errorf("file_size = %d, want 93", size)
	}
}
