package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"backend/internal/db"
	"backend/internal/storage"
)

// mailTask is the message that a mail task names, as the indexer recorded it.
type mailTask struct {
	meta         storage.FileMetadata
	mailbox      string
	targetFolder string
	uidValidity  uint32
	uid          uint32
	query        storage.MailDuplicateQuery
	fingerprint  string
	receivedAt   time.Time
}

func parseMailTask(task *db.Task, mapping map[string]string) mailTask {
	var m mailTask
	if len(task.Metadata) > 0 {
		_ = json.Unmarshal(task.Metadata, &m.meta)
	}
	if m.meta.CustomProps == nil {
		m.meta.CustomProps = map[string]string{}
	}
	props := m.meta.CustomProps

	sourceFolder := props["imap_folder"]
	if sourceFolder == "" {
		// Derive the folder from <folder>/<uidvalidity>:<uid>.
		sourceFolder = "/INBOX"
		if idx := strings.LastIndex(task.FilePath, "/"); idx > 0 {
			sourceFolder = task.FilePath[:idx]
		}
	}
	m.mailbox = props["imap_mailbox"]
	if m.mailbox == "" {
		m.mailbox = strings.Trim(sourceFolder, "/")
	}
	if mapped := props["imap_target_folder"]; strings.TrimSpace(mapped) != "" {
		m.targetFolder = storage.NormalizeMailFolderPath(mapped)
	} else {
		m.targetFolder = storage.ResolveMailTargetFolder(sourceFolder, mapping)
	}

	uidValidity, _ := strconv.ParseUint(props["imap_uid_validity"], 10, 32)
	uid, _ := strconv.ParseUint(props["imap_uid"], 10, 32)
	m.uidValidity, m.uid = uint32(uidValidity), uint32(uid)

	m.query = storage.MailDuplicateQuery{
		MessageID: props["mail_message_id"],
		Date:      props["mail_date"],
		From:      props["mail_from"],
		Subject:   props["mail_subject"],
		Size:      task.FileSize,
	}
	m.fingerprint = props["mail_fingerprint"]
	if m.fingerprint == "" {
		m.fingerprint = storage.MailFingerprint(m.targetFolder, m.query)
		props["mail_fingerprint"] = m.fingerprint
	}

	m.receivedAt = m.meta.ModifiedTime
	if parsed, err := time.Parse(time.RFC3339Nano, props["mail_received_at"]); err == nil && !parsed.IsZero() {
		m.receivedAt = parsed
	}
	return m
}

// alreadyTransferred looks the message up in the migration's own record.
func (p *Processor) alreadyTransferred(ctx context.Context, migrationID, taskID, fingerprint string) (bool, error) {
	found, err := p.tasks.HasCompletedMailDuplicate(ctx, migrationID, taskID, fingerprint)
	if err != nil {
		return false, fmt.Errorf("check migration mail duplicate record: %w", markDatabaseError(err))
	}
	return found, nil
}

// mailErrorCode returns the API error code for a failed mail operation, or "".
// Mail tasks store the code instead of an error text, because the text could
// quote the server. Folder and subject are in the task metadata.
func mailErrorCode(err error) string {
	for _, known := range []struct {
		err  error
		code string
	}{
		{storage.ErrIMAPMessageTooLarge, "IMAP_MESSAGE_TOO_LARGE"},
		{storage.ErrIMAPMessageRejected, "IMAP_MESSAGE_REJECTED"},
		{storage.ErrIMAPContentMismatch, "IMAP_CONTENT_MISMATCH"},
		{storage.ErrIMAPMailboxFull, "IMAP_MAILBOX_FULL"},
		{storage.ErrIMAPAuth, "IMAP_AUTH_FAILED"},
		{storage.ErrIMAPDisabled, "IMAP_DISABLED"},
		{storage.ErrTLSCertificate, "IMAP_CERTIFICATE_INVALID"},
		{storage.ErrServerUnreachable, "IMAP_SERVER_UNREACHABLE"},
	} {
		if errors.Is(err, known.err) {
			return known.code
		}
	}
	return ""
}
