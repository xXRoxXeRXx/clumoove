package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"backend/internal/backuprepo"

	"github.com/lib/pq"
)

const restorePreviewLifetime = 30 * time.Minute

var (
	ErrRestorePreviewNotFound     = errors.New("restore preview not found")
	ErrRestorePreviewInvalidState = errors.New("restore preview invalid state")
	ErrRestorePreviewExpired      = errors.New("restore preview expired")
	ErrRestorePreviewStale        = errors.New("restore preview stale")
	ErrRestoreSnapshotUnavailable = errors.New("restore snapshot unavailable")
	ErrRestoreRetryMismatch       = errors.New("restore retry mismatch")
	ErrRestoreRetryActive         = errors.New("restore retry active")
	// ErrRestoreItemClaimLost reports that another worker has taken the item over.
	ErrRestoreItemClaimLost = errors.New("restore item claim lost")
	// ErrRestoreDataKeysMissing reports an encrypted backup whose restore run
	// has no data keys, or not all of them. It is not about damaged data.
	ErrRestoreDataKeysMissing = errors.New("restore data keys missing")
)

func normalizeRestorePath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" || trimmed == "/" || trimmed == "." {
		return ""
	}
	clean := path.Clean(trimmed)
	clean = strings.Trim(clean, "/")
	if clean == "." {
		return ""
	}
	return clean
}

// RestoreConfigFingerprintWithIdentity is the stable identity of a restore
// configuration. identity is canonical non-secret connection identity (for
// example "profile:<id>" for an owned profile or a normalized endpoint/user), so
// changing only a password, OAuth access token, or run limits never changes a
// retry's immutable configuration.
func RestoreConfigFingerprintWithIdentity(snapshotID string, selectedPaths StringArray, provider, targetRoot, identity, conflictStrategy string) ([sha256.Size]byte, error) {
	return RestoreConfigFingerprintWithMailMapping(snapshotID, selectedPaths, provider, targetRoot, identity, conflictStrategy, nil)
}

// RestoreConfigFingerprintWithMailMapping extends RestoreConfigFingerprintWithIdentity
// with an optional mail folder mapping. When mailFolderMapping is empty, it
// produces the exact same SHA-256 as RestoreConfigFingerprintWithIdentity.
func RestoreConfigFingerprintWithMailMapping(snapshotID string, selectedPaths StringArray, provider, targetRoot, identity, conflictStrategy string, mailFolderMapping StringMap) ([sha256.Size]byte, error) {
	paths := make([]string, 0, len(selectedPaths))
	for _, p := range selectedPaths {
		paths = append(paths, normalizeRestorePath(p))
	}
	sort.Strings(paths)
	var canonicalMapping map[string]string
	if len(mailFolderMapping) > 0 {
		canonicalMapping = make(map[string]string, len(mailFolderMapping))
		for src, tgt := range mailFolderMapping {
			canonicalMapping[normalizeRestorePath(src)] = normalizeRestorePath(tgt)
		}
	}
	payload := struct {
		Format            string            `json:"format"`
		Snapshot          string            `json:"snapshot"`
		Paths             []string          `json:"paths"`
		Provider          string            `json:"provider"`
		Root              string            `json:"root"`
		Identity          string            `json:"identity"`
		Conflict          string            `json:"conflict"`
		MailFolderMapping map[string]string `json:"mail_folder_mapping,omitempty"`
	}{
		Format: "restore-config-v1", Snapshot: snapshotID, Paths: paths,
		Provider:          strings.ToLower(strings.TrimSpace(provider)),
		Root:              strings.Trim(strings.TrimSpace(targetRoot), "/"),
		Identity:          strings.TrimSpace(identity),
		Conflict:          strings.ToUpper(strings.TrimSpace(conflictStrategy)),
		MailFolderMapping: canonicalMapping,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(encoded), nil
}

// RestorePreview is the durable, one-time plan for a restore. It deliberately
// stores only non-secret target profile provenance; credentials remain owned by
// the profile and are loaded by the worker immediately before use.
type RestorePreview struct {
	ID                           string          `json:"id"`
	UserID                       string          `json:"-"`
	BackupJobID                  string          `json:"backup_job_id"`
	BackupSnapshotID             string          `json:"backup_snapshot_id"`
	ResourceType                 string          `json:"-"`
	RetryRestoreJobID            sql.NullString  `json:"retry_restore_job_id,omitempty"`
	TargetProfileID              sql.NullString  `json:"target_profile_id,omitempty"`
	SelectedPaths                StringArray     `json:"selected_paths"`
	TargetProvider               string          `json:"target_provider"`
	TargetURL                    string          `json:"-"`
	TargetUsername               string          `json:"-"`
	TargetPasswordEncrypted      sql.NullString  `json:"-"`
	TargetRefreshTokenEncrypted  sql.NullString  `json:"-"`
	TargetTokenExpiresAt         sql.NullTime    `json:"-"`
	TargetMegaSessionIDEncrypted sql.NullString  `json:"-"`
	TargetMegaMasterKeyEncrypted sql.NullString  `json:"-"`
	TargetConnectionIdentity     string          `json:"-"`
	TargetRoot                   string          `json:"target_root"`
	MailFolderMapping            StringMap       `json:"mail_folder_mapping,omitempty"`
	ConflictStrategy             string          `json:"conflict_strategy"`
	Threads                      int             `json:"threads"`
	BandwidthMbps                int             `json:"bandwidth_mbps"`
	ConfigFingerprint            []byte          `json:"-"`
	Status                       string          `json:"status"`
	TotalFiles                   int             `json:"total_files"`
	TotalDirectories             int             `json:"total_directories"`
	TotalBytes                   int64           `json:"total_bytes"`
	ExistingFileConflicts        int             `json:"existing_file_conflicts"`
	MergeableDirectories         int             `json:"mergeable_directories"`
	TypeConflicts                int             `json:"type_conflicts"`
	UnavailableItems             int             `json:"unavailable_items"`
	ExpectedSkips                int             `json:"expected_skips"`
	ExpectedRenames              int             `json:"expected_renames"`
	MetadataWarnings             int             `json:"metadata_warnings"`
	ConflictExamples             json.RawMessage `json:"conflict_examples"`
	ErrorCode                    sql.NullString  `json:"error_code,omitempty"`
	CoordinatorGeneration        int             `json:"-"`
	CoordinatorLeaseUntil        sql.NullTime    `json:"-"`
	WorkerHash                   sql.NullString  `json:"-"`
	TargetCaseSensitive          bool            `json:"-"`
	ReadyAt                      sql.NullTime    `json:"ready_at,omitempty"`
	ExpiresAt                    sql.NullTime    `json:"expires_at,omitempty"`
	CreatedAt                    time.Time       `json:"created_at"`
	UpdatedAt                    time.Time       `json:"updated_at"`
}

type RestoreJob struct {
	ID                       string         `json:"id"`
	UserID                   string         `json:"-"`
	BackupJobID              sql.NullString `json:"backup_job_id,omitempty"`
	BackupSnapshotID         sql.NullString `json:"backup_snapshot_id,omitempty"`
	ResourceType             string         `json:"-"`
	TargetProfileID          sql.NullString `json:"target_profile_id,omitempty"`
	SelectedPaths            StringArray    `json:"selected_paths"`
	TargetProvider           string         `json:"target_provider"`
	TargetURL                string         `json:"-"`
	TargetUsername           string         `json:"-"`
	TargetConnectionIdentity string         `json:"-"`
	TargetRoot               string         `json:"target_root"`
	MailFolderMapping        StringMap      `json:"mail_folder_mapping,omitempty"`
	ConflictStrategy         string         `json:"conflict_strategy"`
	Threads                  int            `json:"threads"`
	BandwidthMbps            int            `json:"bandwidth_mbps"`
	ConfigFingerprint        []byte         `json:"-"`
	CreatedAt                time.Time      `json:"created_at"`
	UpdatedAt                time.Time      `json:"updated_at"`
}

type RestoreRun struct {
	ID                           string         `json:"id"`
	RestoreJobID                 string         `json:"restore_job_id"`
	Generation                   int            `json:"generation"`
	Status                       string         `json:"status"`
	Threads                      int            `json:"threads"`
	BandwidthMbps                int            `json:"bandwidth_mbps"`
	TargetPasswordEncrypted      sql.NullString `json:"-"`
	TargetRefreshTokenEncrypted  sql.NullString `json:"-"`
	TargetTokenExpiresAt         sql.NullTime   `json:"-"`
	TargetMegaSessionIDEncrypted sql.NullString `json:"-"`
	TargetMegaMasterKeyEncrypted sql.NullString `json:"-"`
	CoordinatorGeneration        int            `json:"-"`
	CoordinatorLeaseUntil        sql.NullTime   `json:"-"`
	WorkerHash                   sql.NullString `json:"-"`
	// TargetCaseSensitive means that the target was checked and can hold names that
	// differ only in case. It only matters where the server decides about that.
	TargetCaseSensitive bool           `json:"-"`
	TotalFiles          int            `json:"total_files"`
	TotalBytes          int64          `json:"total_bytes"`
	ProcessedFiles      int            `json:"processed_files"`
	ProcessedBytes      int64          `json:"processed_bytes"`
	FailedFiles         int            `json:"failed_files"`
	ErrorCode           sql.NullString `json:"error_code,omitempty"`
	ResumeAfter         sql.NullTime   `json:"-"`
	StartedAt           sql.NullTime   `json:"started_at,omitempty"`
	FinishedAt          sql.NullTime   `json:"finished_at,omitempty"`
	CreatedAt           time.Time      `json:"created_at"`
	UpdatedAt           time.Time      `json:"updated_at"`
}

// MarshalJSON serializes the restore run with resume_after formatted as an
// RFC3339 timestamp string when set.
func (r RestoreRun) MarshalJSON() ([]byte, error) {
	type alias RestoreRun
	return json.Marshal(&struct {
		*alias
		ResumeAfter *string `json:"resume_after,omitempty"`
	}{
		alias:       (*alias)(&r),
		ResumeAfter: nullTimeISO(r.ResumeAfter),
	})
}

type RestoreItem struct {
	ID                   string          `json:"id"`
	RestoreRunID         string          `json:"restore_run_id"`
	ParentItemID         sql.NullString  `json:"parent_item_id,omitempty"`
	SnapshotRelativePath string          `json:"snapshot_relative_path"`
	IsDir                bool            `json:"is_dir"`
	SizeBytes            int64           `json:"size_bytes"`
	FileSHA256           []byte          `json:"-"`
	SourceMTime          sql.NullTime    `json:"source_mtime,omitempty"`
	SourceMetadata       json.RawMessage `json:"source_metadata,omitempty"`
	TargetPath           string          `json:"target_path"`
	ResolvedTargetPath   sql.NullString  `json:"resolved_target_path,omitempty"`
	Status               string          `json:"status"`
	VerificationKind     sql.NullString  `json:"verification_kind,omitempty"`
	OutcomeCode          sql.NullString  `json:"outcome_code,omitempty"`
	Attempts             int             `json:"attempts"`
	NextRetryAt          sql.NullTime    `json:"next_retry_at,omitempty"`
	ClaimEpoch           int64           `json:"-"`
	WorkerHash           sql.NullString  `json:"-"`
	ClaimDeadline        sql.NullTime    `json:"-"`
	ErrorCode            sql.NullString  `json:"error_code,omitempty"`
}

// Lease is the claim this worker holds on the item.
func (i RestoreItem) Lease() Lease { return Lease{ID: i.ID, Epoch: i.ClaimEpoch} }

type RestoreItemBlock struct {
	Ordinal       int
	PackPath      string
	PackSHA256    []byte
	PackSizeBytes int64
	PayloadOffset int64
	PayloadLength int
	BlockSHA256   []byte
	PlaintextSize int
	// PackBlockID and DataKeyID are set together, and only for encrypted blocks.
	PackBlockID []byte
	DataKeyID   string
}

// RestorePreviewStats is intentionally aggregate-only: target trees can be
// large and only a bounded, sanitized sample is durable preview output.
type RestorePreviewStats struct {
	Files, Directories, ExistingFiles, MergeableDirectories, TypeConflicts int
	UnavailableItems, ExpectedSkips, ExpectedRenames, MetadataWarnings     int
	Bytes                                                                  int64
	ConflictExamples                                                       json.RawMessage
	// TargetCaseSensitive is stored for the run, see RestoreRun.
	TargetCaseSensitive bool
}

// RestorePreviewItem is the immutable catalog data needed for a read-only
// target preview. It deliberately exposes no pack locators or repository
// credentials to the API layer.
type RestorePreviewItem struct {
	RelativePath string
	IsDir        bool
	SizeBytes    int64
	State        string
	SourceMTime  sql.NullTime
	Metadata     json.RawMessage
}

func listRestorePreviewItemsContext(ctx context.Context, database *sql.DB, preview *RestorePreview) ([]RestorePreviewItem, error) {
	if preview == nil {
		return nil, errors.New("restore preview is required")
	}
	selected, err := json.Marshal(preview.SelectedPaths)
	if err != nil {
		return nil, err
	}
	rows, err := database.QueryContext(ctx, `
		SELECT i.relative_path, i.is_dir, i.size_bytes, i.state, i.mtime, i.metadata
		FROM backup_snapshot_items i JOIN backup_snapshots s ON s.id = i.backup_snapshot_id
		WHERE s.id = $1 AND s.backup_job_id = $2 AND s.state IN ('READY','PARTIAL') AND s.integrity_state <> 'DAMAGED'
		AND `+selectedSnapshotItemSQL("$3")+`
		ORDER BY i.is_dir DESC, length(i.relative_path), i.relative_path`, preview.BackupSnapshotID, preview.BackupJobID, string(selected))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]RestorePreviewItem, 0)
	for rows.Next() {
		var item RestorePreviewItem
		if err := rows.Scan(&item.RelativePath, &item.IsDir, &item.SizeBytes, &item.State, &item.SourceMTime, (*[]byte)(&item.Metadata)); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// claimNextRestoreItemForWorkerContext claims items in the order in which
// listRestorePreviewItemsContext lists them. Planning has already decided in that
// order which item keeps a shared target name. Only items without a reservation,
// for example in a run that an older version planned, still depend on the claims.
func claimNextRestoreItemForWorkerContext(ctx context.Context, database *sql.DB, workerID string) (*RestoreItem, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin restore item claim: %w", err)
	}
	defer tx.Rollback()
	item := &RestoreItem{}
	err = tx.QueryRowContext(ctx, `
		SELECT i.id, i.restore_run_id, i.parent_item_id, i.snapshot_relative_path, i.is_dir, i.size_bytes, i.file_sha256, i.source_mtime, i.source_metadata, i.target_path, i.resolved_target_path, i.status, i.verification_kind, i.outcome_code, i.attempts, i.next_retry_at, i.claim_epoch, i.worker_hash, i.claim_deadline, i.error_code
		FROM restore_items i
		JOIN restore_runs r ON r.id = i.restore_run_id
		JOIN restore_jobs j ON j.id = r.restore_job_id
		WHERE i.status = 'PENDING' AND (i.next_retry_at IS NULL OR i.next_retry_at <= CURRENT_TIMESTAMP) AND r.status = 'RUNNING'
		AND (SELECT COUNT(*) FROM restore_items active WHERE active.restore_run_id = i.restore_run_id AND active.status = 'RUNNING') < j.threads
		AND NOT EXISTS (
			SELECT 1 FROM restore_items parent
			WHERE parent.restore_run_id = i.restore_run_id AND parent.is_dir
			AND parent.status IN ('PENDING','RUNNING')
			AND parent.snapshot_relative_path <> i.snapshot_relative_path
			AND starts_with(i.snapshot_relative_path, parent.snapshot_relative_path || '/')
		)
		ORDER BY i.is_dir DESC, length(i.snapshot_relative_path), i.snapshot_relative_path, i.created_at FOR UPDATE OF i, r SKIP LOCKED LIMIT 1`).Scan(
		&item.ID, &item.RestoreRunID, &item.ParentItemID, &item.SnapshotRelativePath, &item.IsDir, &item.SizeBytes, &item.FileSHA256, &item.SourceMTime, (*[]byte)(&item.SourceMetadata), &item.TargetPath, &item.ResolvedTargetPath, &item.Status, &item.VerificationKind, &item.OutcomeCode, &item.Attempts, &item.NextRetryAt, &item.ClaimEpoch, &item.WorkerHash, &item.ClaimDeadline, &item.ErrorCode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("select restore item: %w", err)
	}
	var claimEpoch int64
	err = tx.QueryRowContext(ctx, `UPDATE restore_items SET status = 'RUNNING', next_retry_at = NULL, error_code = NULL, worker_hash = $2, claim_epoch = claim_epoch + 1, claim_deadline = CURRENT_TIMESTAMP + INTERVAL '2 minutes' WHERE id = $1 AND status = 'PENDING' AND (next_retry_at IS NULL OR next_retry_at <= CURRENT_TIMESTAMP) RETURNING claim_epoch`, item.ID, nullableStringValue(workerID)).Scan(&claimEpoch)
	if err != nil {
		return nil, fmt.Errorf("claim restore item: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit restore item claim: %w", err)
	}
	item.Status = "RUNNING"
	item.ClaimEpoch = claimEpoch
	item.WorkerHash = sql.NullString{String: workerID, Valid: workerID != ""}
	return item, nil
}

