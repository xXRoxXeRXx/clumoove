package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"slices"
	"strings"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/storage"
)

type scannedMail struct {
	folder      string
	mailbox     string
	uidValidity uint32
	uid         uint32
	gmailMsgID  uint64
}

type gmailBackupEntry struct {
	msg        storage.MailMessage
	folderPath string
	normDir    string
	priority   int
	labels     map[string]string
	// folderLabels maps every scanned folder of the message to its label.
	folderLabels map[string]string
}

func addNormalizedGmailLabel(dst map[string]string, raw string) {
	lbl := strings.TrimSpace(raw)
	if lbl == "" || strings.EqualFold(lbl, `\All`) {
		return
	}
	key := lbl
	if strings.HasPrefix(lbl, `\`) {
		key = strings.ToLower(lbl)
	}
	if _, exists := dst[key]; !exists {
		dst[key] = lbl
	}
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func isWholeMailboxSelection(selected []string) bool {
	if len(selected) == 0 {
		return true
	}
	for _, s := range selected {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" || trimmed == "/" {
			return true
		}
	}
	return false
}

// isExcludedDefaultMailFolder reports whether a folder represents spam/junk or
// trash and should be excluded when backing up the whole mailbox by default.
func isExcludedDefaultMailFolder(res storage.CloudResource) bool {
	return storage.IsDefaultExcludedMailRole(storage.DetectMailFolderRole(res.Path, res.Metadata.CustomProps["imap_special_use"]))
}

func parseMailSentTime(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if t, err := mail.ParseDate(raw); err == nil {
		utc := t.UTC()
		return &utc
	}
	for _, layout := range []string{
		time.RFC3339,
		time.RFC1123Z,
		time.RFC1123,
		"Mon, 2 Jan 2006 15:04:05 -0700 (MST)",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			utc := t.UTC()
			return &utc
		}
	}
	return nil
}

func scanMail(ctx context.Context, source SourceProvider, selected []string) ([]scannedFile, []scannedDirectory, runStats, error) {
	mailSrc, ok := source.(storage.MailSource)
	if !ok {
		return nil, nil, runStats{}, errors.New("backup source does not support mail listing")
	}

	wholeMailbox := isWholeMailboxSelection(selected)
	visited := make(map[string]struct{})
	noSelect := make(map[string]bool)
	folderRoles := make(map[string]string)
	if lister, ok := source.(storage.MailFolderLister); ok {
		allFolders, err := lister.ListMailFolders(ctx)
		if err != nil {
			return nil, nil, runStats{}, err
		}
		for _, f := range allFolders {
			norm := storage.NormalizeMailFolderPath(f.Path)
			role := f.Role
			if role == "" {
				role = storage.DetectMailFolderRole(norm, f.SpecialUse)
			}
			if role != "" {
				folderRoles[norm] = role
			}
			if f.NoSelect {
				noSelect[norm] = true
			}
		}
	}
	var queue []string

	if wholeMailbox {
		top, err := source.GetDirectoryListing(ctx, "mails", "/")
		if err != nil {
			return nil, nil, runStats{}, err
		}
		for _, item := range top {
			if item.Path == "" || isExcludedDefaultMailFolder(item) {
				continue
			}
			normItem := storage.NormalizeMailFolderPath(item.Path)
			if role := folderRoles[normItem]; role == storage.MailRoleJunk || role == storage.MailRoleTrash {
				continue
			}
			if _, seen := visited[item.Path]; seen {
				continue
			}
			visited[item.Path] = struct{}{}
			if item.Metadata.CustomProps != nil {
				if item.Metadata.CustomProps["imap_noselect"] == "true" {
					noSelect[normItem] = true
				}
				if role := item.Metadata.CustomProps["imap_role"]; role != "" {
					folderRoles[normItem] = role
				}
			}
			queue = append(queue, item.Path)
		}
	} else {
		for _, raw := range selected {
			norm := "/" + strings.Trim(strings.TrimSpace(raw), "/")
			if norm == "/" {
				continue
			}
			if _, seen := visited[norm]; seen {
				continue
			}
			visited[norm] = struct{}{}
			queue = append(queue, norm)
		}
	}

	files := make([]scannedFile, 0)
	directories := make([]scannedDirectory, 0)
	seenFiles := make(map[string]struct{})
	seenDirs := make(map[string]struct{})
	gmailCoalesced := make(map[uint64]*gmailBackupEntry)
	var gmailOrder []uint64

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, runStats{}, err
		}
		folderPath := queue[0]
		queue = queue[1:]

		normFolder := storage.NormalizeMailFolderPath(folderPath)
		folderRole := folderRoles[normFolder]
		if folderRole == "" {
			folderRole = storage.DetectMailFolderRole(normFolder, "")
		}

		normDir, err := backuprepo.NormalizeRelativePath(strings.TrimPrefix(folderPath, "/"))
		if err != nil {
			return nil, nil, runStats{}, err
		}
		if _, exists := seenDirs[normDir]; !exists {
			seenDirs[normDir] = struct{}{}
			directories = append(directories, scannedDirectory{relativePath: normDir})
		}

		children, err := source.GetDirectoryListing(ctx, "mails", folderPath)
		if err != nil {
			// A snapshot without the subfolders would look complete.
			return nil, nil, runStats{}, err
		}
		for _, child := range children {
			if child.Path == "" {
				continue
			}
			childNorm := storage.NormalizeMailFolderPath(child.Path)
			// Spam and trash are only backed up if they were selected themselves. Those
			// are already in the queue.
			if isExcludedDefaultMailFolder(child) || storage.IsDefaultExcludedMailRole(folderRoles[childNorm]) {
				continue
			}
			if _, seen := visited[child.Path]; seen {
				continue
			}
			visited[child.Path] = struct{}{}
			if child.Metadata.CustomProps != nil {
				if child.Metadata.CustomProps["imap_noselect"] == "true" {
					noSelect[childNorm] = true
				}
				if role := child.Metadata.CustomProps["imap_role"]; role != "" {
					folderRoles[childNorm] = role
				}
			}
			queue = append(queue, child.Path)
		}

		if noSelect[normFolder] {
			continue
		}

		msgs, err := mailSrc.ListMailMessages(ctx, folderPath)
		if err != nil {
			return nil, nil, runStats{}, err
		}

		folderPriority := storage.GmailFolderPriority(folderRole)
		folderLabel := storage.GmailLabelForFolder(normFolder, folderRole)

		for _, msg := range msgs {
			if msg.GmailMsgID != 0 {
				entry, exists := gmailCoalesced[msg.GmailMsgID]
				if !exists {
					entry = &gmailBackupEntry{
						msg:          msg,
						folderPath:   folderPath,
						normDir:      normDir,
						priority:     folderPriority,
						labels:       make(map[string]string),
						folderLabels: make(map[string]string),
					}
					gmailCoalesced[msg.GmailMsgID] = entry
					gmailOrder = append(gmailOrder, msg.GmailMsgID)
				} else if folderPriority > entry.priority {
					entry.msg = msg
					entry.folderPath = folderPath
					entry.normDir = normDir
					entry.priority = folderPriority
				}
				entry.folderLabels[normDir] = folderLabel
				for _, rawLbl := range msg.Labels {
					addNormalizedGmailLabel(entry.labels, rawLbl)
				}
				if folderLabel != "" {
					addNormalizedGmailLabel(entry.labels, folderLabel)
				}
				continue
			}

			relPath, err := backuprepo.NormalizeRelativePath(fmt.Sprintf("%s/%d-%d.eml", normDir, msg.UIDValidity, msg.UID))
			if err != nil {
				return nil, nil, runStats{}, err
			}
			if _, dup := seenFiles[relPath]; dup {
				continue
			}
			seenFiles[relPath] = struct{}{}

			file, err := buildScannedMailFile(folderPath, relPath, msg, nil, nil)
			if err != nil {
				return nil, nil, runStats{}, err
			}
			files = append(files, file)
		}
	}

	for _, gmID := range gmailOrder {
		entry := gmailCoalesced[gmID]
		relPath, err := backuprepo.NormalizeRelativePath(fmt.Sprintf("%s/%d-%d.eml", entry.normDir, entry.msg.UIDValidity, entry.msg.UID))
		if err != nil {
			return nil, nil, runStats{}, err
		}
		if _, dup := seenFiles[relPath]; dup {
			continue
		}
		seenFiles[relPath] = struct{}{}

		var labels []string
		if len(entry.labels) > 0 {
			labels = make([]string, 0, len(entry.labels))
			for _, lbl := range entry.labels {
				labels = append(labels, lbl)
			}
			slices.Sort(labels)
		}
		file, err := buildScannedMailFile(entry.folderPath, relPath, entry.msg, labels, entry.folderLabels)
		if err != nil {
			return nil, nil, runStats{}, err
		}
		files = append(files, file)
	}

	stats := runStats{totalFiles: len(files), totalDirs: len(directories)}
	for _, f := range files {
		stats.totalBytes += f.size
	}
	return files, directories, stats, nil
}

func buildScannedMailFile(folderPath, relPath string, msg storage.MailMessage, labels []string, folderLabels map[string]string) (scannedFile, error) {
	flags := append([]string(nil), msg.Flags...)
	slices.Sort(flags)
	keywords := append([]string(nil), msg.Keywords...)
	slices.Sort(keywords)

	var receivedAt *time.Time
	if !msg.InternalDate.IsZero() {
		utc := msg.InternalDate.UTC()
		receivedAt = &utc
	}

	meta := db.MailSnapshotMetadata{
		Folder:       folderPath,
		Mailbox:      msg.Mailbox,
		UIDValidity:  msg.UIDValidity,
		UID:          msg.UID,
		GmailMsgID:   msg.GmailMsgID,
		ReceivedAt:   receivedAt,
		Flags:        flags,
		Keywords:     keywords,
		Labels:       labels,
		FolderLabels: folderLabels,
		MessageID:    msg.MessageID,
		Subject:      msg.Subject,
		Sender:       msg.From,
		SentDate:     msg.Date,
		SentAt:       parseMailSentTime(msg.Date),
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return scannedFile{}, fmt.Errorf("marshal mail snapshot metadata: %w", err)
	}

	return scannedFile{
		sourcePath:   folderPath,
		relativePath: relPath,
		size:         msg.Size,
		mtime:        msg.InternalDate,
		metadata:     metaJSON,
		mail: &scannedMail{
			folder:      folderPath,
			mailbox:     msg.Mailbox,
			uidValidity: msg.UIDValidity,
			uid:         msg.UID,
			gmailMsgID:  msg.GmailMsgID,
		},
	}, nil
}

// mailServerRetryDelay is how long a run waits for a mail server that stays
// unreachable.
const mailServerRetryDelay = 15 * time.Minute

// mailReconnectDelays are the waits before a message is read again after the
// session to the mail server was lost. The source signs in again by itself.
var mailReconnectDelays = []time.Duration{time.Second, 5 * time.Second, 30 * time.Second}

// backupMailMessage stores one message. Servers end long sessions now and then,
// which must not cost the whole run.
func (c *Coordinator) backupMailMessage(ctx context.Context, job *db.BackupJob, mailSrc storage.MailSource, file scannedFile, stats *runStats, builder *packBuilder) (pendingFile, error) {
	for attempt := 0; ; attempt++ {
		before := *stats
		item, err := c.readMailMessage(ctx, job, mailSrc, file, stats, builder)
		if !errors.Is(err, storage.ErrServerUnreachable) || ctx.Err() != nil {
			return item, err
		}
		*stats = before
		if attempt == len(mailReconnectDelays) || !waitForBackupPoll(ctx, mailReconnectDelays[attempt]) {
			return item, err
		}
	}
}

func (c *Coordinator) readMailMessage(ctx context.Context, job *db.BackupJob, mailSrc storage.MailSource, file scannedFile, stats *runStats, builder *packBuilder) (pendingFile, error) {
	if file.mail == nil {
		return pendingFile{}, errors.New("missing mail identity for message backup")
	}
	reader, err := mailSrc.StreamMailMessage(ctx, file.mail.mailbox, file.mail.uidValidity, file.mail.uid)
	if err != nil {
		return pendingFile{}, err
	}
	counter := &countingReader{r: reader}
	blockIDs := make([]string, 0)
	fileHash, err := backuprepo.SplitBlocks(ctx, counter, func(entry backuprepo.Entry) error {
		hashKey := string(entry.Hash[:])
		if blockID, found := builder.catalogBlockID(hashKey); found {
			blockIDs = append(blockIDs, blockID)
			stats.deduplicatedBytes += int64(len(entry.Data))
			return nil
		}
		if builder.hasPendingBlock(hashKey) {
			blockIDs = append(blockIDs, hashKey)
			stats.deduplicatedBytes += int64(len(entry.Data))
			return nil
		}
		blockID, found, err := c.store.FindBackupBlockContext(ctx, job.ID, entry.Hash[:])
		if err != nil {
			return err
		}
		if found {
			blockIDs = append(blockIDs, blockID)
			stats.deduplicatedBytes += int64(len(entry.Data))
			return nil
		}
		if err := builder.add(ctx, entry); err != nil {
			return err
		}
		blockIDs = append(blockIDs, hashKey)
		return nil
	})
	closeErr := reader.Close()
	if err != nil {
		return pendingFile{}, err
	}
	if closeErr != nil {
		return pendingFile{}, closeErr
	}
	if counter.n != file.size {
		stats.totalBytes += counter.n - file.size
		file.size = counter.n
	}
	return pendingFile{file: file, fileHash: fileHash, blockIDs: blockIDs}, nil
}
