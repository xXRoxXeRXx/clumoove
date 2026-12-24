package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lib/pq"
)

var (
	// ErrBackupCredentialsInUse reports that a run, check, restore or deletion
	// works with the credentials of the backup job.
	ErrBackupCredentialsInUse = errors.New("backup credentials are in use")
	// ErrBackupRepositoryMissing reports that a job has stored packs, but its
	// repository was not found at the new connection.
	ErrBackupRepositoryMissing = errors.New("backup repository is missing at the new connection")
	// ErrBackupCredentialsNotStored wraps every failure of the database.
	ErrBackupCredentialsNotStored = errors.New("backup credentials were not stored")
	// ErrBackupHasNoSource reports an attempt to connect the source of an import.
	ErrBackupHasNoSource = errors.New("imported backup has no source")
)

// ReplaceBackupCredentialsParams describes a new connection for one side of a
// backup job. The caller has tested it and confirmed that it leads to the same
// account and repository.
type ReplaceBackupCredentialsParams struct {
	JobID, UserID string
	// Role is "source" or "target".
	Role       string
	Connection BackupConnectionSnapshot
	// AccountID is empty without OAuth.
	AccountID string
	// RepositoryFound says that the target holds the marker of this repository. It
	// may only be missing while the job has not stored any packs.
	RepositoryFound bool
}

// replaceBackupCredentialsContext stores new credentials unless something uses
// the current ones. It returns sql.ErrNoRows for an absent or foreign job. A
// deletion that waits for its next attempt does not use them: without this it
// could never end after its credentials became unreadable.
func replaceBackupCredentialsContext(ctx context.Context, database *sql.DB, p ReplaceBackupCredentialsParams) error {
	err := replaceBackupCredentialsTx(ctx, database, p)
	for _, refusal := range []error{nil, sql.ErrNoRows, ErrBackupCredentialsInUse, ErrBackupRepositoryMissing, ErrBackupHasNoSource} {
		if err == refusal {
			return err
		}
	}
	return fmt.Errorf("%w: %w", ErrBackupCredentialsNotStored, err)
}

func replaceBackupCredentialsTx(ctx context.Context, database *sql.DB, p ReplaceBackupCredentialsParams) error {
	prefix, ok := credentialColumns(p.Role)
	if !ok {
		return fmt.Errorf("invalid backup credential role %q", p.Role)
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin backup credential replacement: %w", err)
	}
	defer tx.Rollback()

	var lockID int64
	var imported, running bool
	err = tx.QueryRowContext(ctx, `
		SELECT lock_id, imported, status = ANY($3::text[]) FROM backup_jobs WHERE id = $1 AND user_id = $2 FOR UPDATE`,
		p.JobID, p.UserID, pq.Array([]string{"QUEUED", "SCANNING", "RUNNING", "VERIFYING"})).Scan(&lockID, &imported, &running)
	if err != nil {
		return err
	}
	if imported && p.Role == "source" {
		return ErrBackupHasNoSource
	}
	if running {
		return ErrBackupCredentialsInUse
	}
	// Workers hold this lock while they use the repository, also for a run that was
	// paused but has not stopped yet. A task that is claimed but still waits for
	// the lock loads the job, and so the new credentials, only afterwards.
	var free bool
	if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock($1)`, lockID).Scan(&free); err != nil {
		return fmt.Errorf("lock backup repository: %w", err)
	}
	if !free {
		return ErrBackupCredentialsInUse
	}
	var restoring, hasPacks bool
	err = tx.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM restore_runs r JOIN restore_jobs j ON j.id = r.restore_job_id
			WHERE j.backup_job_id = $1 AND r.status IN ('QUEUED','PLANNING','RUNNING','VERIFYING','CANCELLING')),
		EXISTS (SELECT 1 FROM backup_packs WHERE backup_job_id = $1 AND state <> 'DELETED')`, p.JobID).Scan(&restoring, &hasPacks)
	if err != nil {
		return fmt.Errorf("check use of backup credentials: %w", err)
	}
	if restoring {
		return ErrBackupCredentialsInUse
	}
	if p.Role == "target" && hasPacks && !p.RepositoryFound {
		return ErrBackupRepositoryMissing
	}
	c := p.Connection
	result, err := tx.ExecContext(ctx, `
		UPDATE backup_jobs SET `+prefix+`_profile_id = $2, `+prefix+`_url = $3, `+prefix+`_username = $4, `+prefix+`_password_encrypted = $5,
			`+prefix+`_refresh_token_encrypted = $6, `+prefix+`_token_expires_at = $7, `+prefix+`_mega_session_id_encrypted = $8,
			`+prefix+`_mega_master_key_encrypted = $9, `+prefix+`_account_id = COALESCE($10, `+prefix+`_account_id), updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND `+prefix+`_provider = $11`,
		p.JobID, c.ProfileID, c.URL, c.Username, c.PasswordEncrypted, c.RefreshTokenEncrypted, c.TokenExpiresAt,
		c.MegaSessionIDEncrypted, c.MegaMasterKeyEncrypted, nullableBackupString(p.AccountID), c.Provider)
	if err != nil {
		return fmt.Errorf("replace backup credentials: %w", err)
	}
	if updated, err := result.RowsAffected(); err != nil {
		return err
	} else if updated != 1 {
		return errors.New("backup provider does not match the new connection")
	}
	return tx.Commit()
}

// recordBackupAccountContext remembers the account of an OAuth connection. It
// never changes a recorded one.
func recordBackupAccountContext(ctx context.Context, database *sql.DB, jobID, role, accountID string) error {
	prefix, ok := credentialColumns(role)
	if !ok || accountID == "" {
		return errors.New("invalid backup account")
	}
	_, err := database.ExecContext(ctx, `UPDATE backup_jobs SET `+prefix+`_account_id = $2 WHERE id = $1 AND `+prefix+`_account_id IS NULL`, jobID, accountID)
	return err
}
