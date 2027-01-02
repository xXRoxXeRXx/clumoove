package db

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
	"time"

	"backend/internal/backuprepo"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

var (
	// ErrBackupCatalogInvalid reports a decrypted catalog copy whose records
	// contradict each other or the limits of the catalog.
	ErrBackupCatalogInvalid = errors.New("backup catalog copy has invalid records")
	// ErrBackupRepositoryExists reports a repository that the user has
	// already imported.
	ErrBackupRepositoryExists = errors.New("backup repository is already imported")
	// ErrBackupImportTooLarge reports a catalog that exceeds what one user may
	// import in total.
	ErrBackupImportTooLarge  = errors.New("imported backup catalogs are too large")
	errBackupImportClaimLost = errors.New("backup import is no longer active")
)

// BackupCatalogRecord is one record of a catalog copy. Exactly one field is set.
// Records come in the order of the fields, and items follow their snapshot. They
// refer to packs and blocks by their position, so a copy cannot refer to anything
// outside itself. The field names are part of the stored format.
//
// The number of blocks in one record is limited. MoreBlocks continues the list of
// the item before it.
type BackupCatalogRecord struct {
	Job      *BackupCatalogJob      `json:"job,omitempty"`
	Key      *BackupCatalogKey      `json:"key,omitempty"`
	Pack     *BackupCatalogPack     `json:"pack,omitempty"`
	Block    *BackupCatalogBlock    `json:"block,omitempty"`
	Snapshot *BackupCatalogSnapshot `json:"snapshot,omitempty"`
	Item     *BackupCatalogItem     `json:"item,omitempty"`

	MoreBlocks []int `json:"more_blocks,omitempty"`
}

// BackupCatalogSizeLimit bounds a catalog copy, and all catalogs that one user
// has imported. The user who imports a copy could have made it, and all users
// share the database. A size adds up the text of the records and a fixed amount for
// each row, so it exceeds the JSON text and is close to the space in the database.
const BackupCatalogSizeLimit = 4 << 30

const (
	catalogRowSize      = 256
	catalogBlockRefSize = 128
	// A new block can need a pack and a data key of its own.
	catalogPackSize     = 128
	catalogKeySize      = 128
	catalogSnapshotSize = 1024

	maxRecordBlocks = 50_000
	maxImportedKeys = 1_000_000
)

// size must not exceed what the export assumes in selectCatalogSnapshots.
func (r BackupCatalogRecord) size() int64 {
	size := catalogBlockRefSize * len(r.MoreBlocks)
	switch {
	case r.Job != nil:
		size += catalogRowSize + len(r.Job.ResourceType)
		for _, selected := range r.Job.SelectedPaths {
			size += len(selected) + 8
		}
	case r.Key != nil:
		size += catalogKeySize
	case r.Pack != nil:
		size += catalogPackSize
	case r.Block != nil:
		size += catalogRowSize
	case r.Snapshot != nil:
		size += catalogSnapshotSize
		for _, root := range r.Snapshot.SelectedRoots {
			size += len(root) + 8
		}
	case r.Item != nil:
		size += catalogRowSize + len(r.Item.Path) + len(r.Item.Metadata) + len(r.Item.ErrorCode) + catalogBlockRefSize*len(r.Item.Blocks)
	}
	return int64(size)
}

// BackupCatalogJob describes the backup. It holds no connection data.
type BackupCatalogJob struct {
	SourceProvider string   `json:"source_provider"`
	ResourceType   string   `json:"resource_type,omitempty"`
	SelectedPaths  []string `json:"selected_paths"`
}

// BackupCatalogKey is a data key, wrapped with the public key of the repository.
type BackupCatalogKey struct {
	ID      string `json:"id"`
	Wrapped []byte `json:"wrapped"`
}

// BackupCatalogPack is a pack. Its path follows from the checksum.
type BackupCatalogPack struct {
	SHA256 []byte `json:"sha256"`
	Size   int64  `json:"size"`
}

// BackupCatalogBlock is an encrypted block in a pack.
type BackupCatalogBlock struct {
	Pack          int    `json:"pack"`
	Offset        int64  `json:"offset"`
	Length        int    `json:"length"`
	PlaintextSize int    `json:"size"`
	SHA256        []byte `json:"sha256"`
	PackBlockID   []byte `json:"id"`
	DataKeyID     string `json:"key"`
}

// BackupCatalogSnapshot is a visible, undamaged snapshot.
type BackupCatalogSnapshot struct {
	State           string    `json:"state"`
	CreatedAt       time.Time `json:"created_at"`
	SelectedRoots   []string  `json:"selected_roots"`
	TotalFiles      int       `json:"total_files"`
	TotalDirs       int       `json:"total_dirs"`
	TotalBytes      int64     `json:"total_bytes"`
	OmittedUnstable int       `json:"omitted_unstable,omitempty"`
	OmittedError    int       `json:"omitted_error,omitempty"`
}

