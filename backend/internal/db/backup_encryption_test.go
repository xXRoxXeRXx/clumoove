package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	maxPlainPayload     = 4 * 1024 * 1024
	maxEncryptedPayload = maxPlainPayload + 12 + 16
)

// TestBackupEncryptionDDLIsInSchemaAndMigration guards both DDL sources without
// a database.
func TestBackupEncryptionDDLIsInSchemaAndMigration(t *testing.T) {
	for _, path := range []string{filepath.Join("..", "..", "..", "db", "schema.sql"), "db.go"} {
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, fragment := range []string{
			"encryption_public_key BYTEA", "encrypted_private_key BYTEA", "private_key_salt BYTEA",
			"private_key_kdf_time INT", "private_key_kdf_memory_kib INT", "private_key_kdf_threads INT",
			"CONSTRAINT chk_backup_jobs_encryption_keys CHECK (num_nonnulls(",
			"CREATE TABLE IF NOT EXISTS backup_data_keys (",
			"CONSTRAINT chk_backup_blocks_payload_length CHECK (payload_length BETWEEN 1 AND 4194332)",
			"CONSTRAINT chk_restore_item_blocks_payload_length CHECK (payload_length BETWEEN 1 AND 4194332)",
			"format_checked BOOLEAN NOT NULL DEFAULT FALSE", "FUNCTION require_backup_format_check()", "TRIGGER require_backup_runs_format_check",
			"CONSTRAINT chk_backup_blocks_encryption", "CONSTRAINT chk_restore_item_blocks_encryption",
			"CONSTRAINT fk_backup_blocks_data_key FOREIGN KEY (backup_job_id, data_key_id) REFERENCES backup_data_keys(backup_job_id, id)",
		} {
			if !strings.Contains(string(source), fragment) {
				t.Errorf("%s lacks %q", path, fragment)
			}
		}
	}
}

// startRun claims a run for jobID and moves it to RUNNING.
func (d backupTestDatabase) startRun(t *testing.T, jobID string) (*BackupJob, *BackupRun) {
	t.Helper()
	ctx, store := context.Background(), NewBackupStore(d.DB)
	if _, err := store.ClaimBackupJobPassContext(ctx, jobID, "manual", nil); err != nil {
		t.Fatal(err)
	}
	job, run, err := store.ClaimNextQueuedBackupRunContext(ctx)
	if err != nil || run == nil {
		t.Fatalf("claim queued run = (%v, %v), want a run", run, err)
	}
	if ok, err := store.TransitionBackupRunContext(ctx, jobID, run.Generation, run.ID, "SCANNING", "RUNNING"); err != nil || !ok {
		t.Fatalf("start run = (%v, %v)", ok, err)
	}
	return job, run
}

