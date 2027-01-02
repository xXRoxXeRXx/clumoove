package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"backend/internal/sanitize"

	"github.com/lib/pq"
)

type Task struct {
	ID                 string `json:"id"`
	MigrationID        string `json:"migration_id,omitempty"`
	SyncJobID          string `json:"sync_job_id,omitempty"`
	PrerequisiteTaskID string `json:"prerequisite_task_id,omitempty"`
	ResourceType       string `json:"resource_type"` // files, calendars, contacts
	// FilePath is the immutable source-provider path. ResolvedTargetPath is the
	// destination selected after sanitization and conflict resolution.
	FilePath           string         `json:"file_path"`
	ResolvedTargetPath string         `json:"resolved_target_path,omitempty"`
	FileSize           int64          `json:"file_size"`
	Status             string         `json:"status"` // PENDING, RUNNING, COMPLETED, FAILED, SKIPPED, CANCELLED
	Attempts           int            `json:"attempts"`
	ErrorMessage       sql.NullString `json:"error_message,omitempty"`
	NextRetryAt        sql.NullTime   `json:"next_retry_at,omitempty"`
	WorkerHash         sql.NullString `json:"worker_hash,omitempty"`
	// ClaimEpoch is assigned by DequeueTask and fences a particular worker claim.
	ClaimEpoch       int64           `json:"claim_epoch"`
	PassGeneration   int             `json:"pass_generation"`
	SourceHash       sql.NullString  `json:"source_hash,omitempty"`
	TargetHash       sql.NullString  `json:"target_hash,omitempty"`
	ChecksumVerified bool            `json:"checksum_verified"`
	Metadata         json.RawMessage `json:"metadata,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

// IsDirectory reports whether the task represents a directory entry rather than
// a file transfer.
// Lease returns the worker claim this Task was dequeued under.
func (t *Task) Lease() Lease {
	if t == nil {
		return Lease{}
	}
	return Lease{ID: t.ID, Epoch: t.ClaimEpoch}
}

func (t *Task) IsDirectory() bool {
	if t == nil {
		return false
	}
	if strings.HasSuffix(t.FilePath, "/") {
		return true
	}
	if len(t.Metadata) > 0 {
		var meta struct {
			Action string `json:"action"`
		}
		if err := json.Unmarshal(t.Metadata, &meta); err == nil {
			return meta.Action == "mkdir"
		}
	}
	return false
}

type TaskInput struct {
	ResourceType string
	FilePath     string
	FileSize     int64
	// SourceHash is populated when indexing already has a provider-supplied hash.
	// Its zero value persists as NULL.
	SourceHash sql.NullString
	Metadata   json.RawMessage
}

type IndexingError struct {
	ID           int64     `json:"id"`
	MigrationID  string    `json:"migration_id"`
	ResourceType string    `json:"resource_type"`
	Path         string    `json:"path"`
	ErrorMessage string    `json:"error_message"`
	CreatedAt    time.Time `json:"created_at"`
}

type IndexingErrorInput struct {
	ResourceType string
	Path         string
	ErrorMessage string
	Err          error
}

// ErrorListItem is a safe, display-oriented representation of an error that
// occurred while indexing or transferring a migration/sync resource.
type ErrorListItem struct {
	ID           string          `json:"id"`
	Kind         string          `json:"kind"`
	ResourceType string          `json:"resource_type"`
	Path         string          `json:"path"`
	Status       string          `json:"status"`
	Attempts     int             `json:"attempts"`
	ErrorMessage string          `json:"error_message"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
	OccurredAt   time.Time       `json:"occurred_at"`
}

func createTask(db *sql.DB, t *Task) (string, error) {
	query := `
		INSERT INTO tasks (migration_id, resource_type, file_path, file_size, status, metadata, source_hash)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, created_at, updated_at
	`
	err := db.QueryRow(
		query,
		t.MigrationID, t.ResourceType, t.FilePath, t.FileSize, t.Status, t.Metadata, t.SourceHash,
	).Scan(&t.ID, &t.CreatedAt, &t.UpdatedAt)

	if err != nil {
		return "", err
	}
	return t.ID, nil
}