// BackupCatalogItem is a file or directory of the snapshot before it.
type BackupCatalogItem struct {
	Path      string          `json:"path"`
	IsDir     bool            `json:"dir,omitempty"`
	Size      int64           `json:"size,omitempty"`
	Mtime     *time.Time      `json:"mtime,omitempty"`
	Metadata  json.RawMessage `json:"metadata,omitempty"`
	SHA256    []byte          `json:"sha256,omitempty"`
	State     string          `json:"state"`
	ErrorCode string          `json:"error_code,omitempty"`
	Blocks    []int           `json:"blocks,omitempty"`
}

// BackupImportCopy is a catalog copy that an import may read.
type BackupImportCopy struct {
	Sequence int64 `json:"sequence"`
	// KeyEncrypted is the key of the copy, encrypted with ENCRYPTION_SECRET_KEY.
	KeyEncrypted string `json:"key_encrypted"`
}

// BackupImportCopies are the usable copies of a repository, newest first.
type BackupImportCopies []BackupImportCopy

func (c BackupImportCopies) Value() (driver.Value, error) {
	if c == nil {
		return nil, nil
	}
	return json.Marshal([]BackupImportCopy(c))
}

func (c *BackupImportCopies) Scan(value any) error {
	*c = nil
	switch data := value.(type) {
	case nil:
		return nil
	case []byte:
		return json.Unmarshal(data, (*[]BackupImportCopy)(c))
	default:
		return fmt.Errorf("unsupported backup import copies type %T", value)
	}
}

// visibleUndamagedSnapshot holds for a snapshot s that belongs in a catalog copy.
const visibleUndamagedSnapshot = `s.state IN ('READY', 'PARTIAL') AND s.integrity_state <> 'DAMAGED'`

// restorableSnapshot is one that fits into the copy: $2 holds the selected IDs.
const restorableSnapshot = `s.backup_job_id = $1 AND s.id = ANY($2::uuid[])`

const restorableBlocks = `
	SELECT b.* FROM backup_blocks b
	WHERE b.backup_job_id = $1 AND EXISTS (
		SELECT 1 FROM backup_snapshot_item_blocks ib
		JOIN backup_snapshot_items i ON i.id = ib.backup_snapshot_item_id
		JOIN backup_snapshots s ON s.id = i.backup_snapshot_id
		WHERE ib.backup_block_id = b.id AND ` + restorableSnapshot + `
	)`

// selectCatalogSnapshots returns the newest visible, undamaged snapshots whose
// catalog stays within the limit, and how many older ones do not fit.
func selectCatalogSnapshots(ctx context.Context, tx *sql.Tx, jobID string, limit int64) (selected []string, omitted int, err error) {
	// Each block counts for the newest snapshot that uses it.
	err = eachRow(ctx, tx, `
		WITH snap AS (
			SELECT s.id, s.selected_roots, row_number() OVER (ORDER BY s.created_at DESC, s.id DESC) AS position
			FROM backup_snapshots s WHERE s.backup_job_id = $1 AND `+visibleUndamagedSnapshot+`
		), items AS (
			SELECT snap.position, SUM($3 + octet_length(to_json(i.relative_path)::text) + COALESCE(octet_length(i.metadata::text), 0) + COALESCE(octet_length(i.error_code), 0)) AS size
			FROM snap JOIN backup_snapshot_items i ON i.backup_snapshot_id = snap.id GROUP BY snap.position
		), uses AS (
			SELECT ib.backup_block_id, snap.position, COUNT(*) AS refs
			FROM snap JOIN backup_snapshot_items i ON i.backup_snapshot_id = snap.id
			JOIN backup_snapshot_item_blocks ib ON ib.backup_snapshot_item_id = i.id GROUP BY ib.backup_block_id, snap.position
		), refs AS (
			SELECT position, SUM(refs) * $4 AS size FROM uses GROUP BY position
		), blocks AS (
			SELECT position, COUNT(*) * $5 AS size FROM (SELECT MIN(position) AS position FROM uses GROUP BY backup_block_id) first GROUP BY position
		)
		SELECT snap.id, SUM($6 + 8 * jsonb_array_length(snap.selected_roots) + octet_length(snap.selected_roots::text)
			+ COALESCE(items.size, 0) + COALESCE(refs.size, 0) + COALESCE(blocks.size, 0)) OVER (ORDER BY snap.position) <= $2
		FROM snap LEFT JOIN items USING (position) LEFT JOIN refs USING (position) LEFT JOIN blocks USING (position)
		ORDER BY snap.position`, func(rows *sql.Rows) error {
		var id string
		var fits bool
		if err := rows.Scan(&id, &fits); err != nil {
			return err
		}
		if fits {
			selected = append(selected, id)
		} else {
			omitted++
		}
		return nil
	}, jobID, limit, catalogRowSize, catalogBlockRefSize, catalogRowSize+catalogPackSize+catalogKeySize, catalogSnapshotSize)
	return selected, omitted, err
}