// A worker from before encrypted backups claims runs without format_checked.
func TestAWorkerThatIgnoresTheFormatCannotClaimAnEncryptedRun(t *testing.T) {
	for _, encrypted := range []bool{false, true} {
		t.Run(fmt.Sprintf("encrypted=%v", encrypted), func(t *testing.T) {
			database := newBackupTestDatabase(t)
			ctx, store := context.Background(), NewBackupStore(database.DB)
			jobID := database.createJob(t)
			if encrypted {
				database.encryptJob(t, jobID, "public")
			}
			claim, err := store.ClaimBackupJobPassContext(ctx, jobID, "manual", nil)
			if err != nil || claim.Run == nil {
				t.Fatalf("queue run = (%+v, %v)", claim, err)
			}
			_, err = database.Exec(`UPDATE backup_runs SET state = 'SCANNING', started_at = CURRENT_TIMESTAMP WHERE id = $1 AND state = 'QUEUED'`, claim.Run.ID)
			if !encrypted {
				if err != nil {
					t.Errorf("claim of an unencrypted run by an old worker: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("an old worker claimed an encrypted run")
			}
			if _, run, err := store.ClaimNextQueuedBackupRunContext(ctx); err != nil || run == nil || run.ID != claim.Run.ID {
				t.Errorf("claim by a current worker = (%+v, %v), want the run", run, err)
			}
		})
	}
}

func testPack(name string, blocks ...BackupPackBlock) (string, []byte, int64, []BackupPackBlock) {
	hash := sha256.Sum256([]byte(name))
	return "/packs/" + name, hash[:], maxPlainPayload, blocks
}

func testBlock(content string) BackupPackBlock {
	hash := sha256.Sum256([]byte(content))
	return BackupPackBlock{Hash: hash[:], PlaintextSize: maxPlainPayload, PayloadOffset: 36, PayloadLength: maxPlainPayload}
}

func TestEncryptedBlocksKeepTheirDataKey(t *testing.T) {
	database := newBackupTestDatabase(t)
	ctx, store := context.Background(), NewBackupStore(database.DB)
	jobID := database.createJob(t)
	database.encryptJob(t, jobID, "public")
	job, run := database.startRun(t, jobID)
	owned, err := store.GetBackupJobForOwnerContext(ctx, jobID, database.userID)
	if err != nil {
		t.Fatal(err)
	}
	if string(job.EncryptionPublicKey) != "public" || string(owned.EncryptionPublicKey) != "public" {
		t.Errorf("public key = (claimed %q, loaded %q), want public", job.EncryptionPublicKey, owned.EncryptionPublicKey)
	}
	if encoded, err := json.Marshal(job); err != nil || bytes.Contains(bytes.ToLower(encoded), []byte("key")) {
		t.Errorf("job JSON = %s, %v; want no key material", encoded, err)
	}

	const keyID = "aaaaaaaa-0000-4000-8000-000000000001"
	if err := store.CreateBackupDataKeyContext(ctx, jobID, run.Generation+1, run.ID, keyID, []byte("wrapped")); err == nil {
		t.Error("a superseded run stored a data key")
	}
	if err := store.CreateBackupDataKeyContext(ctx, jobID, run.Generation, run.ID, keyID, []byte("wrapped")); err != nil {
		t.Fatalf("store data key: %v", err)
	}
	record := func(name string, block BackupPackBlock) error {
		path, hash, size, blocks := testPack(name, block)
		_, err := store.RecordBackupPackAndBlocksContext(ctx, jobID, path, hash, size, blocks)
		return err
	}
	encrypted := testBlock("encrypted")
	encrypted.PayloadLength, encrypted.PackBlockID, encrypted.DataKeyID = maxEncryptedPayload, bytes.Repeat([]byte{7}, 16), keyID
	if err := record("encrypted", encrypted); err != nil {
		t.Fatalf("record full-size encrypted block: %v", err)
	}
	for name, change := range map[string]func(*BackupPackBlock){
		"unknown data key":     func(b *BackupPackBlock) { b.DataKeyID = "aaaaaaaa-0000-4000-8000-000000000002" },
		"block ID without key": func(b *BackupPackBlock) { b.DataKeyID = "" },
		"oversized payload":    func(b *BackupPackBlock) { b.PayloadLength++ },
	} {
		block := testBlock(name)
		block.PayloadLength, block.PackBlockID, block.DataKeyID = encrypted.PayloadLength, encrypted.PackBlockID, keyID
		change(&block)
		if err := record(name, block); err == nil {
			t.Errorf("recorded a block with %s", name)
		}
	}

	var blockID []byte
	var dataKeyID string
	if err := database.QueryRow(`SELECT pack_block_id, data_key_id FROM backup_blocks WHERE backup_job_id = $1`, jobID).Scan(&blockID, &dataKeyID); err != nil || !bytes.Equal(blockID, encrypted.PackBlockID) || dataKeyID != keyID {
		t.Errorf("stored reference = (%x, %s, %v)", blockID, dataKeyID, err)
	}
	if _, err := database.Exec(`DELETE FROM backup_data_keys WHERE id = $1`, keyID); err == nil {
		t.Error("deleted a data key that a block still references")
	}

	// The key outlives its run, and goes with the job.
	if _, err := database.Exec(`DELETE FROM backup_runs WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	countKeys := func() (count int) {
		t.Helper()
		if err := database.QueryRow(`SELECT COUNT(*) FROM backup_data_keys`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if got := countKeys(); got != 1 {
		t.Errorf("data keys after deleting the run = %d, want 1", got)
	}
	if _, err := database.Exec(`UPDATE backup_jobs SET status = 'DELETING' WHERE id = $1`, jobID); err != nil {
		t.Fatal(err)
	}
	var packID string
	if err := database.QueryRow(`SELECT id FROM backup_packs WHERE backup_job_id = $1`, jobID).Scan(&packID); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkBackupPackDeletedContext(ctx, jobID, packID); err != nil {
		t.Fatal(err)
	}
	if deleted, err := store.DeleteBackupJobAfterRepositoryCleanupContext(ctx, jobID); err != nil || !deleted {
		t.Fatalf("delete job = (%v, %v)", deleted, err)
	}
	if got := countKeys(); got != 0 {
		t.Errorf("data keys after deleting the job = %d, want 0", got)
	}
}

func TestJobKeysMustMatchItsFormat(t *testing.T) {
	database := newBackupTestDatabase(t)
	jobID := database.createJob(t)
	for name, update := range map[string]string{
		"encrypted format without keys": `UPDATE backup_jobs SET format_version = 2 WHERE id = $1`,
		"plaintext format with a key":   `UPDATE backup_jobs SET encryption_public_key = 'public' WHERE id = $1`,
	} {
		if _, err := database.Exec(update, jobID); err == nil {
			t.Errorf("stored a job with %s", name)
		}
	}
}

// TestBackupEncryptionUpgradesExistingInstallation takes the schema back to its
// state before format v2, keeps a v1 backup in it, and starts the new version.
func TestBackupEncryptionUpgradesExistingInstallation(t *testing.T) {
	database := newBackupTestDatabase(t)
	ctx, store := context.Background(), NewBackupStore(database.DB)
	jobID := database.createJob(t)
	if _, err := database.Exec(`
		ALTER TABLE backup_jobs DROP COLUMN encryption_public_key, DROP COLUMN encrypted_private_key, DROP COLUMN private_key_salt,
			DROP COLUMN private_key_kdf_time, DROP COLUMN private_key_kdf_memory_kib, DROP COLUMN private_key_kdf_threads;
		ALTER TABLE backup_blocks DROP COLUMN pack_block_id, DROP COLUMN data_key_id, DROP CONSTRAINT chk_backup_blocks_payload_length,
			ADD CONSTRAINT backup_blocks_payload_length_check CHECK (payload_length BETWEEN 1 AND 4194304);
		ALTER TABLE restore_item_blocks DROP COLUMN pack_block_id, DROP COLUMN data_key_id, DROP CONSTRAINT chk_restore_item_blocks_payload_length,
			ADD CONSTRAINT restore_item_blocks_payload_length_check CHECK (payload_length BETWEEN 1 AND 4194304);
		DROP TABLE backup_data_keys`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`
		WITH pack AS (INSERT INTO backup_packs (backup_job_id, remote_rel_path, sha256, size_bytes, state) VALUES ($1, '/packs/old', $2, 100, 'READY') RETURNING id)
		INSERT INTO backup_blocks (backup_job_id, sha256, plaintext_size, backup_pack_id, payload_offset, payload_length) SELECT $1, $2, 4194304, id, 52, 4194304 FROM pack`,
		jobID, bytes.Repeat([]byte{1}, 32)); err != nil {
		t.Fatal(err)
	}

	// Every restart runs the migration again.
	database.migrate(t)
	database.migrate(t)

	if id, found, err := store.FindBackupBlockContext(ctx, jobID, bytes.Repeat([]byte{1}, 32)); err != nil || !found || id == "" {
		t.Errorf("existing v1 block = (%q, %v, %v), want it unchanged", id, found, err)
	}
	job, run := database.startRun(t, jobID)
	if job.FormatVersion != 1 || job.EncryptionPublicKey != nil {
		t.Errorf("existing job = version %d with key %q, want v1 without a key", job.FormatVersion, job.EncryptionPublicKey)
	}
	path, hash, size, blocks := testPack("v1", testBlock("new v1 block"))
	if _, err := store.RecordBackupPackAndBlocksContext(ctx, jobID, path, hash, size, blocks); err != nil {
		t.Errorf("record v1 block after upgrade: %v", err)
	}

	const keyID = "aaaaaaaa-0000-4000-8000-000000000001"
	database.encryptJob(t, jobID, "public")
	if err := store.CreateBackupDataKeyContext(ctx, jobID, run.Generation, run.ID, keyID, []byte("wrapped")); err != nil {
		t.Fatal(err)
	}
	block := testBlock("v2 block")
	block.PayloadLength, block.PackBlockID, block.DataKeyID = maxEncryptedPayload, bytes.Repeat([]byte{7}, 16), keyID
	path, hash, size, blocks = testPack("v2", block)
	if _, err := store.RecordBackupPackAndBlocksContext(ctx, jobID, path, hash, size, blocks); err != nil {
		t.Errorf("record v2 block after upgrade: %v", err)
	}

	for table, want := range map[string]string{
		"backup_blocks":       "[chk_backup_blocks_encryption chk_backup_blocks_payload_length fk_backup_blocks_data_key]",
		"restore_item_blocks": "[chk_restore_item_blocks_encryption chk_restore_item_blocks_payload_length]",
		"backup_jobs":         "[chk_backup_jobs_encryption_keys]",
	} {
		rows, err := database.Query(`SELECT conname FROM pg_constraint WHERE conrelid = $1::regclass AND (conname LIKE '%payload_length%' OR conname LIKE '%encryption%' OR conname LIKE '%data_key') ORDER BY conname COLLATE "C"`, table)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			names = append(names, name)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(names); got != want {
			t.Errorf("%s constraints = %s, want %s", table, got, want)
		}
	}
}

// Older versions allowed a repository and its data keys only once per
// installation, which prevented imports next to the job that writes to it.
func TestImportNextToItsJobIsPossibleAfterUpgrade(t *testing.T) {
	database := newBackupTestDatabase(t)
	if _, err := database.Exec(`
		DROP INDEX idx_backup_jobs_repository, idx_backup_jobs_imported_repository;
		ALTER TABLE backup_jobs ADD CONSTRAINT backup_jobs_repository_id_key UNIQUE (repository_id);
		ALTER TABLE backup_data_keys ADD CONSTRAINT backup_data_keys_pkey PRIMARY KEY (id)`); err != nil {
		t.Fatal(err)
	}
	jobID := database.createJob(t)
	database.migrate(t)
	database.migrate(t)

	copyJob := func(imported bool) (id string, err error) {
		err = database.QueryRow(`
			INSERT INTO backup_jobs (user_id, repository_id, imported, source_url, source_username, source_password_encrypted, target_url, target_username,
				target_password_encrypted, source_provider, target_provider, target_dir, repository_root, cron_expression, timezone)
			SELECT user_id, repository_id, $2, '', '', '', '', '', '', '', '', '/', '/', '', 'UTC' FROM backup_jobs WHERE id = $1 RETURNING id`, jobID, imported).Scan(&id)
		return id, err
	}
	importID, err := copyJob(true)
	if err != nil {
		t.Fatalf("import next to the job: %v", err)
	}
	if _, err := copyJob(true); err == nil {
		t.Error("a user imported a repository twice")
	}
	if _, err := copyJob(false); err == nil {
		t.Error("two jobs can write to one repository")
	}
	const keyID = "aaaaaaaa-0000-4000-8000-000000000001"
	insertKey := `INSERT INTO backup_data_keys (id, backup_job_id, wrapped_key) VALUES ($1, $2, 'wrapped')`
	for _, id := range []string{jobID, importID} {
		if _, err := database.Exec(insertKey, keyID, id); err != nil {
			t.Errorf("store the key for a job: %v", err)
		}
	}
	if _, err := database.Exec(insertKey, keyID, jobID); err == nil {
		t.Error("a job stored a key twice")
	}
}
