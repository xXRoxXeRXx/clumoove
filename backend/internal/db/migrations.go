package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"
)

var (
	ErrMigrationNotFailed          = errors.New("migration is not in a failed state")
	ErrMigrationNotRetryable       = errors.New("migration is not in a finished state")
	ErrMigrationNotCatchUpEligible = errors.New("migration is not eligible for a catch-up run")
	ErrMigrationIndexingClaimLost  = errors.New("migration indexing claim lost")
	ErrTooManyActiveMigrations     = errors.New("user has too many active migrations")
)

// MaxActiveMigrationsPerUser is how many migrations of one user can be active at
// the same time.
const MaxActiveMigrationsPerUser = 10

// migrationRetentionWindow matches deleteOldMigrations' 30-day retention window.
const migrationRetentionWindow = 30 * 24 * time.Hour

// indexingLeaseDuration matches the maximum lease used by the indexer heartbeat.
// The heartbeat immediately derives a shorter duration from INDEXING_TIMEOUT_MINUTES.
const indexingLeaseDuration = 20 * time.Minute

func isTerminalMigrationStatus(status string) bool {
	switch status {
	case "COMPLETED", "COMPLETED_WITH_ERRORS", "FAILED":
		return true
	default:
		return false
	}
}

type ResourceStats struct {
	Total     int `json:"total"`
	Processed int `json:"processed"`
	Failed    int `json:"failed"`
	Skipped   int `json:"skipped"`
}

type MigrationResourceStats struct {
	Files     ResourceStats `json:"files"`
	Calendars ResourceStats `json:"calendars"`
	Contacts  ResourceStats `json:"contacts"`
	Mails     ResourceStats `json:"mails"`
}

// MailFolderReport summarizes message counts for a single folder in a mail
// migration so the user can verify whether the source account can be closed.
type MailFolderReport struct {
	Folder      string `json:"folder"`
	Found       int    `json:"found"`
	Transferred int    `json:"transferred"`
	Skipped     int    `json:"skipped"`
	Failed      int    `json:"failed"`
}

type Migration struct {
	ID                           string                  `json:"id"`
	UserID                       sql.NullString          `json:"user_id,omitempty"`
	SourceProfileID              sql.NullString          `json:"source_profile_id,omitempty"`
	TargetProfileID              sql.NullString          `json:"target_profile_id,omitempty"`
	SourceURL                    string                  `json:"source_url"`
	SourceUsername               string                  `json:"source_username"`
	SourcePasswordEncrypted      string                  `json:"-"`
	SourceProvider               string                  `json:"source_provider"`
	SourceRefreshTokenEncrypted  sql.NullString          `json:"-"`
	SourceTokenExpiresAt         sql.NullTime            `json:"-"`
	SourceMegaSessionIDEncrypted string                  `json:"-"`
	SourceMegaMasterKeyEncrypted string                  `json:"-"`
	TargetURL                    string                  `json:"target_url"`
	TargetUsername               string                  `json:"target_username"`
	TargetPasswordEncrypted      string                  `json:"-"`
	TargetProvider               string                  `json:"target_provider"`
	TargetRefreshTokenEncrypted  sql.NullString          `json:"-"`
	TargetTokenExpiresAt         sql.NullTime            `json:"-"`
	TargetMegaSessionIDEncrypted string                  `json:"-"`
	TargetMegaMasterKeyEncrypted string                  `json:"-"`
	TargetDir                    string                  `json:"target_dir"`
	Status                       string                  `json:"status"` // PENDING, INDEXING, RUNNING, PAUSED, COMPLETED, FAILED, CANCELLED
	ConflictStrategy             string                  `json:"conflict_strategy"`
	TotalFiles                   int                     `json:"total_files"`
	TotalBytes                   int64                   `json:"total_bytes"`
	ProcessedFiles               int                     `json:"processed_files"`
	ProcessedBytes               int64                   `json:"processed_bytes"`
	LiveBytes                    int64                   `json:"live_bytes"`
	VerifiedFiles                int                     `json:"verified_files"`
	SkippedFiles                 int                     `json:"skipped_files"`
	FailedFiles                  int                     `json:"failed_files"`
	DiscoveryComplete            bool                    `json:"discovery_complete"`
	DiscoveryGeneration          int64                   `json:"-"`
	IndexingLeaseUntil           sql.NullTime            `json:"-"`
	ResumeAfter                  sql.NullTime            `json:"-"`
	ErrorMessage                 sql.NullString          `json:"error_message,omitempty"`
	CreatedAt                    time.Time               `json:"created_at"`
	UpdatedAt                    time.Time               `json:"updated_at"`
	Threads                      int                     `json:"threads"`
	BandwidthLimitMbps           int                     `json:"bandwidth_limit_mbps"`
	PickerSessionID              string                  `json:"picker_session_id,omitempty"`
	SelectedPaths                StringArray             `json:"selected_paths,omitempty"`
	SelectedCalendars            StringArray             `json:"selected_calendars,omitempty"`
	SelectedContacts             StringArray             `json:"selected_contacts,omitempty"`
	SelectedMails                StringArray             `json:"selected_mails,omitempty"`
	MailFolderMapping            StringMap               `json:"mail_folder_mapping,omitempty"`
	ResourceStats                *MigrationResourceStats `json:"resource_stats,omitempty"`
}

// ValidConflictStrategy reports whether strategy is safe for a target write.
// Keep this allowlist shared by request validation and the transfer processor.
func ValidConflictStrategy(strategy string) bool {
	switch strategy {
	case "SKIP", "OVERWRITE", "RENAME":
		return true
	default:
		return false
	}
}

// SupportsCatchUp reports whether a catch-up run can be started on this migration.
func (m Migration) SupportsCatchUp() bool {
	return len(m.SelectedMails) > 0 && (m.Status == "COMPLETED" || m.Status == "COMPLETED_WITH_ERRORS")
}

// CatchUpAvailableUntil returns the timestamp until which this migration remains
// available for a catch-up run before garbage collection removes it (30 days
// after completion). Returns nil when catch-up is not currently available.
func (m Migration) CatchUpAvailableUntil() *time.Time {
	if !m.SupportsCatchUp() || m.UpdatedAt.IsZero() {
		return nil
	}
	until := m.UpdatedAt.Add(migrationRetentionWindow)
	return &until
}

func (m Migration) MarshalJSON() ([]byte, error) {
	type Alias Migration
	return json.Marshal(&struct {
		Alias
		UserID                *string     `json:"user_id"`
		SourceProfileID       *string     `json:"source_profile_id"`
		TargetProfileID       *string     `json:"target_profile_id"`
		ErrorMessage          *string     `json:"error_message"`
		ResumeAfter           *time.Time  `json:"resume_after,omitempty"`
		AllowedActions        []JobAction `json:"allowed_actions"`
		CatchUpAvailableUntil *time.Time  `json:"catch_up_available_until,omitempty"`
	}{
		Alias:                 Alias(m),
		UserID:                nullStringPtr(m.UserID),
		SourceProfileID:       nullStringPtr(m.SourceProfileID),
		TargetProfileID:       nullStringPtr(m.TargetProfileID),
		ErrorMessage:          nullStringPtr(m.ErrorMessage),
		ResumeAfter:           nullTimePtr(m.ResumeAfter),
		AllowedActions:        AllowedMigrationActionsFor(m),
		CatchUpAvailableUntil: m.CatchUpAvailableUntil(),
	})
}