// exportBackupCatalogContext emits everything that a restore needs to know about
// the visible, undamaged snapshots of an encrypted job, as of one moment. It
// leaves out the oldest snapshots if the copy would exceed the limit of an import,
// and returns their number. The order is fixed, so equal catalogs give equal
// records.
func exportBackupCatalogContext(ctx context.Context, database *sql.DB, jobID string, limit int64, emit func(BackupCatalogRecord) error) (int, error) {
	tx, err := database.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// The margin covers the record of the job.
	selected, omitted, err := selectCatalogSnapshots(ctx, tx, jobID, limit-limit/16)
	if err != nil {
		return 0, fmt.Errorf("select backup snapshots: %w", err)
	}
	return omitted, exportSnapshots(ctx, tx, jobID, pq.Array(selected), emit)
}

func exportSnapshots(ctx context.Context, tx *sql.Tx, jobID string, selected any, emit func(BackupCatalogRecord) error) error {

	job := &BackupCatalogJob{}
	var resourceType string
	var selectedPaths StringArray
	if err := tx.QueryRowContext(ctx, `SELECT source_provider, resource_type, selected_paths FROM backup_jobs WHERE id = $1`, jobID).Scan(&job.SourceProvider, &resourceType, &selectedPaths); err != nil {
		return fmt.Errorf("export backup job: %w", err)
	}
	if resourceType != "" && resourceType != DefaultBackupResourceType {
		job.ResourceType = resourceType
	}
	job.SelectedPaths = selectedPaths
	if err := emit(BackupCatalogRecord{Job: job}); err != nil {
		return err
	}

	err := eachRow(ctx, tx, `SELECT k.id, k.wrapped_key FROM backup_data_keys k WHERE k.backup_job_id = $1 AND k.id IN (SELECT data_key_id FROM (`+restorableBlocks+`) used) ORDER BY k.id`, func(rows *sql.Rows) error {
		key := &BackupCatalogKey{}
		if err := rows.Scan(&key.ID, &key.Wrapped); err != nil {
			return err
		}
		return emit(BackupCatalogRecord{Key: key})
	}, jobID, selected)
	if err != nil {
		return fmt.Errorf("export backup data keys: %w", err)
	}

	packs := map[string]int{}
	err = eachRow(ctx, tx, `SELECT p.id, p.sha256, p.size_bytes FROM backup_packs p WHERE p.backup_job_id = $1 AND p.id IN (SELECT backup_pack_id FROM (`+restorableBlocks+`) used) ORDER BY p.id`, func(rows *sql.Rows) error {
		var id string
		pack := &BackupCatalogPack{}
		if err := rows.Scan(&id, &pack.SHA256, &pack.Size); err != nil {
			return err
		}
		packs[id] = len(packs)
		return emit(BackupCatalogRecord{Pack: pack})
	}, jobID, selected)
	if err != nil {
		return fmt.Errorf("export backup packs: %w", err)
	}

	blocks := map[uuid.UUID]int{}
	err = eachRow(ctx, tx, `SELECT b.id, b.backup_pack_id, b.payload_offset, b.payload_length, b.plaintext_size, b.sha256, b.pack_block_id, b.data_key_id FROM (`+restorableBlocks+`) b ORDER BY b.id`, func(rows *sql.Rows) error {
		var id uuid.UUID
		var packID string
		block := &BackupCatalogBlock{}
		if err := rows.Scan(&id, &packID, &block.Offset, &block.Length, &block.PlaintextSize, &block.SHA256, &block.PackBlockID, &block.DataKeyID); err != nil {
			return err
		}
		block.Pack = packs[packID]
		blocks[id] = len(blocks)
		return emit(BackupCatalogRecord{Block: block})
	}, jobID, selected)
	if err != nil {
		return fmt.Errorf("export backup blocks: %w", err)
	}

	type exportedSnapshot struct {
		id     string
		record *BackupCatalogSnapshot
	}
	var snapshots []exportedSnapshot
	err = eachRow(ctx, tx, `
		SELECT s.id, s.state, s.created_at, s.selected_roots, s.total_files, s.total_dirs, s.total_bytes, s.omitted_unstable_count, s.omitted_error_count
		FROM backup_snapshots s WHERE `+restorableSnapshot+` ORDER BY s.created_at, s.id`, func(rows *sql.Rows) error {
		var id string
		var roots StringArray
		snapshot := &BackupCatalogSnapshot{}
		if err := rows.Scan(&id, &snapshot.State, &snapshot.CreatedAt, &roots, &snapshot.TotalFiles, &snapshot.TotalDirs, &snapshot.TotalBytes, &snapshot.OmittedUnstable, &snapshot.OmittedError); err != nil {
			return err
		}
		snapshot.SelectedRoots = roots
		snapshots = append(snapshots, exportedSnapshot{id, snapshot})
		return nil
	}, jobID, selected)
	if err != nil {
		return fmt.Errorf("export backup snapshots: %w", err)
	}
	for _, snapshot := range snapshots {
		if err := emit(BackupCatalogRecord{Snapshot: snapshot.record}); err != nil {
			return err
		}
		if err := exportSnapshotItems(ctx, tx, snapshot.id, blocks, emit); err != nil {
			return fmt.Errorf("export backup snapshot items: %w", err)
		}
	}
	return nil
}

