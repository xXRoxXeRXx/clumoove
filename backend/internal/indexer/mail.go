package indexer

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"backend/internal/db"
	"backend/internal/storage"
)

// indexMailFolders walks each selected mail folder and its nested subfolders
// read-only, creating directory tasks for folder structure and message tasks
// for each email. It never logs subjects, sender addresses, or message bodies.
func indexMailFoldersClaim(
	ctx context.Context,
	migrations MigrationStore,
	client IndexSource,
	selectedMails []string,
	mailFolderMapping map[string]string,
	migID string,
	totalFiles *int,
	totalDirs *int,
	totalBytes *int64,
	indexedPaths map[string]bool,
	indexErrors *[]db.IndexingErrorInput,
	discoveryGeneration int64,
) error {
	mailSrc, ok := client.(storage.MailSource)
	if !ok {
		return fmt.Errorf("source provider does not support mail indexing")
	}

	explicitSelected := make(map[string]bool, len(selectedMails))
	for _, f := range selectedMails {
		norm := storage.NormalizeMailFolderPath(f)
		if norm != "/" {
			explicitSelected[norm] = true
		}
	}
	mappedKeys := make(map[string]bool, len(mailFolderMapping))
	for k := range mailFolderMapping {
		norm := storage.NormalizeMailFolderPath(k)
		if norm != "/" {
			mappedKeys[norm] = true
		}
	}

	folders := deduplicateSelectedPaths(selectedMails)
	visited := make(map[string]bool)
	queue := make([]string, 0, len(folders))
	for _, f := range folders {
		norm := "/" + strings.Trim(strings.TrimSpace(f), "/")
		if norm == "/" {
			// Root "/" means all top-level folders.
			top, err := client.GetDirectoryListing(ctx, "mails", "/")
			if err != nil {
				*indexErrors = append(*indexErrors, db.IndexingErrorInput{
					Path:         "/",
					ResourceType: "mails",
					ErrorMessage: "Unable to list mail folders.",
				})
				continue
			}
			for _, item := range top {
				if item.Path != "" && !visited[item.Path] {
					visited[item.Path] = true
					queue = append(queue, item.Path)
				}
			}
			continue
		}
		if !visited[norm] {
			visited[norm] = true
			queue = append(queue, norm)
		}
	}

	// Track \Noselect folders discovered from GetDirectoryListing so we still
	// traverse their children without attempting EXAMINE on non-selectable containers.
	noSelect := make(map[string]bool)

	for len(queue) > 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		folderPath := queue[0]
		queue = queue[1:]

		targetFolder := storage.ResolveMailTargetFolder(folderPath, mailFolderMapping)
		trimmedTarget := strings.Trim(targetFolder, "/")
		if trimmedTarget != "" && !strings.EqualFold(trimmedTarget, "INBOX") && !noSelect[folderPath] {
			dirKey := fmt.Sprintf("dir:mails:%s", targetFolder)
			if !indexedPaths[dirKey] {
				indexedPaths[dirKey] = true
				mkdirMetaMap := directoryTaskMetadata()
				mkdirMetaMap["imap_target_folder"] = targetFolder
				mkdirMeta, _ := json.Marshal(mkdirMetaMap)
				mkdirTask := &db.Task{
					MigrationID:  migID,
					ResourceType: "mails",
					FilePath:     folderPath,
					FileSize:     0,
					Status:       "PENDING",
					Metadata:     mkdirMeta,
				}
				if _, err := migrations.CreateMigrationTaskWhileIndexingClaim(mkdirTask, discoveryGeneration); err != nil {
					return err
				}
				*totalDirs++
			}
		}

		// Discover child folders before listing messages so nested structures are preserved.
		children, listErr := client.GetDirectoryListing(ctx, "mails", folderPath)
		if listErr == nil {
			for _, child := range children {
				if child.Path == "" || visited[child.Path] {
					continue
				}
				childNorm := storage.NormalizeMailFolderPath(child.Path)
				// When the user reviewed a folder mapping, any known mapped folder
				// that was not selected (for example INBOX.Papierkorb or INBOX.Spam)
				// must stay excluded even when its parent folder is selected.
				if mappedKeys[childNorm] && !explicitSelected[childNorm] {
					continue
				}
				visited[child.Path] = true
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
			*indexErrors = append(*indexErrors, db.IndexingErrorInput{
				Path:         folderPath,
				ResourceType: "mails",
				ErrorMessage: "Unable to list messages in mail folder.",
			})
			continue
		}

		batch := make([]*db.Task, 0, len(msgs))
		var batchBytes int64
		for _, msg := range msgs {
			taskPath := fmt.Sprintf("%s/%d:%d", folderPath, msg.UIDValidity, msg.UID)
			key := resourceIndexKey("mails", taskPath)
			if indexedPaths[key] {
				continue
			}
			indexedPaths[key] = true

			fp := storage.MailFingerprint(targetFolder, storage.MailDuplicateQuery{
				MessageID: msg.MessageID,
				Date:      msg.Date,
				From:      msg.From,
				Subject:   msg.Subject,
				Size:      msg.Size,
			})
			props := map[string]string{
				"imap_mailbox":       msg.Mailbox,
				"imap_folder":        folderPath,
				"imap_target_folder": targetFolder,
				"imap_uid_validity":  strconv.FormatUint(uint64(msg.UIDValidity), 10),
				"imap_uid":          strconv.FormatUint(uint64(msg.UID), 10),
				"mail_message_id":   msg.MessageID,
				"mail_date":         msg.Date,
				"mail_from":         msg.From,
				"mail_subject":      msg.Subject,
				"mail_flags":        strings.Join(msg.Flags, ","),
				"mail_keywords":     strings.Join(msg.Keywords, ","),
				"mail_fingerprint":  fp,
			}
			if !msg.InternalDate.IsZero() {
				props["mail_received_at"] = msg.InternalDate.UTC().Format(time.RFC3339Nano)
			}
			meta := storage.FileMetadata{
				ModifiedTime: msg.InternalDate,
				CustomProps:  props,
			}
			metaJSON, err := json.Marshal(meta)
			if err != nil {
				metaJSON = []byte("{}")
			}
			batch = append(batch, &db.Task{
				MigrationID:  migID,
				ResourceType: "mails",
				FilePath:     taskPath,
				FileSize:     msg.Size,
				Status:       "PENDING",
				Metadata:     metaJSON,
			})
			batchBytes += msg.Size
		}

		if len(batch) > 0 {
			if _, err := migrations.BulkCreateMigrationTasksWhileIndexingClaim(ctx, migID, discoveryGeneration, batch); err != nil {
				return err
			}
			*totalFiles += len(batch)
			*totalBytes += batchBytes
		}
	}

	return nil
}
