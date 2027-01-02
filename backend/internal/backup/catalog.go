package backup

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"slices"

	"backend/internal/backuprepo"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/observability"
)

const (
	// maxCatalogContent and maxCatalogFile bound what an export writes and an
	// import reads. The user chooses the target, so its contents are not trusted.
	// The database keeps the content below its own limit, and compression makes a
	// file at most slightly larger than its content.
	maxCatalogContent = db.BackupCatalogSizeLimit + 64<<20
	maxCatalogFile    = maxCatalogContent + 64<<20
	// maxCatalogRecord bounds the memory for one record.
	maxCatalogRecord = 4 << 20

	// maxImportCopies is how many copies a repository keeps: the last one, and
	// the one before in case the last one is damaged.
	maxImportCopies = 2
	// maxImportAttempts ends an import after about ten minutes without success.
	maxImportAttempts = 20

	codeImportDamaged  = "BACKUP_IMPORT_DAMAGED"
	codeImportFailed   = "BACKUP_IMPORT_FAILED"
	codeImportOutdated = "BACKUP_IMPORT_OUTDATED"
	codeImportTooLarge = "BACKUP_IMPORT_TOO_LARGE"
)

// errCatalogCopyGone reports a copy that was deleted since the import began,
// usually because its installation has stored newer ones.
var errCatalogCopyGone = errors.New("backup catalog copy no longer exists")

// catalogReadTarget is what finding and reading catalog copies takes.
type catalogReadTarget interface {
	backupTargetLister
	StreamDownload(ctx context.Context, resourceType, path string) (io.ReadCloser, error)
}

type catalogDeleterTarget interface {
	backupTargetLister
	packDeleterTarget
}

type maintenanceTarget interface {
	backupTargetLister
	compactionTarget
}

// catalogCopy is a file with the name of a catalog copy.
type catalogCopy struct {
	sequence int64
	path     string
}

// listCatalogCopies returns the copies in a repository, newest first. The
// directory of the repository must exist, the one of the copies need not.
func listCatalogCopies(ctx context.Context, target backupTargetLister, repositoryRoot string) ([]catalogCopy, error) {
	entries, err := target.GetDirectoryListing(ctx, "files", repositoryRoot)
	if err != nil {
		return nil, err
	}
	directory, err := repositoryPath(repositoryRoot, backuprepo.CatalogDirectory)
	if err != nil {
		return nil, err
	}
	found := false
	for _, entry := range entries {
		// Only the name counts: not every provider lists paths the way it was
		// asked for them.
		found = found || (entry.IsDir && path.Base(entry.Path) == backuprepo.CatalogDirectory)
	}
	if !found {
		return nil, nil
	}
	if entries, err = target.GetDirectoryListing(ctx, "files", directory); err != nil {
		return nil, err
	}
	var copies []catalogCopy
	for _, entry := range entries {
		name := path.Base(entry.Path)
		if sequence, ok := backuprepo.ParseCatalogName(name); ok && !entry.IsDir {
			copies = append(copies, catalogCopy{sequence, path.Join(directory, name)})
		}
	}
	slices.SortFunc(copies, func(a, b catalogCopy) int { return cmp.Compare(b.sequence, a.sequence) })
	return copies, nil
}

func readCatalogCopyHeader(ctx context.Context, target catalogReadTarget, copyPath string) (*backuprepo.CatalogHeader, error) {
	reader, err := target.StreamDownload(ctx, "files", copyPath)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return backuprepo.ReadCatalogHeader(reader)
}

// catalogCopyStore is the persistence of storing catalog copies.
type catalogCopyStore interface {
	GetBackupCatalogCopyContext(ctx context.Context, jobID string) (last db.BackupCatalogCopy, restorable bool, err error)
	GetBackupKeysContext(ctx context.Context, jobID, userID string) (*db.BackupKeys, error)
	ExportBackupCatalogContext(ctx context.Context, jobID string, emit func(db.BackupCatalogRecord) error) (omittedSnapshots int, err error)
	RecordBackupCatalogCopyContext(ctx context.Context, jobID string, stored db.BackupCatalogCopy) error
	ConfirmBackupCatalogCopiesContext(ctx context.Context, jobID string, privateKey []byte) error
}

