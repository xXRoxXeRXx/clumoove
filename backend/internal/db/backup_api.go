package db

import (
	"context"
	"database/sql"
	"time"

	"backend/internal/backuprepo"

	"github.com/lib/pq"
)

// BackupConnectionSnapshot is one endpoint of a new backup job as persisted with
// the job: the resolved connection plus its already-encrypted credentials. No
// plaintext secret ever reaches this package.
type BackupConnectionSnapshot struct {
	// ProfileID is the saved connection profile the endpoint was resolved from.
	ProfileID              string
	Provider               string
	URL                    string
	Username               string
	PasswordEncrypted      string
	RefreshTokenEncrypted  sql.NullString
	TokenExpiresAt         sql.NullTime
	MegaSessionIDEncrypted sql.NullString
	MegaMasterKeyEncrypted sql.NullString
}

// CreateBackupJobParams describes a new backup job and its first schedule row.
type CreateBackupJobParams struct {
	UserID         string
	Source         BackupConnectionSnapshot
	Target         BackupConnectionSnapshot
	ResourceType   string
	SelectedPaths  StringArray
	TargetDir      string
	CronExpression string
	Timezone       string
	RetentionCount int
	Threads        int
	// RepositoryID is a new random UUID. Its randomness makes the repository root
	// unguessable, and the private key in KeyPair is bound to it.
	RepositoryID string
	// KeyPair makes the backup encrypted. Without it, the job is unencrypted.
	KeyPair *backuprepo.KeyPair
	// NextRun is the first fire time of the job's schedule.
	NextRun time.Time
}