func nullStringPtr(ns sql.NullString) *string {
	if ns.Valid {
		return &ns.String
	}
	return nil
}

func nullTimePtr(nt sql.NullTime) *time.Time {
	if nt.Valid {
		t := nt.Time.UTC()
		return &t
	}
	return nil
}

// ResumedMigration describes a migration woken up from WAITING_RATE_LIMIT.
type ResumedMigration struct {
	ID             string
	NeedsDiscovery bool
}

type AdminMigrationView struct {
	Migration
	OwnerEmail string `json:"owner_email"`
}

type MigrationListParams struct {
	Page  int
	Limit int
}

type ExpiringOAuthMigration struct {
	MigrationID           string
	Role                  string
	Provider              string
	RefreshTokenEncrypted string
}

type PendingEmailNotification struct {
	MigrationID    string
	UserID         string
	Status         string
	TotalFiles     int
	ProcessedFiles int
	FailedFiles    int
	SkippedFiles   int
	TotalBytes     int64
	ProcessedBytes int64
	ErrorMessage   sql.NullString
}

const createMigrationQuery = `
		INSERT INTO migrations (
			user_id, source_profile_id, target_profile_id, source_url, source_username, source_password_encrypted, source_provider,
			source_refresh_token_encrypted, source_token_expires_at, source_mega_session_id_encrypted, source_mega_master_key_encrypted,
			target_url, target_username, target_password_encrypted, target_provider,
			target_refresh_token_encrypted, target_token_expires_at, target_mega_session_id_encrypted, target_mega_master_key_encrypted,
			status, conflict_strategy, target_dir, threads, bandwidth_limit_mbps,
			picker_session_id, selected_paths, selected_calendars, selected_contacts, selected_mails, mail_folder_mapping
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30)
		RETURNING id, created_at, updated_at
	`

func createMigration(db *sql.DB, m *Migration) (string, error) {
	if err := insertMigration(context.Background(), db, m); err != nil {
		return "", err
	}
	return m.ID, nil
}