// catalogCopier keeps the copies of a repository's catalog at its target.
type catalogCopier struct{ store catalogCopyStore }

// run writes the catalog of an encrypted repository to its target, encrypted
// with the public key, so that it can be restored without this database. The
// caller holds the repository lock and calls it before it deletes packs: until
// the new copy is stored, the last one may still need them.
//
// A copy that would equal the last one is not stored again. Otherwise a target
// that refuses deletions would fill up with every retry.
func (c catalogCopier) run(ctx context.Context, job *db.BackupJob, format backuprepo.Format, target maintenanceTarget) error {
	if !format.Encrypted() || job.DeletionState == "DELETING" {
		return nil
	}
	last, restorable, err := c.store.GetBackupCatalogCopyContext(ctx, job.ID)
	if err != nil {
		return err
	}
	if last.Sequence == 0 && !restorable {
		// There is nothing to restore, and the repository may not exist yet.
		return nil
	}
	keys, err := c.store.GetBackupKeysContext(ctx, job.ID, job.UserID)
	if err != nil {
		return err
	}
	privateKey := keys.KeyPair.Private.Ciphertext
	existing, err := listCatalogCopies(ctx, target, job.RepositoryRoot)
	if err != nil {
		return fmt.Errorf("list catalog copies: %w", err)
	}
	// After a return to an older database, the target can be ahead.
	sequence := last.Sequence + 1
	if len(existing) > 0 {
		sequence = max(sequence, existing[0].sequence+1)
	}

	// The file holds only ciphertext.
	file, err := createSpoolFile()
	if err != nil {
		return err
	}
	defer file.remove()
	hash := sha256.New()
	buffered := bufio.NewWriterSize(io.MultiWriter(file, hash), 1<<20)
	catalogVersion := backuprepo.CatalogVersionForResourceType(job.EffectiveResourceType())
	encrypted, err := backuprepo.NewCatalogWriterForVersion(buffered, job.RepositoryID, sequence, catalogVersion, keys.KeyPair)
	if err != nil {
		return err
	}
	compressed := gzip.NewWriter(encrypted)
	content := sha256.New()
	content.Write(privateKey)
	counter := &limitedWriter{remaining: maxCatalogContent}
	encoder := json.NewEncoder(io.MultiWriter(counter, content, compressed))
	encoder.SetEscapeHTML(false)
	omitted, err := c.store.ExportBackupCatalogContext(ctx, job.ID, func(record db.BackupCatalogRecord) error { return encoder.Encode(record) })
	if err != nil {
		return err
	}
	stored := db.BackupCatalogCopy{Sequence: sequence, ContentHash: content.Sum(nil), OmittedSnapshots: omitted}
	if len(existing) > 0 && existing[0].sequence == last.Sequence && bytes.Equal(stored.ContentHash, last.ContentHash) {
		return c.prune(ctx, job, target, existing[1:], 0, privateKey)
	}
	if err := errors.Join(compressed.Close(), encrypted.Close(), buffered.Flush()); err != nil {
		return fmt.Errorf("write catalog copy: %w", err)
	}
	size, err := file.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}

	remotePath, err := repositoryPath(job.RepositoryRoot, backuprepo.CatalogDirectory, backuprepo.CatalogName(sequence))
	if err != nil {
		return err
	}
	if err := target.CreateParentDirectories(ctx, "files", remotePath); err != nil {
		return err
	}
	if err := uploadCatalogCopy(ctx, target, remotePath, file, size, hash.Sum(nil)); err != nil {
		// What is left would only be deleted after the next success, and
		// repeated failures must not fill the target.
		_ = target.DeleteFile(context.WithoutCancel(ctx), "files", remotePath)
		return err
	}
	if err := c.store.RecordBackupCatalogCopyContext(ctx, job.ID, stored); err != nil {
		return err
	}
	if omitted > 0 {
		observability.Logger(ctx).Warn("backup_catalog_copy_incomplete", slog.String("backup_job_id", job.ID), slog.Int("omitted_snapshots", omitted))
	}
	return c.prune(ctx, job, target, existing, last.Sequence, privateKey)
}

// limitedWriter counts what is written and fails beyond a limit.
type limitedWriter struct{ remaining int64 }

