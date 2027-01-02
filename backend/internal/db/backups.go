package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"backend/internal/backuprepo"

	"github.com/lib/pq"
)

// DefaultBackupResourceType is the resource type used by backup jobs that do
// not specify one (including jobs created before resource_type existed).
const DefaultBackupResourceType = "files"

// MailBackupResourceType is the resource type used by mailbox backup jobs.
const MailBackupResourceType = "mails"

type BackupJob struct {
	ID                           string         `json:"id"`
	UserID                       string         `json:"user_id"`
	LockID                       int64          `json:"-"`
	SourceProfileID              sql.NullString `json:"source_profile_id,omitempty"`
	TargetProfileID              sql.NullString `json:"target_profile_id,omitempty"`
	SourceURL                    string         `json:"source_url"`
	SourceUsername               string         `json:"source_username"`
	SourcePasswordEncrypted      string         `json:"-"`
	SourceRefreshTokenEncrypted  sql.NullString `json:"-"`
	SourceTokenExpiresAt         sql.NullTime   `json:"source_token_expires_at,omitempty"`
	SourceMegaSessionIDEncrypted sql.NullString `json:"-"`
	SourceMegaMasterKeyEncrypted sql.NullString `json:"-"`
	TargetURL                    string         `json:"target_url"`
	TargetUsername               string         `json:"target_username"`
	TargetPasswordEncrypted      string         `json:"-"`
	TargetRefreshTokenEncrypted  sql.NullString `json:"-"`
	TargetTokenExpiresAt         sql.NullTime   `json:"target_token_expires_at,omitempty"`
	TargetMegaSessionIDEncrypted sql.NullString `json:"-"`
	TargetMegaMasterKeyEncrypted sql.NullString `json:"-"`
	SourceAccountID              sql.NullString `json:"-"` // stable ID of an OAuth account, once a run or a new connection reported it
	TargetAccountID              sql.NullString `json:"-"`
	SourceProvider               string         `json:"source_provider"`
	TargetProvider               string         `json:"target_provider"`
	ResourceType                 string         `json:"resource_type"`
	SelectedPaths                StringArray    `json:"selected_paths"`
	TargetDir                    string         `json:"target_dir"`
	RepositoryID                 string         `json:"-"`
	RepositoryRoot               string         `json:"-"`
	FormatVersion                int            `json:"-"` // fixed at creation; alone selects the repository format
	EncryptionPublicKey          []byte         `json:"-"` // set only for encrypted repositories; the protected private key is never loaded here
	CronExpression               string         `json:"cron_expression"`
	Timezone                     string         `json:"timezone"`
	RetentionCount               int            `json:"retention_count"`
	Threads                      int            `json:"threads"`
	Status                       string         `json:"status"`
	RunGeneration                int            `json:"-"`
	ResumeAfter                  sql.NullTime   `json:"-"`
	LastRunAt                    sql.NullTime   `json:"last_run_at,omitempty"`
	LastRunStatus                sql.NullString `json:"last_run_status,omitempty"`
	TotalFiles                   int            `json:"total_files"`
	TotalBytes                   int64          `json:"total_bytes"`
	ProcessedFiles               int            `json:"processed_files"`
	ProcessedBytes               int64          `json:"processed_bytes"`
	DeduplicatedBytes            int64          `json:"deduplicated_bytes"`
	FailedFiles                  int            `json:"failed_files"`
	ErrorCode                    sql.NullString `json:"error_code,omitempty"`
	DeletionState                string         `json:"-"`
	CatalogCopySequence          int64          `json:"-"`
	CatalogCopiedAt              sql.NullTime   `json:"catalog_copied_at,omitempty"`
	CatalogOmittedSnapshots      int            `json:"catalog_omitted_snapshots"` // too old to fit into the last copy
	Imported                     bool           `json:"imported"`                  // restore only; the repository may belong to another installation
	CreatedAt                    time.Time      `json:"created_at"`
	UpdatedAt                    time.Time      `json:"updated_at"`
}

// EffectiveResourceType returns the job's resource type, defaulting to "files"
// for legacy rows or zero-valued structs.
func (b BackupJob) EffectiveResourceType() string {
	if b.ResourceType == "" {
		return DefaultBackupResourceType
	}
	return b.ResourceType
}

// MarshalJSON serializes the backup job with nullable columns (sql.NullString,
// sql.NullTime) resolved to plain JSON strings/null so frontend consumers don't
// receive raw driver structs like {"String":"...","Valid":true}.
func (b BackupJob) MarshalJSON() ([]byte, error) {
	b.ResourceType = b.EffectiveResourceType()
	type alias BackupJob
	// null says that this version does not know the repository format.
	var encrypted *bool
	if format, err := backuprepo.FormatForVersion(b.FormatVersion); err == nil {
		value := format.Encrypted()
		encrypted = &value
	}
	return json.Marshal(&struct {
		*alias
		SourceProfileID      *string     `json:"source_profile_id,omitempty"`
		TargetProfileID      *string     `json:"target_profile_id,omitempty"`
		SourceTokenExpiresAt *string     `json:"source_token_expires_at,omitempty"`
		TargetTokenExpiresAt *string     `json:"target_token_expires_at,omitempty"`
		LastRunAt            *string     `json:"last_run_at,omitempty"`
		LastRunStatus        *string     `json:"last_run_status,omitempty"`
		ErrorCode            *string     `json:"error_code,omitempty"`
		ResumeAfter          *string     `json:"resume_after,omitempty"`
		CatalogCopiedAt      *string     `json:"catalog_copied_at,omitempty"`
		AllowedActions       []JobAction `json:"allowed_actions"`
		Encrypted            *bool       `json:"encrypted"`
	}{
		alias:                (*alias)(&b),
		Encrypted:            encrypted,
		AllowedActions:       AllowedBackupActions(b.Status),
		SourceProfileID:      nullStringPtr(b.SourceProfileID),
		TargetProfileID:      nullStringPtr(b.TargetProfileID),
		SourceTokenExpiresAt: nullTimeISO(b.SourceTokenExpiresAt),
		TargetTokenExpiresAt: nullTimeISO(b.TargetTokenExpiresAt),
		LastRunAt:            nullTimeISO(b.LastRunAt),
		CatalogCopiedAt:      nullTimeISO(b.CatalogCopiedAt),
		LastRunStatus:        nullStringPtr(b.LastRunStatus),
		ErrorCode:            nullStringPtr(b.ErrorCode),
		ResumeAfter:          nullTimeISO(b.ResumeAfter),
	})
}

type BackupRun struct {
	ID                string         `json:"id"`
	BackupJobID       string         `json:"backup_job_id"`
	Generation        int            `json:"generation"`
	Trigger           string         `json:"trigger"`
	ScheduledLocalKey sql.NullString `json:"scheduled_local_key,omitempty"`
	State             string         `json:"state"`
	TotalFiles        int            `json:"total_files"`
	TotalBytes        int64          `json:"total_bytes"`
	ProcessedFiles    int            `json:"processed_files"`
	ProcessedBytes    int64          `json:"processed_bytes"`
	DeduplicatedBytes int64          `json:"deduplicated_bytes"`
	FailedFiles       int            `json:"failed_files"`
	ErrorCode         sql.NullString `json:"error_code,omitempty"`
	ResumeAfter       sql.NullTime   `json:"-"`
	StartedAt         sql.NullTime   `json:"started_at,omitempty"`
	FinishedAt        sql.NullTime   `json:"finished_at,omitempty"`
	CreatedAt         time.Time      `json:"created_at"`
	UpdatedAt         time.Time      `json:"updated_at"`
}

// MarshalJSON serializes the backup run with nullable columns (sql.NullString,
// sql.NullTime) resolved to plain JSON strings/null so frontend consumers don't
// receive raw driver structs like {"String":"...","Valid":true}.
func (r BackupRun) MarshalJSON() ([]byte, error) {
	type alias BackupRun
	return json.Marshal(&struct {
		*alias
		ScheduledLocalKey *string `json:"scheduled_local_key,omitempty"`
		ErrorCode         *string `json:"error_code,omitempty"`
		ResumeAfter       *string `json:"resume_after,omitempty"`
		StartedAt         *string `json:"started_at,omitempty"`
		FinishedAt        *string `json:"finished_at,omitempty"`
	}{
		alias:             (*alias)(&r),
		ScheduledLocalKey: nullStringPtr(r.ScheduledLocalKey),
		ErrorCode:         nullStringPtr(r.ErrorCode),
		ResumeAfter:       nullTimeISO(r.ResumeAfter),
		StartedAt:         nullTimeISO(r.StartedAt),
		FinishedAt:        nullTimeISO(r.FinishedAt),
	})
}

func nullTimeISO(nt sql.NullTime) *string {
	if nt.Valid {
		iso := nt.Time.Format(time.RFC3339)
		return &iso
	}
	return nil
}

// BackupSnapshot is the public, immutable snapshot catalog view. Repository
// paths, pack locators, and block hashes intentionally never leave the worker.
type BackupSnapshot struct {
	ID                   string    `json:"id"`
	State                string    `json:"state"`
	CreatedAt            time.Time `json:"created_at"`
	TotalFiles           int       `json:"total_files"`
	TotalDirs            int       `json:"total_dirs"`
	TotalBytes           int64     `json:"total_bytes"`
	OmittedUnstableCount int       `json:"omitted_unstable_count"`
	OmittedErrorCount    int       `json:"omitted_error_count"`
	IntegrityState       string    `json:"integrity_state"`
}

// BackupSnapshotItem describes one direct child in the read-only snapshot tree.
type BackupSnapshotItem struct {
	RelativePath string          `json:"relative_path"`
	Name         string          `json:"name"`
	IsDir        bool            `json:"is_dir"`
	SizeBytes    int64           `json:"size_bytes"`
	Mtime        *time.Time      `json:"mtime,omitempty"`
	Metadata     json.RawMessage `json:"metadata,omitempty"`
	State        string          `json:"state"`
	ErrorCode    *string         `json:"error_code,omitempty"`
}

// BackupRunProgress holds the counters of a run that stops before its end.
type BackupRunProgress struct {
	TotalFiles, ProcessedFiles, FailedFiles       int
	TotalBytes, ProcessedBytes, DeduplicatedBytes int64
}

// selectedSnapshotItemSQL matches the snapshot items i below the selected paths in
// the JSON array parameter. A Gmail message is stored in one folder but belongs to
// every folder in its folder_labels.
func selectedSnapshotItemSQL(parameter string) string {
	return `EXISTS (
		SELECT 1 FROM jsonb_array_elements_text(` + parameter + `::jsonb) AS selected(path)
		WHERE selected.path = '' OR i.relative_path = selected.path OR starts_with(i.relative_path, selected.path || '/')
			OR EXISTS (
				SELECT 1 FROM jsonb_object_keys(` + snapshotFolderLabelsSQL + `) AS folder(path)
				WHERE folder.path = selected.path OR starts_with(folder.path, selected.path || '/')
			)
	)`
}

const snapshotFolderLabelsSQL = `CASE WHEN jsonb_typeof(i.metadata->'folder_labels') = 'object' THEN i.metadata->'folder_labels' ELSE '{}'::jsonb END`

// MailSnapshotMetadata records the per-message mail metadata stored in
// backup_snapshot_items.metadata (readable in the catalog, per ADR 0001).
type MailSnapshotMetadata struct {
	Folder      string     `json:"folder"`
	Mailbox     string     `json:"mailbox,omitempty"`
	UIDValidity uint32     `json:"uid_validity"`
	UID         uint32     `json:"uid"`
	GmailMsgID  uint64     `json:"gmail_msg_id,omitempty"`
	ReceivedAt  *time.Time `json:"received_at,omitempty"`
	Flags       []string   `json:"flags,omitempty"`
	Keywords    []string   `json:"keywords,omitempty"`
	Labels      []string   `json:"labels,omitempty"`
	// FolderLabels maps each snapshot folder that shows a Gmail message to the
	// label it stands for. The message itself is stored once, in one of them.
	// "All Mail" has the empty label.
	FolderLabels map[string]string `json:"folder_labels,omitempty"`
	MessageID    string            `json:"message_id,omitempty"`
	Subject      string            `json:"subject,omitempty"`
	Sender       string            `json:"sender,omitempty"`
	SentDate     string            `json:"sent_date,omitempty"`
	SentAt       *time.Time        `json:"sent_at,omitempty"`
}

type BackupPack struct {
	ID            string
	RemotePath    string
	SHA256        []byte
	SizeBytes     int64
	State         string
	LastCheckedAt *time.Time
}

// BackupRepositoryConnection is the worker-only view needed to read immutable
// repository packs. It intentionally excludes the backup source credentials.
type BackupRepositoryConnection struct {
	BackupJobID            string
	FormatVersion          int
	RepositoryID           string
	UserID                 string
	Provider               string
	URL                    string
	Username               string
	PasswordEncrypted      string
	RefreshTokenEncrypted  sql.NullString
	TokenExpiresAt         sql.NullTime
	MegaSessionIDEncrypted sql.NullString
	MegaMasterKeyEncrypted sql.NullString
}

func getBackupRepositoryConnectionContext(ctx context.Context, database *sql.DB, jobID string) (*BackupRepositoryConnection, error) {
	connection := &BackupRepositoryConnection{}
	err := database.QueryRowContext(ctx, `SELECT id, format_version, repository_id, user_id, target_provider, target_url, target_username, target_password_encrypted, target_refresh_token_encrypted, target_token_expires_at, target_mega_session_id_encrypted, target_mega_master_key_encrypted FROM backup_jobs WHERE id = $1 AND deletion_state = 'ACTIVE'`, jobID).Scan(&connection.BackupJobID, &connection.FormatVersion, &connection.RepositoryID, &connection.UserID, &connection.Provider, &connection.URL, &connection.Username, &connection.PasswordEncrypted, &connection.RefreshTokenEncrypted, &connection.TokenExpiresAt, &connection.MegaSessionIDEncrypted, &connection.MegaMasterKeyEncrypted)
	if err != nil {
		return nil, err
	}
	return connection, nil
}

func updateBackupRepositoryMegaSessionContext(ctx context.Context, database *sql.DB, backupJobID, sessionIDEncrypted, masterKeyEncrypted string) error {
	_, err := database.ExecContext(ctx, `UPDATE backup_jobs SET target_mega_session_id_encrypted = $2, target_mega_master_key_encrypted = $3 WHERE id = $1 AND deletion_state = 'ACTIVE'`, backupJobID, nullableBackupString(sessionIDEncrypted), nullableBackupString(masterKeyEncrypted))
	return err
}