func getTask(ctx context.Context, db *sql.DB, id string) (*Task, error) {
	query := `
		SELECT id, COALESCE(migration_id::text, ''), COALESCE(sync_job_id::text, ''), COALESCE(prerequisite_task_id::text, ''), resource_type, file_path, COALESCE(resolved_target_path, ''), file_size, status,
		       attempts, error_message, next_retry_at, worker_hash, claim_epoch, pass_generation, source_hash, target_hash,
		       checksum_verified, COALESCE(metadata, '{}'::jsonb), created_at, updated_at
		FROM tasks WHERE id = $1
	`
	var t Task
	err := db.QueryRowContext(ctx, query, id).Scan(
		&t.ID, &t.MigrationID, &t.SyncJobID, &t.PrerequisiteTaskID, &t.ResourceType, &t.FilePath, &t.ResolvedTargetPath, &t.FileSize, &t.Status,
		&t.Attempts, &t.ErrorMessage, &t.NextRetryAt, &t.WorkerHash, &t.ClaimEpoch, &t.PassGeneration, &t.SourceHash, &t.TargetHash,
		&t.ChecksumVerified, &t.Metadata, &t.CreatedAt, &t.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func updateTaskStatus(db *sql.DB, t *Task) error {
	query := `
		UPDATE tasks
		SET status = $1, attempts = $2, error_message = $3, next_retry_at = $4, worker_hash = $5,
		    source_hash = $6, target_hash = $7, checksum_verified = $8, updated_at = CURRENT_TIMESTAMP
		WHERE id = $9
	`
	_, err := db.Exec(query, t.Status, t.Attempts, t.ErrorMessage, t.NextRetryAt, t.WorkerHash,
		t.SourceHash, t.TargetHash, t.ChecksumVerified, t.ID)
	return err
}

// updateClaimedTaskStatus changes a task only while this exact dequeue claim
// still owns it. sql.ErrNoRows means the task was recovered or reclaimed and
// the caller must stop work rather than committing stale results.
func updateClaimedTaskStatus(db *sql.DB, ctx context.Context, t *Task) error {
	if err := t.Lease().validate(); err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `
		UPDATE tasks
		SET status = $1, attempts = $2, error_message = $3, next_retry_at = $4, worker_hash = $5,
		    source_hash = $6, target_hash = $7, checksum_verified = $8, updated_at = CURRENT_TIMESTAMP
		WHERE id = $9 AND status = 'RUNNING' AND claim_epoch = $10
	`, t.Status, t.Attempts, t.ErrorMessage, t.NextRetryAt, t.WorkerHash,
		t.SourceHash, t.TargetHash, t.ChecksumVerified, t.ID, t.ClaimEpoch)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

// heartbeatTaskClaim refreshes only the active fenced claim.
func heartbeatTaskClaim(db *sql.DB, ctx context.Context, lease Lease) (bool, error) {
	if err := lease.validate(); err != nil {
		return false, err
	}
	res, err := db.ExecContext(ctx, `UPDATE tasks SET updated_at = NOW() WHERE id = $1 AND status = 'RUNNING' AND claim_epoch = $2`, lease.ID, lease.Epoch)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// heartbeatSyncTaskClaim refreshes only a claim belonging to the active sync
// generation. A superseded worker observes false and cancels its stream.
func heartbeatSyncTaskClaim(db *sql.DB, ctx context.Context, lease Lease, generation int) (bool, error) {
	if err := lease.validate(); err != nil {
		return false, err
	}
	res, err := db.ExecContext(ctx, `UPDATE tasks AS t SET updated_at = NOW() WHERE t.id = $1 AND t.status = 'RUNNING' AND t.claim_epoch = $2 AND t.pass_generation = $3 AND EXISTS (SELECT 1 FROM sync_jobs sj WHERE sj.id = t.sync_job_id AND sj.run_generation = $3)`, lease.ID, lease.Epoch, generation)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// transitionClaimedTask applies an early worker transition before a Task has
// been loaded, while still fencing it to the payload's dequeue claim.
func transitionClaimedTask(db *sql.DB, ctx context.Context, lease Lease, status string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `UPDATE tasks SET status = $1, worker_hash = NULL, updated_at = NOW() WHERE id = $2 AND status = 'RUNNING' AND claim_epoch = $3`, status, lease.ID, lease.Epoch)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

func getUnverifiedCompletedTasks(db *sql.DB, ctx context.Context, migrationID string) ([]*Task, error) {
	query := `
		SELECT id, COALESCE(migration_id::text, ''), COALESCE(sync_job_id::text, ''), resource_type, file_path, COALESCE(resolved_target_path, ''), file_size, status,
		       attempts, error_message, next_retry_at, worker_hash, source_hash, target_hash,
		       checksum_verified, COALESCE(metadata, '{}'::jsonb), created_at, updated_at
		FROM tasks
		WHERE migration_id = $1 AND status = 'COMPLETED' AND checksum_verified = FALSE
	`
	rows, err := db.QueryContext(ctx, query, migrationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tasks []*Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(
			&t.ID, &t.MigrationID, &t.SyncJobID, &t.ResourceType, &t.FilePath, &t.ResolvedTargetPath, &t.FileSize, &t.Status,
			&t.Attempts, &t.ErrorMessage, &t.NextRetryAt, &t.WorkerHash, &t.SourceHash, &t.TargetHash,
			&t.ChecksumVerified, &t.Metadata, &t.CreatedAt, &t.UpdatedAt,
		); err != nil {
			return nil, err
		}
		tasks = append(tasks, &t)
	}
	return tasks, rows.Err()
}

func markTaskChecksumVerified(db *sql.DB, ctx context.Context, taskID, targetHash string) error {
	query := `
		UPDATE tasks
		SET checksum_verified = TRUE,
		    target_hash = CASE WHEN $2 <> '' THEN $2 ELSE target_hash END,
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = $1
	`
	_, err := db.ExecContext(ctx, query, taskID, targetHash)
	return err
}

// markSyncTaskChecksumVerifiedWhileVerifying rejects writes after an engine
// timeout has withdrawn the sync pass from VERIFYING.
func markSyncTaskChecksumVerifiedWhileVerifying(db *sql.DB, ctx context.Context, taskID, targetHash string, runGeneration, verificationGeneration int) (bool, error) {
	res, err := db.ExecContext(ctx, `
		WITH verified AS (
			UPDATE tasks AS t
			SET checksum_verified = TRUE,
			    target_hash = CASE WHEN $2 <> '' THEN $2 ELSE t.target_hash END,
			    updated_at = CURRENT_TIMESTAMP
			WHERE t.id = $1 AND t.status = 'COMPLETED' AND t.checksum_verified = FALSE
			  AND t.pass_generation = $3
			  AND EXISTS (
				SELECT 1 FROM sync_jobs sj WHERE sj.id = t.sync_job_id
				  AND sj.status = 'VERIFYING' AND sj.run_generation = $3
				  AND sj.verification_generation = $4 AND sj.verification_lease_until > NOW()
			  )
			RETURNING t.sync_job_id
		)
		UPDATE sync_jobs sj
		SET verified_files = verified_files + 1, updated_at = CURRENT_TIMESTAMP
		FROM verified v
		WHERE sj.id = v.sync_job_id
	`, taskID, targetHash, runGeneration, verificationGeneration)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	return affected == 1, err
}

// markSyncTaskChecksumMismatchWhileVerifying records a mismatch only while
// the verifier owns VERIFYING. It does not schedule a retry during finalization.
func markSyncTaskChecksumMismatchWhileVerifying(db *sql.DB, ctx context.Context, task *Task, runGeneration, verificationGeneration int) (bool, error) {
	res, err := db.ExecContext(ctx, `
		UPDATE tasks AS t
		SET status = $1, attempts = $2, error_message = $3, next_retry_at = NULL,
		    worker_hash = $4, source_hash = $5, target_hash = $6,
		    checksum_verified = $7, updated_at = CURRENT_TIMESTAMP
		WHERE t.id = $8 AND t.status = 'COMPLETED' AND t.checksum_verified = FALSE
		  AND t.pass_generation = $9
		  AND EXISTS (
			SELECT 1 FROM sync_jobs sj WHERE sj.id = t.sync_job_id
			  AND sj.status = 'VERIFYING' AND sj.run_generation = $9
			  AND sj.verification_generation = $10 AND sj.verification_lease_until > NOW()
		  )
	`, task.Status, task.Attempts, task.ErrorMessage, task.WorkerHash, task.SourceHash,
		task.TargetHash, task.ChecksumVerified, task.ID, runGeneration, verificationGeneration)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	return affected == 1, err
}

func markAllMigrationTasksVerified(db *sql.DB, ctx context.Context, migrationID string) error {
	query := `
		UPDATE tasks
		SET checksum_verified = TRUE, updated_at = CURRENT_TIMESTAMP
		WHERE migration_id = $1 AND checksum_verified = FALSE
	`
	_, err := db.ExecContext(ctx, query, migrationID)
	return err
}

// updateClaimedTaskResolvedTargetPath persists the destination selected for a
// migration task without ever changing its source-provider file_path.
func updateClaimedTaskResolvedTargetPath(db *sql.DB, ctx context.Context, lease Lease, targetPath string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `UPDATE tasks SET resolved_target_path = $1, updated_at = CURRENT_TIMESTAMP WHERE id = $2 AND status = 'RUNNING' AND claim_epoch = $3`, targetPath, lease.ID, lease.Epoch)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

// reserveClaimedTaskTargetPath claims a target path for a migration task and
// reports false when another task of the migration owns it. A task finds its own
// reservations again on a retry, and may own several. They are deleted with the
// task, because every task that is not deleted can still be retried.
//
// pathKey identifies the path: the caller folds its case where the target does.
func reserveClaimedTaskTargetPath(db *sql.DB, ctx context.Context, lease Lease, pathKey string) (bool, error) {
	if err := lease.validate(); err != nil {
		return false, err
	}
	hash := sha256.Sum256([]byte(pathKey))
	res, err := db.ExecContext(ctx, `
		INSERT INTO migration_path_reservations (migration_id, path_hash, task_id)
		SELECT migration_id, $3, id FROM tasks WHERE id = $1 AND status = 'RUNNING' AND claim_epoch = $2
		ON CONFLICT (migration_id, path_hash) DO UPDATE SET task_id = EXCLUDED.task_id
		WHERE migration_path_reservations.task_id = EXCLUDED.task_id`, lease.ID, lease.Epoch, hash[:])
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err == nil, err
	}
	// No row was written: the path is taken, or the claim is no longer valid.
	var owned int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM tasks WHERE id = $1 AND status = 'RUNNING' AND claim_epoch = $2`, lease.ID, lease.Epoch).Scan(&owned)
	return false, err
}

// updateClaimedTaskMetadata persists task metadata only while this exact
// worker claim remains RUNNING. It prevents a recovered worker from attaching
// target identity to a later transfer attempt.
func updateClaimedTaskMetadata(db *sql.DB, ctx context.Context, lease Lease, metadata json.RawMessage) error {
	if err := lease.validate(); err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `UPDATE tasks SET metadata = $1, updated_at = CURRENT_TIMESTAMP WHERE id = $2 AND status = 'RUNNING' AND claim_epoch = $3`, metadata, lease.ID, lease.Epoch)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

// updateMigrationTaskAndProgress commits a fenced terminal task transition and
// its migration counters together, so a crash cannot leave them divergent.
func updateMigrationTaskAndProgress(db *sql.DB, ctx context.Context, t *Task, filesDelta int, bytesDelta int64, skippedDelta, failedDelta int, liveBytesDelta int64) error {
	if err := t.Lease().validate(); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		UPDATE tasks SET status = $1, attempts = $2, error_message = $3, next_retry_at = $4, worker_hash = $5,
			source_hash = $6, target_hash = $7, checksum_verified = $8, file_size = $12, updated_at = CURRENT_TIMESTAMP
		WHERE id = $9 AND migration_id = $10 AND status = 'RUNNING' AND claim_epoch = $11
	`, t.Status, t.Attempts, t.ErrorMessage, t.NextRetryAt, t.WorkerHash, t.SourceHash, t.TargetHash, t.ChecksumVerified, t.ID, t.MigrationID, t.ClaimEpoch, t.FileSize)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return sql.ErrNoRows
	}
	verifiedDelta := 0
	if t.ChecksumVerified {
		verifiedDelta = 1
	}
	res, err = tx.ExecContext(ctx, `UPDATE migrations SET processed_files = processed_files + $1,
		processed_bytes = processed_bytes + $2, live_bytes = live_bytes + $2 + $3,
		verified_files = verified_files + $4,
		skipped_files = skipped_files + $5, failed_files = failed_files + $6, updated_at = CURRENT_TIMESTAMP WHERE id = $7`,
		filesDelta, bytesDelta, liveBytesDelta, verifiedDelta, skippedDelta, failedDelta, t.MigrationID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

func getActiveTaskPath(db *sql.DB, ctx context.Context, migrationID string) (string, error) {
	paths, err := getActiveTaskPaths(db, ctx, migrationID)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

func getActiveTaskPaths(db *sql.DB, ctx context.Context, migrationID string) ([]string, error) {
	query := `
		SELECT file_path, metadata
		FROM tasks
		WHERE migration_id = $1 AND status = 'RUNNING'
		ORDER BY updated_at DESC
	`
	rows, err := db.QueryContext(ctx, query, migrationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var fp string
		var meta json.RawMessage
		if err := rows.Scan(&fp, &meta); err != nil {
			return nil, err
		}
		paths = append(paths, displayTaskName(fp, meta))
	}
	return paths, rows.Err()
}

// getVerifyingTaskPaths returns paths of completed tasks awaiting checksum verification.
func getVerifyingTaskPaths(db *sql.DB, ctx context.Context, migrationID string) ([]string, error) {
	query := `
		SELECT file_path, metadata
		FROM tasks
		WHERE migration_id = $1 AND status = 'COMPLETED' AND checksum_verified = FALSE
		ORDER BY updated_at ASC
		LIMIT 4
	`
	rows, err := db.QueryContext(ctx, query, migrationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var fp string
		var meta json.RawMessage
		if err := rows.Scan(&fp, &meta); err != nil {
			return nil, err
		}
		paths = append(paths, displayTaskName(fp, meta))
	}
	return paths, rows.Err()
}

func displayTaskName(filePath string, meta json.RawMessage) string {
	if len(meta) == 0 {
		return filePath
	}

	var m struct {
		Name        string            `json:"name"`
		CustomProps map[string]string `json:"custom_props"`
	}
	if err := json.Unmarshal(meta, &m); err != nil {
		return filePath
	}
	if filename := m.CustomProps["immich_filename"]; filename != "" {
		return filename
	}
	if strings.HasPrefix(filePath, "/picker/") && m.Name != "" {
		return m.Name
	}
	return filePath
}

func cancelRemainingPendingTasks(dbsql *sql.DB, migrationID string) (int, error) {
	query := `
		UPDATE tasks
		SET status = 'CANCELLED', updated_at = CURRENT_TIMESTAMP
		WHERE migration_id = $1 AND status IN ('PENDING', 'RUNNING')
	`
	res, err := dbsql.Exec(query, migrationID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// failMigrationForAuthentication finalizes the claimed task, all outstanding
// tasks, migration counters, terminal state, and outbox event in one commit.
func failMigrationForAuthentication(db *sql.DB, ctx context.Context, t *Task, errMsg string) (bool, error) {
	if err := t.Lease().validate(); err != nil {
		return false, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE tasks SET status='FAILED', next_retry_at=NULL, error_message=$1, updated_at=CURRENT_TIMESTAMP
		WHERE id=$2 AND migration_id=$3 AND status='RUNNING' AND claim_epoch=$4`, errMsg, t.ID, t.MigrationID, t.ClaimEpoch)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n != 1 {
		return false, nil
	}
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET status='CANCELLED', next_retry_at=NULL, updated_at=CURRENT_TIMESTAMP
		WHERE migration_id=$1 AND status IN ('PENDING','RUNNING')`, t.MigrationID); err != nil {
		return false, err
	}
	res, err = tx.ExecContext(ctx, `UPDATE migrations m SET
		status='FAILED', error_message=$1, resume_after=NULL, notification_generation=CASE WHEN m.status NOT IN ('COMPLETED','COMPLETED_WITH_ERRORS','FAILED') THEN m.notification_generation+1 ELSE m.notification_generation END,
		processed_files=s.processed, processed_bytes=s.bytes, live_bytes=s.bytes, skipped_files=s.skipped, failed_files=s.failed, updated_at=CURRENT_TIMESTAMP
		FROM (SELECT COUNT(*) FILTER (WHERE status IN ('COMPLETED','SKIPPED','FAILED','CANCELLED'))::int AS processed,
		COALESCE(SUM(file_size) FILTER (WHERE status='COMPLETED'),0)::bigint AS bytes,
		COUNT(*) FILTER (WHERE status='SKIPPED')::int AS skipped,
		COUNT(*) FILTER (WHERE status IN ('FAILED','CANCELLED'))::int AS failed FROM tasks WHERE migration_id=$2) s
		-- Do not overwrite a user cancellation that committed after the worker
		-- claimed its task. Returning no row rolls back all task changes above.
		-- Another thread may have just paused the migration for a provider limit.
		WHERE m.id=$2 AND m.status IN ('RUNNING','INDEXING','WAITING_RATE_LIMIT')`, errMsg, t.MigrationID)
	if err != nil {
		return false, err
	}
	n, err = res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n != 1 {
		return false, nil
	}
	if err = createMigrationNotificationEventTx(tx, t.MigrationID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func cancelPendingTasks(db *sql.DB, migrationID string) error {
	return cancelPendingTasksCtx(context.Background(), db, migrationID)
}

// cancelPendingTasksCtx cancels queued migration tasks with a caller-provided
// deadline, for cleanup paths that must not wait indefinitely on the DB.
func cancelPendingTasksCtx(ctx context.Context, db *sql.DB, migrationID string) error {
	query := `
		UPDATE tasks
		SET status = 'CANCELLED', updated_at = CURRENT_TIMESTAMP
		WHERE migration_id = $1 AND status = 'PENDING'
	`
	_, err := db.ExecContext(ctx, query, migrationID)
	return err
}

// resetFailedTasksForRetry requeues a finished migration's failed and cancelled
// tasks. The status guard (migrationRetryFailedFrom) is enforced in SQL: the
// migration row is locked in the same transaction as the writes, so a status
// read before the call cannot go stale. A migration in any other state is left
// untouched and ErrMigrationNotRetryable is returned.
func resetFailedTasksForRetry(db *sql.DB, ctx context.Context, migrationID string) (int, error) {
	// Authentication failures used to cancel the untouched queue after marking
	// the migration terminal.  Include those tasks so a successful reauth can
	// resume the same migration instead of requiring a full re-index.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	owner, err := lockActiveMigrationsOfOwner(ctx, tx, migrationID)
	if err != nil {
		return 0, err
	}
	var locked int
	err = tx.QueryRowContext(ctx, `
		SELECT 1 FROM migrations WHERE id = $1 AND status = ANY($2::text[]) FOR UPDATE
	`, migrationID, pq.Array(migrationRetryFailedFrom)).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrMigrationNotRetryable
	}
	if err != nil {
		return 0, err
	}

	var count int
	var bytesSum int64
	err = tx.QueryRow(`
		SELECT COUNT(*), COALESCE(SUM(file_size), 0)
		FROM tasks
		WHERE migration_id = $1 AND status IN ('FAILED', 'CANCELLED')
	`, migrationID).Scan(&count, &bytesSum)
	if err != nil {
		return 0, err
	}

	if count == 0 {
		return 0, nil
	}

	_, err = tx.Exec(`
		UPDATE tasks
		SET status = 'PENDING', attempts = 0, next_retry_at = NULL, worker_hash = NULL, error_message = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE migration_id = $1 AND status IN ('FAILED', 'CANCELLED')
	`, migrationID)
	if err != nil {
		return 0, err
	}

	res, err := tx.Exec(`
		UPDATE migrations
		SET failed_files = GREATEST(0, failed_files - $1),
		    processed_files = GREATEST(0, processed_files - $1),
		    processed_bytes = GREATEST(0, processed_bytes - $2),
		    live_bytes = GREATEST(0, processed_bytes - $2),
		    notification_generation = notification_generation + 1,
		    failed_retry_done = FALSE,
		    status = 'RUNNING',
		    error_message = NULL,
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = $3 AND status = ANY($4::text[])
	`, count, bytesSum, migrationID, pq.Array(migrationRetryFailedFrom))
	if err != nil {
		return 0, err
	}

	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}

	if rowsAffected == 0 {
		return 0, nil
	}
	if err := checkActiveMigrationLimit(ctx, tx, owner); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}

	return count, nil
}

// resetMigrationForReindex wipes a failed migration's task queue and restarts
// discovery. The status guard (migrationReindexFrom) is part of the UPDATE, and
// that UPDATE runs first so nothing is deleted for a migration in any other
// state: it returns ErrMigrationNotFailed instead.
func resetMigrationForReindex(db *sql.DB, ctx context.Context, migrationID string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	owner, err := lockActiveMigrationsOfOwner(ctx, tx, migrationID)
	if err != nil {
		return err
	}
	res, err := tx.Exec(`
		UPDATE migrations
		SET total_files = 0, total_bytes = 0, processed_files = 0, processed_bytes = 0,
		    live_bytes = 0, skipped_files = 0, failed_files = 0, status = 'INDEXING',
		    discovery_complete = FALSE, discovery_generation = discovery_generation + 1,
		    error_message = NULL, email_sent = FALSE, notification_generation = notification_generation + 1, updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status = ANY($2::text[])
	`, migrationID, pq.Array(migrationReindexFrom))
	if err != nil {
		return err
	}
	if affected, err := res.RowsAffected(); err != nil {
		return err
	} else if affected == 0 {
		return ErrMigrationNotFailed
	}
	if err := checkActiveMigrationLimit(ctx, tx, owner); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM tasks WHERE migration_id = $1`, migrationID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM indexing_errors WHERE migration_id = $1`, migrationID); err != nil {
		return err
	}

	return tx.Commit()
}

// startMigrationCatchUp transitions a completed mail migration back to INDEXING
// while keeping all previously recorded tasks intact, so the indexer scans the
// source for newly arrived messages without re-transferring existing ones.
func startMigrationCatchUp(database *sql.DB, ctx context.Context, migrationID string) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	owner, err := lockActiveMigrationsOfOwner(ctx, tx, migrationID)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE migrations
		SET status = 'INDEXING',
		    discovery_complete = FALSE,
		    discovery_generation = discovery_generation + 1,
		    indexing_lease_until = NULL,
		    failed_retry_done = FALSE,
		    error_message = NULL,
		    email_sent = FALSE,
		    notification_generation = notification_generation + 1,
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = $1
		  AND status = ANY($2::text[])
		  AND CASE WHEN jsonb_typeof(selected_mails) = 'array' THEN jsonb_array_length(selected_mails) > 0 ELSE FALSE END
	`, migrationID, pq.Array(migrationCatchUpFrom))
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrMigrationNotCatchUpEligible
	}
	if err := checkActiveMigrationLimit(ctx, tx, owner); err != nil {
		return err
	}
	return tx.Commit()
}

func getFailedTasksForReport(db *sql.DB, migrationID string) ([]Task, error) {
	query := `
		SELECT id, migration_id, resource_type, file_path, COALESCE(resolved_target_path, ''), file_size, status, attempts, error_message, metadata, created_at, updated_at
		FROM tasks
		WHERE migration_id = $1 AND status = 'FAILED'
		ORDER BY file_path ASC
	`
	rows, err := db.Query(query, migrationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tasks []Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.MigrationID, &t.ResourceType, &t.FilePath, &t.ResolvedTargetPath, &t.FileSize, &t.Status, &t.Attempts, &t.ErrorMessage, &t.Metadata, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

func recordIndexingErrors(ctx context.Context, db *sql.DB, migrationID string, errors []IndexingErrorInput) error {
	if len(errors) == 0 {
		return nil
	}

	if ctx.Err() != nil {
		log.Printf("Warning: recording indexing errors (%d errors) after parent context expired for migration %s: %v", len(errors), migrationID, ctx.Err())
	}

	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()

	tx, err := db.BeginTx(dbCtx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	const batchSize = 500
	const paramsPerRow = 4

	for start := 0; start < len(errors); start += batchSize {
		end := start + batchSize
		if end > len(errors) {
			end = len(errors)
		}
		batch := errors[start:end]

		args := make([]interface{}, 0, len(batch)*paramsPerRow)
		valuesClauses := make([]string, 0, len(batch))

		for i, e := range batch {
			base := i * paramsPerRow
			errMsg := indexingErrorMessage(e)
			resType := e.ResourceType
			if resType == "" {
				resType = "files"
			}
			args = append(args, migrationID, resType, e.Path, errMsg)
			valuesClauses = append(valuesClauses, fmt.Sprintf("($%d,$%d,$%d,$%d)", base+1, base+2, base+3, base+4))
		}

		query := "INSERT INTO indexing_errors (migration_id, resource_type, path, error_message) VALUES " +
			strings.Join(valuesClauses, ",")

		if _, err := tx.ExecContext(dbCtx, query, args...); err != nil {
			return fmt.Errorf("bulk record indexing errors [%d:%d]: %w", start, end, err)
		}
	}

	return tx.Commit()
}

func indexingErrorMessage(e IndexingErrorInput) string {
	if e.ErrorMessage != "" {
		return e.ErrorMessage
	}
	if e.Err != nil {
		return sanitize.SanitizeError(e.Err.Error())
	}
	return ""
}

func getIndexingErrorsForReport(db *sql.DB, migrationID string) ([]IndexingError, error) {
	query := `
		SELECT id, migration_id, resource_type, path, error_message, created_at
		FROM indexing_errors
		WHERE migration_id = $1
		ORDER BY path ASC
	`
	rows, err := db.Query(query, migrationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var errs []IndexingError
	for rows.Next() {
		var ie IndexingError
		if err := rows.Scan(&ie.ID, &ie.MigrationID, &ie.ResourceType, &ie.Path, &ie.ErrorMessage, &ie.CreatedAt); err != nil {
			return nil, err
		}
		errs = append(errs, ie)
	}
	return errs, rows.Err()
}

// getMigrationErrorsContext returns final transfer failures and non-fatal indexing
// errors in one chronologically ordered, paginated list, honoring caller cancellation.
func getMigrationErrorsContext(ctx context.Context, db *sql.DB, migrationID string, limit, offset int) ([]ErrorListItem, int, error) {
	rows, err := db.QueryContext(ctx, `
		WITH errors AS MATERIALIZED (
			SELECT id::text AS id, 'transfer' AS kind, resource_type, file_path AS path, status, attempts,
			       COALESCE(error_message, '') AS error_message, metadata, updated_at AS occurred_at
			FROM tasks
			WHERE migration_id = $1 AND status = 'FAILED'
			UNION ALL
			SELECT id::text AS id, 'indexing' AS kind, resource_type, path, 'INDEXING' AS status, 0 AS attempts,
			       error_message, '{}'::jsonb AS metadata, created_at AS occurred_at
			FROM indexing_errors
			WHERE migration_id = $1
		), counted AS (
			SELECT COUNT(*) AS total FROM errors
		)
		SELECT page.id, page.kind, page.resource_type, page.path, page.status, page.attempts,
		       page.error_message, page.metadata, page.occurred_at, counted.total
		FROM counted
		LEFT JOIN LATERAL (
			SELECT * FROM errors ORDER BY occurred_at DESC, path ASC, id ASC LIMIT $2 OFFSET $3
		) page ON TRUE
		ORDER BY page.occurred_at DESC NULLS LAST, page.path ASC NULLS LAST, page.id ASC NULLS LAST
	`, migrationID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	items := make([]ErrorListItem, 0)
	total := 0
	for rows.Next() {
		var item ErrorListItem
		var id, kind, resourceType, path, status, errorMessage sql.NullString
		var attempts sql.NullInt32
		var occurredAt sql.NullTime
		var rawMeta []byte
		if err := rows.Scan(&id, &kind, &resourceType, &path, &status, &attempts, &errorMessage, &rawMeta, &occurredAt, &total); err != nil {
			return nil, 0, err
		}
		if !kind.Valid { // The count row remains when the requested page is empty.
			continue
		}
		item.ID, item.Kind, item.ResourceType, item.Path, item.Status = id.String, kind.String, resourceType.String, path.String, status.String
		item.Attempts, item.ErrorMessage, item.OccurredAt = int(attempts.Int32), errorMessage.String, occurredAt.Time
		if len(rawMeta) > 0 {
			item.Metadata = json.RawMessage(rawMeta)
		}
		items = append(items, item)
	}
	return items, total, rows.Err()
}

// getSyncErrorsContext retrieves paginated sync errors while honoring caller cancellation.
func getSyncErrorsContext(ctx context.Context, db *sql.DB, syncJobID string, limit, offset int) ([]ErrorListItem, int, error) {
	rows, err := db.QueryContext(ctx, `
		WITH errors AS MATERIALIZED (
			SELECT id::text AS id, 'transfer' AS kind, resource_type, file_path AS path, status, attempts,
			       COALESCE(error_message, '') AS error_message, updated_at AS occurred_at
			FROM tasks
			WHERE sync_job_id = $1
			  AND (status = 'FAILED' OR (status = 'SKIPPED' AND error_message IS NOT NULL))
		), counted AS (
			SELECT COUNT(*) AS total FROM errors
		)
		SELECT page.id, page.kind, page.resource_type, page.path, page.status, page.attempts,
		       page.error_message, page.occurred_at, counted.total
		FROM counted
		LEFT JOIN LATERAL (
			SELECT * FROM errors ORDER BY occurred_at DESC, path ASC, id ASC LIMIT $2 OFFSET $3
		) page ON TRUE
		ORDER BY page.occurred_at DESC NULLS LAST, page.path ASC NULLS LAST, page.id ASC NULLS LAST
	`, syncJobID, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	items := make([]ErrorListItem, 0)
	total := 0
	for rows.Next() {
		var item ErrorListItem
		var id, kind, resourceType, path, status, errorMessage sql.NullString
		var attempts sql.NullInt32
		var occurredAt sql.NullTime
		if err := rows.Scan(&id, &kind, &resourceType, &path, &status, &attempts, &errorMessage, &occurredAt, &total); err != nil {
			return nil, 0, err
		}
		if !kind.Valid {
			continue
		}
		item.ID, item.Kind, item.ResourceType, item.Path, item.Status = id.String, kind.String, resourceType.String, path.String, status.String
		item.Attempts, item.ErrorMessage, item.OccurredAt = int(attempts.Int32), errorMessage.String, occurredAt.Time
		items = append(items, item)
	}
	return items, total, rows.Err()
}

func deleteIndexingErrors(db *sql.DB, migrationID string) error {
	query := `DELETE FROM indexing_errors WHERE migration_id = $1`
	_, err := db.Exec(query, migrationID)
	return err
}

// hasCompletedMailDuplicate reports whether migrationID already completed a
// mail task with the same content/target-folder fingerprint, excluding the
// current task. This detects duplicates from the migration's own record even
// if UIDVALIDITY changed on the source.
func hasCompletedMailDuplicate(db *sql.DB, ctx context.Context, migrationID, excludeTaskID, fingerprint string) (bool, error) {
	if fingerprint == "" {
		return false, nil
	}
	var exists bool
	err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tasks
			WHERE migration_id = $1
			  AND resource_type = 'mails'
			  AND status = 'COMPLETED'
			  AND id <> $2
			  AND metadata->'custom_props'->>'mail_fingerprint' = $3
		)
	`, migrationID, excludeTaskID, fingerprint).Scan(&exists)
	return exists, err
}
