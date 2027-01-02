package processor

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"path"

	"backend/internal/db"
	"backend/internal/storage"
	"backend/internal/targetpath"
	"backend/internal/throttle"
	"backend/internal/transfer"
)

type mailExportTransferSource struct {
	source      storage.MailSource
	mailbox     string
	uidValidity uint32
	uid         uint32
	// opened is the stream that was opened to learn the real message size. The
	// first download uses it, any other one starts again.
	opened io.ReadCloser
}

func (s *mailExportTransferSource) StreamDownload(ctx context.Context, _, _ string) (io.ReadCloser, error) {
	if opened := s.opened; opened != nil {
		s.opened = nil
		return opened, nil
	}
	return s.source.StreamMailMessage(ctx, s.mailbox, s.uidValidity, s.uid)
}

// executeMailExportTransfer exports a single email message from a read-only
// MailSource to a file-storage target as an unchanged `.eml` file without
// touching disk. Existing target files are skipped (SKIP), and the target
// provider's standard hash or size verification applies.
func (p *Processor) executeMailExportTransfer(
	ctx context.Context,
	mig *db.Migration,
	task *db.Task,
	sourceClient inspectingTransferSource,
	targetClient migrationTarget,
	migrationThrottler *throttle.MigrationThrottler,
) (err error) {
	if mig.ConflictStrategy != "SKIP" {
		return fmt.Errorf("%w: only SKIP conflict strategy is supported for mail", storage.ErrPermanentTransfer)
	}
	if !storage.ProviderSupportsMailExportTarget(mig.TargetProvider) {
		return fmt.Errorf("%w: target provider %s does not support mail export", storage.ErrPermanentTransfer, mig.TargetProvider)
	}

	sourceMail, ok := sourceClient.(storage.MailSource)
	if !ok {
		return fmt.Errorf("%w: source provider does not support mail transfers", storage.ErrPermanentTransfer)
	}

	mail := parseMailTask(task, mig.MailFolderMapping)

	filename := storage.FormatMailExportFilename(mail.receivedAt, mail.query.Date, mail.query.Subject, mail.query, mig.TargetProvider)
	relPath := path.Join(mail.targetFolder, filename)
	plannedPath := task.ResolvedTargetPath
	if plannedPath == "" {
		plannedPath = targetpath.Plan(relPath, mig.TargetDir, mig.TargetProvider)
	}

	// Synchronize parallel workers writing to the same destination file.
	unlockTarget := p.lockTargetFile(targetLockKey(plannedPath, mig.TargetProvider))
	defer unlockTarget()

	// Duplicate Check 1: migration's own record of exported messages (catch-up / retries).
	if done, err := p.alreadyTransferred(ctx, mig.ID, task.ID, mail.fingerprint); err != nil {
		return err
	} else if done {
		return p.skipMigrationTask(ctx, task, "Skipped duplicate message (already exported by this migration)")
	}

	// Resolve final path on the file-storage target using its sanitization,
	// length, case-collision, and SKIP rules.
	claims := &targetClaims{
		proc:         p,
		target:       targetClient,
		lease:        task.Lease(),
		provider:     mig.TargetProvider,
		resourceType: "files",
		planned:      plannedPath,
	}
	defer claims.release()

	res, err := targetpath.Resolve(ctx, targetpath.Request{
		SourcePath:       relPath,
		TargetDir:        mig.TargetDir,
		TargetProvider:   mig.TargetProvider,
		ConflictStrategy: "SKIP",
		ResourceType:     "files",
		PersistedPath:    task.ResolvedTargetPath,
		Target:           targetClient,
		Lister:           targetClient,
		Reservations:     claims,
	})
	if err != nil {
		if isWebDAVSystemConflict(err) {
			return p.skipMigrationTask(ctx, task, fmt.Sprintf("Target file existence check skipped (WebDAV system conflict): %v", err))
		}
		return err
	}
	if res.CaseCollisionErr != nil {
		processorLogf("[Worker %s] Warning: mail export task %s case collision check failed: %v", p.workerID, task.ID, res.CaseCollisionErr)
	}
	if res.Skipped() {
		return p.skipMigrationTask(ctx, task, res.SkipReason)
	}
	targetPath := res.TargetPath

	if err := targetClient.CreateParentDirectories(ctx, "files", targetPath); err != nil {
		return fmt.Errorf("failed to create target directories: %w", err)
	}

	if targetPath != task.ResolvedTargetPath {
		if err := p.tasks.UpdateClaimedTaskResolvedTargetPath(ctx, task.Lease(), targetPath); err != nil {
			return fmt.Errorf("persist resolved mail export target path: %w", markDatabaseError(err))
		}
		task.ResolvedTargetPath = targetPath
	}

	held, progressChan, stopProgress := p.startMigrationProgressReporter(ctx, mig.ID, task.Lease())
	defer stopProgress()
	defer func() { err = held.Explain(err) }()
	ctx = held.Context()

	srcStream, err := sourceMail.StreamMailMessage(ctx, mail.mailbox, mail.uidValidity, mail.uid)
	if err != nil {
		return fmt.Errorf("failed to stream mail message from source: %w", err)
	}
	defer srcStream.Close()
	exportSrc := &mailExportTransferSource{
		source:      sourceMail,
		mailbox:     mail.mailbox,
		uidValidity: mail.uidValidity,
		uid:         mail.uid,
		opened:      srcStream,
	}
	exportMeta := storage.FileMetadata{
		ModifiedTime: mail.receivedAt,
	}

	size := storage.MailStreamSize(srcStream, task.FileSize)
	req := withStagedOverwrite(transfer.Request{
		Context:        ctx,
		Source:         exportSrc,
		Target:         targetClient,
		SourceProvider: mig.SourceProvider,
		TargetProvider: mig.TargetProvider,
		ResourceType:   "files",
		SourcePath:     task.FilePath,
		UploadOptions:  storage.UploadOptions{Metadata: exportMeta, Overwrite: false},
		FileSize:       size,
		Throttler:      migrationThrottler,
		Progress:       progressChan,
		Metadata:       &migrationMetadataPolicy,
	}, targetClient, targetPath, task.ID, false)

	result, err := transfer.Run(req)
	if err != nil {
		return err
	}
	logNonFatalMetadataError(task.ID, mig.TargetProvider, result.MetadataErr)
	// Servers may list an estimated size. The later verification compares the
	// exported file with the size of the task.
	task.FileSize = size

	workerHash := result.WorkerHash()
	task.WorkerHash = sql.NullString{String: workerHash, Valid: true}
	task.TargetHash = sql.NullString{String: workerHash, Valid: true}

	if targetClient.VerificationMode() == storage.VerificationSizeOnly {
		task.ChecksumVerified = true
	} else if targetClient.VerificationMode() == storage.VerificationCryptographicHash {
		tryInlineHashVerify(ctx, task, targetClient, "files", targetPath, result.UploadReceipt.TargetResourceID)
	}

	if err := held.Settle(); err != nil {
		return err
	}
	return p.completeMigrationTask(ctx, mig, task)
}
