package processor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"backend/internal/db"
	"backend/internal/storage"
	"backend/internal/throttle"
)

type mailDuplicateChecker interface {
	HasCompletedMailDuplicate(ctx context.Context, migrationID, excludeTaskID, fingerprint string) (bool, error)
}

// executeMailMigrationTransfer transfers a single email message from a read-only
// MailSource to a MailTarget without touching disk or overwriting/deleting
// anything at the target.
func (p *Processor) executeMailMigrationTransfer(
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

	sourceMail, ok := sourceClient.(storage.MailSource)
	if !ok {
		return fmt.Errorf("%w: source provider does not support mail transfers", storage.ErrPermanentTransfer)
	}
	targetMail, ok := targetClient.(storage.MailTarget)
	if !ok {
		return fmt.Errorf("%w: target provider does not support mail transfers", storage.ErrPermanentTransfer)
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
		// Derive folder from task.FilePath (<folder>/<uidvalidity>:<uid>)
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

	gmailSingleTransfer := props["mail_gmail_single_transfer"] == "true"
	var desiredGmailLabels []string
	if rawLabels := props["mail_gmail_labels_json"]; rawLabels != "" {
		_ = json.Unmarshal([]byte(rawLabels), &desiredGmailLabels)
	}
	var labelTarget storage.MailLabelTarget
	var useGmailLabels bool
	if gmailSingleTransfer {
		if lt, ok := targetClient.(storage.MailLabelTarget); ok {
			if supported, capErr := lt.SupportsGmailLabels(ctx); capErr == nil && supported {
				labelTarget = lt
				useGmailLabels = true
			}
		}
	}

	// Synchronize parallel workers touching the same message fingerprint in the same target folder.
	lockScope := targetFolder
	if useGmailLabels {
		lockScope = "__gmail__"
	}
	unlockTarget := p.lockTargetFile(targetLockKey(lockScope+":"+fingerprint, mig.TargetProvider))
	defer unlockTarget()

	// Duplicate Check 1: migration's own record of transferred messages.
	if checker, ok := p.tasks.(mailDuplicateChecker); ok {
		alreadyMoved, checkErr := checker.HasCompletedMailDuplicate(ctx, mig.ID, task.ID, fingerprint)
		if checkErr != nil {
			return fmt.Errorf("check migration mail duplicate record: %w", markDatabaseError(checkErr))
		}
		if alreadyMoved {
			return p.skipMigrationTask(ctx, task, "Skipped duplicate message (already transferred by this migration)")
		}
	}

	// Duplicate Check 2: target lookup (Message-ID+Date+From+Subject, or Date+From+Subject+Size).
	// For Gmail-to-Gmail single-transfer tasks, also inspect existing labels so
	// repeated transfers backfill any missing labels without duplicating the message.
	if useGmailLabels {
		allMailFolder := props["imap_gmail_all_mail_folder"]
		if strings.TrimSpace(allMailFolder) == "" {
			allMailFolder = "/[Gmail]/All Mail"
		}
		match, dupErr := labelTarget.FindMailDuplicateWithLabels(ctx, allMailFolder, dupQuery)
		if dupErr != nil {
			return fmt.Errorf("failed to check Gmail target for duplicate message: %w", dupErr)
		}
		if !match.Found && storage.NormalizeMailFolderPath(targetFolder) != storage.NormalizeMailFolderPath(allMailFolder) {
			match, dupErr = labelTarget.FindMailDuplicateWithLabels(ctx, targetFolder, dupQuery)
			if dupErr != nil {
				return fmt.Errorf("failed to check target folder for duplicate message: %w", dupErr)
			}
		}
		if match.Found {
			missing := storage.MissingGmailLabels(desiredGmailLabels, match.Labels)
			if len(missing) > 0 {
				_, rejected, applyErr := labelTarget.ApplyMailLabels(ctx, match.Mailbox, match.UIDValidity, match.UID, missing)
				if applyErr != nil {
					return fmt.Errorf("failed to apply missing Gmail labels on existing message: %w", applyErr)
				}
				if len(rejected) > 0 {
					props["mail_rejected_gmail_labels"] = strings.Join(rejected, ", ")
					processorLogf("[Worker %s] Mail task %s: target Gmail disallowed %d system label(s) during label sync\n", p.workerID, task.ID, len(rejected))
				}
			}
			return p.skipMigrationTask(ctx, task, "Skipped duplicate message (already exists on Gmail target)")
		}
	} else {
		existsOnTarget, dupErr := targetMail.FindMailDuplicate(ctx, targetFolder, dupQuery)
		if dupErr != nil {
			return fmt.Errorf("failed to check target folder for duplicate message: %w", dupErr)
		}
		if existsOnTarget {
			return p.skipMigrationTask(ctx, task, "Skipped duplicate message (already exists in target folder)")
		}
	}

	held, progressChan, stopProgress := p.startMigrationProgressReporter(ctx, mig.ID, task.Lease())
	defer stopProgress()
	defer func() { err = held.Explain(err) }()
	ctx = held.Context()

	// Stream raw RFC 5322 message directly from source IMAP socket (zero disk storage).
	srcStream, err := sourceMail.StreamMailMessage(ctx, mailbox, uint32(uidValidity64), uint32(uid64))
	if err != nil {
		return fmt.Errorf("failed to stream mail message from source: %w", err)
	}
	defer srcStream.Close()

	var reader io.Reader = srcStream
	if migrationThrottler != nil {
		reader = throttle.NewThrottledReader(ctx, reader, migrationThrottler)
	}
	reader = &storage.ProgressReader{Reader: reader, ProgressChan: progressChan}
	if migrationThrottler != nil {
		reader = throttle.NewUploadThrottledReader(ctx, reader, migrationThrottler)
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

	appendOpts := storage.MailAppendOptions{
		InternalDate: receivedAt,
		Flags:        splitCommaList(props["mail_flags"]),
		Keywords:     splitCommaList(props["mail_keywords"]),
	}

	res, err := targetMail.AppendMailMessage(ctx, targetFolder, reader, task.FileSize, appendOpts)
	if err != nil {
		if errors.Is(err, storage.ErrIMAPMessageRejected) {
			reason := strings.TrimSpace(strings.TrimPrefix(err.Error(), storage.ErrIMAPMessageRejected.Error()))
			reason = strings.TrimPrefix(reason, ":")
			reason = strings.TrimSpace(reason)
			if reason == "" {
				reason = "rejected by target server"
			}
			subject := props["mail_subject"]
			if subject == "" {
				subject = "(no subject)"
			}
			// Owner-visible task error names folder, subject, and reason.
			// Never log subject to server logs.
			return fmt.Errorf("%w: folder=%s subject=%q reason=%s", storage.ErrIMAPMessageRejected, targetFolder, subject, reason)
		}
		return err
	}

	if useGmailLabels && len(desiredGmailLabels) > 0 {
		_, rejected, applyErr := labelTarget.ApplyMailLabels(ctx, res.Mailbox, res.UIDValidity, res.UID, desiredGmailLabels)
		if applyErr != nil {
			return fmt.Errorf("failed to apply Gmail labels after append: %w", applyErr)
		}
		if len(rejected) > 0 {
			props["mail_rejected_gmail_labels"] = strings.Join(rejected, ", ")
			processorLogf("[Worker %s] Mail task %s: target Gmail disallowed %d system label(s)\n", p.workerID, task.ID, len(rejected))
		}
	}

	props["imap_target_resource_id"] = res.TargetResourceID
	props["mail_fingerprint"] = fingerprint
	if len(res.DroppedKeywords) > 0 {
		props["mail_dropped_keywords"] = strings.Join(res.DroppedKeywords, ", ")
		processorLogf("[Worker %s] Mail task %s: target does not support custom keywords (%d dropped)\n", p.workerID, task.ID, len(res.DroppedKeywords))
	}
	if res.StoredSize != task.FileSize {
		if verifyErr := p.verifyMailContentAfterSizeMismatch(ctx, task, sourceMail, mailbox, uint32(uidValidity64), uint32(uid64), targetClient, targetFolder, res, props); verifyErr != nil {
			return verifyErr
		}
		props["mail_content_verified"] = "harmless_rewrite"
		props["mail_size_mismatch"] = fmt.Sprintf("Stored size (%d bytes) differs from source size (%d bytes); content verified identical", res.StoredSize, task.FileSize)
		processorLogf("[Worker %s] Mail task %s: stored size (%d) differs from source size (%d); verified harmless server rewrite\n", p.workerID, task.ID, res.StoredSize, task.FileSize)
	}

	if updatedMeta, marshalErr := json.Marshal(transferMeta); marshalErr == nil {
		task.Metadata = updatedMeta
		if err := p.tasks.UpdateClaimedTaskMetadata(ctx, task.Lease(), task.Metadata); err != nil {
			return fmt.Errorf("persist mail target metadata: %w", markDatabaseError(err))
		}
	}

	task.WorkerHash = sql.NullString{String: "MAIL", Valid: true}
	task.TargetHash = sql.NullString{String: "MAIL", Valid: true}
	task.ChecksumVerified = true

	if err := held.Settle(); err != nil {
		return err
	}
	return p.completeMigrationTask(ctx, mig, task)
}

func (p *Processor) verifyMailContentAfterSizeMismatch(
	ctx context.Context,
	task *db.Task,
	sourceMail storage.MailSource,
	sourceMailbox string,
	sourceUIDValidity, sourceUID uint32,
	targetClient migrationTarget,
	targetFolder string,
	res storage.MailAppendResult,
	props map[string]string,
) error {
	targetMailSrc, ok := targetClient.(storage.MailSource)
	if !ok {
		return fmt.Errorf("%w: target provider cannot read back message for content verification", storage.ErrIMAPContentMismatch)
	}

	targetMailbox := res.Mailbox
	if targetMailbox == "" && res.TargetResourceID != "" {
		if idx := strings.IndexByte(res.TargetResourceID, 0); idx > 0 {
			targetMailbox = res.TargetResourceID[:idx]
		}
	}
	if targetMailbox == "" {
		targetMailbox = strings.Trim(targetFolder, "/")
	}

	dstStream, err := targetMailSrc.StreamMailMessage(ctx, targetMailbox, res.UIDValidity, res.UID)
	if err != nil {
		return fmt.Errorf("failed to read back target mail message for verification: %w", err)
	}
	dstDigest, dstDigestErr := storage.DigestMailContent(dstStream)
	_ = dstStream.Close()

	subject := props["mail_subject"]
	if subject == "" {
		subject = "(no subject)"
	}

	if dstDigestErr != nil {
		processorLogf("[Worker %s] Mail task %s: target message content unreadable after size mismatch (%d vs %d)\n", p.workerID, task.ID, res.StoredSize, task.FileSize)
		return fmt.Errorf("%w: folder=%s subject=%q reason=stored message content is malformed", storage.ErrIMAPContentMismatch, targetFolder, subject)
	}

	srcStream, err := sourceMail.StreamMailMessage(ctx, sourceMailbox, sourceUIDValidity, sourceUID)
	if err != nil {
		return fmt.Errorf("failed to stream source mail message for verification: %w", err)
	}
	srcDigest, srcDigestErr := storage.DigestMailContent(srcStream)
	_ = srcStream.Close()
	if srcDigestErr != nil {
		return fmt.Errorf("failed to digest source mail message for verification: %w", srcDigestErr)
	}

	diff := storage.CompareMailContent(srcDigest, dstDigest)
	if !diff.Equal {
		processorLogf("[Worker %s] Mail task %s: content verification failed after size mismatch (%d vs %d): %s\n", p.workerID, task.ID, res.StoredSize, task.FileSize, diff.Reason)
		return fmt.Errorf("%w: folder=%s subject=%q reason=%s", storage.ErrIMAPContentMismatch, targetFolder, subject, diff.Reason)
	}
	return nil
}

func splitCommaList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