type BackupMaintenance struct {
	ID                    string         `json:"id"`
	BackupJobID           string         `json:"backup_job_id"`
	UserID                string         `json:"-"`
	LockID                int64          `json:"-"`
	Kind                  string         `json:"kind"`
	State                 string         `json:"state"`
	ByteBudget            sql.NullInt64  `json:"byte_budget,omitempty"`
	VerifyMode            sql.NullString `json:"verify_mode,omitempty"`
	ProcessedBytes        int64          `json:"processed_bytes"`
	TotalPacks            int            `json:"total_packs"`
	CheckedPacks          int            `json:"checked_packs"`
	MissingPacks          int            `json:"missing_packs"`
	DamagedPacks          int            `json:"damaged_packs"`
	CoordinatorGeneration int            `json:"-"`
	CoordinatorLeaseUntil sql.NullTime   `json:"-"`
	WorkerHash            sql.NullString `json:"-"`
	ErrorCode             sql.NullString `json:"error_code,omitempty"`
	StartedAt             sql.NullTime   `json:"started_at,omitempty"`
	FinishedAt            sql.NullTime   `json:"finished_at,omitempty"`
	CreatedAt             time.Time      `json:"created_at"`
}

// Lease is the claim this worker holds on the task.
func (m BackupMaintenance) Lease() Lease {
	return Lease{ID: m.ID, Epoch: int64(m.CoordinatorGeneration)}
}

func (m BackupMaintenance) MarshalJSON() ([]byte, error) {
	type alias BackupMaintenance
	var budget *int64
	if m.ByteBudget.Valid {
		value := m.ByteBudget.Int64
		budget = &value
	}
	var mode, errorCode *string
	if m.VerifyMode.Valid {
		value := m.VerifyMode.String
		mode = &value
	}
	if m.ErrorCode.Valid {
		value := m.ErrorCode.String
		errorCode = &value
	}
	return json.Marshal(&struct {
		*alias
		ByteBudget *int64  `json:"byte_budget,omitempty"`
		VerifyMode *string `json:"verify_mode,omitempty"`
		ErrorCode  *string `json:"error_code,omitempty"`
		StartedAt  *string `json:"started_at,omitempty"`
		FinishedAt *string `json:"finished_at,omitempty"`
	}{alias: (*alias)(&m), ByteBudget: budget, VerifyMode: mode, ErrorCode: errorCode, StartedAt: nullTimeISO(m.StartedAt), FinishedAt: nullTimeISO(m.FinishedAt)})
}

const (
	BackupVerifyMetadata = "METADATA"
	BackupVerifyBudgeted = "BUDGETED"
	BackupVerifyFull     = "FULL"
)

func createBackupVerifyContext(ctx context.Context, database *sql.DB, backupJobID, userID, mode string, byteBudget *int64) (string, error) {
	if mode != BackupVerifyMetadata && mode != BackupVerifyBudgeted && mode != BackupVerifyFull {
		return "", errors.New("invalid backup verify mode")
	}
	if (mode == BackupVerifyBudgeted && (byteBudget == nil || *byteBudget < 64<<20 || *byteBudget > 1<<40)) || (mode != BackupVerifyBudgeted && byteBudget != nil) {
		return "", errors.New("invalid backup verify byte budget")
	}
	var id string
	err := database.QueryRowContext(ctx, `
		INSERT INTO backup_maintenance (backup_job_id, kind, verify_mode, byte_budget)
		SELECT id, 'VERIFY', $3, $4 FROM backup_jobs
		WHERE id = $1 AND user_id = $2 AND deletion_state = 'ACTIVE'
		RETURNING id`, backupJobID, userID, mode, byteBudget).Scan(&id)
	return id, err
}

func listBackupVerifiesForOwnerContext(ctx context.Context, database *sql.DB, backupJobID, userID string) ([]BackupMaintenance, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT m.id, m.backup_job_id, m.kind, m.state, m.byte_budget, m.verify_mode, m.processed_bytes,
			m.total_packs, m.checked_packs, m.missing_packs, m.damaged_packs, m.error_code,
			m.started_at, m.finished_at, m.created_at
		FROM backup_maintenance m JOIN backup_jobs j ON j.id = m.backup_job_id
		WHERE m.backup_job_id = $1 AND j.user_id = $2 AND m.kind = 'VERIFY'
		ORDER BY m.created_at DESC`, backupJobID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	checks := make([]BackupMaintenance, 0)
	for rows.Next() {
		var check BackupMaintenance
		if err := rows.Scan(&check.ID, &check.BackupJobID, &check.Kind, &check.State, &check.ByteBudget, &check.VerifyMode, &check.ProcessedBytes, &check.TotalPacks, &check.CheckedPacks, &check.MissingPacks, &check.DamagedPacks, &check.ErrorCode, &check.StartedAt, &check.FinishedAt, &check.CreatedAt); err != nil {
			return nil, err
		}
		checks = append(checks, check)
	}
	return checks, rows.Err()
}

func getBackupVerifyForOwnerContext(ctx context.Context, database *sql.DB, maintenanceID, userID string) (*BackupMaintenance, error) {
	check := &BackupMaintenance{}
	err := database.QueryRowContext(ctx, `
		SELECT m.id, m.backup_job_id, m.kind, m.state, m.byte_budget, m.verify_mode, m.processed_bytes,
			m.total_packs, m.checked_packs, m.missing_packs, m.damaged_packs, m.error_code,
			m.started_at, m.finished_at, m.created_at
		FROM backup_maintenance m JOIN backup_jobs j ON j.id = m.backup_job_id
		WHERE m.id = $1 AND j.user_id = $2 AND m.kind = 'VERIFY'`, maintenanceID, userID).Scan(
		&check.ID, &check.BackupJobID, &check.Kind, &check.State, &check.ByteBudget, &check.VerifyMode,
		&check.ProcessedBytes, &check.TotalPacks, &check.CheckedPacks, &check.MissingPacks, &check.DamagedPacks,
		&check.ErrorCode, &check.StartedAt, &check.FinishedAt, &check.CreatedAt)
	if err != nil {
		return nil, err
	}
	return check, nil
}

type BackupLiveBlock struct {
	ID   string
	Hash []byte
	Size int
	// PackBlockID identifies an encrypted block inside its pack, which holds no
	// content hash. It is nil for v1.
	PackBlockID []byte
}

type BackupVerifyTarget struct {
	ID         string
	PackID     sql.NullString
	RemotePath string
	SHA256     []byte
	SizeBytes  int64
	ClaimEpoch int64
}

// Lease is the claim this worker holds on the target.
func (t BackupVerifyTarget) Lease() Lease { return Lease{ID: t.ID, Epoch: t.ClaimEpoch} }

func nullableBackupString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// snapshotBackupVerifyTargetsContext starts or resumes a check: it copies the
// packs to cover, and frees the targets an earlier owner was still working on,
// raising their epoch to fence it off. It fails if the caller no longer holds the
// check, whose packs it would pin again.
//
// Copying can take minutes on a large catalog. The check is locked only
// afterwards, because the claim is renewed on the same row in the meantime.
func snapshotBackupVerifyTargetsContext(ctx context.Context, database *sql.DB, lease Lease, backupJobID string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO backup_verify_targets (backup_maintenance_id, backup_pack_id, pack_remote_path, pack_sha256, pack_size_bytes)
		SELECT $1, p.id, p.remote_rel_path, p.sha256, p.size_bytes
		FROM backup_packs p
		WHERE p.backup_job_id = $2 AND p.state = 'READY' AND EXISTS (
			SELECT 1 FROM backup_blocks b JOIN backup_snapshot_item_blocks sib ON sib.backup_block_id = b.id JOIN backup_snapshot_items i ON i.id = sib.backup_snapshot_item_id JOIN backup_snapshots s ON s.id = i.backup_snapshot_id
			WHERE b.backup_pack_id = p.id AND s.state IN ('READY','PARTIAL')
		)
		ON CONFLICT (backup_maintenance_id, pack_remote_path) DO NOTHING`, lease.ID, backupJobID)
	if err != nil {
		return err
	}
	// NO KEY, because two owners that both copied hold a key share lock on the
	// check through their new targets and would deadlock otherwise.
	var held bool
	err = tx.QueryRowContext(ctx, `SELECT TRUE FROM backup_maintenance WHERE id = $1 AND state IN ('RUNNING', 'CANCELLING') AND coordinator_generation = $2 FOR NO KEY UPDATE`, lease.ID, lease.Epoch).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("repository check is no longer claimed")
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE backup_verify_targets SET state = 'PENDING', claim_epoch = claim_epoch + 1, worker_hash = NULL, claim_deadline = NULL WHERE backup_maintenance_id = $1 AND state = 'RUNNING'`, lease.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE backup_maintenance SET total_packs = (SELECT COUNT(*) FROM backup_verify_targets WHERE backup_maintenance_id = $1) WHERE id = $1 AND state = 'RUNNING'`, lease.ID); err != nil {
		return err
	}
	return tx.Commit()
}

// claimNextBackupVerifyTargetContext grants one bounded pack check. The
// persisted target state, epoch, and deadline allow another worker to resume
// after a crash without losing the live-pack pin or replaying a finished pack.
func claimNextBackupVerifyTargetContext(ctx context.Context, database *sql.DB, maintenanceID, workerID string) (*BackupVerifyTarget, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE backup_verify_targets SET state = 'PENDING', worker_hash = NULL, claim_deadline = NULL WHERE backup_maintenance_id = $1 AND state = 'RUNNING' AND claim_deadline < CURRENT_TIMESTAMP`, maintenanceID); err != nil {
		return nil, err
	}
	target := &BackupVerifyTarget{}
	err = tx.QueryRowContext(ctx, `
		SELECT t.id, t.backup_pack_id, t.pack_remote_path, t.pack_sha256, t.pack_size_bytes, t.claim_epoch
		FROM backup_verify_targets t LEFT JOIN backup_packs p ON p.id = t.backup_pack_id
		WHERE t.backup_maintenance_id = $1 AND t.state = 'PENDING'
		ORDER BY p.last_checked_at NULLS FIRST, t.id FOR UPDATE OF t SKIP LOCKED LIMIT 1`, maintenanceID).Scan(&target.ID, &target.PackID, &target.RemotePath, &target.SHA256, &target.SizeBytes, &target.ClaimEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	err = tx.QueryRowContext(ctx, `UPDATE backup_verify_targets SET state = 'RUNNING', claim_epoch = claim_epoch + 1, claim_deadline = CURRENT_TIMESTAMP + INTERVAL '10 minutes', worker_hash = $2 WHERE id = $1 AND state = 'PENDING' RETURNING claim_epoch`, target.ID, nullableBackupString(workerID)).Scan(&target.ClaimEpoch)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return target, nil
}

func releaseBackupVerifyTargetClaimContext(ctx context.Context, database *sql.DB, lease Lease) error {
	if err := lease.validate(); err != nil {
		return err
	}
	_, err := database.ExecContext(ctx, `UPDATE backup_verify_targets SET state = 'PENDING', worker_hash = NULL, claim_deadline = NULL WHERE id = $1 AND state = 'RUNNING' AND claim_epoch = $2`, lease.ID, lease.Epoch)
	return err
}

func completeBackupVerifyTargetContext(ctx context.Context, database *sql.DB, lease Lease, exists bool, expectedSize, actualSize int64) (string, error) {
	if err := lease.validate(); err != nil {
		return "", err
	}
	state := "COMPLETED"
	if !exists || actualSize < 0 {
		state = "MISSING"
	} else if actualSize != expectedSize {
		state = "DAMAGED"
	}
	_, err := database.ExecContext(ctx, `UPDATE backup_verify_targets SET state = $2, error_code = CASE WHEN $2 = 'COMPLETED' THEN NULL ELSE 'BACKUP_PACK_DAMAGED' END, worker_hash = NULL, claim_deadline = NULL, cursor = jsonb_build_object('completed', true) WHERE id = $1 AND state IN ('PENDING','RUNNING') AND claim_epoch = $3`, lease.ID, state, lease.Epoch)
	return state, err
}

// completeBackupVerifyContext ends a check with its counters and releases its
// packs. It reports false, and changes nothing, while a target is unfinished or
// if the caller no longer holds the claim. Only a cancelled check ends early.
func completeBackupVerifyContext(ctx context.Context, database *sql.DB, lease Lease) (bool, error) {
	if err := lease.validate(); err != nil {
		return false, err
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE backup_maintenance m SET state = CASE WHEN state = 'CANCELLING' THEN 'CANCELLED' ELSE 'COMPLETED' END, finished_at = CURRENT_TIMESTAMP, claim_deadline = NULL, checked_packs = (SELECT COUNT(*) FROM backup_verify_targets t WHERE t.backup_maintenance_id = m.id AND t.state = 'COMPLETED'), missing_packs = (SELECT COUNT(*) FROM backup_verify_targets t WHERE t.backup_maintenance_id = m.id AND t.state = 'MISSING'), damaged_packs = (SELECT COUNT(*) FROM backup_verify_targets t WHERE t.backup_maintenance_id = m.id AND t.state = 'DAMAGED') WHERE id = $1 AND state IN ('RUNNING', 'CANCELLING') AND coordinator_generation = $2
		AND (state = 'CANCELLING' OR NOT EXISTS (SELECT 1 FROM backup_verify_targets t WHERE t.backup_maintenance_id = m.id AND t.state IN ('PENDING', 'RUNNING')))`, lease.ID, lease.Epoch)
	if err != nil {
		return false, err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE backup_verify_targets SET backup_pack_id = NULL WHERE backup_maintenance_id = $1`, lease.ID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func markBackupVerifyTargetDamagedContext(ctx context.Context, database *sql.DB, lease Lease) error {
	if err := lease.validate(); err != nil {
		return err
	}
	_, err := database.ExecContext(ctx, `UPDATE backup_verify_targets SET state = 'DAMAGED', error_code = 'BACKUP_PACK_DAMAGED', worker_hash = NULL, claim_deadline = NULL, cursor = jsonb_build_object('completed', true) WHERE id = $1 AND state IN ('PENDING','RUNNING') AND claim_epoch = $2`, lease.ID, lease.Epoch)
	return err
}

// addBackupVerifyProcessedBytesContext does nothing if the caller no longer
// holds the claim.
func addBackupVerifyProcessedBytesContext(ctx context.Context, database *sql.DB, lease Lease, bytes int64) error {
	if err := lease.validate(); err != nil {
		return err
	}
	_, err := database.ExecContext(ctx, `UPDATE backup_maintenance SET processed_bytes = processed_bytes + $2 WHERE id = $1 AND state = 'RUNNING' AND coordinator_generation = $3`, lease.ID, bytes, lease.Epoch)
	return err
}

func markBackupVerifyTargetReadContext(ctx context.Context, database *sql.DB, lease Lease, bytes int64) error {
	if err := lease.validate(); err != nil {
		return err
	}
	_, err := database.ExecContext(ctx, `UPDATE backup_verify_targets SET bytes_read = $2 WHERE id = $1 AND state IN ('PENDING','RUNNING') AND claim_epoch = $3`, lease.ID, bytes, lease.Epoch)
	return err
}

// advanceBackupVerifyCursorContext records progress and renews the claim. It does
// nothing if the caller no longer holds it.
func advanceBackupVerifyCursorContext(ctx context.Context, database *sql.DB, lease Lease, targetID string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	_, err := database.ExecContext(ctx, `UPDATE backup_maintenance SET cursor = jsonb_build_object('last_completed_target_id', $2::text), claim_deadline = CURRENT_TIMESTAMP + INTERVAL '10 minutes', coordinator_lease_until = CURRENT_TIMESTAMP + INTERVAL '2 minutes' WHERE id = $1 AND state = 'RUNNING' AND coordinator_generation = $3`, lease.ID, targetID, lease.Epoch)
	return err
}

type BackupClaimOutcome string

const (
	BackupClaimed        BackupClaimOutcome = "claimed"
	BackupClaimOverlap   BackupClaimOutcome = "overlap"
	BackupClaimDuplicate BackupClaimOutcome = "duplicate_occurrence"
	BackupClaimBlocked   BackupClaimOutcome = "administratively_blocked"
)

type BackupPassClaim struct {
	Outcome BackupClaimOutcome
	Run     *BackupRun
}

// recoverStaleBackupRunsContext fails abandoned active passes so a crashed
// worker cannot permanently block later manual or scheduled runs. Active
// workers renew their heartbeat while executing; recovery only affects a pass
// that has been silent for ten minutes and still owns the job generation.
func recoverStaleBackupRunsContext(ctx context.Context, database *sql.DB) (int, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin stale backup recovery: %w", err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `UPDATE backup_runs r SET state = 'FAILED', error_code = 'BACKUP_RUN_RECOVERED', finished_at = CURRENT_TIMESTAMP
		WHERE r.state IN ('SCANNING', 'RUNNING', 'VERIFYING') AND r.updated_at < CURRENT_TIMESTAMP - INTERVAL '10 minutes'
		AND EXISTS (SELECT 1 FROM backup_jobs j WHERE j.id = r.backup_job_id AND j.run_generation = r.generation AND j.status IN ('SCANNING', 'RUNNING', 'VERIFYING'))
		RETURNING r.id, r.backup_job_id, r.generation`)
	if err != nil {
		return 0, fmt.Errorf("recover stale backup runs: %w", err)
	}
	defer rows.Close()
	type recoveredRun struct {
		id, jobID  string
		generation int
	}
	var recovered []recoveredRun
	for rows.Next() {
		var run recoveredRun
		if err := rows.Scan(&run.id, &run.jobID, &run.generation); err != nil {
			return 0, fmt.Errorf("scan stale backup run: %w", err)
		}
		recovered = append(recovered, run)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate stale backup runs: %w", err)
	}
	for _, run := range recovered {
		if _, err := tx.ExecContext(ctx, `UPDATE backup_jobs SET status = 'FAILED', error_code = 'BACKUP_RUN_RECOVERED', last_run_status = 'FAILED', last_run_at = CURRENT_TIMESTAMP WHERE id = $1 AND run_generation = $2 AND status IN ('SCANNING', 'RUNNING', 'VERIFYING')`, run.jobID, run.generation); err != nil {
			return 0, fmt.Errorf("fail recovered backup job: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM backup_snapshots WHERE backup_job_id = $1 AND backup_run_id = $2 AND state = 'PUBLISHING'`, run.jobID, run.id); err != nil {
			return 0, fmt.Errorf("discard recovered backup snapshot: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit stale backup recovery: %w", err)
	}
	return len(recovered), nil
}

