package db

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"testing"
)

// encryptedCatalog is a v2 job with rows written as a backup run writes them.
type encryptedCatalog struct {
	backupTestDatabase
	t     *testing.T
	store BackupStore
	jobID string
	runs  int
}

func newEncryptedCatalog(t *testing.T) *encryptedCatalog {
	t.Helper()
	database := newBackupTestDatabase(t)
	c := &encryptedCatalog{backupTestDatabase: database, t: t, store: NewBackupStore(database.DB), jobID: database.createJob(t)}
	database.encryptJob(t, c.jobID, "public")
	return c
}

func (c *encryptedCatalog) must(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}

func testDataKeyID(n int) string { return fmt.Sprintf("aaaaaaaa-0000-4000-8000-%012d", n) }

// start begins run n and stores its data key, but records no block yet.
func (c *encryptedCatalog) start() *BackupRun {
	c.t.Helper()
	c.runs++
	_, run := c.startRun(c.t, c.jobID)
	c.must(c.store.CreateBackupDataKeyContext(context.Background(), c.jobID, run.Generation, run.ID, testDataKeyID(c.runs), []byte("wrapped")))
	return run
}

// record stores one pack with a block per content, encrypted with run n's key.
func (c *encryptedCatalog) record(n int, contents ...string) map[string]string {
	c.t.Helper()
	blocks := make([]BackupPackBlock, len(contents))
	for i, content := range contents {
		blocks[i] = testBlock(content)
		blocks[i].PayloadLength = maxEncryptedPayload
		blocks[i].PackBlockID, blocks[i].DataKeyID = blocks[i].Hash[:16], testDataKeyID(n)
	}
	path, hash, size, blocks := testPack(contents[0], blocks...)
	recorded, err := c.store.RecordBackupPackAndBlocksContext(context.Background(), c.jobID, path, hash, size, blocks)
	c.must(err)
	ids := map[string]string{}
	for i, content := range contents {
		ids[content] = recorded[string(blocks[i].Hash)]
	}
	return ids
}

// publish completes the run with a snapshot of one file made of blockIDs.
func (c *encryptedCatalog) publish(run *BackupRun, blockIDs ...string) string {
	c.t.Helper()
	ctx := context.Background()
	snapshotID, err := c.store.CreateBackupSnapshotDraftContext(ctx, c.jobID, run.ID, StringArray{"/docs"})
	c.must(err)
	c.must(c.store.BatchCreateBackupSnapshotItemsAndBlocksContext(ctx, snapshotID, []BatchSnapshotItem{{
		RelativePath: "docs/file", SizeBytes: 1, FileSHA256: bytes.Repeat([]byte{1}, 32), State: "AVAILABLE", BlockIDs: blockIDs,
	}}))
	if ok, err := c.store.TransitionBackupRunContext(ctx, c.jobID, run.Generation, run.ID, "RUNNING", "VERIFYING"); err != nil || !ok {
		c.t.Fatalf("verify run = (%v, %v)", ok, err)
	}
	if ok, err := c.store.PublishBackupSnapshotAndFinalizeContext(ctx, c.jobID, run.Generation, run.ID, snapshotID, "READY", "COMPLETED", 1, 0, 1, 1, 1, 0, 0, 0); err != nil || !ok {
		c.t.Fatalf("publish = (%v, %v)", ok, err)
	}
	return snapshotID
}

// retention returns the claim of a worker that applies retention.
func (d backupTestDatabase) retention(t *testing.T, jobID string) Lease {
	t.Helper()
	lease := Lease{Epoch: 1}
	if err := d.QueryRow(`INSERT INTO backup_maintenance (backup_job_id, kind, state, coordinator_generation) VALUES ($1, 'RETENTION', 'RUNNING', 1) RETURNING id`, jobID).Scan(&lease.ID); err != nil {
		t.Fatal(err)
	}
	return lease
}

func (c *encryptedCatalog) reclaim(packID string) {
	c.t.Helper()
	if ok, err := c.store.MarkBackupPackDeletePendingContext(context.Background(), c.retention(c.t, c.jobID), c.jobID, packID); err != nil || !ok {
		c.t.Fatalf("reserve pack = (%v, %v)", ok, err)
	}
	c.must(c.store.MarkBackupPackDeletedContext(context.Background(), c.jobID, packID))
}