func listRestoreItemBlocksContext(ctx context.Context, database *sql.DB, itemID, runID string) ([]RestoreItemBlock, error) {
	rows, err := database.QueryContext(ctx, `
		SELECT ordinal, pack_remote_path, pack_sha256, pack_size_bytes, payload_offset, payload_length, block_sha256, plaintext_size, pack_block_id, COALESCE(data_key_id::text, '')
		FROM restore_item_blocks b JOIN restore_items i ON i.id = b.restore_item_id
		WHERE b.restore_item_id = $1 AND i.restore_run_id = $2 ORDER BY ordinal`, itemID, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	blocks := make([]RestoreItemBlock, 0)
	for rows.Next() {
		var block RestoreItemBlock
		if err := rows.Scan(&block.Ordinal, &block.PackPath, &block.PackSHA256, &block.PackSizeBytes, &block.PayloadOffset, &block.PayloadLength, &block.BlockSHA256, &block.PlaintextSize, &block.PackBlockID, &block.DataKeyID); err != nil {
			return nil, err
		}
		blocks = append(blocks, block)
	}
	return blocks, rows.Err()
}

func completeRestoreItemContext(ctx context.Context, database *sql.DB, lease Lease, runID string, sizeBytes int64, verificationKind string) (bool, error) {
	if err := lease.validate(); err != nil {
		return false, err
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE restore_items SET status = 'COMPLETED', verification_kind = $3, error_code = NULL, claim_deadline = NULL WHERE id = $1 AND restore_run_id = $2 AND status = 'RUNNING' AND claim_epoch = $4`, lease.ID, runID, verificationKind, lease.Epoch)
	if err != nil {
		return false, err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE restore_runs SET processed_files = processed_files + 1, processed_bytes = processed_bytes + $2 WHERE id = $1 AND status IN ('RUNNING','CANCELLING','WAITING_RATE_LIMIT')`, runID, sizeBytes)
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func completeRestoreDirectoryContext(ctx context.Context, database *sql.DB, lease Lease, runID string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	result, err := database.ExecContext(ctx, `UPDATE restore_items SET status = 'COMPLETED', error_code = NULL, claim_deadline = NULL WHERE id = $1 AND restore_run_id = $2 AND is_dir AND status = 'RUNNING' AND claim_epoch = $3`, lease.ID, runID, lease.Epoch)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.New("restore directory changed while completing")
	}
	return nil
}

func warnRestoreItemContext(ctx context.Context, database *sql.DB, lease Lease, runID, errorCode string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	_, err := database.ExecContext(ctx, `UPDATE restore_items SET status = 'WARNING', error_code = $3 WHERE id = $1 AND restore_run_id = $2 AND status = 'COMPLETED' AND claim_epoch = $4`, lease.ID, runID, errorCode, lease.Epoch)
	return err
}

func failRestoreItemContext(ctx context.Context, database *sql.DB, lease Lease, runID, errorCode string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	_, err := database.ExecContext(ctx, `UPDATE restore_items SET status = 'FAILED', error_code = $3, claim_deadline = NULL WHERE id = $1 AND restore_run_id = $2 AND status = 'RUNNING' AND claim_epoch = $4`, lease.ID, runID, errorCode, lease.Epoch)
	return err
}

// cancelRestoreItemContext ends an item whose worker stopped because the run is
// being cancelled, so that the run can be finalized.
func cancelRestoreItemContext(ctx context.Context, database *sql.DB, lease Lease, runID string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	_, err := database.ExecContext(ctx, `UPDATE restore_items SET status = 'CANCELLED', error_code = 'RESTORE_CANCELLED', worker_hash = NULL, claim_deadline = NULL WHERE id = $1 AND restore_run_id = $2 AND status = 'RUNNING' AND claim_epoch = $3`, lease.ID, runID, lease.Epoch)
	return err
}

// retryRestoreItemContext applies the restore retry contract atomically. The
// stored attempt number is incremented for every failed claim. The first three
// failures are rescheduled after 10s, 30s, and 90s; the fourth is terminal.
func retryRestoreItemContext(ctx context.Context, database *sql.DB, lease Lease, runID, errorCode string) (bool, error) {
	if err := lease.validate(); err != nil {
		return false, err
	}
	result, err := database.ExecContext(ctx, `
		UPDATE restore_items
		SET attempts = attempts + 1,
			status = CASE WHEN attempts + 1 >= 4 THEN 'FAILED' ELSE 'PENDING' END,
			next_retry_at = CASE WHEN attempts + 1 >= 4 THEN NULL ELSE CURRENT_TIMESTAMP + (ARRAY[INTERVAL '10 seconds', INTERVAL '30 seconds', INTERVAL '90 seconds'])[attempts + 1] END,
			error_code = $3, worker_hash = NULL, claim_deadline = NULL
		WHERE id = $1 AND restore_run_id = $2 AND status = 'RUNNING' AND claim_epoch = $4`, lease.ID, runID, errorCode, lease.Epoch)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return false, err
	}
	return true, nil
}