// touchBackupRunContext renews an active run's liveness heartbeat. The job and
// generation predicates prevent an obsolete worker from masking a newer pass. It
// reports false when the run has ended, for example because it was cancelled.
func touchBackupRunContext(ctx context.Context, database *sql.DB, jobID string, generation int, runID string) (bool, error) {
	result, err := database.ExecContext(ctx, `UPDATE backup_runs r SET updated_at = CURRENT_TIMESTAMP WHERE r.id = $1 AND r.backup_job_id = $2 AND r.generation = $3 AND r.state IN ('SCANNING', 'RUNNING', 'VERIFYING') AND EXISTS (SELECT 1 FROM backup_jobs j WHERE j.id = r.backup_job_id AND j.run_generation = r.generation AND j.status IN ('SCANNING', 'RUNNING', 'VERIFYING'))`, runID, jobID, generation)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// backupProfilesSameOAuthAccountContext uses the provider-recorded account ID
// rather than empty OAuth usernames when deciding whether a source is also the
// repository account. Deleted profiles deliberately return false; persisted
// URL/username fallback remains available to callers for legacy jobs.
func backupProfilesSameOAuthAccountContext(ctx context.Context, database *sql.DB, sourceProfileID, targetProfileID sql.NullString) (bool, error) {
	if !sourceProfileID.Valid || !targetProfileID.Valid {
		return false, nil
	}
	var same bool
	err := database.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM connection_profiles source JOIN connection_profiles target ON target.id = $2
		WHERE source.id = $1 AND LOWER(source.provider) = LOWER(target.provider)
			AND source.oauth_user <> '' AND LOWER(source.oauth_user) = LOWER(target.oauth_user)
	)`, sourceProfileID.String, targetProfileID.String).Scan(&same)
	return same, err
}

// BackupScheduleInfo is the minimal scheduler-facing view of a backup job. It
// deliberately excludes credentials and repository paths.
type BackupScheduleInfo struct {
	Status         string
	CronExpression string
	Timezone       string
}

// getBackupScheduleInfoContext loads only scheduling state for a backup job.
func getBackupScheduleInfoContext(ctx context.Context, database *sql.DB, jobID string) (BackupScheduleInfo, error) {
	var info BackupScheduleInfo
	err := database.QueryRowContext(ctx, `SELECT status, cron_expression, timezone FROM backup_jobs WHERE id = $1`, jobID).Scan(&info.Status, &info.CronExpression, &info.Timezone)
	return info, err
}

// claimNextQueuedBackupRunContext claims one queued run without waiting for
// another worker. Claiming also advances the run to SCANNING, so a released row
// lock cannot be picked up by a second worker.
func claimNextQueuedBackupRunContext(ctx context.Context, database *sql.DB) (*BackupJob, *BackupRun, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin queued backup claim: %w", err)
	}
	defer tx.Rollback()

	job := &BackupJob{}
	run := &BackupRun{}
	err = tx.QueryRowContext(ctx, `
		SELECT `+backupJobColumns+`,
			r.id, r.backup_job_id, r.generation, r.trigger, r.scheduled_local_key, r.state, r.total_files, r.total_bytes, r.processed_files,
			r.processed_bytes, r.deduplicated_bytes, r.failed_files, r.error_code, r.resume_after, r.started_at, r.finished_at, r.created_at, r.updated_at
		FROM backup_runs r
		JOIN backup_jobs j ON j.id = r.backup_job_id
		WHERE r.state = 'QUEUED' AND j.status = 'QUEUED' AND j.run_generation = r.generation AND j.deletion_state = 'ACTIVE'
		ORDER BY r.created_at
		FOR UPDATE OF r SKIP LOCKED
		LIMIT 1`).Scan(append(backupJobFields(job),
		&run.ID, &run.BackupJobID, &run.Generation, &run.Trigger, &run.ScheduledLocalKey, &run.State, &run.TotalFiles, &run.TotalBytes, &run.ProcessedFiles,
		&run.ProcessedBytes, &run.DeduplicatedBytes, &run.FailedFiles, &run.ErrorCode, &run.ResumeAfter, &run.StartedAt, &run.FinishedAt, &run.CreatedAt, &run.UpdatedAt,
	)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("select queued backup run: %w", err)
	}
	// format_checked promises that this worker handles the format of the job. The
	// database refuses to give encrypted jobs to workers that do not set it.
	if _, err := tx.ExecContext(ctx, `UPDATE backup_runs SET state = 'SCANNING', format_checked = TRUE, resume_after = NULL, started_at = COALESCE(started_at, CURRENT_TIMESTAMP) WHERE id = $1 AND state = 'QUEUED'`, run.ID); err != nil {
		return nil, nil, fmt.Errorf("mark backup run scanning: %w", err)
	}
	result, err := tx.ExecContext(ctx, `UPDATE backup_jobs SET status = 'SCANNING', resume_after = NULL WHERE id = $1 AND run_generation = $2 AND status = 'QUEUED'`, job.ID, run.Generation)
	if err != nil {
		return nil, nil, fmt.Errorf("mark backup job scanning: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return nil, nil, fmt.Errorf("read backup job claim result: %w", err)
	}
	if updated != 1 {
		return nil, nil, fmt.Errorf("backup job changed while claiming queued run")
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit queued backup claim: %w", err)
	}
	job.Status, run.State = "SCANNING", "SCANNING"
	return job, run, nil
}

func createBackupSnapshotDraftContext(ctx context.Context, database *sql.DB, jobID, runID string, selectedRoots StringArray) (string, error) {
	var id string
	err := database.QueryRowContext(ctx, `
		INSERT INTO backup_snapshots (backup_job_id, backup_run_id, selected_roots)
		VALUES ($1, $2, $3)
		ON CONFLICT (backup_job_id, backup_run_id) DO UPDATE
		SET updated_at = CURRENT_TIMESTAMP
		WHERE backup_snapshots.state = 'PUBLISHING'
		RETURNING id
	`, jobID, runID, selectedRoots).Scan(&id)
	return id, err
}

// backupRunActiveContext is a durable cancellation fence: pausing a job changes
// either state, so a worker must not publish or write further catalog entries.
func backupRunActiveContext(ctx context.Context, database *sql.DB, jobID string, generation int, runID string) (bool, error) {
	var active bool
	err := database.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM backup_runs r JOIN backup_jobs j ON j.id = r.backup_job_id
		WHERE r.id = $1 AND r.backup_job_id = $2 AND r.generation = $3
		AND r.state IN ('SCANNING', 'RUNNING', 'VERIFYING')
		AND j.run_generation = r.generation AND j.status = r.state
	)`, runID, jobID, generation).Scan(&active)
	return active, err
}

func discardBackupSnapshotDraftContext(ctx context.Context, database *sql.DB, snapshotID, jobID, runID string) error {
	_, err := database.ExecContext(ctx, `DELETE FROM backup_snapshots WHERE id = $1 AND backup_job_id = $2 AND backup_run_id = $3 AND state = 'PUBLISHING'`, snapshotID, jobID, runID)
	return err
}

func findBackupBlockContext(ctx context.Context, database *sql.DB, jobID string, hash []byte) (string, bool, error) {
	var id string
	err := database.QueryRowContext(ctx, `
		SELECT b.id FROM backup_blocks b
		JOIN backup_packs p ON p.id = b.backup_pack_id AND p.backup_job_id = b.backup_job_id
		WHERE b.backup_job_id = $1 AND b.sha256 = $2 AND p.state = 'READY'`, jobID, hash).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}

// RecordBackupPackAndBlockContext records content only after its immutable
// remote object was confirmed at the exact encoded size.
type BackupPackBlock struct {
	Hash          []byte
	PlaintextSize int
	PayloadOffset int64
	PayloadLength int
	// PackBlockID and DataKeyID are set together, and only for encrypted blocks.
	PackBlockID []byte
	DataKeyID   string
}

// createBackupDataKeyContext stores a run's wrapped data key. It is fenced like
// other run writes, so a superseded worker cannot add keys.
func createBackupDataKeyContext(ctx context.Context, database *sql.DB, jobID string, generation int, runID, dataKeyID string, wrappedKey []byte) error {
	result, err := database.ExecContext(ctx, `
		INSERT INTO backup_data_keys (id, backup_job_id, backup_run_id, wrapped_key)
		SELECT $4, r.backup_job_id, r.id, $5
		FROM backup_runs r JOIN backup_jobs j ON j.id = r.backup_job_id
		WHERE r.id = $1 AND r.backup_job_id = $2 AND r.generation = $3 AND r.state = 'RUNNING'
			AND j.run_generation = r.generation AND j.status = r.state`, runID, jobID, generation, dataKeyID, wrappedKey)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("backup run is no longer active")
	}
	return nil
}

// lockBackupCatalogTx makes a change of block locators wait for restore planning,
// which holds this lock while it reads locators and pins packs. A plan either has
// its pins committed before the change, or it reads the new locators afterwards.
func lockBackupCatalogTx(ctx context.Context, tx *sql.Tx, jobID string) error {
	var locked bool
	return tx.QueryRowContext(ctx, `SELECT TRUE FROM backup_jobs WHERE id = $1 FOR UPDATE`, jobID).Scan(&locked)
}

// recordBackupPackTx catalogs a pack that was just uploaded and validated. The
// path follows from the contents, so an unencrypted pack can return where an
// earlier one was deleted or damaged. The upload has replaced that object, and
// the new pack takes over its row.
func recordBackupPackTx(ctx context.Context, tx *sql.Tx, jobID, remotePath string, packHash []byte, packSize int64, generation int) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, `
		INSERT INTO backup_packs (backup_job_id, remote_rel_path, sha256, size_bytes, state, generation) VALUES ($1, $2, $3, $4, 'READY', $5)
		ON CONFLICT (backup_job_id, remote_rel_path) DO UPDATE
			SET sha256 = EXCLUDED.sha256, size_bytes = EXCLUDED.size_bytes, state = 'READY', generation = EXCLUDED.generation,
				last_checked_at = NULL, created_at = CURRENT_TIMESTAMP
		RETURNING id`, jobID, remotePath, packHash, packSize, generation).Scan(&id)
	return id, err
}

