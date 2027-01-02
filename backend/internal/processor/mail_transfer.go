package processor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"backend/internal/db"
	"backend/internal/storage"
	"backend/internal/throttle"
)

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

	mail := parseMailTask(task, mig.MailFolderMapping)
	props, targetFolder := mail.meta.CustomProps, mail.targetFolder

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
	unlockTarget := p.lockTargetFile(targetLockKey(lockScope+":"+mail.fingerprint, mig.TargetProvider))
	defer unlockTarget()

	// Duplicate Check 1: migration's own record of transferred messages.
	if done, err := p.alreadyTransferred(ctx, mig.ID, task.ID, mail.fingerprint); err != nil {
		return err
	} else if done {
		return p.skipMigrationTask(ctx, task, "Skipped duplicate message (already transferred by this migration)")
	}

	// Duplicate Check 2: target lookup (Message-ID+Date+From+Subject, or Date+From+Subject+Size).
	// For Gmail-to-Gmail single-transfer tasks, also inspect existing labels so
	// repeated transfers backfill any missing labels without duplicating the message.
	if useGmailLabels {
		allMailFolder, err := labelTarget.AllMailFolder(ctx)
		if err != nil {
			return fmt.Errorf("failed to find the archive of the Gmail target: %w", err)
		}
		match, dupErr := labelTarget.FindMailDuplicateWithLabels(ctx, allMailFolder, mail.query)
		if dupErr != nil {
			return fmt.Errorf("failed to check Gmail target for duplicate message: %w", dupErr)
		}
		if !match.Found && storage.NormalizeMailFolderPath(targetFolder) != storage.NormalizeMailFolderPath(allMailFolder) {
			match, dupErr = labelTarget.FindMailDuplicateWithLabels(ctx, targetFolder, mail.query)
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
		existsOnTarget, dupErr := targetMail.FindMailDuplicate(ctx, targetFolder, mail.query)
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
	srcStream, err := sourceMail.StreamMailMessage(ctx, mail.mailbox, mail.uidValidity, mail.uid)
	if err != nil {
		return fmt.Errorf("failed to stream mail message from source: %w", err)
	}
	defer srcStream.Close()
	size := storage.MailStreamSize(srcStream, task.FileSize)

	var reader io.Reader = srcStream
	if migrationThrottler != nil {
		reader = throttle.NewThrottledReader(ctx, reader, migrationThrottler)
	}
	reader = &storage.ProgressReader{Reader: reader, ProgressChan: progressChan}
	if migrationThrottler != nil {
		reader = throttle.NewUploadThrottledReader(ctx, reader, migrationThrottler)
	}

	appendOpts := storage.MailAppendOptions{
		InternalDate: mail.receivedAt,
		Flags:        splitCommaList(props["mail_flags"]),
		Keywords:     splitCommaList(props["mail_keywords"]),
	}

	res, err := targetMail.AppendMailMessage(ctx, targetFolder, reader, size, appendOpts)
	if err != nil {
		return fmt.Errorf("failed to store mail message on target: %w", err)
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

	// The raw ID is NUL-separated; PostgreSQL jsonb rejects \u0000 (22P05).
	props["imap_target_resource_id"] = strings.ReplaceAll(res.TargetResourceID, "\x00", "|")
	if len(res.DroppedKeywords) > 0 {
		props["mail_dropped_keywords"] = strings.Join(res.DroppedKeywords, ", ")
		processorLogf("[Worker %s] Mail task %s: target does not support custom keywords (%d dropped)\n", p.workerID, task.ID, len(res.DroppedKeywords))
	}
	if res.StoredSize != size {
		if verifyErr := p.verifyMailContentAfterSizeMismatch(ctx, task, sourceMail, mail, targetClient, res); verifyErr != nil {
			return verifyErr
		}
		props["mail_content_verified"] = "harmless_rewrite"
		props["mail_size_mismatch"] = fmt.Sprintf("Stored size (%d bytes) differs from source size (%d bytes); content verified identical", res.StoredSize, size)
		processorLogf("[Worker %s] Mail task %s: stored size (%d) differs from source size (%d); verified harmless server rewrite\n", p.workerID, task.ID, res.StoredSize, size)
	}

	if updatedMeta, marshalErr := json.Marshal(mail.meta); marshalErr == nil {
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
	mail mailTask,
	targetClient migrationTarget,
	res storage.MailAppendResult,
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
		targetMailbox = strings.Trim(mail.targetFolder, "/")
	}

	// The failure names no folder or subject: both are in the task metadata, and
	// the error also reaches the server log.
	diff, err := storage.VerifyStoredMail(ctx,
		func(ctx context.Context) (io.ReadCloser, error) {
			return targetMailSrc.StreamMailMessage(ctx, targetMailbox, res.UIDValidity, res.UID)
		},
		func(ctx context.Context) (io.ReadCloser, error) {
			return sourceMail.StreamMailMessage(ctx, mail.mailbox, mail.uidValidity, mail.uid)
		})
	if errors.Is(err, storage.ErrIMAPContentMismatch) {
		processorLogf("[Worker %s] Mail task %s: content verification failed after size mismatch: %s\n", p.workerID, task.ID, diff.Reason)
	}
	return err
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