func exportSnapshotItems(ctx context.Context, tx *sql.Tx, snapshotID string, blocks map[uuid.UUID]int, emit func(BackupCatalogRecord) error) error {
	var current *BackupCatalogItem
	var currentID uuid.UUID
	var record BackupCatalogRecord
	flush := func() error {
		if current == nil {
			return nil
		}
		return emit(record)
	}
	err := eachRow(ctx, tx, `
		SELECT i.id, i.relative_path, i.is_dir, i.size_bytes, i.mtime, i.metadata, i.file_sha256, i.state, COALESCE(i.error_code, ''), ib.backup_block_id
		FROM backup_snapshot_items i LEFT JOIN backup_snapshot_item_blocks ib ON ib.backup_snapshot_item_id = i.id
		WHERE i.backup_snapshot_id = $1 ORDER BY i.id, ib.ordinal`, func(rows *sql.Rows) error {
		var id uuid.UUID
		var blockID uuid.NullUUID
		var mtime sql.NullTime
		var metadata []byte
		item := &BackupCatalogItem{}
		if err := rows.Scan(&id, &item.Path, &item.IsDir, &item.Size, &mtime, &metadata, &item.SHA256, &item.State, &item.ErrorCode, &blockID); err != nil {
			return err
		}
		if current == nil || id != currentID {
			if err := flush(); err != nil {
				return err
			}
			if mtime.Valid {
				item.Mtime = &mtime.Time
			}
			item.Metadata = metadata
			current, currentID = item, id
			record = BackupCatalogRecord{Item: item}
		}
		if blockID.Valid {
			position, found := blocks[blockID.UUID]
			if !found {
				return errors.New("snapshot item refers to an unknown block")
			}
			if list := record.blockList(); len(*list) < maxRecordBlocks {
				*list = append(*list, position)
				return nil
			}
			if err := emit(record); err != nil {
				return err
			}
			record = BackupCatalogRecord{MoreBlocks: []int{position}}
		}
		return nil
	}, snapshotID)
	if err != nil {
		return err
	}
	return flush()
}

func (r *BackupCatalogRecord) blockList() *[]int {
	if r.Item != nil {
		return &r.Item.Blocks
	}
	return &r.MoreBlocks
}

func eachRow(ctx context.Context, tx *sql.Tx, query string, scan func(*sql.Rows) error, args ...any) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// BackupCatalogCopy describes the last catalog copy at the target of a job.
type BackupCatalogCopy struct {
	Sequence int64
	// ContentHash covers the records and the protected private key.
	ContentHash      []byte
	OmittedSnapshots int
}

// getBackupCatalogCopyContext returns the last copy, and whether the job has
// anything that belongs in one.
func getBackupCatalogCopyContext(ctx context.Context, database *sql.DB, jobID string) (last BackupCatalogCopy, restorable bool, err error) {
	err = database.QueryRowContext(ctx, `
		SELECT j.catalog_copy_sequence, j.catalog_copy_hash, j.catalog_copy_omitted,
			EXISTS (SELECT 1 FROM backup_snapshots s WHERE s.backup_job_id = j.id AND `+visibleUndamagedSnapshot+`)
		FROM backup_jobs j WHERE j.id = $1`, jobID).Scan(&last.Sequence, &last.ContentHash, &last.OmittedSnapshots, &restorable)
	return last, restorable, err
}

func recordBackupCatalogCopyContext(ctx context.Context, database *sql.DB, jobID string, stored BackupCatalogCopy) error {
	_, err := database.ExecContext(ctx, `UPDATE backup_jobs SET catalog_copy_sequence = $2, catalog_copy_hash = $3, catalog_copy_omitted = $4, catalog_copied_at = CURRENT_TIMESTAMP WHERE id = $1 AND catalog_copy_sequence < $2`,
		jobID, stored.Sequence, stored.ContentHash, stored.OmittedSnapshots)
	return err
}

// confirmBackupCatalogCopiesContext notes that every copy at the target uses the
// given protected private key, unless the passphrase was changed again.
func confirmBackupCatalogCopiesContext(ctx context.Context, database *sql.DB, jobID string, privateKey []byte) error {
	_, err := database.ExecContext(ctx, `UPDATE backup_jobs SET catalog_copy_outdated_at = NULL WHERE id = $1 AND encrypted_private_key = $2 AND catalog_copy_outdated_at IS NOT NULL`, jobID, privateKey)
	return err
}

// CreateBackupImportParams describes a repository to import.
type CreateBackupImportParams struct {
	UserID       string
	Target       BackupConnectionSnapshot
	TargetDir    string
	RepositoryID string
	KeyPair      backuprepo.KeyPair
	Copies       BackupImportCopies
}

