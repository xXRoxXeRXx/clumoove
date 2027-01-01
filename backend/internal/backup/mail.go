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
	if res.Metadata.CustomProps != nil {
		switch strings.ToLower(strings.TrimSpace(res.Metadata.CustomProps["imap_special_use"])) {
		case "junk", "trash":
			return true
		}
	}
	switch strings.ToLower(strings.TrimSpace(res.Name)) {
	case "spam", "junk", "junk e-mail", "junk email", "bulk", "bulk mail",
		"trash", "deleted", "deleted items", "deleted messages", "bin",
		"papierkorb", "gelöschte elemente", "gelöschte objekte":
		return true
	}
	return false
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
			if _, seen := visited[item.Path]; seen {
				continue
			}
			visited[item.Path] = struct{}{}
			if item.Metadata.CustomProps != nil && item.Metadata.CustomProps["imap_noselect"] == "true" {
				noSelect[item.Path] = true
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

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, runStats{}, err
		}
		folderPath := queue[0]
		queue = queue[1:]

		normDir, err := backuprepo.NormalizeRelativePath(strings.TrimPrefix(folderPath, "/"))
		if err != nil {
			return nil, nil, runStats{}, err
		}
		if _, exists := seenDirs[normDir]; !exists {
			seenDirs[normDir] = struct{}{}
			directories = append(directories, scannedDirectory{relativePath: normDir})
		}

		children, listErr := source.GetDirectoryListing(ctx, "mails", folderPath)
		if listErr == nil {
			for _, child := range children {
				if child.Path == "" {
					continue
				}
				if wholeMailbox && isExcludedDefaultMailFolder(child) {
					continue
				}
				if _, seen := visited[child.Path]; seen {
					continue
				}
				visited[child.Path] = struct{}{}
				if child.Metadata.CustomProps != nil && child.Metadata.CustomProps["imap_noselect"] == "true" {
					noSelect[child.Path] = true
				}
				queue = append(queue, child.Path)
			}
		}

		if noSelect[folderPath] {
			continue
		}

		msgs, err := mailSrc.ListMailMessages(ctx, folderPath)
		if err != nil {
			return nil, nil, runStats{}, err
		}

		for _, msg := range msgs {
			relPath, err := backuprepo.NormalizeRelativePath(fmt.Sprintf("%s/%d-%d.eml", normDir, msg.UIDValidity, msg.UID))
			if err != nil {
				return nil, nil, runStats{}, err
			}
			if _, dup := seenFiles[relPath]; dup {
				continue
			}
			seenFiles[relPath] = struct{}{}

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
				Folder:      folderPath,
				Mailbox:     msg.Mailbox,
				UIDValidity: msg.UIDValidity,
				UID:         msg.UID,
				ReceivedAt:  receivedAt,
				Flags:       flags,
				Keywords:    keywords,
				MessageID:   msg.MessageID,
				Subject:     msg.Subject,
				Sender:      msg.From,
				SentDate:    msg.Date,
				SentAt:      parseMailSentTime(msg.Date),
			}
			metaJSON, err := json.Marshal(meta)
			if err != nil {
				return nil, nil, runStats{}, fmt.Errorf("marshal mail snapshot metadata: %w", err)
			}

			files = append(files, scannedFile{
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
				},
			})
		}
	}

	stats := runStats{totalFiles: len(files), totalDirs: len(directories)}
	for _, f := range files {
		stats.totalBytes += f.size
	}
	return files, directories, stats, nil
}

func (c *Coordinator) backupMailMessage(ctx context.Context, job *db.BackupJob, mailSrc storage.MailSource, file scannedFile, stats *runStats, builder *packBuilder) (pendingFile, error) {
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