func skipRestoreItemContext(ctx context.Context, database *sql.DB, lease Lease, runID, errorCode string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	_, err := database.ExecContext(ctx, `UPDATE restore_items SET status = 'SKIPPED', error_code = $3, claim_deadline = NULL WHERE id = $1 AND restore_run_id = $2 AND status = 'RUNNING' AND claim_epoch = $4`, lease.ID, runID, errorCode, lease.Epoch)
	return err
}

func setRestoreItemTargetPathContext(ctx context.Context, database *sql.DB, lease Lease, runID, targetPath string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	_, err := database.ExecContext(ctx, `UPDATE restore_items SET target_path = $3, resolved_target_path = $3 WHERE id = $1 AND restore_run_id = $2 AND status = 'RUNNING' AND claim_epoch = $4`, lease.ID, runID, targetPath, lease.Epoch)
	return err
}

// canonicalRestorePath returns the form in which restore_path_reservations stores
// a path key.
func canonicalRestorePath(pathKey string) string {
	canonical := strings.TrimPrefix(path.Clean(pathKey), "/")
	if canonical == "." || canonical == "" {
		return "/"
	}
	return canonical
}

// reserveRestoreTargetPathContext claims a target path for an item of the run and
// returns false if another item has it. Paths with the same pathKey are the same
// path; the caller knows whether the target ignores case. An item owns only one
// reservation: a new one replaces it, and a refused one leaves it as it was.
func reserveRestoreTargetPathContext(ctx context.Context, database *sql.DB, lease Lease, runID, targetPath, pathKey string) (bool, error) {
	if err := lease.validate(); err != nil {
		return false, err
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// The lock keeps the claim until the commit. A worker that has lost it must not
	// replace the reservation of its successor.
	var held bool
	err = tx.QueryRowContext(ctx, `SELECT TRUE FROM restore_items WHERE id = $1 AND restore_run_id = $2 AND status = 'RUNNING' AND claim_epoch = $3 FOR NO KEY UPDATE`, lease.ID, runID, lease.Epoch).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrRestoreItemClaimLost
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM restore_path_reservations WHERE restore_run_id = $1 AND restore_item_id = $2`, runID, lease.ID); err != nil {
		return false, err
	}
	canonical := canonicalRestorePath(pathKey)
	// Older versions stored every key in lower case. In a run that they started,
	// such a key can stand for the same target path.
	result, err := tx.ExecContext(ctx, `
		INSERT INTO restore_path_reservations (restore_run_id, canonical_path, restore_item_id)
		SELECT $1::uuid, $2::text, $3::uuid
		WHERE NOT EXISTS (
			SELECT 1 FROM restore_path_reservations r JOIN restore_items i ON i.id = r.restore_item_id
			WHERE r.restore_run_id = $1::uuid AND r.canonical_path = $4 AND i.target_path = $5)
		ON CONFLICT DO NOTHING`, runID, canonical, lease.ID, strings.ToLower(canonical), targetPath)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil || count != 1 {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// setRestoreDirectoryTargetPathContext persists a directory rename and moves every
// selected descendant along in the same transaction, with the names and the
// reservations that planning gave them. This makes retry target paths stable even
// after a coordinator crash.
func setRestoreDirectoryTargetPathContext(ctx context.Context, database *sql.DB, lease Lease, runID, snapshotPath, targetPath string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var previousPath string
	err = tx.QueryRowContext(ctx, `SELECT target_path FROM restore_items WHERE id = $1 AND restore_run_id = $2 AND claim_epoch = $4 AND snapshot_relative_path = $3 AND is_dir AND status = 'RUNNING' FOR NO KEY UPDATE`, lease.ID, runID, snapshotPath, lease.Epoch).Scan(&previousPath)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("restore directory changed while renaming")
	}
	if err != nil {
		return err
	}
	// The directory has already reserved its new path. A key has as many characters
	// as its path, but no leading slash. A descendant that cannot take its key along
	// loses it and reserves a path when it is processed. An outdated key must not
	// stay: it would no longer start with the path that the next move cuts off.
	_, err = tx.ExecContext(ctx, `
		DELETE FROM restore_path_reservations r
		USING restore_items child, restore_path_reservations dir
		WHERE r.restore_run_id = $1 AND child.id = r.restore_item_id AND child.restore_run_id = $1
		AND starts_with(child.snapshot_relative_path, $3::text || '/')
		AND dir.restore_run_id = $1 AND dir.restore_item_id = $2
		AND (NOT starts_with(child.target_path, $4::text || '/')
			OR octet_length(dir.canonical_path || substring(r.canonical_path FROM char_length($4::text))) > $5
			OR EXISTS (
				SELECT 1 FROM restore_path_reservations taken
				WHERE taken.restore_run_id = $1 AND taken.canonical_path = dir.canonical_path || substring(r.canonical_path FROM char_length($4::text))))`,
		runID, lease.ID, snapshotPath, previousPath, maxPlannedKeyBytes)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE restore_path_reservations r
		SET canonical_path = dir.canonical_path || substring(r.canonical_path FROM char_length($4::text))
		FROM restore_items child, restore_path_reservations dir
		WHERE r.restore_run_id = $1 AND child.id = r.restore_item_id AND child.restore_run_id = $1
		AND starts_with(child.snapshot_relative_path, $3::text || '/')
		AND dir.restore_run_id = $1 AND dir.restore_item_id = $2`,
		runID, lease.ID, snapshotPath, previousPath)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE restore_items i SET target_path = moved.path, resolved_target_path = moved.path
		FROM (
			SELECT id, $3::text || CASE
				WHEN id = $5 THEN ''
				WHEN starts_with(target_path, $4::text || '/') THEN substring(target_path FROM char_length($4::text) + 1)
				ELSE substring(snapshot_relative_path FROM char_length($2::text) + 1) END AS path
			FROM restore_items
			WHERE restore_run_id = $1 AND (id = $5 OR starts_with(snapshot_relative_path, $2::text || '/'))
		) moved
		WHERE i.id = moved.id`, runID, snapshotPath, targetPath, previousPath, lease.ID)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// skipBlockedRestoreItemsContext propagates a skipped or failed directory to
// its descendants so a terminal run cannot be held open by unreachable files.
func skipBlockedRestoreItemsContext(ctx context.Context, database *sql.DB) (int64, error) {
	result, err := database.ExecContext(ctx, `
		UPDATE restore_items child SET status = 'SKIPPED', error_code = 'RESTORE_PARENT_UNAVAILABLE'
		WHERE child.status = 'PENDING' AND EXISTS (
			SELECT 1 FROM restore_items parent
			WHERE parent.restore_run_id = child.restore_run_id AND parent.is_dir
			AND parent.status IN ('SKIPPED','FAILED','CANCELLED')
			AND starts_with(child.snapshot_relative_path, parent.snapshot_relative_path || '/')
		)`)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// RestoreClaimState is what a worker learns when it renews a restore item claim.
type RestoreClaimState int

const (
	// RestoreClaimLost means that the item is no longer claimed by this worker.
	RestoreClaimLost RestoreClaimState = iota
	RestoreClaimHeld
	// RestoreClaimCancelling means that the restore was cancelled and the worker has
	// to stop. Nobody else can claim the item, so it may still clean up.
	RestoreClaimCancelling
)

func heartbeatRestoreItemContext(ctx context.Context, database *sql.DB, lease Lease, runID, workerID string) (RestoreClaimState, error) {
	if err := lease.validate(); err != nil {
		return RestoreClaimLost, err
	}
	var runStatus string
	err := database.QueryRowContext(ctx, `UPDATE restore_items SET updated_at = CURRENT_TIMESTAMP, claim_deadline = CURRENT_TIMESTAMP + INTERVAL '2 minutes' WHERE id = $1 AND restore_run_id = $2 AND claim_epoch = $4 AND worker_hash = $3 AND status = 'RUNNING' RETURNING (SELECT r.status FROM restore_runs r WHERE r.id = restore_items.restore_run_id)`, lease.ID, runID, nullableStringValue(workerID), lease.Epoch).Scan(&runStatus)
	if errors.Is(err, sql.ErrNoRows) {
		// Suspending the user cancels running items directly.
		var cancelled bool
		if err := database.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM restore_items WHERE id = $1 AND restore_run_id = $2 AND claim_epoch = $3 AND status = 'CANCELLED')`, lease.ID, runID, lease.Epoch).Scan(&cancelled); err != nil {
			return RestoreClaimLost, err
		}
		if cancelled {
			return RestoreClaimCancelling, nil
		}
		return RestoreClaimLost, nil
	}
	if err != nil {
		return RestoreClaimLost, err
	}
	if runStatus == "CANCELLING" {
		return RestoreClaimCancelling, nil
	}
	return RestoreClaimHeld, nil
}

func getRestoreRunCredentialSnapshotContext(ctx context.Context, database *sql.DB, runID string) (accessEncrypted string, refreshEncrypted sql.NullString, expiresAt sql.NullTime, err error) {
	err = database.QueryRowContext(ctx, `SELECT target_password_encrypted, target_refresh_token_encrypted, target_token_expires_at FROM restore_runs WHERE id = $1`, runID).Scan(&accessEncrypted, &refreshEncrypted, &expiresAt)
	return
}

// RestoreRunTargetConnection is the worker-only view of a run's restore target:
// the durable job settings joined with the run's credential snapshot and the
// backup job whose repository is read. Secrets stay encrypted.
type RestoreRunTargetConnection struct {
	BackupJobID                  string
	ResourceType                 string
	TargetProvider               string
	TargetURL                    string
	TargetUsername               string
	TargetRoot                   string
	ConflictStrategy             string
	BandwidthMbps                int
	TargetPasswordEncrypted      string
	TargetRefreshEncrypted       sql.NullString
	TargetTokenExpiresAt         sql.NullTime
	TargetMegaSessionEncrypted   sql.NullString
	TargetMegaMasterKeyEncrypted sql.NullString
	TargetCaseSensitive          bool
	SelectedPaths                StringArray
	MailFolderMapping            StringMap
}