// recordBackupPackAndBlocksContext records a fully validated immutable pack and
// every block it contains. Payload offsets are offsets in the remote pack, not
// assumptions about a one-entry pack.
//
// The catalog may still hold a block whose own pack is damaged or deleted. Its
// row then moves to the new pack, with the identity and data key it has there.
// Damaged snapshots that reference the block stay damaged: they are a record of
// what a check found, and nothing has checked their other blocks since. A data
// key that loses its last block this way is deleted by the next maintenance.
func recordBackupPackAndBlocksContext(ctx context.Context, database *sql.DB, jobID, remotePath string, packHash []byte, packSize int64, blocks []BackupPackBlock) (map[string]string, error) {
	if len(blocks) == 0 {
		return nil, errors.New("backup pack must contain blocks")
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := lockBackupCatalogTx(ctx, tx, jobID); err != nil {
		return nil, err
	}
	packID, err := recordBackupPackTx(ctx, tx, jobID, remotePath, packHash, packSize, 0)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]string, len(blocks))
	for _, block := range blocks {
		var blockID string
		err = tx.QueryRowContext(ctx, `
			INSERT INTO backup_blocks (backup_job_id, sha256, plaintext_size, backup_pack_id, payload_offset, payload_length, pack_block_id, data_key_id) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			ON CONFLICT (backup_job_id, sha256) DO UPDATE
				SET plaintext_size = EXCLUDED.plaintext_size, backup_pack_id = EXCLUDED.backup_pack_id, payload_offset = EXCLUDED.payload_offset,
					payload_length = EXCLUDED.payload_length, pack_block_id = EXCLUDED.pack_block_id, data_key_id = EXCLUDED.data_key_id
			RETURNING id`, jobID, block.Hash, block.PlaintextSize, packID, block.PayloadOffset, block.PayloadLength, block.PackBlockID, nullableBackupString(block.DataKeyID)).Scan(&blockID)
		if err != nil {
			return nil, err
		}
		ids[string(block.Hash)] = blockID
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

type BatchSnapshotItem struct {
	RelativePath string
	IsDir        bool
	SizeBytes    int64
	Mtime        time.Time
	Metadata     json.RawMessage
	FileSHA256   []byte
	State        string
	ErrorCode    string
	BlockIDs     []string
}

func nullableBackupJSON(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return []byte(raw)
}

func batchCreateBackupSnapshotItemsAndBlocksContext(ctx context.Context, database *sql.DB, snapshotID string, items []BatchSnapshotItem) error {
	if len(items) == 0 {
		return nil
	}

	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmtItem, err := tx.PrepareContext(ctx, `
		INSERT INTO backup_snapshot_items (
			backup_snapshot_id, relative_path, is_dir, size_bytes, mtime, metadata, file_sha256, state, error_code
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NULLIF($9, ''))
		ON CONFLICT (backup_snapshot_id, relative_path) DO UPDATE SET
			is_dir = EXCLUDED.is_dir, size_bytes = EXCLUDED.size_bytes, mtime = EXCLUDED.mtime, metadata = EXCLUDED.metadata,
			file_sha256 = EXCLUDED.file_sha256, state = EXCLUDED.state, error_code = EXCLUDED.error_code, updated_at = CURRENT_TIMESTAMP
		RETURNING id, xmax <> 0
	`)
	if err != nil {
		return err
	}
	defer stmtItem.Close()

	stmtBlock, err := tx.PrepareContext(ctx, `
		INSERT INTO backup_snapshot_item_blocks (
			backup_snapshot_item_id, ordinal, backup_block_id
		) VALUES ($1, $2, $3)
	`)
	if err != nil {
		return err
	}
	defer stmtBlock.Close()

	for _, item := range items {
		var itemID string
		var replaced bool
		var mtimeVal sql.NullTime
		if !item.Mtime.IsZero() {
			mtimeVal = sql.NullTime{Time: item.Mtime, Valid: true}
		}
		err := stmtItem.QueryRowContext(
			ctx,
			snapshotID,
			item.RelativePath,
			item.IsDir,
			item.SizeBytes,
			mtimeVal,
			nullableBackupJSON(item.Metadata),
			item.FileSHA256,
			item.State,
			item.ErrorCode,
		).Scan(&itemID, &replaced)
		if err != nil {
			return err
		}
		if replaced {
			// The draft holds the item from before a pause. It comes again only if
			// its content had to be stored again, so its old blocks are obsolete.
			if _, err := tx.ExecContext(ctx, `DELETE FROM backup_snapshot_item_blocks WHERE backup_snapshot_item_id = $1`, itemID); err != nil {
				return err
			}
		}
		for ordinal, blockID := range item.BlockIDs {
			if _, err := stmtBlock.ExecContext(ctx, itemID, ordinal, blockID); err != nil {
				return err
			}
		}
	}

	return tx.Commit()
}

func getLatestValidBackupSnapshotIDContext(ctx context.Context, database *sql.DB, jobID string) (string, error) {
	var id string
	err := database.QueryRowContext(ctx, `
		SELECT id
		FROM backup_snapshots
		WHERE backup_job_id = $1 AND state IN ('READY', 'PARTIAL') AND integrity_state = 'VALID'
		ORDER BY created_at DESC
		LIMIT 1
	`, jobID).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return id, nil
}

type BackupSnapshotCatalogItem struct {
	RelativePath string
	SizeBytes    int64
	Mtime        time.Time
	Metadata     json.RawMessage
	FileSHA256   [sha256.Size]byte
	BlockIDs     []string
}

// getBackupSnapshotFileCatalogContext loads the full catalog of reusable file items and block
// references for a given snapshot into memory in a single query.
//
// Performance note: For personal and SMB workloads (thousands to hundreds of thousands of files),
// this full in-memory map enables fast O(1) deduplication checks during incremental backup passes.
// For extremely large snapshots with millions of files, this constitutes a significant memory
// allocation and could be adapted in the future to stream/chunk rows or utilize DB-side set joins.
func getBackupSnapshotFileCatalogContext(ctx context.Context, database *sql.DB, snapshotID string) (map[string]BackupSnapshotCatalogItem, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT i.relative_path, i.size_bytes, i.mtime, i.metadata, i.file_sha256,
			COALESCE(ib.ordinal, -1), COALESCE(ib.backup_block_id::text, ''), COALESCE(p.state, '')
		FROM backup_snapshot_items i
		LEFT JOIN backup_snapshot_item_blocks ib ON ib.backup_snapshot_item_id = i.id
		LEFT JOIN backup_blocks b ON b.id = ib.backup_block_id
		LEFT JOIN backup_packs p ON p.id = b.backup_pack_id
		WHERE i.backup_snapshot_id = $1 AND i.is_dir = FALSE AND i.state = 'AVAILABLE'
		ORDER BY i.relative_path, ib.ordinal ASC
	`, snapshotID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type catalogAcc struct {
		sizeBytes   int64
		mtime       sql.NullTime
		metadata    json.RawMessage
		fileSHA256  [sha256.Size]byte
		hasSHA      bool
		blockIDs    []string
		expectedOrd int
		invalid     bool
	}

	accs := make(map[string]*catalogAcc)
	for rows.Next() {
		var (
			relPath   string
			size      int64
			mtime     sql.NullTime
			metadata  []byte
			fileSHA   []byte
			ordinal   int
			blockID   string
			packState string
		)
		if err := rows.Scan(&relPath, &size, &mtime, &metadata, &fileSHA, &ordinal, &blockID, &packState); err != nil {
			return nil, err
		}
		acc, ok := accs[relPath]
		if !ok {
			acc = &catalogAcc{
				sizeBytes:   size,
				mtime:       mtime,
				metadata:    append(json.RawMessage(nil), metadata...),
				blockIDs:    make([]string, 0),
				expectedOrd: 0,
				invalid:     false,
			}
			if len(fileSHA) == sha256.Size {
				copy(acc.fileSHA256[:], fileSHA)
				acc.hasSHA = true
			} else {
				acc.invalid = true
			}
			accs[relPath] = acc
		}
		if size == 0 {
			if ordinal != -1 && blockID != "" {
				acc.invalid = true
			}
			continue
		}
		if ordinal != acc.expectedOrd || blockID == "" || packState != "READY" {
			acc.invalid = true
			continue
		}
		acc.blockIDs = append(acc.blockIDs, blockID)
		acc.expectedOrd++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	result := make(map[string]BackupSnapshotCatalogItem, len(accs))
	for relPath, acc := range accs {
		if acc.invalid || !acc.hasSHA {
			continue
		}
		if len(acc.metadata) == 0 && (!acc.mtime.Valid || acc.mtime.Time.IsZero()) {
			continue
		}
		if acc.sizeBytes > 0 && len(acc.blockIDs) == 0 {
			continue
		}
		var mtimeVal time.Time
		if acc.mtime.Valid {
			mtimeVal = acc.mtime.Time
		}
		result[relPath] = BackupSnapshotCatalogItem{
			RelativePath: relPath,
			SizeBytes:    acc.sizeBytes,
			Mtime:        mtimeVal,
			Metadata:     acc.metadata,
			FileSHA256:   acc.fileSHA256,
			BlockIDs:     acc.blockIDs,
		}
	}
	return result, nil
}

// publishBackupSnapshotAndFinalizeContext makes the visible snapshot and run
// completion one transaction; a failed or cancelled run never exposes READY.
func publishBackupSnapshotAndFinalizeContext(ctx context.Context, database *sql.DB, jobID string, generation int, runID, snapshotID, snapshotState, runState string, totalFiles, totalDirs int, totalBytes int64, processedFiles int, processedBytes, deduplicatedBytes int64, unstableFiles, failedFiles int) (bool, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE backup_snapshots SET state = $1, total_files = $2, total_dirs = $3, total_bytes = $4, omitted_unstable_count = $5, omitted_error_count = $6, integrity_state = 'VALID' WHERE id = $7 AND backup_job_id = $8 AND backup_run_id = $9 AND state = 'PUBLISHING'`, snapshotState, totalFiles, totalDirs, totalBytes, unstableFiles, failedFiles, snapshotID, jobID, runID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	result, err = tx.ExecContext(ctx, `UPDATE backup_runs SET state = $1, total_files = $2, total_bytes = $3, processed_files = $4, processed_bytes = $5, deduplicated_bytes = $6, failed_files = $7, resume_after = NULL, finished_at = CURRENT_TIMESTAMP WHERE id = $8 AND backup_job_id = $9 AND generation = $10 AND state = 'VERIFYING'`, runState, totalFiles, totalBytes, processedFiles, processedBytes, deduplicatedBytes, failedFiles, runID, jobID, generation)
	if err != nil {
		return false, err
	}
	n, err = result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	result, err = tx.ExecContext(ctx, `UPDATE backup_jobs SET status = 'IDLE', last_run_at = CURRENT_TIMESTAMP, last_run_status = $1, total_files = $2, total_bytes = $3, processed_files = $4, processed_bytes = $5, deduplicated_bytes = $6, failed_files = $7, error_code = NULL, resume_after = NULL WHERE id = $8 AND run_generation = $9 AND status = 'VERIFYING'`, runState, totalFiles, totalBytes, processedFiles, processedBytes, deduplicatedBytes, failedFiles, jobID, generation)
	if err != nil {
		return false, err
	}
	n, err = result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO backup_maintenance (backup_job_id, kind) VALUES ($1, 'RETENTION')`, jobID); err != nil {
		return false, err
	}
	if err := createBackupNotificationEventTx(tx, runID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// listVisibleBackupSnapshotsContext returns only publish-complete snapshots.
// Draft and retention states are not observable through the user catalog.
func listVisibleBackupSnapshotsContext(ctx context.Context, database *sql.DB, jobID string) ([]BackupSnapshot, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT id, state, created_at, total_files, total_dirs, total_bytes,
			omitted_unstable_count, omitted_error_count, integrity_state
		FROM backup_snapshots
		WHERE backup_job_id = $1 AND state IN ('READY', 'PARTIAL', 'DAMAGED')
		ORDER BY created_at DESC`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var snapshots []BackupSnapshot
	for rows.Next() {
		var snapshot BackupSnapshot
		if err := rows.Scan(&snapshot.ID, &snapshot.State, &snapshot.CreatedAt, &snapshot.TotalFiles, &snapshot.TotalDirs, &snapshot.TotalBytes,
			&snapshot.OmittedUnstableCount, &snapshot.OmittedErrorCount, &snapshot.IntegrityState); err != nil {
			return nil, err
		}
		snapshots = append(snapshots, snapshot)
	}
	return snapshots, rows.Err()
}

// listBackupSnapshotChildrenContext lists exactly one tree level. The snapshot
// is bound to its job so a valid snapshot UUID cannot cross an ownership fence.
func listBackupSnapshotChildrenContext(ctx context.Context, database *sql.DB, jobID, snapshotID, directory string) ([]BackupSnapshotItem, error) {
	if directory != "" {
		if _, err := NormalizeBackupSnapshotPath(directory); err != nil {
			return nil, err
		}
	}
	prefix := ""
	if directory != "" {
		prefix = directory + "/"
	}
	likePrefix := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(prefix) + "%"
	rows, err := database.QueryContext(ctx, `
		SELECT i.relative_path, i.is_dir, i.size_bytes, i.mtime, i.metadata, i.state, i.error_code, `+snapshotFolderLabelsSQL+` ? $4
		FROM backup_snapshot_items i
		JOIN backup_snapshots s ON s.id = i.backup_snapshot_id
		WHERE s.id = $1 AND s.backup_job_id = $2 AND s.state IN ('READY', 'PARTIAL', 'DAMAGED')
			AND (i.relative_path LIKE $3 ESCAPE '\' OR `+snapshotFolderLabelsSQL+` ? $4)
		ORDER BY i.is_dir DESC, i.relative_path`, snapshotID, jobID, likePrefix, directory)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	children := make([]BackupSnapshotItem, 0)
	for rows.Next() {
		var item BackupSnapshotItem
		var rawMeta []byte
		var labelled bool
		if err := rows.Scan(&item.RelativePath, &item.IsDir, &item.SizeBytes, &item.Mtime, &rawMeta, &item.State, &item.ErrorCode, &labelled); err != nil {
			return nil, err
		}
		remainder := strings.TrimPrefix(item.RelativePath, prefix)
		if labelled {
			// The message is stored in another folder of the same mailbox.
			remainder = path.Base(item.RelativePath)
		}
		if remainder == "" || strings.Contains(remainder, "/") {
			continue
		}
		item.Name = remainder
		if len(rawMeta) > 0 {
			item.Metadata = json.RawMessage(rawMeta)
		}
		children = append(children, item)
	}
	return children, rows.Err()
}

// listBackupSnapshotMailFoldersContext returns the distinct mail folder paths
// in a restorable snapshot covered by selectedPaths (including parent folders
// of directly selected messages).
func listBackupSnapshotMailFoldersContext(ctx context.Context, database *sql.DB, jobID, snapshotID string, selectedPaths []string) ([]string, error) {
	if len(selectedPaths) == 0 {
		selectedPaths = []string{""}
	}
	encoded, err := json.Marshal(selectedPaths)
	if err != nil {
		return nil, err
	}
	rows, err := database.QueryContext(ctx, `
		SELECT DISTINCT folder_path FROM (
			SELECT i.relative_path AS folder_path
			FROM backup_snapshot_items i
			JOIN backup_snapshots s ON s.id = i.backup_snapshot_id
			WHERE s.id = $1 AND s.backup_job_id = $2
				AND s.state IN ('READY', 'PARTIAL') AND s.integrity_state <> 'DAMAGED'
				AND i.is_dir
				AND EXISTS (
					SELECT 1 FROM jsonb_array_elements_text($3::jsonb) AS selected(path)
					WHERE selected.path = '' OR i.relative_path = selected.path OR starts_with(i.relative_path, selected.path || '/')
				)
			UNION
			SELECT regexp_replace(i.relative_path, '/[^/]+$', '') AS folder_path
			FROM backup_snapshot_items i
			JOIN backup_snapshots s ON s.id = i.backup_snapshot_id
			WHERE s.id = $1 AND s.backup_job_id = $2
				AND s.state IN ('READY', 'PARTIAL') AND s.integrity_state <> 'DAMAGED'
				AND NOT i.is_dir
				AND position('/' in i.relative_path) > 0
				AND EXISTS (
					SELECT 1 FROM jsonb_array_elements_text($3::jsonb) AS selected(path)
					WHERE selected.path = '' OR i.relative_path = selected.path OR starts_with(i.relative_path, selected.path || '/')
				)
			UNION
			-- A message that was selected itself returns to all of its folders.
			SELECT folder.path AS folder_path
			FROM backup_snapshot_items i
			JOIN backup_snapshots s ON s.id = i.backup_snapshot_id
			CROSS JOIN LATERAL jsonb_object_keys(`+snapshotFolderLabelsSQL+`) AS folder(path)
			WHERE s.id = $1 AND s.backup_job_id = $2
				AND s.state IN ('READY', 'PARTIAL') AND s.integrity_state <> 'DAMAGED'
				AND NOT i.is_dir
				AND i.relative_path IN (SELECT jsonb_array_elements_text($3::jsonb))
		) folders
		ORDER BY folder_path`, snapshotID, jobID, string(encoded))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	folders := make([]string, 0)
	for rows.Next() {
		var folder string
		if err := rows.Scan(&folder); err != nil {
			return nil, err
		}
		if folder != "" {
			folders = append(folders, folder)
		}
	}
	return folders, rows.Err()
}

const (
	DefaultSnapshotSearchLimit = 50
	MaxSnapshotSearchLimit     = 200
)

// BackupSnapshotSearchFilter constrains a paginated search over mail messages
// in a single backup snapshot. All fields are optional and combine with AND.
type BackupSnapshotSearchFilter struct {
	Subject string
	Sender  string
	From    *time.Time
	To      *time.Time
	Limit   int
	Offset  int
}

// BackupSnapshotSearchPage is one page of snapshot search results.
type BackupSnapshotSearchPage struct {
	Items   []BackupSnapshotItem `json:"items"`
	Limit   int                  `json:"limit"`
	Offset  int                  `json:"offset"`
	HasMore bool                 `json:"has_more"`
}

var sqlLikeReplacer = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func normalizeBackupSnapshotSearchFilter(f BackupSnapshotSearchFilter) BackupSnapshotSearchFilter {
	out := BackupSnapshotSearchFilter{
		From:   f.From,
		To:     f.To,
		Limit:  f.Limit,
		Offset: f.Offset,
	}
	if s := strings.TrimSpace(f.Subject); s != "" {
		out.Subject = "%" + sqlLikeReplacer.Replace(strings.ToLower(s)) + "%"
	}
	if s := strings.TrimSpace(f.Sender); s != "" {
		out.Sender = "%" + sqlLikeReplacer.Replace(strings.ToLower(s)) + "%"
	}
	if out.Limit <= 0 {
		out.Limit = DefaultSnapshotSearchLimit
	} else if out.Limit > MaxSnapshotSearchLimit {
		out.Limit = MaxSnapshotSearchLimit
	}
	if out.Offset < 0 {
		out.Offset = 0
	}
	return out
}

// searchBackupSnapshotItemsContext searches non-directory items in a visible
// snapshot owned by jobID by subject, sender, and date range using
// parameterized SQL and limit+1 pagination.
func searchBackupSnapshotItemsContext(ctx context.Context, database *sql.DB, jobID, snapshotID string, filter BackupSnapshotSearchFilter) (BackupSnapshotSearchPage, error) {
	norm := normalizeBackupSnapshotSearchFilter(filter)
	rows, err := database.QueryContext(ctx, `
		SELECT i.relative_path, i.is_dir, i.size_bytes, i.mtime, i.metadata, i.state, i.error_code
		FROM backup_snapshot_items i
		JOIN backup_snapshots s ON s.id = i.backup_snapshot_id
		WHERE s.id = $1 AND s.backup_job_id = $2 AND s.state IN ('READY', 'PARTIAL', 'DAMAGED')
			AND NOT i.is_dir
			AND ($3 = '' OR lower(COALESCE(i.metadata->>'subject', '')) LIKE $3 ESCAPE '\')
			AND ($4 = '' OR lower(COALESCE(i.metadata->>'sender', '')) LIKE $4 ESCAPE '\')
			AND ($5::timestamptz IS NULL OR i.mtime >= $5)
			AND ($6::timestamptz IS NULL OR i.mtime < $6)
		ORDER BY i.mtime DESC NULLS LAST, i.relative_path ASC
		LIMIT $7 OFFSET $8`,
		snapshotID, jobID, norm.Subject, norm.Sender, norm.From, norm.To, norm.Limit+1, norm.Offset)
	if err != nil {
		return BackupSnapshotSearchPage{}, err
	}
	defer rows.Close()

	items := make([]BackupSnapshotItem, 0, DefaultSnapshotSearchLimit)
	for rows.Next() {
		var item BackupSnapshotItem
		var rawMeta []byte
		if err := rows.Scan(&item.RelativePath, &item.IsDir, &item.SizeBytes, &item.Mtime, &rawMeta, &item.State, &item.ErrorCode); err != nil {
			return BackupSnapshotSearchPage{}, err
		}
		if idx := strings.LastIndex(item.RelativePath, "/"); idx >= 0 {
			item.Name = item.RelativePath[idx+1:]
		} else {
			item.Name = item.RelativePath
		}
		if len(rawMeta) > 0 {
			item.Metadata = json.RawMessage(rawMeta)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return BackupSnapshotSearchPage{}, err
	}
	hasMore := false
	if len(items) > norm.Limit {
		hasMore = true
		items = items[:norm.Limit]
	}
	return BackupSnapshotSearchPage{
		Items:   items,
		Limit:   norm.Limit,
		Offset:  norm.Offset,
		HasMore: hasMore,
	}, nil
}

// listBackupSnapshotPacksContext returns every immutable object referenced by a
// draft snapshot. It is used only by the worker verification fence.
func listBackupSnapshotPacksContext(ctx context.Context, database *sql.DB, jobID, snapshotID string) ([]BackupPack, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT DISTINCT p.id, p.remote_rel_path, p.sha256, p.size_bytes, p.state, p.last_checked_at
		FROM backup_packs p
		JOIN backup_blocks b ON b.backup_pack_id = p.id AND b.backup_job_id = p.backup_job_id
		JOIN backup_snapshot_item_blocks ib ON ib.backup_block_id = b.id
		JOIN backup_snapshot_items i ON i.id = ib.backup_snapshot_item_id
		JOIN backup_snapshots s ON s.id = i.backup_snapshot_id
		WHERE s.id = $1 AND s.backup_job_id = $2 AND s.state = 'PUBLISHING'
		ORDER BY p.id`, snapshotID, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var packs []BackupPack
	for rows.Next() {
		var pack BackupPack
		if err := rows.Scan(&pack.ID, &pack.RemotePath, &pack.SHA256, &pack.SizeBytes, &pack.State, &pack.LastCheckedAt); err != nil {
			return nil, err
		}
		packs = append(packs, pack)
	}
	return packs, rows.Err()
}

func markBackupPacksCheckedContext(ctx context.Context, database *sql.DB, jobID string, packIDs []string) error {
	if len(packIDs) == 0 {
		return nil
	}
	idsJSON, err := json.Marshal(packIDs)
	if err != nil {
		return err
	}
	_, err = database.ExecContext(ctx, `
		UPDATE backup_packs
		SET last_checked_at = CURRENT_TIMESTAMP
		WHERE backup_job_id = $1 AND state = 'READY'
		  AND id IN (SELECT id::uuid FROM jsonb_array_elements_text($2::jsonb) AS elem(id))`,
		jobID, string(idsJSON))
	return err
}

// markBackupPackDamagedContext propagates a verified missing or corrupt pack to
// only the snapshots that reference it. A draft is kept as diagnosis evidence.
func markBackupPackDamagedContext(ctx context.Context, database *sql.DB, jobID, packID string) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var userID string
	if err := tx.QueryRowContext(ctx, `SELECT user_id FROM backup_jobs WHERE id = $1 FOR UPDATE`, jobID).Scan(&userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE backup_packs SET state = 'DAMAGED' WHERE id = $1 AND backup_job_id = $2`, packID, jobID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE backup_snapshots s SET state = 'DAMAGED', integrity_state = 'DAMAGED'
		WHERE s.backup_job_id = $1 AND s.state IN ('PUBLISHING', 'READY', 'PARTIAL')
			AND EXISTS (
				SELECT 1 FROM backup_snapshot_items i
				JOIN backup_snapshot_item_blocks ib ON ib.backup_snapshot_item_id = i.id
				JOIN backup_blocks b ON b.id = ib.backup_block_id
				WHERE i.backup_snapshot_id = s.id AND b.backup_pack_id = $2
			)`, jobID, packID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	writeAuditLog(database, AuditEntry{UserID: sql.NullString{String: userID, Valid: true}, Action: AuditRepositoryDamageDetected, Target: packID})
	return nil
}

// requestBackupRepositoryDeletionContext blocks all future runs, disables the
// schedule and makes remote cleanup durable before any catalog row is removed.
func requestBackupRepositoryDeletionContext(ctx context.Context, database *sql.DB, jobID, userID string) (bool, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE backup_jobs SET status = 'DELETING', deletion_state = 'DELETING' WHERE id = $1 AND user_id = $2 AND deletion_state = 'ACTIVE'`, jobID, userID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE schedules SET is_active = FALSE WHERE task_type = 'backup' AND task_id = $1`, jobID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE backup_runs SET state = 'CANCELLED', finished_at = CURRENT_TIMESTAMP WHERE backup_job_id = $1 AND state IN ('QUEUED', 'SCANNING', 'RUNNING', 'VERIFYING')`, jobID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE backup_snapshots SET state = 'EXPIRED', expires_at = COALESCE(expires_at, CURRENT_TIMESTAMP) WHERE backup_job_id = $1 AND state IN ('PUBLISHING', 'READY', 'PARTIAL')`, jobID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO backup_maintenance (backup_job_id, kind, byte_budget) VALUES ($1, 'DELETE_REPOSITORY', 1000)`, jobID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// recoverAbandonedBackupMaintenanceContext releases tasks whose worker stopped
// renewing its claim. That is a takeover signal, not a terminal error: every
// kind resumes from the catalog, and a check also from its targets and cursor.
// The next owner waits for the repository lock, and the raised generation fences
// off the previous one. A check that was being cancelled just ends, because it
// would protect its packs from deletion forever.
func recoverAbandonedBackupMaintenanceContext(ctx context.Context, tx *sql.Tx) error {
	const abandoned = `(coordinator_lease_until < CURRENT_TIMESTAMP OR (coordinator_lease_until IS NULL AND claim_deadline < CURRENT_TIMESTAMP))`
	if _, err := tx.ExecContext(ctx, `
		UPDATE backup_maintenance SET state = 'PENDING', claim_deadline = NULL, coordinator_lease_until = NULL, worker_hash = NULL,
			error_code = CASE WHEN kind = 'VERIFY' THEN 'REPOSITORY_CHECK_RECOVERED' ELSE 'BACKUP_MAINTENANCE_RECOVERED' END
		WHERE state = 'RUNNING' AND `+abandoned); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		WITH cancelled AS (
			UPDATE backup_maintenance SET state = 'CANCELLED', finished_at = CURRENT_TIMESTAMP, claim_deadline = NULL, coordinator_lease_until = NULL, worker_hash = NULL
			WHERE state = 'CANCELLING' AND `+abandoned+` RETURNING id
		)
		UPDATE backup_verify_targets SET backup_pack_id = NULL WHERE backup_maintenance_id IN (SELECT id FROM cancelled)`)
	return err
}

// enqueueInterruptedRepositoryDeletionsContext queues the deletion of a
// repository again if its task was cancelled, which happens when the user is
// deactivated. The job cannot leave DELETING in any other way.
func enqueueInterruptedRepositoryDeletionsContext(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO backup_maintenance (backup_job_id, kind, byte_budget)
		SELECT j.id, 'DELETE_REPOSITORY', 1000 FROM backup_jobs j JOIN users u ON u.id = j.user_id
		WHERE u.active AND j.deletion_state = 'DELETING' AND NOT EXISTS (
			SELECT 1 FROM backup_maintenance queued
			WHERE queued.backup_job_id = j.id AND queued.kind = 'DELETE_REPOSITORY' AND queued.state IN ('PENDING', 'RUNNING', 'RETRY_WAIT')
		)`)
	return err
}

// renewBackupMaintenanceContext extends a claim. It reports false when the
// caller no longer holds it: another worker took over, or the task has ended.
func renewBackupMaintenanceContext(ctx context.Context, database *sql.DB, lease Lease) (bool, error) {
	if err := lease.validate(); err != nil {
		return false, err
	}
	result, err := database.ExecContext(ctx, `
		UPDATE backup_maintenance SET claim_deadline = CURRENT_TIMESTAMP + INTERVAL '10 minutes', coordinator_lease_until = CURRENT_TIMESTAMP + INTERVAL '2 minutes'
		WHERE id = $1 AND state IN ('RUNNING', 'CANCELLING') AND coordinator_generation = $2`, lease.ID, lease.Epoch)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func claimNextBackupMaintenanceForWorkerContext(ctx context.Context, database *sql.DB, workerID string) (*BackupMaintenance, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := recoverAbandonedBackupMaintenanceContext(ctx, tx); err != nil {
		return nil, err
	}
	if err := enqueueInterruptedRepositoryDeletionsContext(ctx, tx); err != nil {
		return nil, err
	}
	if err := enqueueOverdueBackupPackReclamationContext(ctx, tx); err != nil {
		return nil, err
	}
	maintenance := &BackupMaintenance{}
	err = tx.QueryRowContext(ctx, `
		SELECT m.id, m.backup_job_id, j.user_id, j.lock_id, m.kind, m.state, m.byte_budget, m.verify_mode, m.processed_bytes, m.coordinator_generation, m.coordinator_lease_until, m.worker_hash
		FROM backup_maintenance m JOIN backup_jobs j ON j.id = m.backup_job_id
		WHERE m.state IN ('PENDING', 'RETRY_WAIT') AND (m.next_retry_at IS NULL OR m.next_retry_at <= CURRENT_TIMESTAMP)
		ORDER BY m.created_at FOR UPDATE OF m SKIP LOCKED LIMIT 1`).Scan(&maintenance.ID, &maintenance.BackupJobID, &maintenance.UserID, &maintenance.LockID, &maintenance.Kind, &maintenance.State, &maintenance.ByteBudget, &maintenance.VerifyMode, &maintenance.ProcessedBytes, &maintenance.CoordinatorGeneration, &maintenance.CoordinatorLeaseUntil, &maintenance.WorkerHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE backup_maintenance SET state = 'RUNNING', attempts = attempts + 1, started_at = COALESCE(started_at, CURRENT_TIMESTAMP), claim_deadline = CURRENT_TIMESTAMP + INTERVAL '10 minutes', coordinator_generation = coordinator_generation + 1, coordinator_lease_until = CURRENT_TIMESTAMP + INTERVAL '2 minutes', worker_hash = $2 WHERE id = $1`, maintenance.ID, nullableBackupString(workerID)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	maintenance.State = "RUNNING"
	maintenance.CoordinatorGeneration++
	maintenance.WorkerHash = sql.NullString{String: workerID, Valid: workerID != ""}
	return maintenance, nil
}

// completeBackupMaintenanceContext ends a task. It does nothing if the caller no
// longer holds the claim, or if the task is gone with its deleted job.
func completeBackupMaintenanceContext(ctx context.Context, database *sql.DB, lease Lease) error {
	if err := lease.validate(); err != nil {
		return err
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var userID, kind, previousState string
	if err := tx.QueryRowContext(ctx, `SELECT j.user_id, m.kind, m.state FROM backup_maintenance m JOIN backup_jobs j ON j.id = m.backup_job_id WHERE m.id = $1 FOR UPDATE`, lease.ID).Scan(&userID, &kind, &previousState); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE backup_maintenance SET state = CASE WHEN state = 'CANCELLING' THEN 'CANCELLED' ELSE 'COMPLETED' END, finished_at = CURRENT_TIMESTAMP, claim_deadline = NULL, error_code = CASE WHEN state = 'CANCELLING' THEN 'BACKUP_VERIFY_CANCELLED' ELSE NULL END WHERE id = $1 AND state IN ('RUNNING', 'CANCELLING') AND coordinator_generation = $2`, lease.ID, lease.Epoch)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count == 0 {
		// VERIFY finalizes its own counters and pins before this generic
		// maintenance completion hook runs.
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE backup_verify_targets SET backup_pack_id = NULL WHERE backup_maintenance_id = $1`, lease.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if kind == "VERIFY" {
		action := AuditRepositoryCheckCompleted
		if previousState == "CANCELLING" {
			action = AuditRepositoryCheckCancelled
		}
		writeAuditLog(database, AuditEntry{UserID: sql.NullString{String: userID, Valid: true}, Action: action, Target: lease.ID})
	}
	return nil
}

// cancelBackupVerifyForOwnerContext is owner-scoped and idempotently requests
// cancellation. Work not yet claimed becomes terminal immediately; active work
// sees CANCELLING at its next durable progress boundary. A check that has ended
// lets go of its packs, as their rows could otherwise never be deleted.
func cancelBackupVerifyForOwnerContext(ctx context.Context, database *sql.DB, maintenanceID, userID string) (bool, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		UPDATE backup_maintenance m
		SET state = CASE WHEN state IN ('PENDING', 'RETRY_WAIT') THEN 'CANCELLED' ELSE 'CANCELLING' END,
			finished_at = CASE WHEN state IN ('PENDING', 'RETRY_WAIT') THEN CURRENT_TIMESTAMP ELSE finished_at END,
			claim_deadline = CASE WHEN state IN ('PENDING', 'RETRY_WAIT') THEN NULL ELSE claim_deadline END,
			error_code = 'BACKUP_VERIFY_CANCELLED'
		FROM backup_jobs j
		WHERE m.id = $1 AND m.backup_job_id = j.id AND j.user_id = $2 AND m.kind = 'VERIFY'
		AND m.state IN ('PENDING', 'RETRY_WAIT', 'RUNNING')`, maintenanceID, userID)
	if err != nil {
		return false, err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE backup_verify_targets SET backup_pack_id = NULL
		WHERE backup_maintenance_id = (SELECT id FROM backup_maintenance WHERE id = $1 AND state = 'CANCELLED')`, maintenanceID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func isBackupMaintenanceCancellingContext(ctx context.Context, database *sql.DB, maintenanceID string) (bool, error) {
	var cancelling bool
	err := database.QueryRowContext(ctx, `SELECT state = 'CANCELLING' FROM backup_maintenance WHERE id = $1`, maintenanceID).Scan(&cancelling)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return cancelling, err
}

func retryBackupMaintenanceContext(ctx context.Context, database *sql.DB, lease Lease, errorCode string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	_, err := database.ExecContext(ctx, `UPDATE backup_maintenance SET state = 'RETRY_WAIT', claim_deadline = NULL, next_retry_at = CURRENT_TIMESTAMP + INTERVAL '30 seconds', error_code = $2 WHERE id = $1 AND state = 'RUNNING' AND coordinator_generation = $3`, lease.ID, errorCode, lease.Epoch)
	return err
}

func listBackupPacksForDeletionContext(ctx context.Context, database *sql.DB, jobID string, limit int) ([]BackupPack, error) {
	rows, err := database.QueryContext(ctx, `SELECT id, remote_rel_path, sha256, size_bytes, state, last_checked_at FROM backup_packs p WHERE backup_job_id = $1 AND state <> 'DELETED' AND NOT EXISTS (SELECT 1 FROM restore_pack_pins pin WHERE pin.backup_pack_id = p.id) AND NOT EXISTS (SELECT 1 FROM backup_verify_targets t JOIN backup_maintenance m ON m.id = t.backup_maintenance_id WHERE t.backup_pack_id = p.id AND m.kind = 'VERIFY' AND m.state IN ('PENDING','RUNNING','RETRY_WAIT','CANCELLING')) AND `+backupPackNotUsedByImport+` ORDER BY created_at LIMIT $2`, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var packs []BackupPack
	for rows.Next() {
		var pack BackupPack
		if err := rows.Scan(&pack.ID, &pack.RemotePath, &pack.SHA256, &pack.SizeBytes, &pack.State, &pack.LastCheckedAt); err != nil {
			return nil, err
		}
		packs = append(packs, pack)
	}
	return packs, rows.Err()
}

// markBackupPackDeletePendingContext reserves a pack for deletion before its
// remote object goes, so that an interrupted deletion never leaves a READY pack
// without an object. It reports false if something needs the pack by now, or if
// the caller no longer holds the maintenance claim.
func markBackupPackDeletePendingContext(ctx context.Context, database *sql.DB, lease Lease, jobID, packID string) (bool, error) {
	if err := lease.validate(); err != nil {
		return false, err
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if err := lockBackupCatalogTx(ctx, tx, jobID); err != nil {
		return false, err
	}
	// Wait for restores that are being planned from an import of this repository.
	// NO KEY, because a running import holds a key share lock on its job.
	if _, err := tx.ExecContext(ctx, `
		SELECT 1 FROM backup_jobs WHERE imported AND repository_id = (SELECT repository_id FROM backup_jobs WHERE id = $1)
		ORDER BY id FOR NO KEY UPDATE`, jobID); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE backup_packs p SET state = 'DELETE_PENDING'
		WHERE p.id = $1 AND p.backup_job_id = $2 AND p.state IN ('READY', 'DELETE_PENDING')
			AND EXISTS (SELECT 1 FROM backup_maintenance WHERE id = $3 AND backup_job_id = $2 AND state = 'RUNNING' AND coordinator_generation = $4)
			AND `+backupPackUnneeded, packID, jobID, lease.ID, lease.Epoch)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	return true, tx.Commit()
}

// markBackupPackDeletedContext records that a remote pack is gone, and drops the
// blocks nothing refers to. Outside the deletion of a whole repository the pack
// must still be reserved: a pack stored again at its path is READY and stays.
func markBackupPackDeletedContext(ctx context.Context, database *sql.DB, jobID, packID string) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockBackupCatalogTx(ctx, tx, jobID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM backup_snapshot_item_blocks ib
		USING backup_snapshot_items i, backup_snapshots s, backup_blocks b
		WHERE ib.backup_snapshot_item_id = i.id AND i.backup_snapshot_id = s.id
			AND ib.backup_block_id = b.id AND b.backup_job_id = $1 AND b.backup_pack_id = $2
			AND s.state IN ('EXPIRED', 'DELETING')`, jobID, packID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM backup_blocks b WHERE b.backup_job_id = $1 AND b.backup_pack_id = $2 AND NOT EXISTS (SELECT 1 FROM backup_snapshot_item_blocks ib WHERE ib.backup_block_id = b.id)`, jobID, packID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE backup_packs SET state = 'DELETED' WHERE id = $1 AND backup_job_id = $2 AND (state = 'DELETE_PENDING' OR EXISTS (SELECT 1 FROM backup_jobs WHERE id = $2 AND status = 'DELETING')) AND NOT EXISTS (SELECT 1 FROM restore_pack_pins WHERE backup_pack_id = backup_packs.id) AND NOT EXISTS (SELECT 1 FROM backup_verify_targets t JOIN backup_maintenance m ON m.id = t.backup_maintenance_id WHERE t.backup_pack_id = backup_packs.id AND m.kind = 'VERIFY' AND m.state IN ('PENDING','RUNNING','RETRY_WAIT','CANCELLING'))`, packID, jobID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("backup pack is in use or no longer reserved for deletion")
	}
	return tx.Commit()
}

// deleteUnusedBackupDataKeysContext removes the wrapped data keys of a job that
// neither a block nor an unfinished restore references. Restored blocks have no
// foreign key to their data key, so they are checked here. The caller holds the
// repository lock; a run that is still active keeps its key even if it lost
// that lock before recording a first block.
func deleteUnusedBackupDataKeysContext(ctx context.Context, database *sql.DB, jobID string) error {
	_, err := database.ExecContext(ctx, `
		DELETE FROM backup_data_keys k
		WHERE k.backup_job_id = $1
			AND NOT EXISTS (SELECT 1 FROM backup_blocks b WHERE b.backup_job_id = k.backup_job_id AND b.data_key_id = k.id)
			AND NOT EXISTS (SELECT 1 FROM backup_runs r WHERE r.id = k.backup_run_id AND r.state IN ('QUEUED','SCANNING','RUNNING','VERIFYING','WAITING_RATE_LIMIT'))
			AND NOT EXISTS (
				SELECT 1 FROM restore_item_blocks rb
				JOIN restore_items i ON i.id = rb.restore_item_id
				JOIN restore_runs r ON r.id = i.restore_run_id
				WHERE rb.data_key_id = k.id AND r.status IN ('QUEUED','PLANNING','RUNNING','VERIFYING','WAITING_RATE_LIMIT','CANCELLING')
			)`, jobID)
	return err
}

func enqueueBackupMaintenanceContext(ctx context.Context, database *sql.DB, jobID, kind string) error {
	_, err := database.ExecContext(ctx, `INSERT INTO backup_maintenance (backup_job_id, kind, byte_budget) VALUES ($1, $2, CASE WHEN $2 = 'COMPACTION' THEN 536870912 ELSE NULL END)`, jobID, kind)
	return err
}

// expireBackupSnapshotsContext retains the newest N visible snapshots. It does
// not delete data itself; old objects remain readable to the compactor until
// their last live reference has been determined transactionally.
func expireBackupSnapshotsContext(ctx context.Context, database *sql.DB, jobID string, keep int) error {
	_, err := database.ExecContext(ctx, `
		UPDATE backup_snapshots SET state = 'EXPIRED', expires_at = CURRENT_TIMESTAMP
		WHERE id IN (
			SELECT id FROM (
				SELECT id, row_number() OVER (ORDER BY created_at DESC) AS position
				FROM backup_snapshots WHERE backup_job_id = $1 AND state IN ('READY', 'PARTIAL')
			) retained WHERE position > $2
		)`, jobID, keep)
	return err
}

// backupPackNotUsedByImport holds for a pack p unless an active restore or
// active check of an import on this instance reads the same object. An import has
// rows of its own for the packs of a repository. Removing an import leaves the
// objects alone, so its own packs are never held back by another import.
const backupPackNotUsedByImport = `
			NOT EXISTS (
				SELECT 1 FROM backup_jobs own
				JOIN backup_jobs other ON other.repository_id = own.repository_id AND other.imported
				JOIN backup_packs used ON used.backup_job_id = other.id AND used.sha256 = p.sha256
				WHERE own.id = p.backup_job_id AND NOT own.imported AND (
					EXISTS (SELECT 1 FROM restore_pack_pins pin WHERE pin.backup_pack_id = used.id)
					OR EXISTS (
						SELECT 1 FROM backup_verify_targets t
						JOIN backup_maintenance m ON m.id = t.backup_maintenance_id
						WHERE t.backup_pack_id = used.id AND m.kind = 'VERIFY'
						AND m.state IN ('PENDING','RUNNING','RETRY_WAIT','CANCELLING')
					)
				)
			)`

// backupSnapshotKeepsBlocks holds for a snapshot s whose blocks must stay: it is
// visible, or it is the draft of an unfinished run. A run that waits for a
// provider limit releases the repository lock and continues its draft later.
const backupSnapshotKeepsBlocks = `(s.state IN ('READY', 'PARTIAL') OR (s.state = 'PUBLISHING' AND EXISTS (
				SELECT 1 FROM backup_runs r WHERE r.id = s.backup_run_id
				AND r.state IN ('QUEUED','SCANNING','RUNNING','VERIFYING','WAITING_RATE_LIMIT')
			)))`

// backupPackUnneeded holds for a pack p that no active restore, active check,
// visible snapshot or unfinished run needs.
const backupPackUnneeded = backupPackNotUsedByImport + `
			AND NOT EXISTS (SELECT 1 FROM restore_pack_pins pin WHERE pin.backup_pack_id = p.id)
			AND NOT EXISTS (
				SELECT 1 FROM backup_verify_targets t
				JOIN backup_maintenance m ON m.id = t.backup_maintenance_id
				WHERE t.backup_pack_id = p.id AND m.kind = 'VERIFY'
				AND m.state IN ('PENDING','RUNNING','RETRY_WAIT','CANCELLING')
			)
			AND NOT EXISTS (
				SELECT 1 FROM backup_blocks b
				JOIN backup_snapshot_item_blocks ib ON ib.backup_block_id = b.id
				JOIN backup_snapshot_items i ON i.id = ib.backup_snapshot_item_id
				JOIN backup_snapshots s ON s.id = i.backup_snapshot_id
				WHERE b.backup_pack_id = p.id AND ` + backupSnapshotKeepsBlocks + `
			)`

// enqueueOverdueBackupPackReclamationContext queues RETENTION for jobs with a
// compacted pack that was still needed when it was replaced, but no longer is.
// It uses the condition by which RETENTION selects packs, so a task that ends
// leaves nothing to queue again.
//
// RETENTION also stores the catalog copy of encrypted backups. Jobs that have a
// snapshot but no copy yet, as after an upgrade, are therefore queued as well. So
// are jobs whose target may still hold a copy that accepts an old passphrase, at
// most once a day after an attempt that could not delete it.
func enqueueOverdueBackupPackReclamationContext(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO backup_maintenance (backup_job_id, kind)
		SELECT j.id, 'RETENTION' FROM backup_jobs j JOIN users u ON u.id = j.user_id
		WHERE u.active AND j.deletion_state = 'ACTIVE' AND NOT j.imported
			AND (
				EXISTS (SELECT 1 FROM backup_packs p WHERE p.backup_job_id = j.id AND p.state = 'DELETE_PENDING' AND `+backupPackUnneeded+`)
				OR (j.encryption_public_key IS NOT NULL AND j.catalog_copy_sequence = 0 AND EXISTS (SELECT 1 FROM backup_snapshots s WHERE s.backup_job_id = j.id AND `+visibleUndamagedSnapshot+`))
				OR (j.catalog_copy_outdated_at IS NOT NULL AND j.catalog_copy_sequence > 0 AND NOT EXISTS (
					SELECT 1 FROM backup_maintenance done
					WHERE done.backup_job_id = j.id AND done.kind = 'RETENTION' AND done.state = 'COMPLETED'
						AND done.finished_at > GREATEST(j.catalog_copy_outdated_at, CURRENT_TIMESTAMP - INTERVAL '1 day')
				))
			)
			AND NOT EXISTS (
				SELECT 1 FROM backup_maintenance queued
				WHERE queued.backup_job_id = j.id AND queued.kind IN ('RETENTION', 'COMPACTION')
				AND queued.state IN ('PENDING', 'RUNNING', 'RETRY_WAIT')
			)`)
	return err
}

func listBackupReclaimablePacksContext(ctx context.Context, database *sql.DB, jobID string, limit int) ([]BackupPack, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT p.id, p.remote_rel_path, p.sha256, p.size_bytes, p.state, p.last_checked_at
		FROM backup_packs p
		WHERE p.backup_job_id = $1 AND p.state IN ('READY', 'DELETE_PENDING') AND `+backupPackUnneeded+`
		ORDER BY p.created_at LIMIT $2`, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var packs []BackupPack
	for rows.Next() {
		var pack BackupPack
		if err := rows.Scan(&pack.ID, &pack.RemotePath, &pack.SHA256, &pack.SizeBytes, &pack.State, &pack.LastCheckedAt); err != nil {
			return nil, err
		}
		packs = append(packs, pack)
	}
	return packs, rows.Err()
}

func listBackupLiveBlocksContext(ctx context.Context, database *sql.DB, jobID, packID string) ([]BackupLiveBlock, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT b.id, b.sha256, b.plaintext_size, b.pack_block_id FROM backup_blocks b
		WHERE b.backup_job_id = $1 AND b.backup_pack_id = $2 AND EXISTS (
			SELECT 1 FROM backup_snapshot_item_blocks ib
			JOIN backup_snapshot_items i ON i.id = ib.backup_snapshot_item_id
			JOIN backup_snapshots s ON s.id = i.backup_snapshot_id
			WHERE ib.backup_block_id = b.id AND `+backupSnapshotKeepsBlocks+`
		)
		ORDER BY b.id`, jobID, packID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var blocks []BackupLiveBlock
	for rows.Next() {
		var block BackupLiveBlock
		if err := rows.Scan(&block.ID, &block.Hash, &block.Size, &block.PackBlockID); err != nil {
			return nil, err
		}
		blocks = append(blocks, block)
	}
	return blocks, rows.Err()
}

func findBackupCompactionCandidateContext(ctx context.Context, database *sql.DB, jobID string) (*BackupPack, error) {
	pack := &BackupPack{}
	err := database.QueryRowContext(ctx, `
		SELECT p.id, p.remote_rel_path, p.sha256, p.size_bytes, p.state, p.last_checked_at
		FROM backup_packs p WHERE p.backup_job_id = $1 AND p.state = 'READY'
			AND EXISTS (SELECT 1 FROM backup_blocks b JOIN backup_snapshot_item_blocks ib ON ib.backup_block_id = b.id JOIN backup_snapshot_items i ON i.id = ib.backup_snapshot_item_id JOIN backup_snapshots s ON s.id = i.backup_snapshot_id WHERE b.backup_pack_id = p.id AND `+backupSnapshotKeepsBlocks+`)
			AND EXISTS (SELECT 1 FROM backup_blocks b WHERE b.backup_pack_id = p.id AND NOT EXISTS (SELECT 1 FROM backup_snapshot_item_blocks ib JOIN backup_snapshot_items i ON i.id = ib.backup_snapshot_item_id JOIN backup_snapshots s ON s.id = i.backup_snapshot_id WHERE ib.backup_block_id = b.id AND `+backupSnapshotKeepsBlocks+`))
		ORDER BY p.created_at LIMIT 1`, jobID).Scan(&pack.ID, &pack.RemotePath, &pack.SHA256, &pack.SizeBytes, &pack.State, &pack.LastCheckedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return pack, nil
}

// replaceBackupPackLocatorsContext switches every live locator before the old
// pack may be deleted. The old object is deliberately left DELETE_PENDING.
func replaceBackupPackLocatorsContext(ctx context.Context, database *sql.DB, jobID, oldPackID, remotePath string, packHash []byte, packSize int64, blocks []BackupPackBlock, blockIDs []string) (string, error) {
	if len(blocks) == 0 || len(blocks) != len(blockIDs) {
		return "", errors.New("replacement backup pack blocks are invalid")
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := lockBackupCatalogTx(ctx, tx, jobID); err != nil {
		return "", err
	}
	replacementID, err := recordBackupPackTx(ctx, tx, jobID, remotePath, packHash, packSize, 1)
	if err != nil {
		return "", err
	}
	for index, block := range blocks {
		result, err := tx.ExecContext(ctx, `UPDATE backup_blocks SET backup_pack_id = $1, payload_offset = $2, payload_length = $3 WHERE id = $4 AND backup_job_id = $5 AND backup_pack_id = $6 AND sha256 = $7`, replacementID, block.PayloadOffset, block.PayloadLength, blockIDs[index], jobID, oldPackID, block.Hash)
		if err != nil {
			return "", err
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			return "", errors.New("backup block changed during compaction")
		}
	}
	// Expired snapshots are hidden permanently, so their block mappings can be
	// discarded before reclamation while retaining the snapshot's audit metadata.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM backup_snapshot_item_blocks ib
		USING backup_snapshot_items i, backup_snapshots s, backup_blocks b
		WHERE ib.backup_snapshot_item_id = i.id AND i.backup_snapshot_id = s.id
			AND ib.backup_block_id = b.id AND b.backup_job_id = $1 AND b.backup_pack_id = $2
			AND s.state IN ('EXPIRED', 'DELETING')`, jobID, oldPackID); err != nil {
		return "", err
	}
	// Dead locators must disappear before the old pack is removed. Otherwise a
	// later dedup lookup could reference a pack that no longer exists remotely.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM backup_blocks b
		WHERE b.backup_job_id = $1 AND b.backup_pack_id = $2
			AND NOT EXISTS (SELECT 1 FROM backup_snapshot_item_blocks ib WHERE ib.backup_block_id = b.id)`, jobID, oldPackID); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE backup_packs SET state = 'DELETE_PENDING' WHERE id = $1 AND backup_job_id = $2 AND state = 'READY'`, oldPackID, jobID); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return replacementID, nil
}

// hasBackupPacksContext reports whether packs of a job are not deleted yet.
func hasBackupPacksContext(ctx context.Context, database *sql.DB, jobID string) (left bool, err error) {
	err = database.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM backup_packs WHERE backup_job_id = $1 AND state <> 'DELETED')`, jobID).Scan(&left)
	return left, err
}

func deleteBackupJobAfterRepositoryCleanupContext(ctx context.Context, database *sql.DB, jobID string) (bool, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var ready bool
	err = tx.QueryRowContext(ctx, `SELECT TRUE FROM backup_jobs WHERE id = $1 AND status = 'DELETING' AND NOT EXISTS (SELECT 1 FROM backup_packs WHERE backup_job_id = $1 AND state <> 'DELETED') FOR UPDATE`, jobID).Scan(&ready)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// Damaged snapshots never expire, so their blocks are still here and would
	// block the cascade from the job to its packs and data keys.
	if _, err := tx.ExecContext(ctx, `DELETE FROM backup_snapshots WHERE backup_job_id = $1`, jobID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM backup_blocks WHERE backup_job_id = $1`, jobID); err != nil {
		return false, err
	}
	// Checks that ended before they released their packs would block it as well.
	// No active check is left here, because it keeps its packs from being DELETED.
	if _, err := tx.ExecContext(ctx, `
		UPDATE backup_verify_targets SET backup_pack_id = NULL
		WHERE backup_maintenance_id IN (SELECT id FROM backup_maintenance WHERE backup_job_id = $1)`, jobID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM backup_jobs WHERE id = $1`, jobID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// NormalizeBackupSnapshotPath accepts the catalog's slash-separated relative
// paths and rejects traversal before it reaches the SQL tree predicate.
func NormalizeBackupSnapshotPath(value string) (string, error) {
	if strings.Contains(value, `\`) || strings.HasPrefix(value, "/") {
		return "", errors.New("invalid backup snapshot path")
	}
	parts := strings.Split(value, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", errors.New("invalid backup snapshot path")
		}
	}
	return value, nil
}

const insertBackupJobQuery = `
	INSERT INTO backup_jobs (
		user_id, source_profile_id, target_profile_id, source_url, source_username, source_password_encrypted,
		source_refresh_token_encrypted, source_token_expires_at, source_mega_session_id_encrypted, source_mega_master_key_encrypted,
		target_url, target_username, target_password_encrypted, target_refresh_token_encrypted, target_token_expires_at,
		target_mega_session_id_encrypted, target_mega_master_key_encrypted, source_provider, target_provider,
		selected_paths, target_dir, repository_root, cron_expression, timezone, retention_count, threads, status, deletion_state
	) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28)
	RETURNING id, lock_id, repository_id, created_at, updated_at
`

func getBackupJobForOwnerContext(ctx context.Context, database *sql.DB, jobID, userID string) (*BackupJob, error) {
	job := &BackupJob{}
	err := scanBackupJob(database.QueryRowContext(ctx, `
		SELECT `+backupJobColumns+`
		FROM backup_jobs j WHERE id = $1 AND user_id = $2
	`, jobID, userID), job)
	if err != nil {
		return nil, err
	}
	return job, nil
}

func listBackupRunsForOwnerContext(ctx context.Context, database *sql.DB, backupJobID, userID string) ([]BackupRun, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT r.id, r.backup_job_id, r.generation, r.trigger, r.scheduled_local_key, r.state,
			r.total_files, r.total_bytes, r.processed_files, r.processed_bytes, r.deduplicated_bytes, r.failed_files,
			r.error_code, r.resume_after, r.started_at, r.finished_at, r.created_at, r.updated_at
		FROM backup_runs r
		JOIN backup_jobs j ON j.id = r.backup_job_id
		WHERE r.backup_job_id = $1 AND j.user_id = $2
		ORDER BY r.created_at DESC
	`, backupJobID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	runs := make([]BackupRun, 0)
	for rows.Next() {
		var run BackupRun
		if err := rows.Scan(
			&run.ID, &run.BackupJobID, &run.Generation, &run.Trigger, &run.ScheduledLocalKey, &run.State,
			&run.TotalFiles, &run.TotalBytes, &run.ProcessedFiles, &run.ProcessedBytes, &run.DeduplicatedBytes, &run.FailedFiles,
			&run.ErrorCode, &run.ResumeAfter, &run.StartedAt, &run.FinishedAt, &run.CreatedAt, &run.UpdatedAt,
		); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return runs, nil
}

func updateBackupJobContext(ctx context.Context, database *sql.DB, backupJobID, userID, cronExpression, timezone string, retentionCount, threads int, nextRun *time.Time) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		UPDATE backup_jobs
		SET cron_expression = $3, timezone = $4, retention_count = $5, threads = $6, updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND user_id = $2 AND deletion_state = 'ACTIVE' AND NOT imported
	`, backupJobID, userID, cronExpression, timezone, retentionCount, threads)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return sql.ErrNoRows
	}

	if nextRun != nil {
		_, err = tx.ExecContext(ctx, `
			UPDATE schedules
			SET cron_expression = $3, next_run_at = $4
			WHERE task_type = 'backup' AND task_id = $1 AND user_id = $2 AND is_active = TRUE
		`, backupJobID, userID, cronExpression, *nextRun)
		if err != nil {
			return err
		}
	}

	return tx.Commit()
}

func listBackupJobsForOwnerContext(ctx context.Context, database *sql.DB, userID string) ([]BackupJob, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT `+backupJobColumns+`
		FROM backup_jobs j WHERE user_id = $1 ORDER BY created_at DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var jobs []BackupJob
	for rows.Next() {
		var job BackupJob
		if err := scanBackupJob(rows, &job); err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return jobs, nil
}

type backupJobScanner interface {
	Scan(dest ...any) error
}

// backupJobColumns are all columns of a BackupJob, for a query on backup_jobs j.
const backupJobColumns = `j.id, j.user_id, j.lock_id, j.source_profile_id, j.target_profile_id, j.source_url, j.source_username, j.source_password_encrypted,
			j.source_refresh_token_encrypted, j.source_token_expires_at, j.source_mega_session_id_encrypted, j.source_mega_master_key_encrypted,
			j.target_url, j.target_username, j.target_password_encrypted, j.target_refresh_token_encrypted, j.target_token_expires_at,
			j.target_mega_session_id_encrypted, j.target_mega_master_key_encrypted, j.source_provider, j.target_provider, j.resource_type, j.selected_paths,
			j.target_dir, j.repository_id, j.repository_root, j.cron_expression, j.timezone, j.retention_count, j.threads, j.status, j.run_generation, j.resume_after,
			j.last_run_at, j.last_run_status, j.total_files, j.total_bytes, j.processed_files, j.processed_bytes, j.deduplicated_bytes, j.failed_files,
			j.error_code, j.deletion_state, j.created_at, j.updated_at, j.format_version, j.encryption_public_key,
			j.catalog_copy_sequence, j.catalog_copied_at, j.catalog_copy_omitted, j.imported,
			j.source_account_id, j.target_account_id`

// backupJobFields are the scan destinations for backupJobColumns.
func backupJobFields(job *BackupJob) []any {
	return []any{
		&job.ID, &job.UserID, &job.LockID, &job.SourceProfileID, &job.TargetProfileID, &job.SourceURL, &job.SourceUsername, &job.SourcePasswordEncrypted,
		&job.SourceRefreshTokenEncrypted, &job.SourceTokenExpiresAt, &job.SourceMegaSessionIDEncrypted, &job.SourceMegaMasterKeyEncrypted,
		&job.TargetURL, &job.TargetUsername, &job.TargetPasswordEncrypted, &job.TargetRefreshTokenEncrypted, &job.TargetTokenExpiresAt,
		&job.TargetMegaSessionIDEncrypted, &job.TargetMegaMasterKeyEncrypted, &job.SourceProvider, &job.TargetProvider, &job.ResourceType, &job.SelectedPaths,
		&job.TargetDir, &job.RepositoryID, &job.RepositoryRoot, &job.CronExpression, &job.Timezone, &job.RetentionCount, &job.Threads, &job.Status, &job.RunGeneration, &job.ResumeAfter,
		&job.LastRunAt, &job.LastRunStatus, &job.TotalFiles, &job.TotalBytes, &job.ProcessedFiles, &job.ProcessedBytes, &job.DeduplicatedBytes, &job.FailedFiles,
		&job.ErrorCode, &job.DeletionState, &job.CreatedAt, &job.UpdatedAt, &job.FormatVersion, &job.EncryptionPublicKey,
		&job.CatalogCopySequence, &job.CatalogCopiedAt, &job.CatalogOmittedSnapshots, &job.Imported,
		&job.SourceAccountID, &job.TargetAccountID,
	}
}

func scanBackupJob(row backupJobScanner, job *BackupJob) error {
	return row.Scan(backupJobFields(job)...)
}

func verifyBackupJobOwnershipContext(ctx context.Context, database *sql.DB, jobID, userID string) (bool, error) {
	var owned bool
	err := database.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM backup_jobs WHERE id = $1 AND user_id = $2)`, jobID, userID).Scan(&owned)
	return owned, err
}

func claimBackupJobPassContext(ctx context.Context, database *sql.DB, jobID, trigger string, scheduledLocalKey *string) (BackupPassClaim, error) {
	if trigger != "manual" && trigger != "schedule" && trigger != "catch_up" {
		return BackupPassClaim{}, fmt.Errorf("invalid backup trigger %q", trigger)
	}
	if trigger == "manual" && scheduledLocalKey != nil {
		return BackupPassClaim{}, fmt.Errorf("manual backup run cannot have a scheduled local key")
	}

	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return BackupPassClaim{}, fmt.Errorf("begin backup pass claim: %w", err)
	}
	defer tx.Rollback()

	var status string
	var generation int
	err = tx.QueryRowContext(ctx, `SELECT status, run_generation FROM backup_jobs WHERE id = $1 FOR UPDATE`, jobID).Scan(&status, &generation)
	if err != nil {
		return BackupPassClaim{}, err
	}
	if status == "QUEUED" || status == "SCANNING" || status == "RUNNING" || status == "VERIFYING" || status == "WAITING_RATE_LIMIT" {
		return BackupPassClaim{Outcome: BackupClaimOverlap}, nil
	}
	if !slices.Contains(backupActionSources[JobActionStart], status) {
		return BackupPassClaim{Outcome: BackupClaimBlocked}, nil
	}

	run := &BackupRun{}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO backup_runs (backup_job_id, generation, trigger, scheduled_local_key)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (backup_job_id, scheduled_local_key) WHERE scheduled_local_key IS NOT NULL DO NOTHING
		RETURNING id, backup_job_id, generation, trigger, scheduled_local_key, state, created_at, updated_at
	`, jobID, generation+1, trigger, scheduledLocalKey).Scan(
		&run.ID, &run.BackupJobID, &run.Generation, &run.Trigger, &run.ScheduledLocalKey, &run.State, &run.CreatedAt, &run.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return BackupPassClaim{Outcome: BackupClaimDuplicate}, nil
	}
	if err != nil {
		return BackupPassClaim{}, fmt.Errorf("insert backup run: %w", err)
	}

	result, err := tx.ExecContext(ctx, `
		UPDATE backup_jobs SET status = 'QUEUED', run_generation = $1, error_code = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE id = $2 AND run_generation = $3 AND status = ANY($4::text[])
	`, run.Generation, jobID, generation, pq.Array(backupActionSources[JobActionStart]))
	if err != nil {
		return BackupPassClaim{}, fmt.Errorf("reserve backup job: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return BackupPassClaim{}, fmt.Errorf("read backup claim result: %w", err)
	}
	if updated != 1 {
		return BackupPassClaim{}, fmt.Errorf("backup job changed while locked")
	}
	if err := tx.Commit(); err != nil {
		return BackupPassClaim{}, fmt.Errorf("commit backup pass claim: %w", err)
	}
	return BackupPassClaim{Outcome: BackupClaimed, Run: run}, nil
}

func transitionBackupRunContext(ctx context.Context, database *sql.DB, jobID string, generation int, runID, expectedState, nextState string) (bool, error) {
	if !validBackupTransition(expectedState, nextState) {
		return false, fmt.Errorf("invalid backup run transition %s to %s", expectedState, nextState)
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin backup run transition: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		UPDATE backup_runs SET state = $1, started_at = CASE WHEN $1 = 'SCANNING' THEN COALESCE(started_at, CURRENT_TIMESTAMP) ELSE started_at END, updated_at = CURRENT_TIMESTAMP
		WHERE id = $2 AND backup_job_id = $3 AND generation = $4 AND state = $5
	`, nextState, runID, jobID, generation, expectedState)
	if err != nil {
		return false, fmt.Errorf("transition backup run: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read backup run transition result: %w", err)
	}
	if updated == 0 {
		return false, nil
	}
	result, err = tx.ExecContext(ctx, `
		UPDATE backup_jobs SET status = $1, updated_at = CURRENT_TIMESTAMP
		WHERE id = $2 AND run_generation = $3 AND status = $4
	`, nextState, jobID, generation, expectedState)
	if err != nil {
		return false, fmt.Errorf("transition backup job: %w", err)
	}
	updated, err = result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read backup job transition result: %w", err)
	}
	if updated == 0 {
		return false, fmt.Errorf("backup job state no longer matches run")
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit backup run transition: %w", err)
	}
	return true, nil
}

