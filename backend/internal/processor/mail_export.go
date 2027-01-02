package processor

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"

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
}

func (s mailExportTransferSource) StreamDownload(ctx context.Context, _, _ string) (io.ReadCloser, error) {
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

	var transferMeta storage.FileMetadata
	if len(task.Metadata) > 0 {
		_ = json.Unmarshal(task.Metadata, &transferMeta)
	}
	if transferMeta.CustomProps == nil {
		transferMeta.CustomProps = map[string]string{}
	}
	props := transferMeta.CustomProps

	mailbox := props["imap_mailbox"]
	sourceFolder := props["imap_folder"]
	if sourceFolder == "" {
		if idx := strings.LastIndex(task.FilePath, "/"); idx > 0 {
			sourceFolder = task.FilePath[:idx]
		} else {
			sourceFolder = "/INBOX"
		}
	}
	if mailbox == "" {
		mailbox = strings.Trim(sourceFolder, "/")
	}
	targetFolder := props["imap_target_folder"]
	if strings.TrimSpace(targetFolder) == "" {
		targetFolder = storage.ResolveMailTargetFolder(sourceFolder, mig.MailFolderMapping)
	} else {
		targetFolder = storage.NormalizeMailFolderPath(targetFolder)
	}

	uidValidity64, _ := strconv.ParseUint(props["imap_uid_validity"], 10, 32)
	uid64, _ := strconv.ParseUint(props["imap_uid"], 10, 32)

	dupQuery := storage.MailDuplicateQuery{
		MessageID: props["mail_message_id"],
		Date:      props["mail_date"],
		From:      props["mail_from"],
		Subject:   props["mail_subject"],
		Size:      task.FileSize,
	}
	fingerprint := props["mail_fingerprint"]
	if fingerprint == "" {
		fingerprint = storage.MailFingerprint(targetFolder, dupQuery)
		props["mail_fingerprint"] = fingerprint
	}

	var receivedAt time.Time
	if raw := props["mail_received_at"]; raw != "" {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, raw); parseErr == nil {
			receivedAt = parsed
		}
	}
	if receivedAt.IsZero() && !transferMeta.ModifiedTime.IsZero() {
		receivedAt = transferMeta.ModifiedTime
	}

	filename := storage.FormatMailExportFilename(receivedAt, dupQuery.Date, dupQuery.Subject, dupQuery, mig.TargetProvider)
	relPath := path.Join(targetFolder, filename)
	plannedPath := task.ResolvedTargetPath
	if plannedPath == "" {
		plannedPath = targetpath.Plan(relPath, mig.TargetDir, mig.TargetProvider)
	}

	// Synchronize parallel workers writing to the same destination file.
	unlockTarget := p.lockTargetFile(targetLockKey(plannedPath, mig.TargetProvider))
	defer unlockTarget()

	// Duplicate Check 1: migration's own record of exported messages (catch-up / retries).
	if checker, ok := p.tasks.(mailDuplicateChecker); ok {
		alreadyMoved, checkErr := checker.HasCompletedMailDuplicate(ctx, mig.ID, task.ID, fingerprint)
		if checkErr != nil {
			return fmt.Errorf("check migration mail duplicate record: %w", markDatabaseError(checkErr))
		}
		if alreadyMoved {
			return p.skipMigrationTask(ctx, task, "Skipped duplicate message (already exported by this migration)")
		}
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

	exportSrc := mailExportTransferSource{
		source:      sourceMail,
		mailbox:     mailbox,
		uidValidity: uint32(uidValidity64),
		uid:         uint32(uid64),
	}
	exportMeta := storage.FileMetadata{
		ModifiedTime: receivedAt,
	}

	req := withStagedOverwrite(transfer.Request{
		Context:        ctx,
		Source:         exportSrc,
		Target:         targetClient,
		SourceProvider: mig.SourceProvider,
		TargetProvider: mig.TargetProvider,
		ResourceType:   "files",
		SourcePath:     task.FilePath,
		UploadOptions:  storage.UploadOptions{Metadata: exportMeta, Overwrite: false},
		FileSize:       task.FileSize,
		Throttler:      migrationThrottler,
		Progress:       progressChan,
		Metadata:       &migrationMetadataPolicy,
	}, targetClient, targetPath, task.ID, false)

	result, err := transfer.Run(req)
	if err != nil {
		return err
	}
	logNonFatalMetadataError(task.ID, mig.TargetProvider, result.MetadataErr)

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