// createBackupImportContext inserts a job without a source and a schedule.
func createBackupImportContext(ctx context.Context, database *sql.DB, p CreateBackupImportParams) (string, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	private := p.KeyPair.Private
	var id string
	err = tx.QueryRowContext(ctx, `
		INSERT INTO backup_jobs (user_id, target_profile_id, target_url, target_username, target_password_encrypted, target_refresh_token_encrypted,
			target_token_expires_at, target_mega_session_id_encrypted, target_mega_master_key_encrypted, target_provider, target_dir, repository_id, repository_root,
			format_version, encryption_public_key, encrypted_private_key, private_key_salt, private_key_kdf_time, private_key_kdf_memory_kib, private_key_kdf_threads,
			imported, import_copies, status, source_url, source_username, source_password_encrypted, source_provider, cron_expression, timezone)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::uuid, $11 || '/.clumoove-backup/' || $12::uuid::text,
			$13, $14, $15, $16, $17, $18, $19, TRUE, $20, 'IMPORTING', '', '', '', '', '', 'UTC')
		ON CONFLICT (user_id, repository_id) WHERE imported DO NOTHING RETURNING id`,
		p.UserID, p.Target.ProfileID, p.Target.URL, p.Target.Username, p.Target.PasswordEncrypted, p.Target.RefreshTokenEncrypted,
		p.Target.TokenExpiresAt, p.Target.MegaSessionIDEncrypted, p.Target.MegaMasterKeyEncrypted, p.Target.Provider, p.TargetDir, p.RepositoryID,
		backuprepo.FormatVersionEncrypted, p.KeyPair.PublicKey, private.Ciphertext, private.Salt, private.KDF.Time, private.KDF.MemoryKiB, private.KDF.Threads, p.Copies).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrBackupRepositoryExists
	}
	if err != nil {
		return "", fmt.Errorf("insert imported backup: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO backup_maintenance (backup_job_id, kind) VALUES ($1, 'IMPORT')`, id); err != nil {
		return "", fmt.Errorf("queue backup import: %w", err)
	}
	return id, tx.Commit()
}

func getBackupImportCopiesContext(ctx context.Context, database *sql.DB, jobID string) (BackupImportCopies, error) {
	var copies BackupImportCopies
	err := database.QueryRowContext(ctx, `SELECT import_copies FROM backup_jobs WHERE id = $1 AND status = 'IMPORTING'`, jobID).Scan(&copies)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return copies, err
}

// importClaimHeld fences an import: the job still waits for it, and the caller
// still holds the maintenance claim $2 with the generation $3.
const importClaimHeld = `id = $1 AND status = 'IMPORTING' AND EXISTS (
	SELECT 1 FROM backup_maintenance m WHERE m.id = $2 AND m.backup_job_id = $1 AND m.kind = 'IMPORT' AND m.state = 'RUNNING' AND m.coordinator_generation = $3)`

func failBackupImportContext(ctx context.Context, database *sql.DB, lease Lease, jobID, errorCode string) error {
	if err := lease.validate(); err != nil {
		return err
	}
	_, err := database.ExecContext(ctx, `UPDATE backup_jobs SET status = 'IMPORT_FAILED', error_code = $4, import_copies = NULL WHERE `+importClaimHeld, jobID, lease.ID, lease.Epoch, errorCode)
	return err
}

func importBackupCatalogContext(ctx context.Context, database *sql.DB, lease Lease, jobID string, limit int64, next func(*BackupCatalogRecord) error) error {
	if err := lease.validate(); err != nil {
		return err
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	i := &catalogImport{ctx: ctx, tx: tx, jobID: jobID, limit: limit, keys: map[string]bool{}, packIDs: uuid.New(), blockIDs: uuid.New()}
	var userID string
	if err := tx.QueryRowContext(ctx, `SELECT repository_root, user_id FROM backup_jobs WHERE id = $1 AND status = 'IMPORTING'`, jobID).Scan(&i.root, &userID); err != nil {
		return err
	}
	// Imports of one user run one after the other, so that each sees the size of
	// the others.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('backup-import:' || $1, 0))`, userID); err != nil {
		return err
	}
	var used int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(import_size), 0) FROM backup_jobs WHERE user_id = $1`, userID).Scan(&used); err != nil {
		return err
	}
	i.limit -= used
	for {
		var record BackupCatalogRecord
		if err := next(&record); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return err
		}
		if err := i.add(record); err != nil {
			return importError(err)
		}
	}
	if err := errors.Join(i.finishItem(), i.flush()); err != nil {
		return importError(err)
	}
	if i.job == nil {
		return ErrBackupCatalogInvalid
	}
	latest := i.latest
	if latest == nil {
		latest = &BackupCatalogSnapshot{}
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE backup_jobs SET status = 'IMPORTED', import_copies = NULL, error_code = NULL, source_provider = $4, resource_type = $12, selected_paths = $5, run_generation = $6,
			total_files = $7, total_bytes = $8, processed_files = $7, processed_bytes = $8, last_run_at = $9, last_run_status = $10, import_size = $11
		WHERE `+importClaimHeld, jobID, lease.ID, lease.Epoch, i.job.SourceProvider, StringArray(i.job.SelectedPaths), i.snapshots,
		latest.TotalFiles, latest.TotalBytes, sql.NullTime{Time: latest.CreatedAt, Valid: i.latest != nil}, sql.NullString{String: runStateOf(latest.State), Valid: i.latest != nil}, i.size, i.jobResourceType)
	if err != nil {
		return importError(err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.Join(errBackupImportClaimLost, err)
	}
	return tx.Commit()
}