func (c *encryptedCatalog) assertKeys(when string, want ...int) {
	c.t.Helper()
	c.must(c.store.DeleteUnusedBackupDataKeysContext(context.Background(), c.jobID))
	rows, err := c.Query(`SELECT id FROM backup_data_keys WHERE backup_job_id = $1 ORDER BY id`, c.jobID)
	c.must(err)
	defer rows.Close()
	var got, wanted []string
	for rows.Next() {
		var id string
		c.must(rows.Scan(&id))
		got = append(got, id)
	}
	c.must(rows.Err())
	for _, n := range want {
		wanted = append(wanted, testDataKeyID(n))
	}
	if !slices.Equal(got, wanted) {
		c.t.Errorf("%s: data keys = %v, want %v", when, got, wanted)
	}
}

func TestDataKeyIsKeptWhileARunBlockOrRestoreNeedsIt(t *testing.T) {
	c := newEncryptedCatalog(t)
	ctx := context.Background()
	other := &encryptedCatalog{backupTestDatabase: c.backupTestDatabase, t: t, store: c.store, runs: 100}
	c.must(c.QueryRow(`INSERT INTO users (email, password_hash, display_name) VALUES ('other@example.test', 'hash', 'Other') RETURNING id`).Scan(&other.userID))
	other.jobID = other.createJob(t)
	c.encryptJob(t, other.jobID, "public")
	other.start()

	run := c.start()
	c.assertKeys("running backup without a block", 1)
	blocks := c.record(1, "content")
	c.publish(run, blocks["content"])
	c.assertKeys("block in a snapshot", 1)

	// A restore froze the block before its snapshot expired.
	var restoreRunID string
	c.must(c.QueryRow(`
		WITH job AS (
			INSERT INTO restore_jobs (user_id, backup_job_id, source_backup_ref, source_snapshot_ref, selected_paths, target_provider, target_root, conflict_strategy, config_fingerprint)
			VALUES ($1, $2, $2, $2, '["/docs"]', 'nextcloud', '/restore', 'SKIP', $4) RETURNING id
		), run AS (
			INSERT INTO restore_runs (restore_job_id, generation, status) SELECT id, 1, 'RUNNING' FROM job RETURNING id
		), item AS (
			INSERT INTO restore_items (restore_run_id, snapshot_relative_path, is_dir, target_path) SELECT id, 'docs/file', FALSE, '/restore/docs/file' FROM run RETURNING id
		), block AS (
			INSERT INTO restore_item_blocks (restore_item_id, ordinal, pack_remote_path, pack_sha256, pack_size_bytes, payload_offset, payload_length, block_sha256, plaintext_size, pack_block_id, data_key_id)
			SELECT item.id, 0, '/packs/content', b.sha256, 1, b.payload_offset, b.payload_length, b.sha256, b.plaintext_size, b.pack_block_id, b.data_key_id FROM item, backup_blocks b WHERE b.id = $3
		) SELECT id FROM run`, c.userID, c.jobID, blocks["content"], bytes.Repeat([]byte{1}, 32)).Scan(&restoreRunID))
	c.must(c.store.ExpireBackupSnapshotsContext(ctx, c.jobID, 0))
	packs, err := c.store.ListBackupReclaimablePacksContext(ctx, c.jobID, 10)
	c.must(err)
	if len(packs) != 1 {
		t.Fatalf("reclaimable packs = %v, want one", packs)
	}
	c.reclaim(packs[0].ID)
	for _, state := range []string{"QUEUED", "PLANNING", "RUNNING", "WAITING_RATE_LIMIT", "VERIFYING", "CANCELLING"} {
		_, err := c.Exec(`UPDATE restore_runs SET status = $2 WHERE id = $1`, restoreRunID, state)
		c.must(err)
		c.assertKeys("restore in state "+state, 1)
	}
	_, err = c.Exec(`UPDATE restore_runs SET status = 'COMPLETED' WHERE id = $1`, restoreRunID)
	c.must(err)
	c.assertKeys("finished restore")

	var others int
	c.must(other.QueryRow(`SELECT COUNT(*) FROM backup_data_keys WHERE backup_job_id = $1`, other.jobID).Scan(&others))
	if others != 1 {
		t.Errorf("another job has %d data keys, want its own one untouched", others)
	}
}