// createBackupJobContext inserts the job and its active schedule in one
// transaction and returns the job id. The repository format follows from
// KeyPair and cannot change later.
func createBackupJobContext(ctx context.Context, database *sql.DB, p CreateBackupJobParams) (string, error) {
	resourceType := p.ResourceType
	if resourceType == "" {
		resourceType = DefaultBackupResourceType
	}
	formatVersion := backuprepo.FormatVersion
	// The key columns of an unencrypted job stay NULL.
	var publicKey, privateKey, salt, kdfTime, kdfMemory, kdfThreads any
	if keys := p.KeyPair; keys != nil {
		formatVersion = backuprepo.FormatVersionEncrypted
		publicKey, privateKey, salt = keys.PublicKey, keys.Private.Ciphertext, keys.Private.Salt
		kdfTime, kdfMemory, kdfThreads = keys.Private.KDF.Time, keys.Private.KDF.MemoryKiB, keys.Private.KDF.Threads
	}
	var id string
	tx, err := database.BeginTx(ctx, nil)
	if err == nil {
		err = tx.QueryRowContext(ctx, `
			INSERT INTO backup_jobs (user_id, source_profile_id, target_profile_id, source_url, source_username, source_password_encrypted,
				source_refresh_token_encrypted, source_token_expires_at, source_mega_session_id_encrypted, source_mega_master_key_encrypted,
				target_url, target_username, target_password_encrypted, target_refresh_token_encrypted, target_token_expires_at, target_mega_session_id_encrypted,
				target_mega_master_key_encrypted, source_provider, target_provider, resource_type, selected_paths, target_dir, repository_id, repository_root,
				cron_expression, timezone, retention_count, threads, format_version,
				encryption_public_key, encrypted_private_key, private_key_salt, private_key_kdf_time, private_key_kdf_memory_kib, private_key_kdf_threads)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $34, $20, $21, $26::uuid,
				$21 || '/.clumoove-backup/' || $26::uuid::text, $22, $23, $24, $25, $27, $28, $29, $30, $31, $32, $33) RETURNING id`,
			p.UserID, p.Source.ProfileID, p.Target.ProfileID, p.Source.URL, p.Source.Username, p.Source.PasswordEncrypted, p.Source.RefreshTokenEncrypted, p.Source.TokenExpiresAt, p.Source.MegaSessionIDEncrypted, p.Source.MegaMasterKeyEncrypted,
			p.Target.URL, p.Target.Username, p.Target.PasswordEncrypted, p.Target.RefreshTokenEncrypted, p.Target.TokenExpiresAt, p.Target.MegaSessionIDEncrypted, p.Target.MegaMasterKeyEncrypted, p.Source.Provider, p.Target.Provider, p.SelectedPaths, p.TargetDir,
			p.CronExpression, p.Timezone, p.RetentionCount, p.Threads,
			p.RepositoryID, formatVersion, publicKey, privateKey, salt, kdfTime, kdfMemory, kdfThreads, resourceType).Scan(&id)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO schedules (user_id, task_type, task_id, cron_expression, next_run_at, is_active) VALUES ($1, 'backup', $2, $3, $4, TRUE)`, p.UserID, id, p.CronExpression, p.NextRun)
	}
	if err == nil {
		err = tx.Commit()
	} else if tx != nil {
		_ = tx.Rollback()
	}
	if err != nil {
		return "", err
	}
	return id, nil
}

// pauseBackupJobContext pauses an owned job in a pausable state, cancels its
// in-flight runs and deactivates its schedule in one transaction. It reports
// false, with nothing changed, when the job is absent, not owned or not in a
// state that can pause.
func pauseBackupJobContext(ctx context.Context, database *sql.DB, jobID, userID string) (bool, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `UPDATE backup_jobs SET status = 'PAUSED', resume_after = NULL WHERE id = $1 AND user_id = $2 AND status = ANY($3::text[])`, jobID, userID, pq.Array(BackupActionSources(JobActionPause)))
	if err != nil {
		return false, err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if updated != 1 {
		return false, nil
	}
	if _, err = tx.ExecContext(ctx, `UPDATE backup_runs SET state = 'CANCELLED', resume_after = NULL, finished_at = CURRENT_TIMESTAMP WHERE backup_job_id = $1 AND state IN ('QUEUED','SCANNING','RUNNING','VERIFYING','WAITING_RATE_LIMIT')`, jobID); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM backup_snapshots WHERE backup_job_id = $1 AND state = 'PUBLISHING'`, jobID); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE schedules SET is_active = FALSE WHERE task_type = 'backup' AND task_id = $1`, jobID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// resumeBackupJobContext resumes an owned job in a resumable state and
// reactivates its schedule at the next fire time. The job row is locked while
// nextRun runs, so the schedule it computes from is the one that is persisted.
// It reports false, with nothing changed, when the job is absent, not owned or
// not in a state that can resume.
func resumeBackupJobContext(ctx context.Context, database *sql.DB, jobID, userID string, nextRun func(cronExpression, timezone string) (time.Time, error)) (bool, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var cronExpression, timezone string
	err = tx.QueryRowContext(ctx, `SELECT cron_expression, timezone FROM backup_jobs WHERE id = $1 AND user_id = $2 AND status = ANY($3::text[]) FOR UPDATE`, jobID, userID, pq.Array(BackupActionSources(JobActionResume))).Scan(&cronExpression, &timezone)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE backup_jobs SET status = 'IDLE' WHERE id = $1 AND user_id = $2 AND status = ANY($3::text[])`, jobID, userID, pq.Array(BackupActionSources(JobActionResume)))
	if err != nil {
		return false, err
	}
	next, err := nextRun(cronExpression, timezone)
	if err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE schedules SET is_active = TRUE, next_run_at = $1 WHERE task_type = 'backup' AND task_id = $2`, next, jobID); err != nil {
		return false, err
	}
	if updated, err := result.RowsAffected(); err != nil || updated != 1 {
		return false, nil
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// backupSnapshotRestorableContext reports whether snapshotID belongs to jobID
// and can be restored from: it is published and not known to be damaged.
func backupSnapshotRestorableContext(ctx context.Context, database *sql.DB, jobID, snapshotID string) (bool, error) {
	var exists bool
	err := database.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM backup_snapshots WHERE id = $1 AND backup_job_id = $2 AND state IN ('READY','PARTIAL') AND integrity_state <> 'DAMAGED')`, snapshotID, jobID).Scan(&exists)
	return exists, err
}

// anyBackupSnapshotPathPrefixContext calls match with the distinct prefixes of
// depth segments of all paths in snapshotID (owned by jobID), until one matches.
// Paths with fewer segments are left out.
func anyBackupSnapshotPathPrefixContext(ctx context.Context, database *sql.DB, jobID, snapshotID string, depth int, match func(prefix string) bool) (bool, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT DISTINCT array_to_string((string_to_array(i.relative_path, '/'))[1:$3::int], '/')
		FROM backup_snapshot_items i
		JOIN backup_snapshots s ON s.id = i.backup_snapshot_id
		WHERE s.id = $1 AND s.backup_job_id = $2 AND split_part(i.relative_path, '/', $3::int) <> ''`, snapshotID, jobID, depth)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var prefix string
		if err := rows.Scan(&prefix); err != nil {
			return false, err
		}
		if match(prefix) {
			return true, nil
		}
	}
	return false, rows.Err()
}