func (w *limitedWriter) Write(data []byte) (int, error) {
	if w.remaining -= int64(len(data)); w.remaining < 0 {
		return 0, errors.New("backup catalog exceeds the size of a copy")
	}
	return len(data), nil
}

func uploadCatalogCopy(ctx context.Context, target packWriterTarget, remotePath string, content io.Reader, size int64, hash []byte) error {
	if err := target.StreamUpload(ctx, "files", remotePath, content, size); err != nil {
		return fmt.Errorf("upload catalog copy: %w", err)
	}
	reader, err := target.StreamDownload(ctx, "files", remotePath)
	if err != nil {
		return fmt.Errorf("read catalog copy back: %w", err)
	}
	defer reader.Close()
	stored := sha256.New()
	if _, err := io.Copy(stored, reader); err != nil {
		return fmt.Errorf("read catalog copy back: %w", err)
	}
	if !bytes.Equal(stored.Sum(nil), hash) {
		return errors.New("stored catalog copy differs from the original")
	}
	return nil
}

// prune deletes the copies in old, newest first, except the previous one. That
// goes as well if it accepts a passphrase that is no longer valid. If previous
// is 0, the newest usable one counts as the previous one.
//
// A copy that cannot be deleted does not fail the task: the new copy is stored, and
// the next task tries again. The job stays marked while one might accept an old
// passphrase.
func (c catalogCopier) prune(ctx context.Context, job *db.BackupJob, target maintenanceTarget, old []catalogCopy, previous int64, privateKey []byte) error {
	var failures []error
	kept := false
	for _, candidate := range old {
		if !kept && (previous == 0 || candidate.sequence == previous) {
			header, err := readCatalogCopyHeader(ctx, target, candidate.path)
			if err == nil && bytes.Equal(header.Private.Ciphertext, privateKey) {
				kept = true
				continue
			}
			if err != nil && !errors.Is(err, backuprepo.ErrCatalogDamaged) && !errors.Is(err, backuprepo.ErrUnsupportedFormat) {
				failures = append(failures, fmt.Errorf("check previous catalog copy: %w", err))
				continue
			}
		}
		if err := target.DeleteFile(ctx, "files", candidate.path); err != nil {
			failures = append(failures, fmt.Errorf("delete old catalog copy: %w", err))
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(failures) > 0 {
		observability.Logger(ctx).Warn("backup_catalog_copies_not_pruned", slog.String("backup_job_id", job.ID), slog.Int("failed", len(failures)), observability.Error(failures[0]))
		return nil
	}
	return c.store.ConfirmBackupCatalogCopiesContext(ctx, job.ID, privateKey)
}

func deleteCatalogCopies(ctx context.Context, target catalogDeleterTarget, repositoryRoot string) error {
	copies, err := listCatalogCopies(ctx, target, repositoryRoot)
	if err != nil {
		return err
	}
	for _, old := range copies {
		if err := target.DeleteFile(ctx, "files", old.path); err != nil {
			return err
		}
	}
	return nil
}

// catalogImportStore is the persistence of an import.
type catalogImportStore interface {
	GetBackupImportCopiesContext(ctx context.Context, jobID string) (db.BackupImportCopies, error)
	ImportBackupCatalogContext(ctx context.Context, lease db.Lease, jobID string, next func(*db.BackupCatalogRecord) error) error
	FailBackupImportContext(ctx context.Context, lease db.Lease, jobID, errorCode string) error
}

// catalogImport reads the catalog of an existing repository into this
// installation. The caller holds the maintenance claim and the repository lock.
type catalogImport struct {
	store         catalogImportStore
	encryptionKey string
	// connect opens the target of the job. The import closes it.
	connect func(ctx context.Context, job *db.BackupJob) (TargetProvider, error)
	// onImported is called after the catalog was stored.
	onImported func()
}

// run fills the catalog of an imported job from a copy at its target. If the
// newest copy is damaged, it takes the one before.
func (c catalogImport) run(ctx context.Context, maintenance *db.BackupMaintenance, job *db.BackupJob) error {
	copies, err := c.store.GetBackupImportCopiesContext(ctx, job.ID)
	if err != nil || len(copies) == 0 {
		return err
	}
	logger := backupMaintenanceLogger(ctx, maintenance)
	if maintenance.CoordinatorGeneration > maxImportAttempts {
		// The attempts before ended without an error, so they took the worker down.
		logger.Error("backup_import_abandoned", slog.Int("attempts", maintenance.CoordinatorGeneration-1))
		return c.store.FailBackupImportContext(ctx, maintenance.Lease(), job.ID, codeImportFailed)
	}
	code := codeImportDamaged
	err = func() error {
		target, err := c.connect(ctx, job)
		if err != nil {
			code = "BACKUP_CONNECTION_FAILED"
			return err
		}
		defer target.Close()
		gone := false
		for _, candidate := range copies {
			err = c.importCopy(ctx, maintenance.Lease(), job, target, candidate)
			if err == nil {
				c.onImported()
				return nil
			}
			if errors.Is(err, db.ErrBackupImportTooLarge) {
				code = codeImportTooLarge
				return err
			}
			if !isUnusableCopy(err) {
				code = codeImportFailed
				return err
			}
			gone = gone || errors.Is(err, errCatalogCopyGone)
			switch {
			case errors.Is(err, backuprepo.ErrUnsupportedFormat):
				code = backuprepo.CodeUnsupportedFormat
			case backuprepo.IsKeyError(err):
				// The copy may be fine, but ENCRYPTION_SECRET_KEY is not the one
				// that the API used.
				code = codeImportFailed
			}
			logger.Warn("backup_import_copy_unusable", slog.Int64("sequence", candidate.Sequence), observability.Error(err))
		}
		if gone {
			// The repository is probably fine and has newer copies.
			code = codeImportOutdated
		}
		return err
	}()
	if err == nil || ctx.Err() != nil {
		return err
	}
	if !isUnusableCopy(err) && !errors.Is(err, db.ErrBackupImportTooLarge) && maintenance.CoordinatorGeneration < maxImportAttempts {
		return err
	}
	logger.LogAttrs(ctx, slog.LevelError, "backup_import_failed", backupFailureAttrs(code, err)...)
	return c.store.FailBackupImportContext(ctx, maintenance.Lease(), job.ID, code)
}

// isUnusableCopy reports that repeating the import of a copy cannot help.
func isUnusableCopy(err error) bool {
	return errors.Is(err, backuprepo.ErrCatalogDamaged) || errors.Is(err, errCatalogCopyGone) || errors.Is(err, db.ErrBackupCatalogInvalid) ||
		errors.Is(err, backuprepo.ErrUnsupportedFormat) || backuprepo.IsKeyError(err)
}

func (c catalogImport) importCopy(ctx context.Context, lease db.Lease, job *db.BackupJob, target packVerifierTarget, candidate db.BackupImportCopy) error {
	key, err := crypto.DecryptBytesWithDomain(candidate.KeyEncrypted, c.encryptionKey, crypto.DomainBackupCatalogKey)
	if err != nil {
		return fmt.Errorf("%w: open catalog key: %v", backuprepo.ErrInvalidKeyMaterial, err)
	}
	defer clear(key)
	remotePath, err := repositoryPath(job.RepositoryRoot, backuprepo.CatalogDirectory, backuprepo.CatalogName(candidate.Sequence))
	if err != nil {
		return err
	}
	exists, size, err := target.FileExists(ctx, "files", remotePath)
	if err != nil {
		return err
	}
	if !exists {
		return errCatalogCopyGone
	}
	if size > maxCatalogFile {
		return fmt.Errorf("%w: too large", backuprepo.ErrCatalogDamaged)
	}
	// Reading a complete file first keeps the database transaction short, and
	// tells a lost connection from a copy that is cut off.
	file, err := createSpoolFile()
	if err != nil {
		return err
	}
	defer file.remove()
	reader, err := target.StreamDownload(ctx, "files", remotePath)
	if err != nil {
		return err
	}
	downloaded, err := io.Copy(file, io.LimitReader(reader, maxCatalogFile+1))
	if err = errors.Join(err, reader.Close()); err != nil {
		return err
	}
	if downloaded != size {
		return errors.New("catalog copy was not downloaded completely")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	source := bufio.NewReaderSize(file, 1<<20)
	header, err := backuprepo.ReadCatalogHeader(source)
	if err != nil {
		return err
	}
	if header.RepositoryID != job.RepositoryID || header.Sequence != candidate.Sequence {
		return fmt.Errorf("%w: belongs elsewhere", backuprepo.ErrCatalogDamaged)
	}
	content, err := backuprepo.OpenCatalog(source, header, key)
	if err != nil {
		return err
	}
	next, err := catalogRecords(content)
	if err != nil {
		return err
	}
	checked := func(record *db.BackupCatalogRecord) error {
		if err := next(record); err != nil {
			return err
		}
		if record.Job != nil && header.Version < backuprepo.CatalogVersionForResourceType(record.Job.ResourceType) {
			return db.ErrBackupCatalogInvalid
		}
		return nil
	}
	return c.store.ImportBackupCatalogContext(ctx, lease, job.ID, checked)
}

// catalogRecords returns a function that decodes one record after the other. It
// returns io.EOF only at the authenticated end of the copy.
func catalogRecords(content io.Reader) (func(*db.BackupCatalogRecord) error, error) {
	damaged := func(err error) error {
		if errors.Is(err, backuprepo.ErrCatalogDamaged) {
			return err
		}
		return fmt.Errorf("%w: %v", backuprepo.ErrCatalogDamaged, err)
	}
	// Without a ByteReader, gzip would read ahead and hide what follows it.
	source := bufio.NewReader(content)
	decompressed, err := gzip.NewReader(source)
	if err != nil {
		return nil, damaged(err)
	}
	limited := &io.LimitedReader{R: decompressed, N: maxCatalogContent}
	lines := bufio.NewScanner(limited)
	lines.Buffer(make([]byte, 0, 64<<10), maxCatalogRecord)
	return func(record *db.BackupCatalogRecord) error {
		if lines.Scan() {
			if err := json.Unmarshal(lines.Bytes(), record); err != nil {
				return damaged(err)
			}
			return nil
		}
		if err := lines.Err(); err != nil {
			return damaged(err)
		}
		if limited.N <= 0 {
			return damaged(errors.New("too large"))
		}
		if _, err := source.ReadByte(); !errors.Is(err, io.EOF) {
			return damaged(errors.New("trailing data"))
		}
		return io.EOF
	}, nil
}

// importRemovalStore is the persistence of removing an import.
type importRemovalStore interface {
	ListBackupPacksForDeletionContext(ctx context.Context, jobID string, limit int) ([]db.BackupPack, error)
	MarkBackupPackDeletedContext(ctx context.Context, jobID, packID string) error
	RetryBackupMaintenanceContext(ctx context.Context, lease db.Lease, errorCode string) error
	DeleteBackupJobAfterRepositoryCleanupContext(ctx context.Context, jobID string) (bool, error)
}

// importRemoval has no access to the target.
type importRemoval struct{ store importRemovalStore }

// run deletes an imported job from this installation. Its repository stays as it
// is, because another installation may still use it.
func (c importRemoval) run(ctx context.Context, maintenance *db.BackupMaintenance, job *db.BackupJob) error {
	const limit = 1000
	packs, err := c.store.ListBackupPacksForDeletionContext(ctx, job.ID, limit)
	if err != nil {
		return err
	}
	for _, pack := range packs {
		if err := c.store.MarkBackupPackDeletedContext(ctx, job.ID, pack.ID); err != nil {
			return err
		}
	}
	if len(packs) == limit {
		return c.store.RetryBackupMaintenanceContext(ctx, maintenance.Lease(), "")
	}
	deleted, err := c.store.DeleteBackupJobAfterRepositoryCleanupContext(ctx, job.ID)
	if err == nil && !deleted {
		err = errors.New("imported backup is still in use")
	}
	return err
}

// spoolFile is a temporary file for a catalog copy, which can be too large for
// the memory of a worker. It only ever holds ciphertext.
type spoolFile struct{ *os.File }

func createSpoolFile() (spoolFile, error) {
	file, err := os.CreateTemp("", "clumoove-catalog-*")
	if err != nil {
		return spoolFile{}, fmt.Errorf("create temporary catalog file: %w", err)
	}
	return spoolFile{file}, nil
}

func (f spoolFile) remove() {
	_ = f.Close()
	_ = os.Remove(f.Name())
}