// importError tells records that the database refuses from its other errors.
func importError(err error) error {
	var refused *pq.Error
	if errors.As(err, &refused) && (refused.Code.Class() == "22" || refused.Code.Class() == "23") {
		return fmt.Errorf("%w: %s", ErrBackupCatalogInvalid, refused.Code.Name())
	}
	return err
}

func runStateOf(snapshotState string) string {
	if snapshotState == "PARTIAL" {
		return "PARTIAL"
	}
	return "COMPLETED"
}

// catalogImport writes records in batches. The user who imports a copy could
// have made it, so nothing in it is trusted: every row gets a new ID and belongs
// to the importing job, and references are positions within the copy.
type catalogImport struct {
	ctx   context.Context
	tx    *sql.Tx
	jobID string
	root  string

	stage           int
	job             *BackupCatalogJob
	jobResourceType string
	keys            map[string]bool
	limit           int64
	size            int64
	pending         int64
	packIDs         uuid.UUID
	blockIDs        uuid.UUID
	packs           []int32 // sizes
	blocks          []int32 // plaintext sizes
	item            *importedItem
	snapshots       int
	snapshot        string
	latest          *BackupCatalogSnapshot

	keyRows, packRows, blockRows, itemRows, itemBlockRows [][]any
}

// importedItem is the last item, whose list of blocks may go on.
type importedItem struct {
	id      string
	source  *BackupCatalogItem
	ordinal int
	size    int64
}

// A batch ends with either limit, so that large rows do not pile up in memory.
const (
	importBatchRows = 5000
	importBatchSize = 8 << 20
)

// positionID derives the ID of a pack or block from its position, which saves the
// memory for a list. The first half of the base is random for each import.
func positionID(base uuid.UUID, position int) uuid.UUID {
	binary.BigEndian.PutUint64(base[8:], uint64(position))
	return base
}

func (i *catalogImport) add(record BackupCatalogRecord) error {
	// Records that refer to others come after them, so that each reference can
	// be checked at once and flush can write the tables in a fixed order.
	stage := 0
	for position, set := range []bool{record.Job != nil, record.Key != nil, record.Pack != nil, record.Block != nil, record.Snapshot != nil || record.Item != nil || record.MoreBlocks != nil} {
		if set {
			stage = position + 1
		}
	}
	if stage == 0 || stage < i.stage || (stage == 1) != (i.stage == 0) {
		return ErrBackupCatalogInvalid
	}
	i.stage = stage
	size := record.size()
	i.size += size
	i.pending += size
	if i.size > i.limit {
		return ErrBackupImportTooLarge
	}
	var err error
	switch {
	case record.Job != nil:
		err = i.addJob(record.Job)
	case record.Key != nil:
		err = i.addKey(record.Key)
	case record.Pack != nil:
		err = i.addPack(record.Pack)
	case record.Block != nil:
		err = i.addBlock(record.Block)
	case record.Snapshot != nil:
		err = i.addSnapshot(record.Snapshot)
	case record.Item != nil:
		err = i.addItem(record.Item)
	default:
		err = i.addItemBlocks(record.MoreBlocks)
	}
	if err != nil {
		return err
	}
	if len(i.keyRows)+len(i.packRows)+len(i.blockRows)+len(i.itemRows)+len(i.itemBlockRows) >= importBatchRows || i.pending >= importBatchSize {
		return i.flush()
	}
	return nil
}

var providerNamePattern = regexp.MustCompile(`^[a-z0-9_-]{1,40}$`)
var itemErrorCodePattern = regexp.MustCompile(`^[A-Z0-9_]{1,100}$`)

func (i *catalogImport) addJob(job *BackupCatalogJob) error {
	if !providerNamePattern.MatchString(job.SourceProvider) {
		return ErrBackupCatalogInvalid
	}
	for _, selected := range job.SelectedPaths {
		if strings.ContainsRune(selected, 0) {
			return ErrBackupCatalogInvalid
		}
	}
	resourceType := job.ResourceType
	if resourceType == "" {
		resourceType = DefaultBackupResourceType
	}
	if resourceType != DefaultBackupResourceType && resourceType != MailBackupResourceType {
		return ErrBackupCatalogInvalid
	}
	i.job = job
	i.jobResourceType = resourceType
	return nil
}