func validBackupTransition(expectedState, nextState string) bool {
	return (expectedState == "QUEUED" && nextState == "SCANNING") ||
		(expectedState == "SCANNING" && nextState == "RUNNING") ||
		(expectedState == "RUNNING" && nextState == "VERIFYING")
}

func finalizeBackupRunContext(ctx context.Context, database *sql.DB, jobID string, generation int, runID, expectedState, terminalState string, totalFiles int, totalBytes int64, processedFiles int, processedBytes, deduplicatedBytes int64, failedFiles int, errorCode *string) (bool, error) {
	if (expectedState != "SCANNING" && expectedState != "RUNNING" && expectedState != "VERIFYING") || (terminalState != "COMPLETED" && terminalState != "PARTIAL" && terminalState != "CANCELLED") {
		return false, fmt.Errorf("invalid backup run finalization")
	}
	return completeBackupRunContext(ctx, database, jobID, generation, runID, expectedState, terminalState, "IDLE", totalFiles, totalBytes, processedFiles, processedBytes, deduplicatedBytes, failedFiles, errorCode)
}

func failBackupRunContext(ctx context.Context, database *sql.DB, jobID string, generation int, runID, expectedState string, errorCode string) (bool, error) {
	if expectedState != "QUEUED" && expectedState != "SCANNING" && expectedState != "RUNNING" && expectedState != "VERIFYING" {
		return false, fmt.Errorf("invalid backup run failure state %q", expectedState)
	}
	return completeBackupRunContext(ctx, database, jobID, generation, runID, expectedState, "FAILED", "FAILED", 0, 0, 0, 0, 0, 0, &errorCode)
}