// getRestoreRunTargetConnectionContext loads the target connection of one run.
// A missing run returns sql.ErrNoRows.
func getRestoreRunTargetConnectionContext(ctx context.Context, database *sql.DB, runID string) (*RestoreRunTargetConnection, error) {
	c := &RestoreRunTargetConnection{}
	err := database.QueryRowContext(ctx, `
		SELECT j.backup_job_id, COALESCE(b.resource_type, 'files'), j.target_provider, j.target_url, j.target_username, j.target_root, j.conflict_strategy,
			r.bandwidth_mbps, COALESCE(r.target_password_encrypted, ''), r.target_refresh_token_encrypted,
			r.target_token_expires_at, r.target_mega_session_id_encrypted, r.target_mega_master_key_encrypted, r.target_case_sensitive,
			j.selected_paths, j.mail_folder_mapping
		FROM restore_runs r
		JOIN restore_jobs j ON j.id = r.restore_job_id
		LEFT JOIN backup_jobs b ON b.id = j.backup_job_id
		WHERE r.id = $1`, runID).Scan(
		&c.BackupJobID, &c.ResourceType, &c.TargetProvider, &c.TargetURL, &c.TargetUsername, &c.TargetRoot, &c.ConflictStrategy, &c.BandwidthMbps,
		&c.TargetPasswordEncrypted, &c.TargetRefreshEncrypted, &c.TargetTokenExpiresAt, &c.TargetMegaSessionEncrypted, &c.TargetMegaMasterKeyEncrypted, &c.TargetCaseSensitive,
		&c.SelectedPaths, &c.MailFolderMapping)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// updateRestoreRunMegaSessionContext stores a newly issued MEGA session only
// while the same run remains active. It deliberately never writes sessions to
// the durable restore job, because a later retry must be previewed again.
func updateRestoreRunMegaSessionContext(ctx context.Context, database *sql.DB, runID, sessionIDEncrypted, masterKeyEncrypted string) error {
	_, err := database.ExecContext(ctx, `
		UPDATE restore_runs SET target_mega_session_id_encrypted = $2, target_mega_master_key_encrypted = $3
		WHERE id = $1 AND status IN ('QUEUED','PLANNING','RUNNING','VERIFYING','CANCELLING')`, runID, nullableStringValue(sessionIDEncrypted), nullableStringValue(masterKeyEncrypted))
	return err
}

func nullableStringValue(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// recoverStaleRestoreItemsContext only reclaims claims whose worker heartbeat
// has been absent for ten minutes. CANCELLING runs drain to CANCELLED instead
// of re-queuing target mutations after a worker crash.
func recoverStaleRestoreItemsContext(ctx context.Context, database *sql.DB) (int64, error) {
	result, err := database.ExecContext(ctx, `
		UPDATE restore_items i
		SET status = CASE WHEN r.status = 'RUNNING' THEN 'PENDING' ELSE 'CANCELLED' END,
			next_retry_at = NULL,
			error_code = CASE r.status WHEN 'RUNNING' THEN 'RESTORE_WORKER_RECOVERED' WHEN 'FAILED' THEN COALESCE(r.error_code, 'RESTORE_CANCELLED') ELSE 'RESTORE_CANCELLED' END,
			worker_hash = NULL,
			claim_deadline = NULL,
			updated_at = CURRENT_TIMESTAMP
		FROM restore_runs r
		WHERE r.id = i.restore_run_id AND i.status = 'RUNNING'
		AND r.status IN ('RUNNING', 'CANCELLING', 'FAILED')
		AND (i.claim_deadline < CURRENT_TIMESTAMP OR (i.claim_deadline IS NULL AND i.updated_at < CURRENT_TIMESTAMP - INTERVAL '10 minutes'))`)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// finalizeCompletedRestoreRunsContext closes drained runs and releases their
// pins in the same transaction. A failed/skipped item yields PARTIAL if any
// file succeeded, otherwise FAILED; no target object is rolled back.
func finalizeCompletedRestoreRunsContext(ctx context.Context, database *sql.DB) (int, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT r.id, j.user_id FROM restore_runs r JOIN restore_jobs j ON j.id = r.restore_job_id WHERE r.status = 'RUNNING' AND NOT EXISTS (SELECT 1 FROM restore_items i WHERE i.restore_run_id = r.id AND i.status IN ('PENDING','RUNNING')) FOR UPDATE OF r SKIP LOCKED`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type summary struct {
		id, userID           string
		completed, imperfect int
		bytes                int64
		status               string
	}
	var summaries []summary
	for rows.Next() {
		var value summary
		if err := rows.Scan(&value.id, &value.userID); err != nil {
			return 0, err
		}
		summaries = append(summaries, value)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, value := range summaries {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE status IN ('COMPLETED','WARNING')), COUNT(*) FILTER (WHERE status IN ('FAILED','SKIPPED','WARNING','CANCELLED')), COALESCE(SUM(size_bytes) FILTER (WHERE status IN ('COMPLETED','WARNING')), 0) FROM restore_items WHERE restore_run_id = $1`, value.id).Scan(&value.completed, &value.imperfect, &value.bytes); err != nil {
			return 0, err
		}
		status := "COMPLETED"
		if value.imperfect > 0 && value.completed > 0 {
			status = "PARTIAL"
		} else if value.imperfect > 0 || value.completed == 0 {
			status = "FAILED"
		}
		value.status = status
		if _, err := tx.ExecContext(ctx, `UPDATE restore_runs SET status = $2, processed_files = $3, processed_bytes = $4, failed_files = $5, finished_at = CURRENT_TIMESTAMP WHERE id = $1 AND status = 'RUNNING'`, value.id, status, value.completed, value.bytes, value.imperfect); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM restore_pack_pins WHERE restore_run_id = $1`, value.id); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE restore_runs SET `+clearRestoreRunSecrets+` WHERE id = $1 AND status IN ('COMPLETED','PARTIAL','FAILED')`, value.id); err != nil {
			return 0, err
		}
		if err := createRestoreNotificationEventTx(tx, value.id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for _, value := range summaries {
		action := AuditRestoreCompleted
		if value.status == "PARTIAL" {
			action = AuditRestorePartial
		}
		if value.status == "FAILED" {
			action = AuditRestoreFailed
		}
		writeAuditLog(database, AuditEntry{UserID: sql.NullString{String: value.userID, Valid: true}, Action: action, Target: value.id})
	}
	return len(summaries), nil
}

// finalizeCancellingRestoreRunsContext releases pins only after the final live
// item drains. Pending work was marked CANCELLED by the cancellation request. The
// same applies to runs that failRestoreRunContext ended while items were live.
func finalizeCancellingRestoreRunsContext(ctx context.Context, database *sql.DB) (int, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT r.id, j.user_id FROM restore_runs r JOIN restore_jobs j ON j.id = r.restore_job_id WHERE r.status = 'CANCELLING' AND NOT EXISTS (SELECT 1 FROM restore_items i WHERE i.restore_run_id = r.id AND i.status = 'RUNNING') FOR UPDATE OF r SKIP LOCKED`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type cancelledRun struct{ id, userID string }
	var ids []cancelledRun
	for rows.Next() {
		var value cancelledRun
		if err := rows.Scan(&value.id, &value.userID); err != nil {
			return 0, err
		}
		ids = append(ids, value)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM restore_pack_pins p USING restore_runs r WHERE r.id = p.restore_run_id AND r.status = 'FAILED' AND NOT EXISTS (SELECT 1 FROM restore_items i WHERE i.restore_run_id = r.id AND i.status = 'RUNNING')`); err != nil {
		return 0, err
	}
	for _, value := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE restore_runs SET status = 'CANCELLED', finished_at = CURRENT_TIMESTAMP WHERE id = $1 AND status = 'CANCELLING'`, value.id); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM restore_pack_pins WHERE restore_run_id = $1`, value.id); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE restore_runs SET `+clearRestoreRunSecrets+` WHERE id = $1 AND status = 'CANCELLED'`, value.id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for _, value := range ids {
		writeAuditLog(database, AuditEntry{UserID: sql.NullString{String: value.userID, Valid: true}, Action: AuditRestoreCancelled, Target: value.id})
	}
	return len(ids), nil
}

func listRestoreRunsForOwnerContext(ctx context.Context, database *sql.DB, userID string) ([]RestoreRun, error) {
	rows, err := database.QueryContext(ctx, `SELECT r.id, r.restore_job_id, r.generation, r.status, r.total_files, r.total_bytes, r.processed_files, r.processed_bytes, r.failed_files, r.error_code, r.resume_after, r.started_at, r.finished_at, r.created_at, r.updated_at FROM restore_runs r JOIN restore_jobs j ON j.id = r.restore_job_id WHERE j.user_id = $1 ORDER BY r.created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runs := make([]RestoreRun, 0)
	for rows.Next() {
		var run RestoreRun
		if err := scanRestoreRun(rows, &run); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

func getRestoreRunForOwnerContext(ctx context.Context, database *sql.DB, runID, userID string) (*RestoreRun, error) {
	run := &RestoreRun{}
	err := database.QueryRowContext(ctx, `SELECT r.id, r.restore_job_id, r.generation, r.status, r.total_files, r.total_bytes, r.processed_files, r.processed_bytes, r.failed_files, r.error_code, r.resume_after, r.started_at, r.finished_at, r.created_at, r.updated_at FROM restore_runs r JOIN restore_jobs j ON j.id = r.restore_job_id WHERE r.id = $1 AND j.user_id = $2`, runID, userID).Scan(restoreRunDestinations(run)...)
	if err != nil {
		return nil, err
	}
	return run, nil
}

func listRestoreItemsForRunOwnerContext(ctx context.Context, database *sql.DB, runID, userID string) ([]RestoreItem, error) {
	rows, err := database.QueryContext(ctx, `SELECT i.id, i.restore_run_id, i.parent_item_id, i.snapshot_relative_path, i.is_dir, i.size_bytes, i.file_sha256, i.source_mtime, i.source_metadata, i.target_path, i.resolved_target_path, i.status, i.verification_kind, i.outcome_code, i.attempts, i.next_retry_at, i.error_code FROM restore_items i JOIN restore_runs r ON r.id = i.restore_run_id JOIN restore_jobs j ON j.id = r.restore_job_id WHERE i.restore_run_id = $1 AND j.user_id = $2 ORDER BY i.snapshot_relative_path`, runID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]RestoreItem, 0)
	for rows.Next() {
		var item RestoreItem
		if err := rows.Scan(&item.ID, &item.RestoreRunID, &item.ParentItemID, &item.SnapshotRelativePath, &item.IsDir, &item.SizeBytes, &item.FileSHA256, &item.SourceMTime, (*[]byte)(&item.SourceMetadata), &item.TargetPath, &item.ResolvedTargetPath, &item.Status, &item.VerificationKind, &item.OutcomeCode, &item.Attempts, &item.NextRetryAt, &item.ErrorCode); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func listRestoreItemsForOwnerContext(ctx context.Context, database *sql.DB, runID, userID string) ([]RestoreItem, error) {
	return listRestoreItemsForRunOwnerContext(ctx, database, runID, userID)
}

func cancelRestoreRunForOwnerContext(ctx context.Context, database *sql.DB, runID, userID string) (bool, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE restore_runs r SET status = 'CANCELLING', resume_after = NULL FROM restore_jobs j WHERE r.restore_job_id = j.id AND r.id = $1 AND j.user_id = $2 AND r.status IN ('QUEUED','PLANNING','RUNNING','WAITING_RATE_LIMIT')`, runID, userID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE restore_items SET status = 'CANCELLED', error_code = 'RESTORE_CANCELLED' WHERE restore_run_id = $1 AND status = 'PENDING'`, runID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE restore_runs SET status = 'CANCELLED', finished_at = CURRENT_TIMESTAMP, `+clearRestoreRunSecrets+` WHERE id = $1 AND status = 'CANCELLING' AND NOT EXISTS (SELECT 1 FROM restore_items WHERE restore_run_id = $1 AND status = 'RUNNING')`, runID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM restore_pack_pins WHERE restore_run_id = $1 AND EXISTS (SELECT 1 FROM restore_runs WHERE id = $1 AND status = 'CANCELLED')`, runID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// deleteRestoreJobForOwnerContext retains active evidence until a run has
// drained. Cascading deletion then removes run items, frozen recipes and any
// already-terminal pin rows together.
func deleteRestoreJobForOwnerContext(ctx context.Context, database *sql.DB, jobID, userID string) (bool, error) {
	result, err := database.ExecContext(ctx, `
		DELETE FROM restore_jobs j
		WHERE j.id = $1 AND j.user_id = $2
		AND NOT EXISTS (SELECT 1 FROM restore_runs r WHERE r.restore_job_id = j.id AND r.status IN ('QUEUED','PLANNING','RUNNING','VERIFYING','WAITING_RATE_LIMIT','CANCELLING'))`, jobID, userID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

type restoreRunScanner interface{ Scan(...any) error }

func scanRestoreRun(row restoreRunScanner, run *RestoreRun) error {
	return row.Scan(restoreRunDestinations(run)...)
}

func restoreRunDestinations(run *RestoreRun) []any {
	return []any{&run.ID, &run.RestoreJobID, &run.Generation, &run.Status, &run.TotalFiles, &run.TotalBytes, &run.ProcessedFiles, &run.ProcessedBytes, &run.FailedFiles, &run.ErrorCode, &run.ResumeAfter, &run.StartedAt, &run.FinishedAt, &run.CreatedAt, &run.UpdatedAt}
}

func claimNextQueuedRestoreRunForWorkerContext(ctx context.Context, database *sql.DB, workerID string) (*RestoreJob, *RestoreRun, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin restore run claim: %w", err)
	}
	defer tx.Rollback()
	job := &RestoreJob{}
	run := &RestoreRun{}
	err = tx.QueryRowContext(ctx, `
		SELECT j.id, j.user_id, j.backup_job_id, j.backup_snapshot_id, COALESCE(b.resource_type, 'files'), j.target_profile_id, j.selected_paths, j.target_provider, j.target_root, j.mail_folder_mapping, j.conflict_strategy, j.threads, j.bandwidth_mbps, j.created_at, j.updated_at,
			r.id, r.restore_job_id, r.generation, r.status, r.total_files, r.total_bytes, r.processed_files, r.processed_bytes, r.failed_files, r.error_code, r.started_at, r.finished_at, r.created_at, r.updated_at, r.target_case_sensitive, r.coordinator_generation
		FROM restore_runs r
		JOIN restore_jobs j ON j.id = r.restore_job_id
		LEFT JOIN backup_jobs b ON b.id = j.backup_job_id
		WHERE r.status = 'QUEUED'
		ORDER BY r.created_at FOR UPDATE OF r SKIP LOCKED LIMIT 1`).Scan(
		&job.ID, &job.UserID, &job.BackupJobID, &job.BackupSnapshotID, &job.ResourceType, &job.TargetProfileID, &job.SelectedPaths, &job.TargetProvider, &job.TargetRoot, &job.MailFolderMapping, &job.ConflictStrategy, &job.Threads, &job.BandwidthMbps, &job.CreatedAt, &job.UpdatedAt,
		&run.ID, &run.RestoreJobID, &run.Generation, &run.Status, &run.TotalFiles, &run.TotalBytes, &run.ProcessedFiles, &run.ProcessedBytes, &run.FailedFiles, &run.ErrorCode, &run.StartedAt, &run.FinishedAt, &run.CreatedAt, &run.UpdatedAt, &run.TargetCaseSensitive, &run.CoordinatorGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("select queued restore run: %w", err)
	}
	result, err := tx.ExecContext(ctx, `UPDATE restore_runs SET status = 'PLANNING', started_at = CURRENT_TIMESTAMP, coordinator_generation = coordinator_generation + 1, coordinator_lease_until = CURRENT_TIMESTAMP + INTERVAL '2 minutes', worker_hash = $2 WHERE id = $1 AND status = 'QUEUED'`, run.ID, nullableStringValue(workerID))
	if err != nil {
		return nil, nil, fmt.Errorf("claim restore run: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return nil, nil, errors.New("restore run changed while claiming")
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit restore run claim: %w", err)
	}
	run.Status = "PLANNING"
	run.CoordinatorGeneration++
	run.WorkerHash = sql.NullString{String: workerID, Valid: workerID != ""}
	return job, run, nil
}

// RestoreTargetPath is the target path that planning gives an item of a run.
type RestoreTargetPath struct {
	RelativePath string
	TargetPath   string
	// PathKey reserves the path, see reserveRestoreTargetPathContext. It is empty if
	// the item gets no reservation.
	PathKey string
}

// maxPlannedKeyBytes keeps the reservations of many items in one statement below the
// size limit of an index entry (about 2700 bytes), so that a very long path cannot
// fail the others. An item with a longer key reserves it when it is processed.
const maxPlannedKeyBytes = 2600

// restoreTargetBatch bounds the arrays of one statement.
const restoreTargetBatch = 5000

// reserveRestoreTargetsTx stores the planned target paths before any item can be
// claimed, so that the workers cannot race for a shared name.
func reserveRestoreTargetsTx(ctx context.Context, tx *sql.Tx, runID string, targets []RestoreTargetPath) error {
	for batch := range slices.Chunk(targets, restoreTargetBatch) {
		relativePaths, targetPaths, keys := make([]string, len(batch)), make([]string, len(batch)), make([]string, len(batch))
		for i, target := range batch {
			relativePaths[i], targetPaths[i] = target.RelativePath, target.TargetPath
			if target.PathKey != "" {
				if key := canonicalRestorePath(target.PathKey); len(key) <= maxPlannedKeyBytes {
					keys[i] = key
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `
			WITH planned AS (
				SELECT i.id, i.target_path AS previous, p.target_path, p.canonical_path
				FROM unnest($2::text[], $3::text[], $4::text[]) AS p(relative_path, target_path, canonical_path)
				JOIN restore_items i ON i.restore_run_id = $1 AND i.snapshot_relative_path = p.relative_path AND i.status = 'PENDING'
			), renamed AS (
				UPDATE restore_items i SET target_path = p.target_path, resolved_target_path = p.target_path
				FROM planned p WHERE i.id = p.id AND p.previous <> p.target_path
			)
			INSERT INTO restore_path_reservations (restore_run_id, canonical_path, restore_item_id)
			SELECT $1, canonical_path, id FROM planned WHERE canonical_path <> ''`,
			runID, pq.Array(relativePaths), pq.Array(targetPaths), pq.Array(keys)); err != nil {
			return err
		}
	}
	return nil
}

// planRestoreRunContext freezes all source block locators while the source
// catalog is locked. Retention and compaction may run after this commit, but
// cannot remove any pinned pack until the restore run terminalizes. targets are
// the target paths of the items; an item without one gets its path when it is
// processed.
func planRestoreRunContext(ctx context.Context, database *sql.DB, job *RestoreJob, run *RestoreRun, targets []RestoreTargetPath) (bool, error) {
	if job == nil || run == nil || job.ID == "" || run.ID == "" || !job.BackupJobID.Valid || !job.BackupSnapshotID.Valid {
		return false, errors.New("restore job/run is incomplete")
	}
	selectedPaths, err := json.Marshal(job.SelectedPaths)
	if err != nil {
		return false, fmt.Errorf("encode restore selection: %w", err)
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin restore planning: %w", err)
	}
	defer tx.Rollback()

	var lockedSnapshotID string
	err = tx.QueryRowContext(ctx, `
		SELECT s.id FROM backup_snapshots s JOIN backup_jobs b ON b.id = s.backup_job_id
		WHERE s.id = $1 AND s.backup_job_id = $2 AND s.state IN ('READY','PARTIAL')
		AND s.integrity_state <> 'DAMAGED' AND b.deletion_state = 'ACTIVE' FOR UPDATE OF s, b`, job.BackupSnapshotID.String, job.BackupJobID.String).Scan(&lockedSnapshotID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, errors.New("restore snapshot is no longer restorable")
	}
	if err != nil {
		return false, fmt.Errorf("lock restore snapshot: %w", err)
	}
	var invalidRecipe bool
	err = tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM backup_snapshot_items i
			WHERE i.backup_snapshot_id = $1 AND NOT i.is_dir AND i.state = 'AVAILABLE' AND i.size_bytes > 0
			AND `+selectedSnapshotItemSQL("$2")+`
			AND (
				NOT EXISTS (SELECT 1 FROM backup_snapshot_item_blocks sib WHERE sib.backup_snapshot_item_id = i.id)
				OR EXISTS (
					SELECT 1 FROM backup_snapshot_item_blocks sib JOIN backup_blocks b ON b.id = sib.backup_block_id JOIN backup_packs p ON p.id = b.backup_pack_id
					WHERE sib.backup_snapshot_item_id = i.id AND (p.backup_job_id <> $3 OR p.state <> 'READY' OR b.payload_offset + b.payload_length > p.size_bytes)
				)
			)
		)`, job.BackupSnapshotID.String, string(selectedPaths), job.BackupJobID.String).Scan(&invalidRecipe)
	if err != nil {
		return false, fmt.Errorf("validate restore block recipes: %w", err)
	}
	if invalidRecipe {
		return false, errors.New("restore snapshot has unavailable block recipes")
	}

	// Snapshot-relative names are appended only after validation at preview
	// creation. Keeping the expression in SQL makes the item+recipe snapshot a
	// single set-based transaction rather than a Go loop under catalog locks.
	_, err = tx.ExecContext(ctx, `
		INSERT INTO restore_items (restore_run_id, snapshot_relative_path, is_dir, size_bytes, file_sha256, source_mtime, source_metadata, target_path, resolved_target_path, status, error_code)
		SELECT $1, i.relative_path, i.is_dir, i.size_bytes, i.file_sha256, i.mtime, i.metadata,
			CASE WHEN $2 = '/' THEN '/' || i.relative_path ELSE $2 || '/' || i.relative_path END,
			CASE WHEN $2 = '/' THEN '/' || i.relative_path ELSE $2 || '/' || i.relative_path END,
			CASE WHEN i.is_dir THEN 'PENDING' WHEN i.state = 'AVAILABLE' THEN 'PENDING' ELSE 'SKIPPED' END,
			CASE WHEN i.is_dir OR i.state = 'AVAILABLE' THEN NULL ELSE COALESCE(i.error_code, 'RESTORE_SOURCE_UNAVAILABLE') END
		FROM backup_snapshot_items i
		WHERE i.backup_snapshot_id = $3
		AND `+selectedSnapshotItemSQL("$4"),
		run.ID, job.TargetRoot, job.BackupSnapshotID.String, string(selectedPaths))
	if err != nil {
		return false, fmt.Errorf("create restore items: %w", err)
	}
	if _, err = tx.ExecContext(ctx, `
		UPDATE restore_items child
		SET parent_item_id = parent.id
		FROM restore_items parent
		WHERE child.restore_run_id = $1 AND parent.restore_run_id = $1 AND parent.is_dir
		  AND position('/' in child.snapshot_relative_path) > 0
		  AND parent.snapshot_relative_path = regexp_replace(child.snapshot_relative_path, '/[^/]+$', '')`,
		run.ID); err != nil {
		return false, fmt.Errorf("link restore item directory hierarchy: %w", err)
	}
	if err := reserveRestoreTargetsTx(ctx, tx, run.ID, targets); err != nil {
		return false, fmt.Errorf("reserve restore target paths: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO restore_item_blocks (restore_item_id, ordinal, pack_remote_path, pack_sha256, pack_size_bytes, payload_offset, payload_length, block_sha256, plaintext_size, pack_block_id, data_key_id)
		SELECT ri.id, sib.ordinal, p.remote_rel_path, p.sha256, p.size_bytes, b.payload_offset, b.payload_length, b.sha256, b.plaintext_size, b.pack_block_id, b.data_key_id
		FROM restore_items ri
		JOIN backup_snapshot_items si ON si.relative_path = ri.snapshot_relative_path AND si.backup_snapshot_id = $1
		JOIN backup_snapshot_item_blocks sib ON sib.backup_snapshot_item_id = si.id
		JOIN backup_blocks b ON b.id = sib.backup_block_id AND b.backup_job_id = $2
		JOIN backup_packs p ON p.id = b.backup_pack_id AND p.backup_job_id = b.backup_job_id
		WHERE ri.restore_run_id = $3 AND ri.status = 'PENDING' AND NOT ri.is_dir AND p.state = 'READY'`,
		job.BackupSnapshotID.String, job.BackupJobID.String, run.ID)
	if err != nil {
		return false, fmt.Errorf("freeze restore block locators: %w", err)
	}
	var keysMissing bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM restore_item_blocks b JOIN restore_items i ON i.id = b.restore_item_id JOIN restore_runs r ON r.id = i.restore_run_id
			WHERE r.id = $1 AND b.data_key_id IS NOT NULL AND NOT COALESCE(r.data_keys_encrypted ? b.data_key_id::text, FALSE)
		)`, run.ID).Scan(&keysMissing); err != nil {
		return false, fmt.Errorf("check restore data keys: %w", err)
	}
	if keysMissing {
		return false, ErrRestoreDataKeysMissing
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO restore_pack_pins (restore_run_id, backup_pack_id)
		SELECT DISTINCT $1::uuid, b.backup_pack_id
		FROM restore_items ri
		JOIN backup_snapshot_items si ON si.relative_path = ri.snapshot_relative_path AND si.backup_snapshot_id = $2
		JOIN backup_snapshot_item_blocks sib ON sib.backup_snapshot_item_id = si.id
		JOIN backup_blocks b ON b.id = sib.backup_block_id AND b.backup_job_id = $3
		WHERE ri.restore_run_id = $1 AND ri.status = 'PENDING' AND NOT ri.is_dir`,
		run.ID, job.BackupSnapshotID.String, job.BackupJobID.String)
	if err != nil {
		return false, fmt.Errorf("pin restore packs: %w", err)
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE restore_runs SET status = 'RUNNING', total_files = (SELECT COUNT(*) FROM restore_items WHERE restore_run_id = $1 AND NOT is_dir), total_bytes = (SELECT COALESCE(SUM(size_bytes), 0) FROM restore_items WHERE restore_run_id = $1 AND NOT is_dir), coordinator_lease_until = NULL, worker_hash = NULL, target_case_sensitive = $4
		WHERE id = $1 AND restore_job_id = $2 AND generation = $3 AND status = 'PLANNING' AND coordinator_generation = $5`, run.ID, job.ID, run.Generation, run.TargetCaseSensitive, run.CoordinatorGeneration)
	if err != nil {
		return false, fmt.Errorf("activate planned restore run: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return false, errors.New("restore run changed during planning")
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit restore planning: %w", err)
	}
	return true, nil
}

// failRestoreRunPlanningContext terminalizes a run that could not freeze a
// restorable source catalog. No pack pins exist until planning commits. It does
// nothing if another worker has claimed the run since.
func failRestoreRunPlanningContext(ctx context.Context, database *sql.DB, run *RestoreRun, errorCode string) (bool, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var userID string
	result, err := tx.ExecContext(ctx, `
		UPDATE restore_runs SET status = 'FAILED', error_code = $4, finished_at = CURRENT_TIMESTAMP, `+clearRestoreRunSecrets+`
		WHERE id = $1 AND restore_job_id = $2 AND generation = $3 AND status = 'PLANNING' AND coordinator_generation = $5`, run.ID, run.RestoreJobID, run.Generation, errorCode, run.CoordinatorGeneration)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if err = tx.QueryRowContext(ctx, `SELECT user_id FROM restore_jobs WHERE id = $1`, run.RestoreJobID).Scan(&userID); err != nil {
		return false, err
	}
	if err = createRestoreNotificationEventTx(tx, run.ID); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	writeAuditLog(database, AuditEntry{UserID: sql.NullString{String: userID, Valid: true}, Action: AuditRestoreFailed, Target: run.ID})
	return true, nil
}

// failRestoreRunContext aborts an active restore run immediately with a typed
// error code (for example when the target mailbox is full or credentials are no
// longer valid). The failing item is marked FAILED, remaining PENDING items are
// marked CANCELLED, temporary credentials are cleared, and the run transitions to
// FAILED, even if another thread has just paused it for a provider limit. Pack
// pins stay until no item reads from the packs any more. A worker that has lost
// the item changes nothing.
func failRestoreRunContext(ctx context.Context, database *sql.DB, lease Lease, runID, errorCode string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	failed, err := tx.ExecContext(ctx, `UPDATE restore_items SET status = 'FAILED', error_code = $4, outcome_code = $4, worker_hash = NULL, claim_deadline = NULL, updated_at = CURRENT_TIMESTAMP WHERE id = $1 AND restore_run_id = $2 AND claim_epoch = $3 AND status = 'RUNNING'`, lease.ID, runID, lease.Epoch, errorCode)
	if err != nil {
		return err
	}
	if held, err := failed.RowsAffected(); err != nil || held != 1 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE restore_items SET status = 'CANCELLED', error_code = $2, updated_at = CURRENT_TIMESTAMP WHERE restore_run_id = $1 AND status = 'PENDING'`, runID, errorCode); err != nil {
		return err
	}
	var completed, imperfect int
	var bytes int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE status IN ('COMPLETED','WARNING')), COUNT(*) FILTER (WHERE status IN ('FAILED','SKIPPED','WARNING','CANCELLED')), COALESCE(SUM(size_bytes) FILTER (WHERE status IN ('COMPLETED','WARNING')), 0) FROM restore_items WHERE restore_run_id = $1`, runID).Scan(&completed, &imperfect, &bytes); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE restore_runs SET status = 'FAILED', error_code = $2, processed_files = $3, processed_bytes = $4, failed_files = $5, resume_after = NULL, finished_at = CURRENT_TIMESTAMP, `+clearRestoreRunSecrets+` WHERE id = $1 AND status IN ('RUNNING', 'WAITING_RATE_LIMIT')`, runID, errorCode, completed, bytes, imperfect)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	var userID string
	if n == 1 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM restore_pack_pins WHERE restore_run_id = $1 AND NOT EXISTS (SELECT 1 FROM restore_items WHERE restore_run_id = $1 AND status = 'RUNNING')`, runID); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT j.user_id FROM restore_runs r JOIN restore_jobs j ON j.id = r.restore_job_id WHERE r.id = $1`, runID).Scan(&userID); err != nil {
			return err
		}
		if err := createRestoreNotificationEventTx(tx, runID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if n == 1 {
		writeAuditLog(database, AuditEntry{UserID: sql.NullString{String: userID, Valid: true}, Action: AuditRestoreFailed, Target: runID})
	}
	return nil
}

// createRestorePreviewContext records a pending preview only after the API has
// verified ownership and provider capabilities. The worker owns all target-tree
// enumeration and marks it READY later.
func createRestorePreviewContext(ctx context.Context, database *sql.DB, preview *RestorePreview) (string, error) {
	if preview == nil || preview.UserID == "" || preview.BackupJobID == "" || preview.BackupSnapshotID == "" || preview.TargetProvider == "" || preview.TargetRoot == "" {
		return "", errors.New("restore preview is incomplete")
	}
	if len(preview.ConfigFingerprint) == 0 {
		profileID := ""
		if preview.TargetProfileID.Valid {
			profileID = preview.TargetProfileID.String
		}
		identity := preview.TargetConnectionIdentity
		if identity == "" {
			identity = "profile:" + profileID
		}
		fingerprint, err := RestoreConfigFingerprintWithMailMapping(preview.BackupSnapshotID, preview.SelectedPaths, preview.TargetProvider, preview.TargetRoot, identity, preview.ConflictStrategy, preview.MailFolderMapping)
		if err != nil {
			return "", fmt.Errorf("fingerprint restore preview: %w", err)
		}
		preview.ConfigFingerprint = fingerprint[:]
	}
	var id string
	err := database.QueryRowContext(ctx, `
		INSERT INTO restore_previews (user_id, backup_job_id, backup_snapshot_id, retry_restore_job_id, target_profile_id, selected_paths, target_provider, target_url, target_username, target_password_encrypted, target_refresh_token_encrypted, target_token_expires_at, target_mega_session_id_encrypted, target_mega_master_key_encrypted, target_connection_identity, target_root, mail_folder_mapping, conflict_strategy, threads, bandwidth_mbps, config_fingerprint)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21)
		RETURNING id`, preview.UserID, preview.BackupJobID, preview.BackupSnapshotID, preview.RetryRestoreJobID, preview.TargetProfileID, preview.SelectedPaths, preview.TargetProvider, preview.TargetURL, preview.TargetUsername, preview.TargetPasswordEncrypted, preview.TargetRefreshTokenEncrypted, preview.TargetTokenExpiresAt, preview.TargetMegaSessionIDEncrypted, preview.TargetMegaMasterKeyEncrypted, preview.TargetConnectionIdentity, preview.TargetRoot, preview.MailFolderMapping, preview.ConflictStrategy, preview.Threads, preview.BandwidthMbps, preview.ConfigFingerprint).Scan(&id)
	return id, err
}

func claimNextRestorePreviewForWorkerContext(ctx context.Context, database *sql.DB, workerID string) (*RestorePreview, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin restore preview claim: %w", err)
	}
	defer tx.Rollback()
	preview := &RestorePreview{}
	err = tx.QueryRowContext(ctx, `
		SELECT p.id, p.user_id, p.backup_job_id, p.backup_snapshot_id, b.resource_type, p.retry_restore_job_id, p.target_profile_id, p.selected_paths, p.target_provider, p.target_url, p.target_username, p.target_password_encrypted, p.target_refresh_token_encrypted, p.target_token_expires_at, p.target_mega_session_id_encrypted, p.target_mega_master_key_encrypted, p.target_connection_identity, p.target_root, p.mail_folder_mapping, p.conflict_strategy, p.threads, p.bandwidth_mbps, p.config_fingerprint, p.status, p.total_files, p.total_directories, p.total_bytes, p.existing_file_conflicts, p.mergeable_directories, p.type_conflicts, p.unavailable_items, p.expected_skips, p.expected_renames, p.metadata_warnings, p.conflict_examples, p.error_code, p.coordinator_generation, p.coordinator_lease_until, p.worker_hash, p.ready_at, p.expires_at, p.created_at, p.updated_at
		FROM restore_previews p
		JOIN backup_jobs b ON b.id = p.backup_job_id
		WHERE p.status = 'QUEUED' ORDER BY p.created_at FOR UPDATE OF p SKIP LOCKED LIMIT 1`).Scan(
		&preview.ID, &preview.UserID, &preview.BackupJobID, &preview.BackupSnapshotID, &preview.ResourceType, &preview.RetryRestoreJobID, &preview.TargetProfileID, &preview.SelectedPaths, &preview.TargetProvider, &preview.TargetURL, &preview.TargetUsername, &preview.TargetPasswordEncrypted, &preview.TargetRefreshTokenEncrypted, &preview.TargetTokenExpiresAt, &preview.TargetMegaSessionIDEncrypted, &preview.TargetMegaMasterKeyEncrypted, &preview.TargetConnectionIdentity, &preview.TargetRoot, &preview.MailFolderMapping, &preview.ConflictStrategy, &preview.Threads, &preview.BandwidthMbps, &preview.ConfigFingerprint, &preview.Status, &preview.TotalFiles, &preview.TotalDirectories, &preview.TotalBytes, &preview.ExistingFileConflicts, &preview.MergeableDirectories, &preview.TypeConflicts, &preview.UnavailableItems, &preview.ExpectedSkips, &preview.ExpectedRenames, &preview.MetadataWarnings, &preview.ConflictExamples, &preview.ErrorCode, &preview.CoordinatorGeneration, &preview.CoordinatorLeaseUntil, &preview.WorkerHash, &preview.ReadyAt, &preview.ExpiresAt, &preview.CreatedAt, &preview.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("select restore preview: %w", err)
	}
	result, err := tx.ExecContext(ctx, `UPDATE restore_previews SET status = 'RUNNING', coordinator_generation = coordinator_generation + 1, coordinator_lease_until = CURRENT_TIMESTAMP + INTERVAL '2 minutes', worker_hash = $2 WHERE id = $1 AND status = 'QUEUED'`, preview.ID, nullableStringValue(workerID))
	if err != nil {
		return nil, fmt.Errorf("claim restore preview: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return nil, fmt.Errorf("restore preview changed while claiming")
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit restore preview claim: %w", err)
	}
	preview.Status = "RUNNING"
	preview.CoordinatorGeneration++
	preview.WorkerHash = sql.NullString{String: workerID, Valid: workerID != ""}
	return preview, nil
}

func completeRestorePreviewWithStatsFencedContext(ctx context.Context, database *sql.DB, previewID string, generation int, workerID string, stats RestorePreviewStats) (bool, error) {
	if len(stats.ConflictExamples) == 0 {
		stats.ConflictExamples = json.RawMessage("[]")
	}
	result, err := database.ExecContext(ctx, `
		UPDATE restore_previews SET status = 'READY', total_files = $2, total_directories = $3, total_bytes = $4,
			existing_file_conflicts = $5, mergeable_directories = $6, type_conflicts = $7, unavailable_items = $8,
			expected_skips = $9, expected_renames = $10, metadata_warnings = $11, conflict_examples = $12,
			ready_at = CURRENT_TIMESTAMP, expires_at = CURRENT_TIMESTAMP + $13::interval, error_code = NULL,
			coordinator_lease_until = NULL, worker_hash = NULL, target_case_sensitive = $16
		WHERE id = $1 AND status = 'RUNNING' AND ($14 = 0 OR (coordinator_generation = $14 AND worker_hash IS NOT DISTINCT FROM $15))`, previewID, stats.Files, stats.Directories, stats.Bytes,
		stats.ExistingFiles, stats.MergeableDirectories, stats.TypeConflicts, stats.UnavailableItems,
		stats.ExpectedSkips, stats.ExpectedRenames, stats.MetadataWarnings, stats.ConflictExamples,
		fmt.Sprintf("%d seconds", int(restorePreviewLifetime.Seconds())), generation, nullableStringValue(workerID), stats.TargetCaseSensitive)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func failRestorePreviewFencedContext(ctx context.Context, database *sql.DB, previewID string, generation int, workerID, errorCode string) error {
	_, err := database.ExecContext(ctx, `UPDATE restore_previews SET status = 'FAILED', error_code = $2, target_password_encrypted = NULL, target_refresh_token_encrypted = NULL, target_mega_session_id_encrypted = NULL, target_mega_master_key_encrypted = NULL, coordinator_lease_until = NULL, worker_hash = NULL WHERE id = $1 AND status = 'RUNNING' AND ($3 = 0 OR (coordinator_generation = $3 AND worker_hash IS NOT DISTINCT FROM $4))`, previewID, errorCode, generation, nullableStringValue(workerID))
	return err
}

func renewRestorePreviewLeaseContext(ctx context.Context, database *sql.DB, previewID string, generation int, workerID string) (bool, error) {
	result, err := database.ExecContext(ctx, `UPDATE restore_previews SET coordinator_lease_until = CURRENT_TIMESTAMP + INTERVAL '2 minutes' WHERE id = $1 AND status = 'RUNNING' AND coordinator_generation = $2 AND worker_hash IS NOT DISTINCT FROM $3`, previewID, generation, nullableStringValue(workerID))
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func cancelRestorePreviewForOwnerContext(ctx context.Context, database *sql.DB, previewID, userID string) (bool, error) {
	result, err := database.ExecContext(ctx, `UPDATE restore_previews SET status = 'CANCELLED', error_code = 'RESTORE_PREVIEW_CANCELLED', target_password_encrypted = NULL, target_refresh_token_encrypted = NULL, target_mega_session_id_encrypted = NULL, target_mega_master_key_encrypted = NULL, coordinator_lease_until = NULL, worker_hash = NULL WHERE id = $1 AND user_id = $2 AND status IN ('QUEUED', 'RUNNING', 'READY')`, previewID, userID)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

// expireRestorePreviewsContext clears previews which can no longer be
// consumed. It is safe to run periodically from every worker.
func expireRestorePreviewsContext(ctx context.Context, database *sql.DB) error {
	_, err := database.ExecContext(ctx, `UPDATE restore_previews SET status = 'EXPIRED', target_password_encrypted = NULL, target_refresh_token_encrypted = NULL, target_mega_session_id_encrypted = NULL, target_mega_master_key_encrypted = NULL, coordinator_lease_until = NULL, worker_hash = NULL WHERE status = 'READY' AND expires_at <= CURRENT_TIMESTAMP`)
	return err
}

// recoverStaleRestorePlanningContext only recovers phases that perform no
// target mutation. Transfer items remain owned until explicit cancellation or
// future lease fencing is available, avoiding duplicate remote writes.
func recoverStaleRestorePlanningContext(ctx context.Context, database *sql.DB) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE restore_previews SET status = 'QUEUED', error_code = NULL, coordinator_lease_until = NULL, worker_hash = NULL WHERE status = 'RUNNING' AND (coordinator_lease_until < CURRENT_TIMESTAMP OR (coordinator_lease_until IS NULL AND updated_at < CURRENT_TIMESTAMP - INTERVAL '5 minutes'))`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE restore_runs SET status = 'QUEUED', error_code = NULL, coordinator_lease_until = NULL, worker_hash = NULL WHERE status = 'PLANNING' AND (coordinator_lease_until < CURRENT_TIMESTAMP OR (coordinator_lease_until IS NULL AND updated_at < CURRENT_TIMESTAMP - INTERVAL '5 minutes'))`); err != nil {
		return err
	}
	return tx.Commit()
}

func getRestorePreviewForOwnerContext(ctx context.Context, database *sql.DB, previewID, userID string) (*RestorePreview, error) {
	preview := &RestorePreview{}
	err := database.QueryRowContext(ctx, `SELECT id, user_id, backup_job_id, backup_snapshot_id, retry_restore_job_id, target_profile_id, selected_paths, target_provider, target_root, mail_folder_mapping, conflict_strategy, threads, bandwidth_mbps, config_fingerprint, status, total_files, total_directories, total_bytes, existing_file_conflicts, mergeable_directories, type_conflicts, unavailable_items, expected_skips, expected_renames, metadata_warnings, conflict_examples, error_code, ready_at, expires_at, created_at, updated_at FROM restore_previews WHERE id = $1 AND user_id = $2`, previewID, userID).Scan(
		&preview.ID, &preview.UserID, &preview.BackupJobID, &preview.BackupSnapshotID, &preview.RetryRestoreJobID, &preview.TargetProfileID, &preview.SelectedPaths, &preview.TargetProvider, &preview.TargetRoot, &preview.MailFolderMapping, &preview.ConflictStrategy, &preview.Threads, &preview.BandwidthMbps, &preview.ConfigFingerprint, &preview.Status, &preview.TotalFiles, &preview.TotalDirectories, &preview.TotalBytes, &preview.ExistingFileConflicts, &preview.MergeableDirectories, &preview.TypeConflicts, &preview.UnavailableItems, &preview.ExpectedSkips, &preview.ExpectedRenames, &preview.MetadataWarnings, &preview.ConflictExamples, &preview.ErrorCode, &preview.ReadyAt, &preview.ExpiresAt, &preview.CreatedAt, &preview.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return preview, nil
}

// consumeRestorePreviewContext turns an unexpired READY preview into the first
// queued run in one transaction. The live snapshot check intentionally happens
// here as well as during preview generation because retention or damage can
// change the repository between the two operations.
func consumeRestorePreviewContext(ctx context.Context, database *sql.DB, previewID, userID string, dataKeys RestoreDataKeys) (*RestoreJob, *RestoreRun, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin restore preview consume: %w", err)
	}
	defer tx.Rollback()

	preview := &RestorePreview{}
	err = tx.QueryRowContext(ctx, `
		SELECT id, user_id, backup_job_id, backup_snapshot_id, retry_restore_job_id, target_profile_id, selected_paths, target_provider, target_url, target_username, target_password_encrypted, target_refresh_token_encrypted, target_token_expires_at, target_mega_session_id_encrypted, target_mega_master_key_encrypted, target_connection_identity, target_root, mail_folder_mapping, conflict_strategy, threads, bandwidth_mbps, config_fingerprint, status, total_files, total_directories, total_bytes, existing_file_conflicts, mergeable_directories, type_conflicts, unavailable_items, expected_skips, expected_renames, metadata_warnings, conflict_examples, error_code, coordinator_generation, coordinator_lease_until, worker_hash, ready_at, expires_at, created_at, updated_at, target_case_sensitive
		FROM restore_previews WHERE id = $1 AND user_id = $2 FOR UPDATE`, previewID, userID).Scan(
		&preview.ID, &preview.UserID, &preview.BackupJobID, &preview.BackupSnapshotID, &preview.RetryRestoreJobID, &preview.TargetProfileID, &preview.SelectedPaths, &preview.TargetProvider, &preview.TargetURL, &preview.TargetUsername, &preview.TargetPasswordEncrypted, &preview.TargetRefreshTokenEncrypted, &preview.TargetTokenExpiresAt, &preview.TargetMegaSessionIDEncrypted, &preview.TargetMegaMasterKeyEncrypted, &preview.TargetConnectionIdentity, &preview.TargetRoot, &preview.MailFolderMapping, &preview.ConflictStrategy, &preview.Threads, &preview.BandwidthMbps, &preview.ConfigFingerprint, &preview.Status, &preview.TotalFiles, &preview.TotalDirectories, &preview.TotalBytes, &preview.ExistingFileConflicts, &preview.MergeableDirectories, &preview.TypeConflicts, &preview.UnavailableItems, &preview.ExpectedSkips, &preview.ExpectedRenames, &preview.MetadataWarnings, &preview.ConflictExamples, &preview.ErrorCode, &preview.CoordinatorGeneration, &preview.CoordinatorLeaseUntil, &preview.WorkerHash, &preview.ReadyAt, &preview.ExpiresAt, &preview.CreatedAt, &preview.UpdatedAt, &preview.TargetCaseSensitive)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, ErrRestorePreviewNotFound
		}
		return nil, nil, err
	}
	if err := checkRestorePreviewStartable(preview.Status, preview.ExpiresAt); err != nil {
		return nil, nil, err
	}

	var formatVersion int
	err = tx.QueryRowContext(ctx, `
		SELECT j.format_version FROM backup_snapshots s JOIN backup_jobs j ON j.id = s.backup_job_id
		WHERE s.id = $1 AND s.backup_job_id = $2 AND j.user_id = $3 AND j.deletion_state = 'ACTIVE'
		AND s.state IN ('READY','PARTIAL') AND s.integrity_state <> 'DAMAGED'`, preview.BackupSnapshotID, preview.BackupJobID, userID).Scan(&formatVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrRestoreSnapshotUnavailable
	}
	if err != nil {
		return nil, nil, fmt.Errorf("check restore snapshot: %w", err)
	}
	format, err := backuprepo.FormatForVersion(formatVersion)
	if err != nil {
		return nil, nil, err
	}
	if format.Encrypted() && dataKeys == nil {
		return nil, nil, ErrRestoreDataKeysMissing
	}

	job := &RestoreJob{}
	if preview.RetryRestoreJobID.Valid {
		var storedFingerprint []byte
		err = tx.QueryRowContext(ctx, `
			SELECT id, user_id, backup_job_id, backup_snapshot_id, target_profile_id, selected_paths, target_provider, target_url, target_username, target_connection_identity, target_root, mail_folder_mapping, conflict_strategy, threads, bandwidth_mbps, config_fingerprint, created_at, updated_at
			FROM restore_jobs WHERE id = $1 AND user_id = $2 FOR UPDATE`, preview.RetryRestoreJobID.String, userID).Scan(
			&job.ID, &job.UserID, &job.BackupJobID, &job.BackupSnapshotID, &job.TargetProfileID, &job.SelectedPaths, &job.TargetProvider, &job.TargetURL, &job.TargetUsername, &job.TargetConnectionIdentity, &job.TargetRoot, &job.MailFolderMapping, &job.ConflictStrategy, &job.Threads, &job.BandwidthMbps, &storedFingerprint, &job.CreatedAt, &job.UpdatedAt)
		if err != nil {
			return nil, nil, fmt.Errorf("load retry restore job: %w", err)
		}
		if !bytes.Equal(storedFingerprint, preview.ConfigFingerprint) {
			return nil, nil, ErrRestoreRetryMismatch
		}
		var terminal bool
		if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM restore_runs WHERE restore_job_id = $1 AND status IN ('QUEUED','PLANNING','RUNNING','VERIFYING','CANCELLING'))`, job.ID).Scan(&terminal); err != nil || !terminal {
			if err != nil {
				return nil, nil, fmt.Errorf("check retry run state: %w", err)
			}
			return nil, nil, ErrRestoreRetryActive
		}
	} else {
		err = tx.QueryRowContext(ctx, `
			INSERT INTO restore_jobs (user_id, backup_job_id, backup_snapshot_id, source_backup_ref, source_snapshot_ref, target_profile_id, selected_paths, target_provider, target_url, target_username, target_connection_identity, target_root, mail_folder_mapping, conflict_strategy, threads, bandwidth_mbps, config_fingerprint)
			VALUES ($1, $2, $3, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
			RETURNING id, user_id, backup_job_id, backup_snapshot_id, target_profile_id, selected_paths, target_provider, target_url, target_username, target_connection_identity, target_root, mail_folder_mapping, conflict_strategy, threads, bandwidth_mbps, created_at, updated_at`,
			userID, preview.BackupJobID, preview.BackupSnapshotID, preview.TargetProfileID, preview.SelectedPaths, preview.TargetProvider, preview.TargetURL, preview.TargetUsername, preview.TargetConnectionIdentity, preview.TargetRoot, preview.MailFolderMapping, preview.ConflictStrategy, preview.Threads, preview.BandwidthMbps, preview.ConfigFingerprint).Scan(
			&job.ID, &job.UserID, &job.BackupJobID, &job.BackupSnapshotID, &job.TargetProfileID, &job.SelectedPaths, &job.TargetProvider, &job.TargetURL, &job.TargetUsername, &job.TargetConnectionIdentity, &job.TargetRoot, &job.MailFolderMapping, &job.ConflictStrategy, &job.Threads, &job.BandwidthMbps, &job.CreatedAt, &job.UpdatedAt)
		if err != nil {
			return nil, nil, fmt.Errorf("create restore job: %w", err)
		}
	}
	run := &RestoreRun{}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO restore_runs (restore_job_id, generation, threads, bandwidth_mbps, target_password_encrypted, target_refresh_token_encrypted, target_token_expires_at, target_mega_session_id_encrypted, target_mega_master_key_encrypted, data_keys_encrypted, target_case_sensitive)
		VALUES ($1, COALESCE((SELECT MAX(generation) + 1 FROM restore_runs WHERE restore_job_id = $1), 1), $2, $3, $4, $5, $6, $7, $8, $9, $10)
		RETURNING id, restore_job_id, generation, status, threads, bandwidth_mbps, target_password_encrypted, target_refresh_token_encrypted, target_token_expires_at, target_mega_session_id_encrypted, target_mega_master_key_encrypted, coordinator_generation, coordinator_lease_until, worker_hash, total_files, total_bytes, processed_files, processed_bytes, failed_files, error_code, started_at, finished_at, created_at, updated_at, target_case_sensitive`,
		job.ID, preview.Threads, preview.BandwidthMbps, preview.TargetPasswordEncrypted, preview.TargetRefreshTokenEncrypted, preview.TargetTokenExpiresAt, preview.TargetMegaSessionIDEncrypted, preview.TargetMegaMasterKeyEncrypted, dataKeys, preview.TargetCaseSensitive).Scan(
		&run.ID, &run.RestoreJobID, &run.Generation, &run.Status, &run.Threads, &run.BandwidthMbps, &run.TargetPasswordEncrypted, &run.TargetRefreshTokenEncrypted, &run.TargetTokenExpiresAt, &run.TargetMegaSessionIDEncrypted, &run.TargetMegaMasterKeyEncrypted, &run.CoordinatorGeneration, &run.CoordinatorLeaseUntil, &run.WorkerHash, &run.TotalFiles, &run.TotalBytes, &run.ProcessedFiles, &run.ProcessedBytes, &run.FailedFiles, &run.ErrorCode, &run.StartedAt, &run.FinishedAt, &run.CreatedAt, &run.UpdatedAt, &run.TargetCaseSensitive)
	if err != nil {
		return nil, nil, fmt.Errorf("create restore run: %w", err)
	}
	result, err := tx.ExecContext(ctx, `UPDATE restore_previews SET status = 'CONSUMED', target_password_encrypted = NULL, target_refresh_token_encrypted = NULL, target_mega_session_id_encrypted = NULL, target_mega_master_key_encrypted = NULL WHERE id = $1 AND status = 'READY'`, preview.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("consume restore preview: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return nil, nil, errors.New("restore preview changed while consuming")
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit restore preview consume: %w", err)
	}
	return job, run, nil
}

// ExpiringOAuthRestoreRun describes an active restore run whose target OAuth token is expiring.
type ExpiringOAuthRestoreRun struct {
	RestoreRunID          string
	UserID                string
	Provider              string
	RefreshTokenEncrypted string
}

// getExpiringOAuthRestoreRuns returns active restore runs whose OAuth access tokens expire within 15 minutes.
func getExpiringOAuthRestoreRuns(database *sql.DB) ([]ExpiringOAuthRestoreRun, error) {
	rows, err := database.Query(`
		SELECT r.id, j.user_id, j.target_provider, r.target_refresh_token_encrypted
		FROM restore_runs r
		JOIN restore_jobs j ON j.id = r.restore_job_id
		WHERE r.status IN ('RUNNING', 'PLANNING', 'VERIFYING', 'WAITING_RATE_LIMIT')
		  AND r.target_refresh_token_encrypted IS NOT NULL
		  AND r.target_token_expires_at IS NOT NULL
		  AND r.target_token_expires_at <= CURRENT_TIMESTAMP + INTERVAL '15 minutes'
	`)
	if err != nil {
		return nil, fmt.Errorf("get expiring oauth restore runs: %w", err)
	}
	defer rows.Close()

	var result []ExpiringOAuthRestoreRun
	for rows.Next() {
		var e ExpiringOAuthRestoreRun
		if err := rows.Scan(&e.RestoreRunID, &e.UserID, &e.Provider, &e.RefreshTokenEncrypted); err != nil {
			return nil, fmt.Errorf("scan expiring oauth restore run: %w", err)
		}
		result = append(result, e)
	}
	return result, rows.Err()
}

// pauseRestoreRunForRateLimitContext moves a running restore into
// WAITING_RATE_LIMIT with resume_after and returns the claimed item to PENDING
// without incrementing its retry attempts. A worker that has lost the item changes
// nothing.
func pauseRestoreRunForRateLimitContext(ctx context.Context, database *sql.DB, lease Lease, runID string, resumeAfter time.Time) (bool, error) {
	if err := lease.validate(); err != nil {
		return false, err
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin restore rate-limit pause: %w", err)
	}
	defer tx.Rollback()

	utc := resumeAfter.UTC()
	res, err := tx.ExecContext(ctx, `
		UPDATE restore_runs
		SET status = 'WAITING_RATE_LIMIT',
		    resume_after = GREATEST(COALESCE(resume_after, $2), $2),
		    error_code = NULL,
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND status IN ('RUNNING', 'WAITING_RATE_LIMIT')
	`, runID, utc)
	if err != nil {
		return false, fmt.Errorf("pause restore run for rate limit: %w", err)
	}
	updated, err := res.RowsAffected()
	if err != nil || updated == 0 {
		return false, err
	}

	requeued, err := tx.ExecContext(ctx, `
		UPDATE restore_items
		SET status = 'PENDING',
		    next_retry_at = NULL,
		    error_code = NULL,
		    worker_hash = NULL,
		    claim_deadline = NULL,
		    updated_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND restore_run_id = $2 AND status = 'RUNNING' AND claim_epoch = $3
	`, lease.ID, runID, lease.Epoch)
	if err != nil {
		return false, fmt.Errorf("requeue rate-limited restore item: %w", err)
	}
	if held, err := requeued.RowsAffected(); err != nil || held != 1 {
		return false, err
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit restore rate-limit pause: %w", err)
	}
	return true, nil
}

// resumeDueRateLimitedRestoreRunsContext moves waiting restore runs whose
// resume_after window has elapsed back to RUNNING so workers claim pending items.
func resumeDueRateLimitedRestoreRunsContext(ctx context.Context, database *sql.DB, now time.Time) (int, error) {
	result, err := database.ExecContext(ctx, `
		UPDATE restore_runs
		SET status = 'RUNNING',
		    resume_after = NULL,
		    updated_at = CURRENT_TIMESTAMP
		WHERE status = 'WAITING_RATE_LIMIT'
		  AND resume_after IS NOT NULL
		  AND resume_after <= $1
	`, now.UTC())
	if err != nil {
		return 0, fmt.Errorf("resume due rate-limited restore runs: %w", err)
	}
	n, err := result.RowsAffected()
	return int(n), err
}
