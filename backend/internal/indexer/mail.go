package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"backend/internal/db"
	"backend/internal/storage"
)

type gmailCoalescedMsg struct {
	msg            storage.MailMessage
	sourceFolder   string
	targetFolder   string
	targetPriority int
	labels         map[string]string
	// sourceFolders are all selected folders that show the message.
	sourceFolders []string
}

func isFatalMailIndexingError(err error) bool {
	return errors.Is(err, storage.ErrIMAPRateLimit) || errors.Is(err, storage.ErrIMAPAuth)
}

// indexMailFolders walks each selected mail folder and its nested subfolders
// read-only, creating directory tasks for folder structure and message tasks
// for each email. It never logs subjects, sender addresses, or message bodies.
func indexMailFoldersClaim(
	ctx context.Context,
	migrations MigrationStore,
	client IndexSource,
	targetProvider string,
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

	targetIsGmail := targetProvider == "gmail"

	// Discover folder roles and \Noselect flags upfront via MailFolderLister
	// when available so even explicitly selected folders (like /[Gmail]/All Mail)
	// have their RFC 6154 special-use role known without listing their parent.
	folderRoles := make(map[string]string)
	noSelect := make(map[string]bool)
	if lister, ok := client.(storage.MailFolderLister); ok {
		allFolders, err := lister.ListMailFolders(ctx)
		if err != nil {
			if isFatalMailIndexingError(err) {
				return err
			}
			*indexErrors = append(*indexErrors, db.IndexingErrorInput{
				Path:         "/",
				ResourceType: "mails",
				ErrorMessage: "Unable to list mail folders.",
			})
		} else {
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

	// excluded reports folders that a parent selection does not cover: those the
	// user saw in the folder mapping and left out, and spam and trash otherwise.
	excluded := func(folder storage.CloudResource) bool {
		norm := storage.NormalizeMailFolderPath(folder.Path)
		if explicitSelected[norm] {
			return false
		}
		if mappedKeys[norm] {
			return true
		}
		role := folderRoles[norm]
		if role == "" {
			role = storage.DetectMailFolderRole(norm, folder.Metadata.CustomProps["imap_special_use"])
		}
		return storage.IsDefaultExcludedMailRole(role)
	}
	visited := make(map[string]bool)
	// A selection is only an entry point: a selected folder stays in the queue
	// even below another selected one, because a deselected folder between them
	// ends the walk from above.
	queue := make([]string, 0, len(selectedMails))
	for _, f := range selectedMails {
		norm := storage.NormalizeMailFolderPath(f)
		if norm == "/" {
			// Root "/" means all top-level folders.
			top, err := client.GetDirectoryListing(ctx, "mails", "/")
			if err != nil {
				if isFatalMailIndexingError(err) {
					return err
				}
				*indexErrors = append(*indexErrors, db.IndexingErrorInput{
					Path:         "/",
					ResourceType: "mails",
					ErrorMessage: "Unable to list mail folders.",
				})
				continue
			}
			for _, item := range top {
				if item.Path != "" && !visited[item.Path] && !excluded(item) {
					visited[item.Path] = true
					if item.Metadata.CustomProps != nil {
						if item.Metadata.CustomProps["imap_noselect"] == "true" {
							noSelect[item.Path] = true
						}
						if role := item.Metadata.CustomProps["imap_role"]; role != "" {
							folderRoles[storage.NormalizeMailFolderPath(item.Path)] = role
						}
					}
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

	// Track Gmail-to-Gmail coalesced messages keyed by X-GM-MSGID so each
	// unique message is transferred once with all of its selected labels.
	gmailCoalesced := make(map[uint64]*gmailCoalescedMsg)
	var gmailOrder []uint64
	for len(queue) > 0 {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		folderPath := queue[0]
		queue = queue[1:]

		normFolder := storage.NormalizeMailFolderPath(folderPath)
		folderRole := folderRoles[normFolder]
		if folderRole == "" {
			folderRole = storage.DetectMailFolderRole(normFolder, "")
		}

		targetFolder := storage.ResolveMailTargetFolderWithRole(folderPath, folderRole, mailFolderMapping, targetIsGmail)
		// The names come from the source server and must not lead out of the target.
		if storage.ValidateMailFolderPath(folderPath) != nil || storage.ValidateMailFolderPath(targetFolder) != nil {
			*indexErrors = append(*indexErrors, db.IndexingErrorInput{
				Path:         folderPath,
				ResourceType: "mails",
				ErrorMessage: "Mail folder has an invalid name.",
			})
			continue
		}
		trimmedTarget := strings.Trim(targetFolder, "/")
		if trimmedTarget != "" && (!strings.EqualFold(trimmedTarget, "INBOX") || !storage.IsMailProvider(targetProvider)) && !noSelect[normFolder] {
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
		if listErr != nil {
			if isFatalMailIndexingError(listErr) {
				return listErr
			}
			*indexErrors = append(*indexErrors, db.IndexingErrorInput{
				Path:         folderPath,
				ResourceType: "mails",
				ErrorMessage: "Unable to list subfolders of mail folder.",
			})
		} else {
			for _, child := range children {
				if child.Path == "" || visited[child.Path] {
					continue
				}
				childNorm := storage.NormalizeMailFolderPath(child.Path)
				if excluded(child) {
					continue
				}
				visited[child.Path] = true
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
		}

		if noSelect[normFolder] {
			continue
		}

		msgs, err := mailSrc.ListMailMessages(ctx, folderPath)
		if err != nil {
			if isFatalMailIndexingError(err) {
				return err
			}
			*indexErrors = append(*indexErrors, db.IndexingErrorInput{
				Path:         folderPath,
				ResourceType: "mails",
				ErrorMessage: "Unable to list messages in mail folder.",
			})
			continue
		}

		// Apply target-independent Gmail source rules ("All Mail" contributes
		// only messages without any other label).
		msgs = storage.FilterGmailSourceMessages(folderRole, msgs)

		folderLabel := storage.GmailLabelForMappedFolder(folderPath, folderRole, targetFolder)
		folderPriority := storage.GmailFolderPriority(folderRole)

		batch := make([]*db.Task, 0, len(msgs))
		var batchBytes int64
		for _, msg := range msgs {
			if targetIsGmail && msg.GmailMsgID != 0 {
				entry, exists := gmailCoalesced[msg.GmailMsgID]
				if !exists {
					entry = &gmailCoalescedMsg{
						msg:            msg,
						sourceFolder:   folderPath,
						targetFolder:   targetFolder,
						targetPriority: folderPriority,
						labels:         make(map[string]string),
					}
					gmailCoalesced[msg.GmailMsgID] = entry
					gmailOrder = append(gmailOrder, msg.GmailMsgID)
				} else if folderPriority > entry.targetPriority {
					entry.msg = msg
					entry.sourceFolder = folderPath
					entry.targetFolder = targetFolder
					entry.targetPriority = folderPriority
				}
				if !slices.Contains(entry.sourceFolders, folderPath) {
					entry.sourceFolders = append(entry.sourceFolders, folderPath)
				}
				if folderLabel != "" {
					lblKey := folderLabel
					if strings.HasPrefix(folderLabel, `\`) {
						lblKey = strings.ToLower(folderLabel)
					}
					entry.labels[lblKey] = folderLabel
				}
				continue
			}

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
				"imap_uid":           strconv.FormatUint(uint64(msg.UID), 10),
				"mail_message_id":    msg.MessageID,
				"mail_date":          msg.Date,
				"mail_from":          msg.From,
				"mail_subject":       msg.Subject,
				"mail_flags":         strings.Join(msg.Flags, ","),
				"mail_keywords":      strings.Join(msg.Keywords, ","),
				"mail_fingerprint":   fp,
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

	if len(gmailOrder) > 0 {
		batch := make([]*db.Task, 0, len(gmailOrder))
		var batchBytes int64
		for _, gmID := range gmailOrder {
			entry := gmailCoalesced[gmID]
			msg := entry.msg
			taskPath := fmt.Sprintf("/__gmail__/%d", gmID)
			key := resourceIndexKey("mails", taskPath)
			if indexedPaths[key] {
				continue
			}
			indexedPaths[key] = true

			labels := make([]string, 0, len(entry.labels))
			for _, lbl := range entry.labels {
				labels = append(labels, lbl)
			}
			sort.Strings(labels)
			labelsJSON, _ := json.Marshal(labels)
			foldersJSON, _ := json.Marshal(entry.sourceFolders)

			fp := storage.MailFingerprint("__gmail__", storage.MailDuplicateQuery{
				MessageID: msg.MessageID,
				Date:      msg.Date,
				From:      msg.From,
				Subject:   msg.Subject,
				Size:      msg.Size,
			})
			props := map[string]string{
				"imap_mailbox":               msg.Mailbox,
				"imap_folder":                entry.sourceFolder,
				"imap_target_folder":         entry.targetFolder,
				"mail_source_folders_json":   string(foldersJSON),
				"imap_uid_validity":          strconv.FormatUint(uint64(msg.UIDValidity), 10),
				"imap_uid":                   strconv.FormatUint(uint64(msg.UID), 10),
				"mail_message_id":            msg.MessageID,
				"mail_date":                  msg.Date,
				"mail_from":                  msg.From,
				"mail_subject":               msg.Subject,
				"mail_flags":                 strings.Join(msg.Flags, ","),
				"mail_keywords":              strings.Join(msg.Keywords, ","),
				"mail_fingerprint":           fp,
				"mail_gmail_msgid":           strconv.FormatUint(gmID, 10),
				"mail_gmail_labels_json":     string(labelsJSON),
				"mail_gmail_single_transfer": "true",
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
