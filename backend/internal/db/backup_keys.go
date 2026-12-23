package db

import (
	"context"
	"database/sql"
	"fmt"

	"backend/internal/backuprepo"
)

// BackupKeys is the stored key material of a backup job. An unencrypted one has
// neither a key pair nor data keys.
type BackupKeys struct {
	FormatVersion int
	RepositoryID  string
	Imported      bool
	KeyPair       backuprepo.KeyPair
	// WrappedDataKeys holds data keys by ID: those of the selected files for a
	// restore preview, otherwise all that the job has.
	WrappedDataKeys map[string][]byte
}

// backupKeyColumns selects the values for BackupKeys.columns from backup_jobs j.
const backupKeyColumns = `j.format_version, j.repository_id, j.imported, j.encryption_public_key, j.encrypted_private_key, j.private_key_salt,
			COALESCE(j.private_key_kdf_time, 0), COALESCE(j.private_key_kdf_memory_kib, 0), COALESCE(j.private_key_kdf_threads, 0)`

func (k *BackupKeys) columns() []any {
	private := &k.KeyPair.Private
	return []any{&k.FormatVersion, &k.RepositoryID, &k.Imported, &k.KeyPair.PublicKey, &private.Ciphertext, &private.Salt,
		&private.KDF.Time, &private.KDF.MemoryKiB, &private.KDF.Threads}
}

// listWrappedDataKeysContext runs a query for the ID and wrapped key of data keys.
func listWrappedDataKeysContext(ctx context.Context, database *sql.DB, query string, args ...any) (map[string][]byte, error) {
	rows, err := database.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list wrapped data keys: %w", err)
	}
	defer rows.Close()
	keys := map[string][]byte{}
	for rows.Next() {
		var id string
		var wrapped []byte
		if err := rows.Scan(&id, &wrapped); err != nil {
			return nil, err
		}
		keys[id] = wrapped
	}
	return keys, rows.Err()
}

func getBackupKeysContext(ctx context.Context, database *sql.DB, jobID, userID string) (*BackupKeys, error) {
	keys := &BackupKeys{}
	err := database.QueryRowContext(ctx, `
		SELECT `+backupKeyColumns+`
		FROM backup_jobs j WHERE j.id = $1 AND j.user_id = $2 AND j.deletion_state = 'ACTIVE'`, jobID, userID).Scan(keys.columns()...)
	if err != nil {
		return nil, fmt.Errorf("load backup key pair: %w", err)
	}
	keys.WrappedDataKeys, err = listWrappedDataKeysContext(ctx, database, `SELECT id, wrapped_key FROM backup_data_keys WHERE backup_job_id = $1`, jobID)
	if err != nil {
		return nil, err
	}
	return keys, nil
}

// replaceBackupPrivateKeyContext is one statement that compares the stored key,
// so of two changes based on the same key only one succeeds. The random nonce
// and salt make every stored value unique. It also queues RETENTION, which
// replaces the catalog copies at the target that still accept the old passphrase.
// catalog_copy_outdated_at outlives the task, in case that is cancelled.
func replaceBackupPrivateKeyContext(ctx context.Context, database *sql.DB, jobID, userID string, current, replacement backuprepo.ProtectedKey) (bool, error) {
	result, err := database.ExecContext(ctx, `
		WITH changed AS (
			UPDATE backup_jobs SET encrypted_private_key = $3, private_key_salt = $4,
				private_key_kdf_time = $5, private_key_kdf_memory_kib = $6, private_key_kdf_threads = $7,
				catalog_copy_outdated_at = CURRENT_TIMESTAMP
			WHERE id = $1 AND user_id = $2 AND deletion_state = 'ACTIVE' AND NOT imported AND encrypted_private_key = $8
			RETURNING id
		)
		INSERT INTO backup_maintenance (backup_job_id, kind) SELECT id, 'RETENTION' FROM changed`,
		jobID, userID, replacement.Ciphertext, replacement.Salt, replacement.KDF.Time, replacement.KDF.MemoryKiB, replacement.KDF.Threads, current.Ciphertext)
	if err != nil {
		return false, fmt.Errorf("replace backup private key: %w", err)
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}