func TestEncryptedRetentionAndCompactionKeepLiveBlocks(t *testing.T) {
	c := newEncryptedCatalog(t)
	ctx := context.Background()
	first := c.start()
	keep := c.record(1, "keep")
	c.publish(first, keep["keep"])
	second := c.start()
	// One pack with blocks of both runs.
	shared := c.record(2, "live", "dead")
	if _, err := c.Exec(`UPDATE backup_blocks SET backup_pack_id = (SELECT backup_pack_id FROM backup_blocks WHERE id = $1) WHERE id = $2`, shared["live"], keep["keep"]); err != nil {
		t.Fatal(err)
	}
	c.publish(second, keep["keep"], shared["live"], shared["dead"])
	third := c.start()
	c.record(3, "unreferenced")
	c.publish(third, keep["keep"], shared["live"])

	c.must(c.store.ExpireBackupSnapshotsContext(ctx, c.jobID, 1))
	packs, err := c.store.ListBackupReclaimablePacksContext(ctx, c.jobID, 10)
	c.must(err)
	if len(packs) != 2 {
		t.Fatalf("reclaimable packs = %d, want the emptied and the unreferenced one", len(packs))
	}
	for _, pack := range packs {
		c.reclaim(pack.ID)
	}
	c.assertKeys("after retention", 1, 2)

	candidate, err := c.store.FindBackupCompactionCandidateContext(ctx, c.jobID)
	c.must(err)
	if candidate == nil {
		t.Fatal("no pack to compact")
	}
	live, err := c.store.ListBackupLiveBlocksContext(ctx, c.jobID, candidate.ID)
	c.must(err)
	type reference struct{ blockID, dataKeyID string }
	want := map[string]reference{
		keep["keep"]:   {string(testBlock("keep").Hash[:16]), testDataKeyID(1)},
		shared["live"]: {string(testBlock("live").Hash[:16]), testDataKeyID(2)},
	}
	if len(live) != len(want) {
		t.Fatalf("live blocks = %d, want %d", len(live), len(want))
	}
	var moved []BackupPackBlock
	var ids []string
	for i, block := range live {
		if string(block.PackBlockID) != want[block.ID].blockID {
			t.Errorf("live block %s has pack block ID %x", block.ID, block.PackBlockID)
		}
		moved = append(moved, BackupPackBlock{Hash: block.Hash, PlaintextSize: block.Size, PayloadOffset: int64(1000 * (i + 1)), PayloadLength: maxEncryptedPayload})
		ids = append(ids, block.ID)
	}
	path, hash, size, _ := testPack("replacement")
	replacementID, err := c.store.ReplaceBackupPackLocatorsContext(ctx, c.jobID, candidate.ID, path, hash, size, moved, ids)
	c.must(err)
	c.must(c.store.MarkBackupPackDeletedContext(ctx, c.jobID, candidate.ID))
	c.assertKeys("after compaction", 1, 2)

	for i, id := range ids {
		var packID, keyID string
		var blockID []byte
		var offset int64
		c.must(c.QueryRow(`SELECT backup_pack_id, payload_offset, pack_block_id, data_key_id FROM backup_blocks WHERE id = $1`, id).Scan(&packID, &offset, &blockID, &keyID))
		if packID != replacementID || offset != moved[i].PayloadOffset || (reference{string(blockID), keyID}) != want[id] {
			t.Errorf("moved block %s = pack %s at %d with ID %x and key %s", id, packID, offset, blockID, keyID)
		}
	}
	var blocks int
	c.must(c.QueryRow(`SELECT COUNT(*) FROM backup_blocks WHERE backup_job_id = $1`, c.jobID).Scan(&blocks))
	if blocks != 2 {
		t.Errorf("catalog holds %d blocks, want only the live ones", blocks)
	}
}

