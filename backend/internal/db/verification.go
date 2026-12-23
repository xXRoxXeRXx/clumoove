package db

import (
	"context"
	"database/sql"
	"errors"
)

// claimMigrationVerification grants one worker a fenced verification pass. A
// new generation invalidates every write from a prior, expired lease holder.
func claimMigrationVerification(db *sql.DB, ctx context.Context, migrationID string) (int, bool, error) {
	var generation int
	err := db.QueryRowContext(ctx, `
		UPDATE migrations
		SET verification_generation = verification_generation + 1,
		    verification_lease_until = NOW() + INTERVAL '2 minutes',
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = $1
		  AND status = 'VERIFYING'
		  AND (verification_lease_until IS NULL OR verification_lease_until <= NOW())
		RETURNING verification_generation
	`, migrationID).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return generation, err == nil, err
}

// renewMigrationVerificationLease keeps a claimed pass alive and confirms it
// is still entitled to commit verification results.
func renewMigrationVerificationLease(db *sql.DB, ctx context.Context, migrationID string, generation int) (bool, error) {
	res, err := db.ExecContext(ctx, `
		UPDATE migrations
		SET verification_lease_until = NOW() + INTERVAL '2 minutes', updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status = 'VERIFYING' AND verification_generation = $2
		  AND verification_lease_until > NOW()
	`, migrationID, generation)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func releaseMigrationVerificationLease(db *sql.DB, ctx context.Context, migrationID string, generation int) error {
	_, err := db.ExecContext(ctx, `
		UPDATE migrations SET verification_lease_until = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND verification_generation = $2 AND status = 'VERIFYING'
	`, migrationID, generation)
	return err
}

// claimSyncJobVerification grants one worker a fenced verification pass for a
// specific sync run. A new lease generation invalidates stale verifier writes.
func claimSyncJobVerification(db *sql.DB, ctx context.Context, syncJobID string) (int, bool, error) {
	var generation int
	err := db.QueryRowContext(ctx, `
		UPDATE sync_jobs
		SET verification_generation = verification_generation + 1,
		    verification_lease_until = NOW() + INTERVAL '2 minutes',
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status = 'VERIFYING'
		  AND (verification_lease_until IS NULL OR verification_lease_until <= NOW())
		RETURNING verification_generation
	`, syncJobID).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return generation, err == nil, err
}

func renewSyncJobVerificationLease(db *sql.DB, ctx context.Context, syncJobID string, runGeneration, verificationGeneration int) (bool, error) {
	res, err := db.ExecContext(ctx, `
		UPDATE sync_jobs
		SET verification_lease_until = NOW() + INTERVAL '2 minutes', updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status = 'VERIFYING' AND run_generation = $2
		  AND verification_generation = $3 AND verification_lease_until > NOW()
	`, syncJobID, runGeneration, verificationGeneration)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func releaseSyncJobVerificationLease(db *sql.DB, ctx context.Context, syncJobID string, verificationGeneration int) error {
	_, err := db.ExecContext(ctx, `
		UPDATE sync_jobs SET verification_lease_until = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status = 'VERIFYING' AND verification_generation = $2
	`, syncJobID, verificationGeneration)
	return err
}

func markMigrationTaskChecksumVerifiedWhileVerifying(db *sql.DB, ctx context.Context, taskID string, targetHash string, generation int) (bool, error) {
	res, err := db.ExecContext(ctx, `
		WITH verified AS (
			UPDATE tasks AS t
			SET checksum_verified = TRUE,
			    target_hash = CASE WHEN $2 <> '' THEN $2 ELSE t.target_hash END,
			    updated_at = CURRENT_TIMESTAMP
			WHERE t.id = $1 AND t.status = 'COMPLETED' AND t.checksum_verified = FALSE
			  AND EXISTS (
				SELECT 1 FROM migrations m
				WHERE m.id = t.migration_id AND m.status = 'VERIFYING'
				  AND m.verification_generation = $3 AND m.verification_lease_until > NOW()
			  )
			RETURNING t.migration_id
		)
		UPDATE migrations m
		SET verified_files = verified_files + 1, updated_at = CURRENT_TIMESTAMP
		FROM verified v
		WHERE m.id = v.migration_id
	`, taskID, targetHash, generation)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func markMigrationTaskChecksumMismatchWhileVerifying(db *sql.DB, ctx context.Context, task *Task, generation int) (bool, error) {
	// The verifier populates ErrorMessage, TargetHash, and NextRetryAt before
	// calling this function. A zero NextRetryAt deliberately suppresses retry.
	// Lock and transition the parent in the same statement as the task write.
	// This prevents a retryable mismatch from being visible while the migration
	// still appears eligible for verification finalization.
	res, err := db.ExecContext(ctx, `
		WITH eligible_migration AS (
			SELECT m.id
			FROM migrations m
			JOIN tasks t ON t.migration_id = m.id
			WHERE t.id = $1
			  AND m.status = 'VERIFYING'
			  AND m.verification_generation = $5
			  AND m.verification_lease_until > NOW()
			FOR UPDATE OF m
		), updated_task AS (
			UPDATE tasks AS t
			SET status = 'FAILED', error_message = $2, next_retry_at = $3,
			    target_hash = $4, checksum_verified = FALSE, updated_at = CURRENT_TIMESTAMP
			FROM eligible_migration m
			WHERE t.id = $1 AND t.migration_id = m.id
			  AND t.status = 'COMPLETED' AND t.checksum_verified = FALSE
			RETURNING t.migration_id
		)
		UPDATE migrations m
		SET status = CASE WHEN $3::timestamptz IS NOT NULL THEN 'RUNNING' ELSE m.status END,
		    -- The pass ends here, so the next one must not wait for its lease.
		    verification_lease_until = CASE WHEN $3::timestamptz IS NOT NULL THEN NULL ELSE m.verification_lease_until END,
		    updated_at = CURRENT_TIMESTAMP
		FROM updated_task t
		WHERE m.id = t.migration_id
	`, task.ID, task.ErrorMessage, task.NextRetryAt, task.TargetHash, generation)
	if err != nil {
		return false, err
	}
	// RowsAffected reflects the outer migrations UPDATE: one row means both the
	// task was written and its parent transition (when retryable) was applied.
	n, err := res.RowsAffected()
	return n == 1, err
}