func (i *catalogImport) addKey(key *BackupCatalogKey) error {
	id, err := uuid.Parse(key.ID)
	if err != nil || id.String() != key.ID || len(key.Wrapped) == 0 || len(key.Wrapped) > 1024 || len(i.keys) >= maxImportedKeys {
		return ErrBackupCatalogInvalid
	}
	i.keys[key.ID] = true
	i.keyRows = append(i.keyRows, []any{key.ID, i.jobID, key.Wrapped})
	return nil
}

func (i *catalogImport) addPack(pack *BackupCatalogPack) error {
	if len(pack.SHA256) != sha256.Size || pack.Size <= 0 || pack.Size > backuprepo.MaxPackSize {
		return ErrBackupCatalogInvalid
	}
	id := positionID(i.packIDs, len(i.packs))
	i.packs = append(i.packs, int32(pack.Size))
	i.packRows = append(i.packRows, []any{id.String(), i.jobID, path.Join(i.root, "packs", hex.EncodeToString(pack.SHA256)+".pack"), pack.SHA256, pack.Size, "READY"})
	return nil
}

func (i *catalogImport) addBlock(block *BackupCatalogBlock) error {
	format, err := backuprepo.FormatForVersion(int(backuprepo.FormatVersionEncrypted))
	if err != nil {
		return err
	}
	if block.Pack < 0 || block.Pack >= len(i.packs) || !i.keys[block.DataKeyID] || len(block.SHA256) != sha256.Size || len(block.PackBlockID) != len(backuprepo.BlockID{}) ||
		block.PlaintextSize < 1 || block.PlaintextSize > backuprepo.BlockSize || block.Length != format.PayloadLength(block.PlaintextSize) ||
		block.Offset < 0 || block.Offset > int64(i.packs[block.Pack])-int64(block.Length) {
		return ErrBackupCatalogInvalid
	}
	id := positionID(i.blockIDs, len(i.blocks))
	i.blocks = append(i.blocks, int32(block.PlaintextSize))
	i.blockRows = append(i.blockRows, []any{id.String(), i.jobID, block.SHA256, block.PlaintextSize, positionID(i.packIDs, block.Pack).String(), block.Offset, block.Length, block.PackBlockID, block.DataKeyID})
	return nil
}

func (i *catalogImport) addSnapshot(snapshot *BackupCatalogSnapshot) error {
	if (snapshot.State != "READY" && snapshot.State != "PARTIAL") || snapshot.CreatedAt.IsZero() {
		return ErrBackupCatalogInvalid
	}
	// The items before belong to the previous snapshot.
	if err := errors.Join(i.finishItem(), i.flush()); err != nil {
		return err
	}
	i.snapshots++
	if i.latest == nil || snapshot.CreatedAt.After(i.latest.CreatedAt) {
		i.latest = snapshot
	}
	var runID string
	if err := i.tx.QueryRowContext(i.ctx, `
		INSERT INTO backup_runs (backup_job_id, generation, trigger, state, total_files, total_bytes, processed_files, processed_bytes, failed_files, format_checked, started_at, finished_at, created_at)
		VALUES ($1, $2, 'manual', $3, $4, $5, $4, $5, $6, TRUE, $7, $7, $7) RETURNING id`,
		i.jobID, i.snapshots, runStateOf(snapshot.State), snapshot.TotalFiles, snapshot.TotalBytes, snapshot.OmittedError, snapshot.CreatedAt).Scan(&runID); err != nil {
		return fmt.Errorf("import backup run: %w", err)
	}
	if err := i.tx.QueryRowContext(i.ctx, `
		INSERT INTO backup_snapshots (backup_job_id, backup_run_id, state, selected_roots, total_files, total_dirs, total_bytes, omitted_unstable_count, omitted_error_count, integrity_state, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'VALID', $10) RETURNING id`,
		i.jobID, runID, snapshot.State, StringArray(snapshot.SelectedRoots), snapshot.TotalFiles, snapshot.TotalDirs, snapshot.TotalBytes, snapshot.OmittedUnstable, snapshot.OmittedError, snapshot.CreatedAt).Scan(&i.snapshot); err != nil {
		return fmt.Errorf("import backup snapshot: %w", err)
	}
	return nil
}

// addItemBlocks appends blocks to the last item.
func (i *catalogImport) addItemBlocks(positions []int) error {
	if len(positions) == 0 {
		return nil
	}
	if i.item == nil || i.item.source.IsDir || len(positions) > maxRecordBlocks {
		return ErrBackupCatalogInvalid
	}
	for _, position := range positions {
		if position < 0 || position >= len(i.blocks) {
			return ErrBackupCatalogInvalid
		}
		i.item.size += int64(i.blocks[position])
		i.itemBlockRows = append(i.itemBlockRows, []any{i.item.id, i.item.ordinal, positionID(i.blockIDs, position).String()})
		i.item.ordinal++
	}
	return nil
}