func TestDeletingAnEncryptedJobRemovesItsKeyMaterial(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		t.Run(fmt.Sprintf("damaged=%v", damaged), func(t *testing.T) {
			c := newEncryptedCatalog(t)
			ctx := context.Background()
			run := c.start()
			blocks := c.record(1, "content")
			intact := c.record(1, "intact")
			c.publish(run, blocks["content"], intact["intact"])
			wantPacks := 2
			if damaged {
				// Retention then removes the snapshot's intact pack.
				var packID string
				c.must(c.QueryRow(`SELECT backup_pack_id FROM backup_blocks WHERE id = $1`, blocks["content"]).Scan(&packID))
				c.must(c.store.MarkBackupPackDamagedContext(ctx, c.jobID, packID))
				reclaimable, err := c.store.ListBackupReclaimablePacksContext(ctx, c.jobID, 10)
				c.must(err)
				if len(reclaimable) != 1 {
					t.Fatalf("reclaimable packs = %d, want 1", len(reclaimable))
				}
				c.reclaim(reclaimable[0].ID)
				wantPacks = 1
			}

			if ok, err := NewBackupAPIStore(c.DB).RequestBackupRepositoryDeletionContext(ctx, c.jobID, c.userID); err != nil || !ok {
				t.Fatalf("request deletion = (%v, %v)", ok, err)
			}
			packs, err := c.store.ListBackupPacksForDeletionContext(ctx, c.jobID, 10)
			c.must(err)
			if len(packs) != wantPacks {
				t.Fatalf("packs to delete = %d, want %d", len(packs), wantPacks)
			}
			for _, pack := range packs {
				c.must(c.store.MarkBackupPackDeletedContext(ctx, c.jobID, pack.ID))
			}
			if deleted, err := c.store.DeleteBackupJobAfterRepositoryCleanupContext(ctx, c.jobID); err != nil || !deleted {
				t.Fatalf("delete job = (%v, %v)", deleted, err)
			}

			var left int
			c.must(c.QueryRow(`SELECT (SELECT COUNT(*) FROM backup_jobs) + (SELECT COUNT(*) FROM backup_data_keys) + (SELECT COUNT(*) FROM backup_blocks)`).Scan(&left))
			if left != 0 {
				t.Errorf("%d rows left, want no job, key or block", left)
			}
		})
	}
}

func TestPackIsReservedForDeletionOnlyWhileNothingNeedsIt(t *testing.T) {
	c := newEncryptedCatalog(t)
	ctx := context.Background()
	run := c.start()
	blocks := c.record(1, "content")
	var packID string
	c.must(c.QueryRow(`SELECT backup_pack_id FROM backup_blocks WHERE id = $1`, blocks["content"]).Scan(&packID))
	lease := c.retention(t, c.jobID)
	reserve := func(lease Lease) bool {
		t.Helper()
		reserved, err := c.store.MarkBackupPackDeletePendingContext(ctx, lease, c.jobID, packID)
		c.must(err)
		return reserved
	}
	found := func() bool {
		t.Helper()
		_, found, err := c.store.FindBackupBlockContext(ctx, c.jobID, testBlock("content").Hash)
		c.must(err)
		return found
	}

	c.publish(run, blocks["content"])
	if reserve(lease) || !found() {
		t.Error("reserved a pack that a visible snapshot needs")
	}
	c.must(c.store.ExpireBackupSnapshotsContext(ctx, c.jobID, 0))
	if reserve(Lease{ID: lease.ID, Epoch: lease.Epoch + 1}) || !found() {
		t.Error("reserved a pack without holding the claim")
	}
	if err := c.store.MarkBackupPackDeletedContext(ctx, c.jobID, packID); err == nil {
		t.Error("marked a pack DELETED that was not reserved")
	}
	if !reserve(lease) || !reserve(lease) {
		t.Error("an unneeded pack was not reserved, or not again after an interruption")
	}
	if found() {
		t.Error("a reserved pack is still used for deduplication")
	}
	if packs, err := c.store.ListBackupReclaimablePacksContext(ctx, c.jobID, 10); err != nil || len(packs) != 1 {
		t.Errorf("reclaimable packs = (%v, %v), want the reserved one", packs, err)
	}
}

