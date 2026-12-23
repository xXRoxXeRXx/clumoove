package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"backend/internal/backuprepo"
)

// RestoreDataKeys are the data keys of an encrypted backup that one restore run
// needs, by data key ID. Every value is encrypted with ENCRYPTION_SECRET_KEY.
// Nil means that no keys were provided, unlike an empty map, which is right for
// a selection without file contents.
type RestoreDataKeys map[string]string

func (k RestoreDataKeys) Value() (driver.Value, error) {
	if k == nil {
		return nil, nil
	}
	return json.Marshal(map[string]string(k))
}

func (k *RestoreDataKeys) Scan(value any) error {
	*k = nil
	switch data := value.(type) {
	case nil:
		return nil
	case []byte:
		return json.Unmarshal(data, (*map[string]string)(k))
	default:
		return fmt.Errorf("unsupported restore data keys type %T", value)
	}
}

// RestorePreviewKeys is the stored key material of the backup that a preview
// restores. Only FormatVersion and RepositoryID are set for an unencrypted one.
type RestorePreviewKeys struct {
	FormatVersion int
	RepositoryID  string
	KeyPair       backuprepo.KeyPair
	// WrappedDataKeys holds the data keys of the selected files, by ID.
	WrappedDataKeys map[string][]byte
}

// checkRestorePreviewStartable decides whether a preview can become a run.
func checkRestorePreviewStartable(status string, expiresAt sql.NullTime) error {
	if status == "EXPIRED" || (expiresAt.Valid && !expiresAt.Time.After(time.Now())) {
		return ErrRestorePreviewExpired
	}
	if status != "READY" {
		return ErrRestorePreviewInvalidState
	}
	return nil
}

func getRestorePreviewKeysContext(ctx context.Context, database *sql.DB, previewID, userID string) (*RestorePreviewKeys, error) {
	var status, jobID, snapshotID, selectedPaths string
	var expiresAt sql.NullTime
	err := database.QueryRowContext(ctx, `SELECT status, expires_at, backup_job_id, backup_snapshot_id, selected_paths FROM restore_previews WHERE id = $1 AND user_id = $2`, previewID, userID).Scan(&status, &expiresAt, &jobID, &snapshotID, &selectedPaths)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRestorePreviewNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load restore preview: %w", err)
	}
	if err := checkRestorePreviewStartable(status, expiresAt); err != nil {
		return nil, err
	}

	keys := &RestorePreviewKeys{WrappedDataKeys: map[string][]byte{}}
	private := &keys.KeyPair.Private
	err = database.QueryRowContext(ctx, `
		SELECT j.format_version, j.repository_id, j.encryption_public_key, j.encrypted_private_key, j.private_key_salt,
			COALESCE(j.private_key_kdf_time, 0), COALESCE(j.private_key_kdf_memory_kib, 0), COALESCE(j.private_key_kdf_threads, 0)
		FROM backup_snapshots s JOIN backup_jobs j ON j.id = s.backup_job_id
		WHERE s.id = $1 AND s.backup_job_id = $2 AND j.user_id = $3 AND j.deletion_state = 'ACTIVE'
		AND s.state IN ('READY','PARTIAL') AND s.integrity_state <> 'DAMAGED'`, snapshotID, jobID, userID).Scan(
		&keys.FormatVersion, &keys.RepositoryID, &keys.KeyPair.PublicKey, &private.Ciphertext, &private.Salt,
		&private.KDF.Time, &private.KDF.MemoryKiB, &private.KDF.Threads)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrRestoreSnapshotUnavailable
	}
	if err != nil {
		return nil, fmt.Errorf("load backup key pair: %w", err)
	}

	// The selection matches planRestoreRunContext, so that a run gets every key
	// it needs and no other.
	rows, err := database.QueryContext(ctx, `
		SELECT k.id, k.wrapped_key FROM backup_data_keys k
		WHERE k.backup_job_id = $1 AND k.id IN (
			SELECT b.data_key_id FROM backup_snapshot_items i
			JOIN backup_snapshot_item_blocks sib ON sib.backup_snapshot_item_id = i.id
			JOIN backup_blocks b ON b.id = sib.backup_block_id AND b.backup_job_id = $1
			WHERE i.backup_snapshot_id = $2 AND NOT i.is_dir AND i.state = 'AVAILABLE'
			AND EXISTS (SELECT 1 FROM jsonb_array_elements_text($3::jsonb) AS selected(path) WHERE selected.path = '' OR i.relative_path = selected.path OR i.relative_path LIKE selected.path || '/%')
		)`, jobID, snapshotID, selectedPaths)
	if err != nil {
		return nil, fmt.Errorf("list wrapped data keys: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var wrapped []byte
		if err := rows.Scan(&id, &wrapped); err != nil {
			return nil, err
		}
		keys.WrappedDataKeys[id] = wrapped
	}
	return keys, rows.Err()
}

func getRestoreRunDataKeysContext(ctx context.Context, database *sql.DB, runID string) (RestoreDataKeys, error) {
	var keys RestoreDataKeys
	err := database.QueryRowContext(ctx, `SELECT data_keys_encrypted FROM restore_runs WHERE id = $1`, runID).Scan(&keys)
	return keys, err
}