func completeBackupRunContext(ctx context.Context, database *sql.DB, jobID string, generation int, runID, expectedState, terminalState, jobState string, totalFiles int, totalBytes int64, processedFiles int, processedBytes, deduplicatedBytes int64, failedFiles int, errorCode *string) (bool, error) {
	if totalFiles < 0 || totalBytes < 0 || processedFiles < 0 || processedBytes < 0 || deduplicatedBytes < 0 || failedFiles < 0 {
		return false, fmt.Errorf("backup run totals must not be negative")
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin backup run completion: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		UPDATE backup_runs
		SET state = $1, total_files = $2, total_bytes = $3, processed_files = $4, processed_bytes = $5,
			deduplicated_bytes = $6, failed_files = $7, error_code = $8, resume_after = NULL, finished_at = CURRENT_TIMESTAMP, updated_at = CURRENT_TIMESTAMP
		WHERE id = $9 AND backup_job_id = $10 AND generation = $11 AND state = $12
	`, terminalState, totalFiles, totalBytes, processedFiles, processedBytes, deduplicatedBytes, failedFiles, nullableString(errorCode), runID, jobID, generation, expectedState)
	if err != nil {
		return false, fmt.Errorf("complete backup run: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read backup run completion result: %w", err)
	}
	if updated == 0 {
		return false, nil
	}
	result, err = tx.ExecContext(ctx, `
		UPDATE backup_jobs
		SET status = $1, last_run_at = CURRENT_TIMESTAMP, last_run_status = $2, total_files = $3, total_bytes = $4,
			processed_files = $5, processed_bytes = $6, deduplicated_bytes = $7, failed_files = $8, error_code = $9, resume_after = NULL, updated_at = CURRENT_TIMESTAMP
		WHERE id = $10 AND run_generation = $11 AND status = $12
	`, jobState, terminalState, totalFiles, totalBytes, processedFiles, processedBytes, deduplicatedBytes, failedFiles, nullableString(errorCode), jobID, generation, expectedState)
	if err != nil {
		return false, fmt.Errorf("complete backup job: %w", err)
	}
	updated, err = result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read backup job completion result: %w", err)
	}
	if updated == 0 {
		return false, fmt.Errorf("backup job state no longer matches run")
	}
	if err := createBackupNotificationEventTx(tx, runID); err != nil {
		return false, fmt.Errorf("create backup notification event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit backup run completion: %w", err)
	}
	return true, nil
}

func nullableString(value *string) sql.NullString {
	if value == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *value, Valid: true}
}

// pauseBackupRunForRateLimitContext moves an active backup run and its job into
// WAITING_RATE_LIMIT with resume_after while keeping any PUBLISHING draft
// snapshot intact so already-stored packs and items are reused on resume.
func pauseBackupRunForRateLimitContext(ctx context.Context, database *sql.DB, jobID string, generation int, runID, expectedState string, resumeAfter time.Time, progress BackupRunProgress) (bool, error) {
	if expectedState != "SCANNING" && expectedState != "RUNNING" {
		return false, fmt.Errorf("invalid backup rate-limit pause state %q", expectedState)
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin backup rate-limit pause: %w", err)
	}
	defer tx.Rollback()

	utc := resumeAfter.UTC()
	result, err := tx.ExecContext(ctx, `
		UPDATE backup_runs
		SET state = 'WAITING_RATE_LIMIT',
		    resume_after = $1,
		    total_files = $2,
		    total_bytes = $3,
		    processed_files = $4,
		    processed_bytes = $5,
		    deduplicated_bytes = $6,
		    failed_files = $7,
		    error_code = NULL,
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = $8 AND backup_job_id = $9 AND generation = $10 AND state = $11
	`, utc, progress.TotalFiles, progress.TotalBytes, progress.ProcessedFiles, progress.ProcessedBytes, progress.DeduplicatedBytes, progress.FailedFiles, runID, jobID, generation, expectedState)
	if err != nil {
		return false, fmt.Errorf("pause backup run for rate limit: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil || updated == 0 {
		return false, err
	}

	result, err = tx.ExecContext(ctx, `
		UPDATE backup_jobs
		SET status = 'WAITING_RATE_LIMIT',
		    resume_after = $1,
		    total_files = $2,
		    total_bytes = $3,
		    processed_files = $4,
		    processed_bytes = $5,
		    deduplicated_bytes = $6,
		    failed_files = $7,
		    error_code = NULL,
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = $8 AND run_generation = $9 AND status = $10
	`, utc, progress.TotalFiles, progress.TotalBytes, progress.ProcessedFiles, progress.ProcessedBytes, progress.DeduplicatedBytes, progress.FailedFiles, jobID, generation, expectedState)
	if err != nil {
		return false, fmt.Errorf("pause backup job for rate limit: %w", err)
	}
	updated, err = result.RowsAffected()
	if err != nil || updated == 0 {
		return false, fmt.Errorf("backup job state no longer matches run")
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit backup rate-limit pause: %w", err)
	}
	return true, nil
}

// resumeDueRateLimitedBackupRunsContext moves waiting backup runs whose
// resume_after window has elapsed back to QUEUED so a worker claims them again.
func resumeDueRateLimitedBackupRunsContext(ctx context.Context, database *sql.DB, now time.Time) (int, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin backup rate-limit resume: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
		UPDATE backup_runs r
		SET state = 'QUEUED', resume_after = NULL, updated_at = CURRENT_TIMESTAMP
		FROM backup_jobs j
		WHERE j.id = r.backup_job_id
		  AND j.run_generation = r.generation
		  AND j.status = 'WAITING_RATE_LIMIT'
		  AND j.deletion_state = 'ACTIVE'
		  AND r.state = 'WAITING_RATE_LIMIT'
		  AND r.resume_after IS NOT NULL
		  AND r.resume_after <= $1
		RETURNING r.backup_job_id, r.generation
	`, now.UTC())
	if err != nil {
		return 0, fmt.Errorf("resume due rate-limited backup runs: %w", err)
	}
	defer rows.Close()

	type resumedJob struct {
		jobID      string
		generation int
	}
	var resumed []resumedJob
	for rows.Next() {
		var item resumedJob
		if err := rows.Scan(&item.jobID, &item.generation); err != nil {
			return 0, fmt.Errorf("scan resumed backup run: %w", err)
		}
		resumed = append(resumed, item)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate resumed backup runs: %w", err)
	}
	for _, item := range resumed {
		if _, err := tx.ExecContext(ctx, `
			UPDATE backup_jobs
			SET status = 'QUEUED', resume_after = NULL, updated_at = CURRENT_TIMESTAMP
			WHERE id = $1 AND run_generation = $2 AND status = 'WAITING_RATE_LIMIT'
		`, item.jobID, item.generation); err != nil {
			return 0, fmt.Errorf("requeue resumed backup job: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit backup rate-limit resume: %w", err)
	}
	return len(resumed), nil
}