// An import has pack rows of its own, but reads the same objects as the job that
// writes to the repository.
func TestPacksThatAnImportReadsAreNotDeleted(t *testing.T) {
	c := newEncryptedCatalog(t)
	ctx := context.Background()
	c.start()
	blocks := c.record(1, "content")
	var packID string
	c.must(c.QueryRow(`SELECT backup_pack_id FROM backup_blocks WHERE id = $1`, blocks["content"]).Scan(&packID))
	lease := c.retention(t, c.jobID)

	// Two users have imported the repository.
	importJob := func(name string) (jobID, importedPack string) {
		c.must(c.QueryRow(`INSERT INTO users (email, password_hash, display_name) VALUES ($1, 'hash', 'Name') RETURNING id`, name+"@example.test").Scan(&jobID))
		c.must(c.QueryRow(`
			INSERT INTO backup_jobs (user_id, repository_id, imported, source_url, source_username, source_password_encrypted, target_url, target_username,
				target_password_encrypted, source_provider, target_provider, target_dir, repository_root, cron_expression, timezone)
			SELECT $2, repository_id, TRUE, '', '', '', '', '', '', '', '', '/', '/', '', 'UTC' FROM backup_jobs WHERE id = $1 RETURNING id`, c.jobID, jobID).Scan(&jobID))
		c.must(c.QueryRow(`
			INSERT INTO backup_packs (backup_job_id, remote_rel_path, sha256, size_bytes, state)
			SELECT $2, remote_rel_path, sha256, size_bytes, 'READY' FROM backup_packs WHERE id = $1 RETURNING id`, packID, jobID).Scan(&importedPack))
		return jobID, importedPack
	}
	importID, importedPack := importJob("first")
	otherImportID, _ := importJob("second")

	var checkID string
	expect := func(when string, free bool) {
		t.Helper()
		for list, find := range map[string]func(context.Context, string, int) ([]BackupPack, error){
			"reclaimable": c.store.ListBackupReclaimablePacksContext, "deletable": c.store.ListBackupPacksForDeletionContext,
		} {
			packs, err := find(ctx, c.jobID, 10)
			c.must(err)
			if (len(packs) == 1) != free {
				t.Errorf("%s: %d %s packs, want free = %v", when, len(packs), list, free)
			}
		}
		reserved, err := c.store.MarkBackupPackDeletePendingContext(ctx, lease, c.jobID, packID)
		c.must(err)
		if reserved != free {
			t.Errorf("%s: reserved = %v, want %v", when, reserved, free)
		}
		// Another import can be removed at any time, since that deletes no object.
		packs, err := c.store.ListBackupPacksForDeletionContext(ctx, otherImportID, 10)
		if err != nil || len(packs) != 1 {
			t.Errorf("%s: another import cannot be removed: %d packs, %v", when, len(packs), err)
		}
	}

	c.must(c.QueryRow(`INSERT INTO backup_maintenance (backup_job_id, kind, state, verify_mode) VALUES ($1, 'VERIFY', 'RUNNING', 'FULL') RETURNING id`, importID).Scan(&checkID))
	_, err := c.Exec(`INSERT INTO backup_verify_targets (backup_maintenance_id, backup_pack_id, pack_remote_path, pack_sha256, pack_size_bytes)
		SELECT $1, id, remote_rel_path, sha256, size_bytes FROM backup_packs WHERE id = $2`, checkID, importedPack)
	c.must(err)
	expect("check of the import", false)
	_, err = c.Exec(`UPDATE backup_maintenance SET state = 'COMPLETED' WHERE id = $1`, checkID)
	c.must(err)

	var runID string
	c.must(c.QueryRow(`
		WITH job AS (
			INSERT INTO restore_jobs (user_id, backup_job_id, source_backup_ref, source_snapshot_ref, target_provider, target_root, conflict_strategy, config_fingerprint)
			SELECT user_id, id, id, id, 'nextcloud', '/', 'SKIP', decode(repeat('00', 32), 'hex') FROM backup_jobs WHERE id = $1 RETURNING id
		) INSERT INTO restore_runs (restore_job_id, generation, status) SELECT id, 1, 'RUNNING' FROM job RETURNING id`, importID).Scan(&runID))
	_, err = c.Exec(`INSERT INTO restore_pack_pins (restore_run_id, backup_pack_id) VALUES ($1, $2)`, runID, importedPack)
	c.must(err)
	expect("restore from the import", false)
	if left, err := c.store.HasBackupPacksContext(ctx, c.jobID); err != nil || !left {
		t.Errorf("packs left = (%v, %v), want true", left, err)
	}
	_, err = c.Exec(`DELETE FROM restore_pack_pins WHERE restore_run_id = $1`, runID)
	c.must(err)
	expect("nothing", true)
}