// finishItem checks the last item once its list of blocks is complete.
func (i *catalogImport) finishItem() error {
	item := i.item
	i.item = nil
	if item != nil && item.source.State == "AVAILABLE" && item.size != item.source.Size {
		return ErrBackupCatalogInvalid
	}
	return nil
}

func (i *catalogImport) addItem(item *BackupCatalogItem) error {
	if err := i.finishItem(); err != nil {
		return err
	}
	if i.snapshot == "" || strings.ContainsRune(item.Path, 0) {
		return ErrBackupCatalogInvalid
	}
	if _, err := NormalizeBackupSnapshotPath(item.Path); err != nil {
		return ErrBackupCatalogInvalid
	}
	if item.IsDir != (item.SHA256 == nil) {
		return ErrBackupCatalogInvalid
	}
	if bytes.ContainsRune(item.Metadata, 0) {
		return ErrBackupCatalogInvalid
	}
	if i.jobResourceType == MailBackupResourceType && !item.IsDir {
		if err := validateImportedMailMetadata(item.Metadata, item.State == "AVAILABLE"); err != nil {
			return err
		}
	}
	id := uuid.New().String()
	i.item = &importedItem{id: id, source: item}
	if err := i.addItemBlocks(item.Blocks); err != nil {
		return err
	}
	var mtime, metadata, errorCode any
	if item.Mtime != nil {
		mtime = *item.Mtime
	}
	if len(item.Metadata) > 0 {
		metadata = string(item.Metadata)
	}
	if itemErrorCodePattern.MatchString(item.ErrorCode) {
		errorCode = item.ErrorCode
	}
	var hash any
	if item.SHA256 != nil {
		hash = item.SHA256
	}
	i.itemRows = append(i.itemRows, []any{id, i.snapshot, item.Path, item.IsDir, item.Size, mtime, metadata, hash, item.State, errorCode})
	return nil
}

func validateImportedMailMetadata(raw json.RawMessage, requireIdentity bool) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		if requireIdentity {
			return ErrBackupCatalogInvalid
		}
		return nil
	}
	if trimmed[0] != '{' {
		return ErrBackupCatalogInvalid
	}
	var meta MailSnapshotMetadata
	if err := json.Unmarshal(trimmed, &meta); err != nil {
		return ErrBackupCatalogInvalid
	}
	if requireIdentity && (meta.Folder == "" || meta.UIDValidity == 0 || meta.UID == 0) {
		return ErrBackupCatalogInvalid
	}
	for _, s := range []string{meta.Folder, meta.Mailbox, meta.MessageID, meta.Subject, meta.Sender, meta.SentDate} {
		if strings.ContainsRune(s, 0) {
			return ErrBackupCatalogInvalid
		}
	}
	for folder, label := range meta.FolderLabels {
		if strings.ContainsRune(folder, 0) || strings.ContainsRune(label, 0) {
			return ErrBackupCatalogInvalid
		}
	}
	for _, list := range [][]string{meta.Flags, meta.Keywords, meta.Labels} {
		for _, s := range list {
			if strings.ContainsRune(s, 0) {
				return ErrBackupCatalogInvalid
			}
		}
	}
	return nil
}

// flush writes the collected rows. The order satisfies the foreign keys.
func (i *catalogImport) flush() error {
	i.pending = 0
	for _, table := range []struct {
		name    string
		columns []string
		rows    *[][]any
	}{
		{"backup_data_keys", []string{"id", "backup_job_id", "wrapped_key"}, &i.keyRows},
		{"backup_packs", []string{"id", "backup_job_id", "remote_rel_path", "sha256", "size_bytes", "state"}, &i.packRows},
		{"backup_blocks", []string{"id", "backup_job_id", "sha256", "plaintext_size", "backup_pack_id", "payload_offset", "payload_length", "pack_block_id", "data_key_id"}, &i.blockRows},
		{"backup_snapshot_items", []string{"id", "backup_snapshot_id", "relative_path", "is_dir", "size_bytes", "mtime", "metadata", "file_sha256", "state", "error_code"}, &i.itemRows},
		{"backup_snapshot_item_blocks", []string{"backup_snapshot_item_id", "ordinal", "backup_block_id"}, &i.itemBlockRows},
	} {
		if err := copyRows(i.ctx, i.tx, table.name, table.columns, *table.rows); err != nil {
			return fmt.Errorf("import %s: %w", table.name, err)
		}
		*table.rows = (*table.rows)[:0]
	}
	return nil
}

func copyRows(ctx context.Context, tx *sql.Tx, table string, columns []string, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	statement, err := tx.PrepareContext(ctx, pq.CopyIn(table, columns...))
	if err != nil {
		return err
	}
	defer statement.Close()
	for _, row := range rows {
		if _, err := statement.ExecContext(ctx, row...); err != nil {
			return err
		}
	}
	_, err = statement.ExecContext(ctx)
	return err
}