// createMigrationWithinLimit creates an active migration unless the user already
// has MaxActiveMigrationsPerUser of them.
func createMigrationWithinLimit(ctx context.Context, database *sql.DB, m *Migration) (string, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := lockActiveMigrationsOfUser(ctx, tx, m.UserID); err != nil {
		return "", err
	}
	if err := insertMigration(ctx, tx, m); err != nil {
		return "", err
	}
	if err := checkActiveMigrationLimit(ctx, tx, m.UserID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return m.ID, nil
}

// lockActiveMigrationsOfUser makes other starts of the same user wait for tx, so
// that checkActiveMigrationLimit counts correctly. It comes before any lock on a
// migration, as in the suspension of a user.
func lockActiveMigrationsOfUser(ctx context.Context, tx *sql.Tx, userID sql.NullString) error {
	if !userID.Valid {
		return nil
	}
	_, err := tx.ExecContext(ctx, `SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE`, userID.String)
	return err
}

// lockActiveMigrationsOfOwner is lockActiveMigrationsOfUser for the owner of a
// migration, which it returns. A missing migration has none.
func lockActiveMigrationsOfOwner(ctx context.Context, tx *sql.Tx, migrationID string) (sql.NullString, error) {
	var userID sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT user_id FROM migrations WHERE id = $1`, migrationID).Scan(&userID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return userID, err
	}
	return userID, lockActiveMigrationsOfUser(ctx, tx, userID)
}

// checkActiveMigrationLimit runs after tx has activated a migration, and returns
// ErrTooManyActiveMigrations if that was one too many.
func checkActiveMigrationLimit(ctx context.Context, tx *sql.Tx, userID sql.NullString) error {
	if !userID.Valid {
		return nil
	}
	var active int
	if err := tx.QueryRowContext(ctx, countActiveMigrationsQuery, userID.String).Scan(&active); err != nil {
		return err
	}
	if active > MaxActiveMigrationsPerUser {
		return ErrTooManyActiveMigrations
	}
	return nil
}

func insertMigration(ctx context.Context, database queryExecerContext, m *Migration) error {
	return database.QueryRowContext(ctx,
		createMigrationQuery,
		m.UserID, m.SourceProfileID, m.TargetProfileID, m.SourceURL, m.SourceUsername, m.SourcePasswordEncrypted, m.SourceProvider,
		m.SourceRefreshTokenEncrypted, m.SourceTokenExpiresAt, m.SourceMegaSessionIDEncrypted, m.SourceMegaMasterKeyEncrypted,
		m.TargetURL, m.TargetUsername, m.TargetPasswordEncrypted, m.TargetProvider,
		m.TargetRefreshTokenEncrypted, m.TargetTokenExpiresAt, m.TargetMegaSessionIDEncrypted, m.TargetMegaMasterKeyEncrypted,
		m.Status, m.ConflictStrategy, m.TargetDir, m.Threads, m.BandwidthLimitMbps,
		m.PickerSessionID, m.SelectedPaths, m.SelectedCalendars, m.SelectedContacts, m.SelectedMails, m.MailFolderMapping,
	).Scan(&m.ID, &m.CreatedAt, &m.UpdatedAt)
}

// createMigrationAndSchedule creates a scheduled migration and its one-shot
// schedule atomically, preventing scheduled migrations without a trigger.
func createMigrationAndSchedule(db *sql.DB, migration *Migration, schedule *Schedule) (string, error) {
	resetMigrationAndSchedule(migration, schedule)
	tx, err := db.Begin()
	if err != nil {
		return "", err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
			resetMigrationAndSchedule(migration, schedule)
		}
	}()

	if err := insertMigration(context.Background(), tx, migration); err != nil {
		return "", err
	}
	schedule.TaskID = migration.ID
	if err := insertSchedule(context.Background(), tx, schedule); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	committed = true
	return migration.ID, nil
}

func resetMigrationAndSchedule(migration *Migration, schedule *Schedule) {
	migration.ID = ""
	migration.CreatedAt = time.Time{}
	migration.UpdatedAt = time.Time{}
	schedule.ID = ""
	schedule.TaskID = ""
	schedule.CreatedAt = time.Time{}
	schedule.UpdatedAt = time.Time{}
}

func getMigration(db *sql.DB, id string) (*Migration, error) {
	return getMigrationContext(context.Background(), db, id)
}

// getMigrationContext retrieves a migration while honoring caller cancellation.
func getMigrationContext(ctx context.Context, db *sql.DB, id string) (*Migration, error) {
	return queryMigration(ctx, db, `WHERE id = $1`, id)
}

// getOwnedMigrationContext loads a migration only if it belongs to userID, in a
// single owner-scoped query. A missing migration and one owned by another user
// are indistinguishable: both return sql.ErrNoRows.
func getOwnedMigrationContext(ctx context.Context, db *sql.DB, id, userID string) (*Migration, error) {
	return queryMigration(ctx, db, `WHERE id = $1 AND user_id = $2`, id, userID)
}

// queryMigration selects the full migration row. where is a fixed SQL fragment
// supplied by the callers above; values are always passed as parameters.
func queryMigration(ctx context.Context, db *sql.DB, where string, args ...any) (*Migration, error) {
	query := `
		SELECT id, user_id, source_profile_id, target_profile_id, source_url, source_username, source_password_encrypted, source_provider,
		       source_refresh_token_encrypted, source_token_expires_at, COALESCE(source_mega_session_id_encrypted, ''), COALESCE(source_mega_master_key_encrypted, ''),
		       target_url, target_username, target_password_encrypted, target_provider,
		       target_refresh_token_encrypted, target_token_expires_at, COALESCE(target_mega_session_id_encrypted, ''), COALESCE(target_mega_master_key_encrypted, ''),
		       status, conflict_strategy, total_files, total_bytes, processed_files,
		       processed_bytes, live_bytes, verified_files, skipped_files, failed_files, error_message,
		       discovery_complete, discovery_generation, indexing_lease_until, resume_after,
		       created_at, updated_at, target_dir, threads, bandwidth_limit_mbps,
		       picker_session_id, selected_paths, selected_calendars, selected_contacts, selected_mails, mail_folder_mapping
		FROM migrations ` + where + `
	`
	var m Migration
	err := db.QueryRowContext(ctx, query, args...).Scan(
		&m.ID, &m.UserID, &m.SourceProfileID, &m.TargetProfileID, &m.SourceURL, &m.SourceUsername, &m.SourcePasswordEncrypted, &m.SourceProvider,
		&m.SourceRefreshTokenEncrypted, &m.SourceTokenExpiresAt, &m.SourceMegaSessionIDEncrypted, &m.SourceMegaMasterKeyEncrypted,
		&m.TargetURL, &m.TargetUsername, &m.TargetPasswordEncrypted, &m.TargetProvider,
		&m.TargetRefreshTokenEncrypted, &m.TargetTokenExpiresAt, &m.TargetMegaSessionIDEncrypted, &m.TargetMegaMasterKeyEncrypted,
		&m.Status, &m.ConflictStrategy, &m.TotalFiles, &m.TotalBytes, &m.ProcessedFiles,
		&m.ProcessedBytes, &m.LiveBytes, &m.VerifiedFiles, &m.SkippedFiles, &m.FailedFiles, &m.ErrorMessage, &m.DiscoveryComplete, &m.DiscoveryGeneration, &m.IndexingLeaseUntil, &m.ResumeAfter,
		&m.CreatedAt, &m.UpdatedAt, &m.TargetDir, &m.Threads, &m.BandwidthLimitMbps,
		&m.PickerSessionID, &m.SelectedPaths, &m.SelectedCalendars, &m.SelectedContacts, &m.SelectedMails, &m.MailFolderMapping,
	)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// getMigrationsForUserContext lists migrations while honoring caller cancellation.
func getMigrationsForUserContext(ctx context.Context, db *sql.DB, userID string) ([]Migration, error) {
	query := `
		SELECT id, user_id, source_profile_id, target_profile_id, source_url, source_username, source_provider,
		       target_url, target_username, target_provider, status,
		       conflict_strategy, total_files, total_bytes, processed_files,
		       processed_bytes, live_bytes, verified_files, skipped_files, failed_files, error_message,
		       resume_after, created_at, updated_at, target_dir, threads
		FROM migrations
		WHERE user_id = $1 AND COALESCE(picker_session_id, '') NOT LIKE 'file-manager-transfer:%'
		ORDER BY created_at DESC
	`
	rows, err := db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var list []Migration
	for rows.Next() {
		var m Migration
		err := rows.Scan(
			&m.ID, &m.UserID, &m.SourceProfileID, &m.TargetProfileID, &m.SourceURL, &m.SourceUsername, &m.SourceProvider,
			&m.TargetURL, &m.TargetUsername, &m.TargetProvider, &m.Status,
			&m.ConflictStrategy, &m.TotalFiles, &m.TotalBytes, &m.ProcessedFiles,
			&m.ProcessedBytes, &m.LiveBytes, &m.VerifiedFiles, &m.SkippedFiles, &m.FailedFiles, &m.ErrorMessage,
			&m.ResumeAfter, &m.CreatedAt, &m.UpdatedAt, &m.TargetDir, &m.Threads,
		)
		if err != nil {
			return nil, err
		}
		list = append(list, m)
	}
	return list, rows.Err()
}

// listAllMigrationsContext lists migrations for administration while honoring caller cancellation.
func listAllMigrationsContext(ctx context.Context, database *sql.DB, p MigrationListParams) ([]AdminMigrationView, int, error) {
	var total int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM migrations`).Scan(&total); err != nil {
		return nil, 0, err
	}

	offset := (p.Page - 1) * p.Limit
	if offset < 0 {
		offset = 0
	}
	query := `
		SELECT m.id, m.user_id, m.source_profile_id, m.target_profile_id, m.source_url, m.source_username, m.source_provider, m.target_url,
		       m.target_username, m.target_provider, m.target_dir, m.status, m.conflict_strategy,
		       m.total_files, m.total_bytes, m.processed_files, m.processed_bytes, m.skipped_files,
		       m.failed_files, m.error_message, m.created_at, m.updated_at, m.threads,
		       m.bandwidth_limit_mbps, COALESCE(u.email, ''),
		       m.selected_paths, m.selected_calendars, m.selected_contacts, m.selected_mails, m.mail_folder_mapping
		FROM migrations m
		LEFT JOIN users u ON u.id = m.user_id
		ORDER BY m.created_at DESC
		LIMIT $1 OFFSET $2
	`
	rows, err := database.QueryContext(ctx, query, p.Limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	views := []AdminMigrationView{}
	for rows.Next() {
		var v AdminMigrationView
		var uid sql.NullString
		var errMsg sql.NullString
		if err := rows.Scan(
			&v.ID, &uid, &v.SourceProfileID, &v.TargetProfileID, &v.SourceURL, &v.SourceUsername, &v.SourceProvider, &v.TargetURL,
			&v.TargetUsername, &v.TargetProvider, &v.TargetDir, &v.Status, &v.ConflictStrategy,
			&v.TotalFiles, &v.TotalBytes, &v.ProcessedFiles, &v.ProcessedBytes, &v.SkippedFiles,
			&v.FailedFiles, &errMsg, &v.CreatedAt, &v.UpdatedAt, &v.Threads,
			&v.BandwidthLimitMbps, &v.OwnerEmail,
			&v.SelectedPaths, &v.SelectedCalendars, &v.SelectedContacts, &v.SelectedMails, &v.MailFolderMapping,
		); err != nil {
			return nil, 0, err
		}
		v.UserID = uid
		v.ErrorMessage = errMsg
		views = append(views, v)
	}
	return views, total, nil
}

// pauseMigrationForConnectionLoss transitions only an active migration. A
// worker can observe a network failure after a user has cancelled the job, so
// this guard must be part of the update rather than a preceding read.
func pauseMigrationForConnectionLoss(ctx context.Context, db *sql.DB, id string) (bool, error) {
	result, err := db.ExecContext(ctx, `
		UPDATE migrations
		SET status = 'PAUSED_CONNECTION_LOSS', indexing_lease_until = NULL, resume_after = NULL, error_message = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status IN ('RUNNING', 'INDEXING')
	`, id)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// pauseMigrationForRateLimit moves an active migration into WAITING_RATE_LIMIT
// with the earliest time the worker should resume it. If another worker thread
// already moved the migration into WAITING_RATE_LIMIT, it keeps the later
// resume_after and still returns true so that thread requeues its task cleanly.
func pauseMigrationForRateLimit(ctx context.Context, db *sql.DB, id string, resumeAfter time.Time) (bool, error) {
	result, err := db.ExecContext(ctx, `
		UPDATE migrations
		SET status = 'WAITING_RATE_LIMIT',
		    resume_after = GREATEST(COALESCE(resume_after, $2), $2),
		    indexing_lease_until = NULL,
		    error_message = NULL,
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status IN ('RUNNING', 'INDEXING', 'WAITING_RATE_LIMIT')
	`, id, resumeAfter.UTC())
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected > 0, err
}

// resumeDueRateLimitedMigrations wakes up migrations whose provider-limit wait
// window has elapsed. Cancelled or already-resumed migrations are untouched.
func resumeDueRateLimitedMigrations(ctx context.Context, db *sql.DB, now time.Time) ([]ResumedMigration, error) {
	rows, err := db.QueryContext(ctx, `
		UPDATE migrations
		SET status = CASE WHEN discovery_complete THEN 'RUNNING' ELSE 'INDEXING' END,
		    resume_after = NULL,
		    discovery_generation = CASE WHEN discovery_complete THEN discovery_generation ELSE discovery_generation + 1 END,
		    indexing_lease_until = CASE WHEN discovery_complete THEN NULL ELSE CURRENT_TIMESTAMP + ($2 * INTERVAL '1 second') END,
		    updated_at = CURRENT_TIMESTAMP
		WHERE status = 'WAITING_RATE_LIMIT'
		  AND resume_after IS NOT NULL
		  AND resume_after <= $1
		RETURNING id, NOT discovery_complete
	`, now.UTC(), int64(indexingLeaseDuration.Seconds()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var resumed []ResumedMigration
	for rows.Next() {
		var r ResumedMigration
		if err := rows.Scan(&r.ID, &r.NeedsDiscovery); err != nil {
			return resumed, err
		}
		resumed = append(resumed, r)
	}
	return resumed, rows.Err()
}

// recoverConnectionLostMigration resumes only the paused state owned by the
// connection-recovery scheduler. It deliberately cannot overwrite a later
// cancellation or terminal transition. needsDiscovery is returned from the
// same fenced update, so a later pause cannot cause a spurious indexer launch.
func recoverConnectionLostMigration(db *sql.DB, id string) (recovered bool, needsDiscovery bool, err error) {
	err = db.QueryRow(`
		UPDATE migrations
		SET status = CASE WHEN discovery_complete THEN 'RUNNING' ELSE 'INDEXING' END,
		    discovery_generation = CASE WHEN discovery_complete THEN discovery_generation ELSE discovery_generation + 1 END,
		    indexing_lease_until = CASE WHEN discovery_complete THEN NULL ELSE CURRENT_TIMESTAMP + ($2 * INTERVAL '1 second') END,
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status = 'PAUSED_CONNECTION_LOSS'
		RETURNING NOT discovery_complete
	`, id, int64(indexingLeaseDuration.Seconds())).Scan(&needsDiscovery)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return err == nil, needsDiscovery, err
}

// resumeMigration continues execution when discovery is complete, otherwise it
// creates a new fenced discovery attempt.  resumed reports whether the
// status guard (the resume sources of the migration action table) applied, and
// needsDiscovery whether the caller must start an indexer.
func resumeMigration(db *sql.DB, id string) (resumed bool, needsDiscovery bool, err error) {
	err = db.QueryRow(`
		UPDATE migrations
		SET status = CASE WHEN discovery_complete THEN 'RUNNING' ELSE 'INDEXING' END,
		    discovery_generation = CASE WHEN discovery_complete THEN discovery_generation ELSE discovery_generation + 1 END,
		    indexing_lease_until = CASE WHEN discovery_complete THEN NULL ELSE CURRENT_TIMESTAMP + ($2 * INTERVAL '1 second') END,
		    error_message = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status = ANY($3::text[])
		RETURNING NOT discovery_complete
	`, id, int64(indexingLeaseDuration.Seconds()), pq.Array(migrationActionSources[JobActionResume])).Scan(&needsDiscovery)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	return err == nil, needsDiscovery, err
}

// failMigrationWhileIndexing records an indexing failure only if the indexer
// still owns the migration lifecycle. It prevents a late provider error from
// replacing a user's CANCELLED status.
func failMigrationWhileIndexing(db *sql.DB, id string, errMsg *string) (bool, error) {
	return failMigrationWhileIndexingClaim(db, id, 0, errMsg)
}

func failMigrationWhileIndexingClaim(db *sql.DB, id string, generation int64, errMsg *string) (bool, error) {
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`
		UPDATE migrations
		SET status = 'FAILED', error_message = $1, indexing_lease_until = NULL, updated_at = CURRENT_TIMESTAMP,
		    notification_generation = notification_generation + 1
		WHERE id = $2 AND status = 'INDEXING' AND ($3 = 0 OR discovery_generation = $3)
	`, errMsg, id, generation)
	if err != nil {
		return false, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if rowsAffected != 1 {
		return false, nil
	}
	if err := createMigrationNotificationEventTx(tx, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// failStaleIndexingMigration marks only a long-stale indexing migration as
// failed. The timestamp guard prevents recovery from overwriting a newly
// started indexer after it has been selected for inspection.
func failStaleIndexingMigration(ctx context.Context, database *sql.DB, id string, errMsg *string) (bool, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		UPDATE migrations
		SET status = 'FAILED', error_message = $1, updated_at = CURRENT_TIMESTAMP,
		    notification_generation = notification_generation + 1
		WHERE id = $2
		  AND status = 'INDEXING'
		  AND (indexing_lease_until IS NULL OR indexing_lease_until <= NOW())
	`, errMsg, id)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected != 1 {
		return false, nil
	}
	if err := createMigrationNotificationEventTx(tx, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// StaleIndexingMigration identifies a migration whose indexer lease expired,
// with its owner for the audit entry (NULL for migrations without one).
type StaleIndexingMigration struct {
	ID     string
	UserID sql.NullString
}

// recoverStaleScheduledIndexingMigrations returns expired INDEXING migrations
// that have a schedule to SCHEDULED in one statement and reports which ones it
// moved. The caller then reactivates their schedules. On a read failure it
// returns the rows read so far together with the error, because those
// migrations have already left INDEXING.
func recoverStaleScheduledIndexingMigrations(ctx context.Context, database *sql.DB, errMsg string) ([]StaleIndexingMigration, error) {
	rows, err := database.QueryContext(ctx, `
		UPDATE migrations m
		SET status = 'SCHEDULED', indexing_lease_until = NULL, error_message = $1, updated_at = CURRENT_TIMESTAMP
		WHERE m.status = 'INDEXING'
		  AND (m.indexing_lease_until IS NULL OR m.indexing_lease_until <= NOW())
		  AND EXISTS (
			SELECT 1 FROM schedules s
			WHERE s.task_type = 'migration' AND s.task_id = m.id
		)
		RETURNING m.id, m.user_id
	`, errMsg)
	if err != nil {
		return nil, err
	}
	return scanStaleIndexingMigrations(rows)
}

// reactivateMigrationSchedules makes every schedule of a migration due now.
func reactivateMigrationSchedules(ctx context.Context, database *sql.DB, migrationID string) error {
	_, err := database.ExecContext(ctx, `
		UPDATE schedules SET is_active = TRUE, next_run_at = NOW(), updated_at = CURRENT_TIMESTAMP
		WHERE task_type = 'migration' AND task_id = $1
	`, migrationID)
	return err
}

// listStaleUnscheduledIndexingMigrations lists INDEXING migrations with an
// expired lease and no schedule. It only selects; failStaleIndexingMigration
// re-checks the lease when it fails each one.
func listStaleUnscheduledIndexingMigrations(ctx context.Context, database *sql.DB) ([]StaleIndexingMigration, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT m.id, m.user_id FROM migrations m
		WHERE m.status = 'INDEXING' AND (m.indexing_lease_until IS NULL OR m.indexing_lease_until <= NOW())
		  AND NOT EXISTS (SELECT 1 FROM schedules s WHERE s.task_type = 'migration' AND s.task_id = m.id)
	`)
	if err != nil {
		return nil, err
	}
	return scanStaleIndexingMigrations(rows)
}

// scanStaleIndexingMigrations reads every row it can. A row that fails to scan
// is skipped and reported through the returned error, so one bad row does not
// hide the migrations after it.
func scanStaleIndexingMigrations(rows *sql.Rows) ([]StaleIndexingMigration, error) {
	defer rows.Close()
	var out []StaleIndexingMigration
	var scanErr error
	for rows.Next() {
		var m StaleIndexingMigration
		if err := rows.Scan(&m.ID, &m.UserID); err != nil {
			scanErr = errors.Join(scanErr, err)
			continue
		}
		out = append(out, m)
	}
	return out, errors.Join(scanErr, rows.Err())
}

// claimScheduledMigrationForIndexing atomically claims a scheduled migration for
// indexing. A false result means the row either does not exist or is no longer
// in SCHEDULED state; both cases are intentionally treated as an invalid claim.
func claimScheduledMigrationForIndexing(db *sql.DB, id string) (bool, error) {
	return claimScheduledMigrationForIndexingContext(context.Background(), db, id)
}

// claimScheduledMigrationForIndexingContext atomically claims a scheduled
// migration while honoring caller cancellation.
func claimScheduledMigrationForIndexingContext(ctx context.Context, db *sql.DB, id string) (bool, error) {
	query := `
		UPDATE migrations
		SET status = 'INDEXING', discovery_complete = FALSE, discovery_generation = discovery_generation + 1, indexing_lease_until = CURRENT_TIMESTAMP + ($2 * INTERVAL '1 second'), error_message = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status = 'SCHEDULED'
	`
	result, err := db.ExecContext(ctx, query, id, int64(indexingLeaseDuration.Seconds()))
	if err != nil {
		return false, err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rowsAffected == 1, nil
}

// renewMigrationIndexingLease extends a generation-fenced indexer lease. A false
// result means a pause/resume successor or terminal transition owns the row.
func renewMigrationIndexingLease(ctx context.Context, database *sql.DB, id string, generation int64, duration time.Duration) (bool, error) {
	res, err := database.ExecContext(ctx, `
		UPDATE migrations
		SET indexing_lease_until = CURRENT_TIMESTAMP + ($3 * INTERVAL '1 second')
		WHERE id = $1 AND status = 'INDEXING' AND discovery_generation = $2
	`, id, generation, int64(duration.Seconds()))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// transitionMigrationIndexingToRunning completes indexing. It rejects a stale
// transition instead of silently leaving newly-created tasks unrunnable.
func transitionMigrationIndexingToRunning(db *sql.DB, id string) error {
	return transitionMigrationIndexingToRunningClaim(db, id, 0)
}

func transitionMigrationIndexingToRunningClaim(db *sql.DB, id string, generation int64) error {
	query := `
		UPDATE migrations
		SET status = 'RUNNING', discovery_complete = TRUE, failed_retry_done = FALSE, indexing_lease_until = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status = 'INDEXING' AND ($2 = 0 OR discovery_generation = $2)
	`
	result, err := db.Exec(query, id, generation)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected != 1 {
		return ErrMigrationIndexingClaimLost
	}
	// No notification event is created on RUNNING: notifications are emitted
	// only for terminal migration states.
	return nil
}

// maybeRetryFailedMigrationTasks performs a single-shot final retry for terminally
// failed tasks (status = 'FAILED' AND next_retry_at IS NULL) before the migration
// transitions to verification or completion. Returns true if tasks were requeued.
func maybeRetryFailedMigrationTasks(db *sql.DB, ctx context.Context, migrationID string) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	// Atomically claim the final retry phase for this RUNNING migration if terminally failed tasks exist
	// and no active tasks remain.
	claimQuery := `
		UPDATE migrations
		SET failed_retry_done = TRUE, updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status = 'RUNNING' AND failed_retry_done = FALSE
		  AND EXISTS (
			SELECT 1 FROM tasks t
			WHERE t.migration_id = migrations.id
			  AND t.status = 'FAILED'
			  AND t.next_retry_at IS NULL
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM tasks t
			WHERE t.migration_id = migrations.id
			  AND (t.status IN ('PENDING', 'RUNNING') OR (t.status = 'FAILED' AND t.next_retry_at IS NOT NULL))
		  )
	`
	res, err := tx.ExecContext(ctx, claimQuery, migrationID)
	if err != nil {
		return false, fmt.Errorf("failed to claim final retry for migration %s: %w", migrationID, err)
	}
	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if rowsAffected == 0 {
		return false, nil
	}

	// Reset terminally failed tasks to PENDING.
	updateTasksQuery := `
		UPDATE tasks
		SET status = 'PENDING',
		    attempts = 0,
		    next_retry_at = NULL,
		    worker_hash = NULL,
		    error_message = NULL,
		    checksum_verified = FALSE,
		    updated_at = CURRENT_TIMESTAMP
		WHERE migration_id = $1 AND status = 'FAILED' AND next_retry_at IS NULL
	`
	_, err = tx.ExecContext(ctx, updateTasksQuery, migrationID)
	if err != nil {
		return false, fmt.Errorf("failed to requeue terminally failed tasks for migration %s: %w", migrationID, err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("failed to commit final retry transaction for migration %s: %w", migrationID, err)
	}
	return true, nil
}

// transitionMigrationIndexingToCompleted completes an empty migration without
// allowing an indexer that lost its lifecycle claim to overwrite cancellation.
func transitionMigrationIndexingToCompleted(db *sql.DB, id string) error {
	return transitionMigrationIndexingToCompletedClaim(db, id, 0)
}

func transitionMigrationIndexingToCompletedClaim(db *sql.DB, id string, generation int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`
		UPDATE migrations
		SET status = 'COMPLETED', discovery_complete = TRUE, updated_at = CURRENT_TIMESTAMP,
		    notification_generation = notification_generation + 1
		WHERE id = $1 AND status = 'INDEXING' AND ($2 = 0 OR discovery_generation = $2)
	`, id, generation)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected != 1 {
		return ErrMigrationIndexingClaimLost
	}
	if err := createMigrationNotificationEventTx(tx, id); err != nil {
		return err
	}
	return tx.Commit()
}

// createMigrationTaskWhileIndexing creates a task only while the migration's
// INDEXING claim is still active. The status predicate and insert are one SQL
// statement, so cancellation cannot leave a task inserted after its pending
// task sweep has completed.
func createMigrationTaskWhileIndexing(db *sql.DB, t *Task) (string, error) {
	query := `
		INSERT INTO tasks (migration_id, resource_type, file_path, file_size, status, metadata, source_hash)
		SELECT $1, $2, $3, $4, $5, $6, $7
		WHERE EXISTS (SELECT 1 FROM migrations WHERE id = $1 AND status = 'INDEXING')
		RETURNING id, created_at, updated_at
	`
	err := db.QueryRow(query, t.MigrationID, t.ResourceType, t.FilePath, t.FileSize, t.Status, t.Metadata, t.SourceHash).Scan(&t.ID, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrMigrationIndexingClaimLost
	}
	if err != nil {
		return "", err
	}
	return t.ID, nil
}

func createMigrationTaskWhileIndexingClaim(db *sql.DB, t *Task, generation int64) (string, error) {
	query := `
		INSERT INTO tasks (migration_id, resource_type, file_path, file_size, status, metadata, source_hash)
		SELECT $1, $2, $3, $4, $5, $6, $7
		WHERE EXISTS (SELECT 1 FROM migrations WHERE id = $1 AND status = 'INDEXING' AND ($8 = 0 OR discovery_generation = $8))
		RETURNING id, created_at, updated_at
	`
	err := db.QueryRow(query, t.MigrationID, t.ResourceType, t.FilePath, t.FileSize, t.Status, t.Metadata, t.SourceHash, generation).
		Scan(&t.ID, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrMigrationIndexingClaimLost
	}
	if err != nil {
		return "", err
	}
	return t.ID, nil
}

// BulkCreateMigrationTasksWhileIndexing persists indexing batches only while
// the migration still has the INDEXING lifecycle claim. All batches share one
// transaction, so a lost claim rolls back every earlier batch in this call.
func bulkCreateMigrationTasksUnfenced(ctx context.Context, db *sql.DB, migrationID string, tasks []*Task) (bool, error) {
	return bulkCreateMigrationTasksWhileIndexing(ctx, db, migrationID, 0, tasks, false)
}

func bulkCreateMigrationTasksWhileIndexingClaim(ctx context.Context, db *sql.DB, migrationID string, generation int64, tasks []*Task) (bool, error) {
	return bulkCreateMigrationTasksWhileIndexing(ctx, db, migrationID, generation, tasks, true)
}

func bulkCreateMigrationTasksWhileIndexing(ctx context.Context, db *sql.DB, migrationID string, generation int64, tasks []*Task, fenced bool) (bool, error) {
	if len(tasks) == 0 {
		return true, nil
	}

	const batchSize = 2000
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	tx, err := db.BeginTx(dbCtx, nil)
	if err != nil {
		return false, fmt.Errorf("bulk create migration tasks: begin tx: %w", err)
	}
	defer tx.Rollback()

	for start := 0; start < len(tasks); start += batchSize {
		end := start + batchSize
		if end > len(tasks) {
			end = len(tasks)
		}
		batch := tasks[start:end]
		const paramsPerRow = 7
		args := make([]interface{}, 0, 2+len(batch)*paramsPerRow)
		args = append(args, migrationID)
		if fenced {
			args = append(args, generation)
		}
		valuesClauses := make([]string, 0, len(batch))
		for i, t := range batch {
			base := 2 + i*paramsPerRow
			if fenced {
				base++
			}
			args = append(args, t.ResourceType, t.FilePath, t.FileSize, t.SourceHash, t.Status, t.Metadata, t.ErrorMessage)
			valuesClauses = append(valuesClauses, fmt.Sprintf("($%d,$%d,$%d::bigint,$%d,$%d,$%d::jsonb,$%d::text)", base, base+1, base+2, base+3, base+4, base+5, base+6))
		}
		claim := "WHERE EXISTS (SELECT 1 FROM migrations WHERE id = $1 AND status = 'INDEXING')"
		if fenced {
			claim = "WHERE EXISTS (SELECT 1 FROM migrations WHERE id = $1 AND status = 'INDEXING' AND discovery_generation = $2)"
		}
		query := `INSERT INTO tasks (migration_id, resource_type, file_path, file_size, source_hash, status, metadata, error_message)
			SELECT $1, v.resource_type, v.file_path, v.file_size, v.source_hash, v.status, v.metadata, v.error_message
			FROM (VALUES ` + strings.Join(valuesClauses, ",") + `) AS v(resource_type, file_path, file_size, source_hash, status, metadata, error_message)
			` + claim
		res, err := tx.ExecContext(dbCtx, query, args...)
		if err != nil {
			return false, fmt.Errorf("bulk create migration tasks: insert batch [%d:%d]: %w", start, end, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		// All batches share this transaction; a lost claim rolls back every
		// batch inserted so far before this function returns.
		if n != int64(len(batch)) {
			return false, ErrMigrationIndexingClaimLost
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func updateMigrationBandwidthLimit(db *sql.DB, id string, limitMbps int) error {
	query := `
		UPDATE migrations
		SET bandwidth_limit_mbps = $1, updated_at = CURRENT_TIMESTAMP
		WHERE id = $2
	`
	_, err := db.Exec(query, limitMbps, id)
	return err
}

func updateMigrationThreads(db *sql.DB, id string, threads int) error {
	query := `
		UPDATE migrations
		SET threads = $1, updated_at = CURRENT_TIMESTAMP
		WHERE id = $2
	`
	_, err := db.Exec(query, threads, id)
	return err
}

func updateMigrationPickerSession(db *sql.DB, id string, pickerSessionID string) error {
	query := `
		UPDATE migrations
		SET picker_session_id = $1, updated_at = CURRENT_TIMESTAMP
		WHERE id = $2
	`
	_, err := db.Exec(query, pickerSessionID, id)
	return err
}

func updateMigrationTotals(db *sql.DB, id string, totalFiles int, totalBytes int64) error {
	query := `
		UPDATE migrations
		SET total_files = $1, total_bytes = $2, updated_at = CURRENT_TIMESTAMP
		WHERE id = $3
	`
	_, err := db.Exec(query, totalFiles, totalBytes, id)
	return err
}

// updateMigrationTotalsWhileIndexingClaim prevents a superseded traversal from
// overwriting totals after its successor has resumed discovery.
func updateMigrationTotalsWhileIndexingClaim(db *sql.DB, id string, generation int64, totalFiles int, totalBytes int64) error {
	result, err := db.Exec(`
		UPDATE migrations SET total_files = $1, total_bytes = $2, updated_at = CURRENT_TIMESTAMP
		WHERE id = $3 AND status = 'INDEXING' AND discovery_generation = $4
	`, totalFiles, totalBytes, id, generation)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrMigrationIndexingClaimLost
	}
	return nil
}

// migrationIndexedTaskKeys lets a restarted discovery traversal skip work that
// was durably inserted by an earlier generation. Directory tasks use a
// different key from transfers at the same path. This intentionally scans the
// migration's task set once on resume: completed tasks must be included too,
// otherwise a restarted traversal could transfer them a second time.
func migrationIndexedTaskKeys(db *sql.DB, migrationID string) (map[string]bool, error) {
	rows, err := db.Query(`SELECT resource_type, file_path, COALESCE(metadata->>'action', '') FROM tasks WHERE migration_id = $1`, migrationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make(map[string]bool)
	for rows.Next() {
		var resourceType, filePath, action string
		if err := rows.Scan(&resourceType, &filePath, &action); err != nil {
			return nil, err
		}
		if action == "mkdir" {
			keys["dir:"+resourceType+":"+filePath] = true
		} else {
			keys[resourceType+":"+filePath] = true
		}
	}
	return keys, rows.Err()
}

func migrationTaskTotals(db *sql.DB, migrationID string) (int, int64, error) {
	var files int
	var bytes int64
	err := db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(file_size), 0) FROM tasks WHERE migration_id = $1`, migrationID).Scan(&files, &bytes)
	return files, bytes, err
}

func addLiveBytes(db *sql.DB, ctx context.Context, id string, bytesDelta int64) error {
	query := `
		UPDATE migrations
		SET live_bytes = live_bytes + $1, updated_at = CURRENT_TIMESTAMP
		WHERE id = $2
	`
	_, err := db.ExecContext(ctx, query, bytesDelta, id)
	return err
}

func resetLiveBytes(db *sql.DB, ctx context.Context, id string) error {
	query := `
		UPDATE migrations
		SET live_bytes = processed_bytes, updated_at = CURRENT_TIMESTAMP
		WHERE id = $1
	`
	_, err := db.ExecContext(ctx, query, id)
	return err
}

func reconcileMigrationProgressUnfenced(dbsql *sql.DB, migrationID string) error {
	_, err := reconcileMigrationProgress(dbsql, migrationID, nil)
	return err
}

// reconcileMigrationProgressWhileVerifying finalizes a verification pass only
// while its generation still owns the active lease.
func reconcileMigrationProgressWhileVerifying(dbsql *sql.DB, migrationID string, generation int) (bool, error) {
	return reconcileMigrationProgress(dbsql, migrationID, &generation)
}

func reconcileMigrationProgress(dbsql *sql.DB, migrationID string, generation *int) (bool, error) {
	// A false, nil result for a fenced caller means its lease expired or was
	// superseded; another verifier owns finalization and this caller must no-op.
	var verificationGeneration sql.NullInt64
	if generation != nil {
		verificationGeneration = sql.NullInt64{Int64: int64(*generation), Valid: true}
	}
	query := `
		WITH task_stats AS (
			SELECT
				COUNT(*) FILTER (WHERE status = 'COMPLETED') AS done_files,
				COALESCE(SUM(file_size) FILTER (WHERE status = 'COMPLETED'), 0) AS done_bytes,
				COUNT(*) FILTER (WHERE status = 'SKIPPED') AS skip_files,
				COUNT(*) FILTER (WHERE status = 'FAILED') AS fail_files,
				COUNT(*) FILTER (WHERE status = 'CANCELLED') AS cancelled_files,
				-- A FAILED task with a retry time is still transfer work.  In
				-- particular, an OAuth refresh deliberately parks the task in FAILED
				-- until the retry scheduler recreates its provider.  Treating that
				-- state as terminal can start checksum verification before the retry
				-- is dequeued, after which workers are intentionally barred from
				-- claiming the task.
				COUNT(*) FILTER (WHERE status IN ('PENDING', 'RUNNING') OR (status = 'FAILED' AND next_retry_at IS NOT NULL)) AS active_files,
				COUNT(*) FILTER (WHERE status = 'COMPLETED' AND checksum_verified = TRUE) AS verified_files,
				COUNT(*) FILTER (WHERE status = 'COMPLETED' AND checksum_verified = FALSE) AS unverified_files
			FROM tasks
			WHERE migration_id = $1
		),
		error_stats AS (
			SELECT COUNT(*) AS err_files
			FROM indexing_errors
			WHERE migration_id = $1
		)
		UPDATE migrations m
		SET processed_files = t.done_files + t.skip_files + t.fail_files + t.cancelled_files,
		    processed_bytes = t.done_bytes,
		    live_bytes      = t.done_bytes,
		    verified_files  = t.verified_files,
		    skipped_files   = t.skip_files,
			failed_files    = t.fail_files + t.cancelled_files,
			notification_generation = CASE
				WHEN m.status IN ('RUNNING', 'VERIFYING') AND t.active_files = 0 AND t.unverified_files = 0
				THEN m.notification_generation + 1
				ELSE m.notification_generation
			END,
		    status = CASE
		        -- A scheduler can select RUNNING just before another transaction
		        -- finalizes it. Terminal states must therefore be sticky here.
		        WHEN m.status IN ('CANCELLED', 'PAUSED', 'PAUSED_CONNECTION_LOSS', 'WAITING_RATE_LIMIT', 'COMPLETED', 'COMPLETED_WITH_ERRORS', 'FAILED') THEN m.status
		        -- Task workers are allowed to run while discovery streams tasks,
		        -- but completion belongs exclusively to the fenced indexer until
		        -- the durable discovery marker is set.
		        WHEN m.status = 'INDEXING' AND NOT m.discovery_complete THEN 'INDEXING'
		        WHEN t.active_files > 0 THEN 'RUNNING'
		        WHEN t.unverified_files > 0 THEN 'VERIFYING'
				WHEN (t.fail_files + t.cancelled_files + e.err_files) > 0 THEN 'COMPLETED_WITH_ERRORS'
		        ELSE 'COMPLETED'
		    END,
		    updated_at = CURRENT_TIMESTAMP
		FROM task_stats t, error_stats e
		WHERE m.id = $1
		  AND ($2::bigint IS NULL OR (m.status = 'VERIFYING' AND m.verification_generation = $2 AND m.verification_lease_until > NOW()))
	`
	tx, err := dbsql.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(query, migrationID, verificationGeneration)
	if err != nil {
		return false, fmt.Errorf("ReconcileMigrationProgress exec failed for %s: %w", migrationID, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		if generation != nil {
			return false, nil
		}
		return false, fmt.Errorf("ReconcileMigrationProgress: migration %s not found", migrationID)
	}
	var status string
	if err := tx.QueryRow(`SELECT status FROM migrations WHERE id = $1`, migrationID).Scan(&status); err != nil {
		return false, err
	}
	if isTerminalMigrationStatus(status) {
		if err := createMigrationNotificationEventTx(tx, migrationID); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

const countActiveMigrationsQuery = `
	SELECT COUNT(*) FROM migrations
	WHERE user_id = $1
	  AND status IN ('INDEXING', 'RUNNING', 'PAUSED', 'PAUSED_CONNECTION_LOSS', 'WAITING_RATE_LIMIT')
`

func countActiveMigrationsForUser(db *sql.DB, userID string) (int, error) {
	var count int
	err := db.QueryRow(countActiveMigrationsQuery, userID).Scan(&count)
	return count, err
}

func verifyMigrationOwnership(db *sql.DB, migrationID, userID string) (bool, error) {
	return verifyMigrationOwnershipContext(context.Background(), db, migrationID, userID)
}

// verifyMigrationOwnershipContext verifies ownership while honoring caller cancellation.
func verifyMigrationOwnershipContext(ctx context.Context, db *sql.DB, migrationID, userID string) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM migrations WHERE id = $1 AND user_id = $2)`
	var exists bool
	err := db.QueryRowContext(ctx, query, migrationID, userID).Scan(&exists)
	return exists, err
}

// migrationExistsContext reports whether a migration with this id exists,
// whoever owns it. It reads no row data; it only lets a caller whose
// owner-scoped lookup found nothing tell a missing id from a foreign one.
func migrationExistsContext(ctx context.Context, db *sql.DB, migrationID string) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM migrations WHERE id = $1)`, migrationID).Scan(&exists)
	return exists, err
}

func getMigrationOwnerID(database queryExecerContext, migrationID string) (string, error) {
	var owner sql.NullString
	err := database.QueryRowContext(context.Background(), `SELECT user_id FROM migrations WHERE id = $1`, migrationID).Scan(&owner)
	if err != nil {
		return "", err
	}
	if !owner.Valid {
		return "", fmt.Errorf("migration %s has no owner", migrationID)
	}
	return owner.String, nil
}

func deleteMigrationCascade(db *sql.DB, migrationID string) error {
	_ = deleteSchedulesForTask(db, "migration", migrationID)
	query := `DELETE FROM migrations WHERE id = $1`
	_, err := db.Exec(query, migrationID)
	return err
}

func deleteOldMigrations(db *sql.DB) (int64, error) {
	query := `
		DELETE FROM migrations
		WHERE status IN ('COMPLETED', 'FAILED', 'CANCELLED', 'COMPLETED_WITH_ERRORS')
		  AND updated_at < NOW() - INTERVAL '30 days'
	`
	res, err := db.Exec(query)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func getMigrationResourceStats(db *sql.DB, migrationID string) (*MigrationResourceStats, error) {
	query := `
		SELECT resource_type, status, COUNT(*)
		FROM tasks
		WHERE migration_id = $1
		GROUP BY resource_type, status
	`
	rows, err := db.Query(query, migrationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	stats := &MigrationResourceStats{}
	for rows.Next() {
		var resType, status string
		var count int
		if err := rows.Scan(&resType, &status, &count); err != nil {
			return nil, err
		}

		var target *ResourceStats
		switch resType {
		case "calendars":
			target = &stats.Calendars
		case "contacts":
			target = &stats.Contacts
		case "mails":
			target = &stats.Mails
		default:
			target = &stats.Files
		}

		target.Total += count
		switch status {
		case "COMPLETED":
			target.Processed += count
		case "FAILED":
			target.Failed += count
		case "SKIPPED":
			target.Skipped += count
		}
	}
	return stats, rows.Err()
}

func getMigrationMailFolderReportContext(ctx context.Context, db *sql.DB, migrationID string) ([]MailFolderReport, error) {
	query := `
		SELECT
			folders.folder,
			COUNT(*) FILTER (WHERE COALESCE(metadata->>'action', '') <> 'mkdir') AS found,
			COUNT(*) FILTER (WHERE COALESCE(metadata->>'action', '') <> 'mkdir' AND status = 'COMPLETED') AS transferred,
			COUNT(*) FILTER (WHERE COALESCE(metadata->>'action', '') <> 'mkdir' AND status = 'SKIPPED') AS skipped,
			COUNT(*) FILTER (WHERE COALESCE(metadata->>'action', '') <> 'mkdir' AND status = 'FAILED') AS failed
		FROM tasks
		-- A Gmail message is transferred once but counts in each of its folders.
		CROSS JOIN LATERAL jsonb_array_elements_text(COALESCE(
			NULLIF(metadata->'custom_props'->>'mail_source_folders_json', '')::jsonb,
			jsonb_build_array(COALESCE(
				NULLIF(metadata->'custom_props'->>'imap_folder', ''),
				CASE
					WHEN COALESCE(metadata->>'action', '') = 'mkdir' THEN file_path
					WHEN POSITION('/' IN file_path) > 0 THEN REGEXP_REPLACE(file_path, '/[^/]+$', '')
					ELSE '/INBOX'
				END
			))
		)) AS folders(folder)
		WHERE migration_id = $1
		  AND resource_type = 'mails'
		GROUP BY folders.folder
		ORDER BY folders.folder ASC
	`
	rows, err := db.QueryContext(ctx, query, migrationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	report := make([]MailFolderReport, 0)
	for rows.Next() {
		var row MailFolderReport
		if err := rows.Scan(&row.Folder, &row.Found, &row.Transferred, &row.Skipped, &row.Failed); err != nil {
			return nil, err
		}
		report = append(report, row)
	}
	return report, rows.Err()
}

func getExpiringOAuthMigrations(db *sql.DB) ([]ExpiringOAuthMigration, error) {
	threshold := time.Now().Add(15 * time.Minute)
	query := `
		SELECT id, 'source' AS role, source_provider, source_refresh_token_encrypted
		FROM migrations
		WHERE status IN ('INDEXING', 'RUNNING', 'WAITING_RATE_LIMIT')
		  AND source_refresh_token_encrypted IS NOT NULL
		  AND source_token_expires_at IS NOT NULL
		  AND source_token_expires_at < $1
		UNION ALL
		SELECT id, 'target' AS role, target_provider, target_refresh_token_encrypted
		FROM migrations
		WHERE status IN ('INDEXING', 'RUNNING', 'WAITING_RATE_LIMIT')
		  AND target_refresh_token_encrypted IS NOT NULL
		  AND target_token_expires_at IS NOT NULL
		  AND target_token_expires_at < $1
	`
	rows, err := db.Query(query, threshold)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []ExpiringOAuthMigration
	for rows.Next() {
		var e ExpiringOAuthMigration
		if err := rows.Scan(&e.MigrationID, &e.Role, &e.Provider, &e.RefreshTokenEncrypted); err != nil {
			return nil, err
		}
		result = append(result, e)
	}
	return result, rows.Err()
}

func lockPendingEmailNotifications(dbsql *sql.DB, limit int) (*sql.Tx, []PendingEmailNotification, error) {
	tx, err := dbsql.Begin()
	if err != nil {
		return nil, nil, err
	}

	query := `
		SELECT m.id, m.user_id, m.status, m.total_files, m.processed_files,
		       m.failed_files, m.skipped_files, m.total_bytes, m.processed_bytes, m.error_message
		FROM migrations m
		WHERE m.status IN ('COMPLETED', 'FAILED', 'COMPLETED_WITH_ERRORS')
		  AND m.email_sent = FALSE
		  AND m.user_id IS NOT NULL
		ORDER BY m.id
		LIMIT $1
		FOR UPDATE SKIP LOCKED
	`
	rows, err := tx.Query(query, limit)
	if err != nil {
		_ = tx.Rollback()
		return nil, nil, err
	}

	var notifications []PendingEmailNotification
	for rows.Next() {
		var n PendingEmailNotification
		err := rows.Scan(&n.MigrationID, &n.UserID, &n.Status, &n.TotalFiles, &n.ProcessedFiles,
			&n.FailedFiles, &n.SkippedFiles, &n.TotalBytes, &n.ProcessedBytes, &n.ErrorMessage)
		if err != nil {
			rows.Close()
			_ = tx.Rollback()
			return nil, nil, err
		}
		notifications = append(notifications, n)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		_ = tx.Rollback()
		return nil, nil, err
	}
	rows.Close()

	return tx, notifications, nil
}

func markMigrationEmailSentTx(tx *sql.Tx, migrationID string) error {
	_, err := tx.Exec(
		`UPDATE migrations SET email_sent = TRUE, updated_at = CURRENT_TIMESTAMP WHERE id = $1`,
		migrationID,
	)
	return err
}

func markMigrationEmailSent(db *sql.DB, migrationID string) error {
	query := `UPDATE migrations SET email_sent = TRUE WHERE id = $1`
	_, err := db.Exec(query, migrationID)
	return err
}
