package restore

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/claim"
	"backend/internal/db"
	"backend/internal/storage"
	"backend/internal/throttle"
)

// previewMailTarget enumerates a mail restore preview without calling
// file-only provider methods such as FileExists or InspectResource.
func previewMailTarget(
	ctx context.Context,
	target PreviewTargetClient,
	preview *db.RestorePreview,
	items []db.RestorePreviewItem,
) (db.RestorePreviewStats, error) {
	existingFolders, err := enumerateMailTargetFolders(ctx, target)
	if err != nil {
		return db.RestorePreviewStats{}, err
	}

	stats := db.RestorePreviewStats{
		TargetCaseSensitive: true,
		ConflictExamples:    json.RawMessage("[]"),
	}
	for _, item := range items {
		if item.IsDir {
			stats.Directories++
			targetPath, err := previewTargetPath(preview.TargetRoot, item.RelativePath)
			if err != nil {
				return db.RestorePreviewStats{}, err
			}
			if _, exists := existingFolders[targetPath]; exists {
				stats.MergeableDirectories++
			}
			continue
		}
		stats.Files++
		stats.Bytes += item.SizeBytes
		if unavailable(item) {
			stats.UnavailableItems++
		}
	}
	return stats, nil
}

func enumerateMailTargetFolders(ctx context.Context, target PreviewTargetClient) (map[string]struct{}, error) {
	folders := make(map[string]struct{})
	if lister, ok := target.(storage.MailFolderLister); ok {
		list, err := lister.ListMailFolders(ctx)
		if err != nil {
			return nil, err
		}
		for _, f := range list {
			clean := path.Clean("/" + strings.TrimPrefix(f.Path, "/"))
			folders[clean] = struct{}{}
		}
		return folders, nil
	}

	queue := []string{"/"}
	visited := make(map[string]struct{}, 16)
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if _, seen := visited[current]; seen {
			continue
		}
		visited[current] = struct{}{}
		entries, err := target.GetDirectoryListing(ctx, db.MailBackupResourceType, current)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			clean := path.Clean("/" + strings.TrimPrefix(entry.Path, "/"))
			folders[clean] = struct{}{}
			if entry.IsDir {
				queue = append(queue, clean)
			}
		}
	}
	return folders, nil
}

// transferMailItem restores a single mail folder or message from a backup
// snapshot into an IMAP mailbox target. Messages are checked for duplicates
// first and never overwrite or delete existing mail.
func (c *Coordinator) transferMailItem(
	ctx context.Context,
	shutdown context.Context,
	held itemClaim,
	heldCtx context.Context,
	item *db.RestoreItem,
	repositoryProvider RepositorySource,
	targetProvider RestoreTarget,
	format backuprepo.Format,
	dataKeys map[string]*backuprepo.DataKey,
	throttler *throttle.MigrationThrottler,
) error {
	if item.IsDir {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err := targetProvider.CreateDirectory(heldCtx, db.MailBackupResourceType, item.TargetPath); err != nil {
			return err
		}
		return c.store.CompleteRestoreDirectoryContext(heldCtx, item.Lease(), item.RestoreRunID)
	}

	mailTarget, ok := targetProvider.(storage.MailTarget)
	if !ok {
		return fmt.Errorf("restore target does not support mail append: %w", storage.ErrUnsupportedResourceType)
	}

	var meta db.MailSnapshotMetadata
	if len(item.SourceMetadata) > 0 && string(item.SourceMetadata) != "null" {
		if err := json.Unmarshal(item.SourceMetadata, &meta); err != nil {
			return fmt.Errorf("decode mail snapshot metadata: %w", err)
		}
	}

	targetFolder := path.Dir(item.TargetPath)
	if targetFolder == "." || targetFolder == "" {
		targetFolder = "/INBOX"
	}

	dupQuery := storage.MailDuplicateQuery{
		MessageID: meta.MessageID,
		Date:      meta.SentDate,
		From:      meta.Sender,
		Subject:   meta.Subject,
		Size:      item.SizeBytes,
	}
	duplicate, err := mailTarget.FindMailDuplicate(ctx, targetFolder, dupQuery)
	if err != nil {
		return err
	}
	if duplicate {
		return c.store.SkipRestoreItemContext(ctx, item.Lease(), item.RestoreRunID, "RESTORE_TARGET_EXISTS")
	}

	recipes, expected, err := c.loadRestoreItemRecipes(ctx, item, format, dataKeys)
	if err != nil {
		return err
	}

	finishing, stopFinishing := context.WithCancel(heldCtx)
	defer stopFinishing()
	defer context.AfterFunc(shutdown, stopFinishing)()

	source := c.newBackupSource(repositoryProvider, format, recipes, item.SizeBytes, expected, throttler)
	reader, err := source.StreamDownload(ctx, db.MailBackupResourceType, item.SnapshotRelativePath)
	if err != nil {
		if source.err != nil {
			return source.err
		}
		return err
	}

	var internalDate time.Time
	if meta.ReceivedAt != nil && !meta.ReceivedAt.IsZero() {
		internalDate = meta.ReceivedAt.UTC()
	} else if item.SourceMTime.Valid {
		internalDate = item.SourceMTime.Time.UTC()
	}

	appendOpts := storage.MailAppendOptions{
		InternalDate: internalDate,
		Flags:        meta.Flags,
		Keywords:     meta.Keywords,
	}
	appendRes, appendErr := mailTarget.AppendMailMessage(ctx, targetFolder, reader, item.SizeBytes, appendOpts)
	_ = reader.Close()
	if source.err != nil {
		return source.err
	}
	if appendErr != nil {
		return appendErr
	}

	if err := held.Settle(); err != nil {
		return err
	}
	completed, err := c.store.CompleteRestoreItemContext(finishing, item.Lease(), item.RestoreRunID, item.SizeBytes, "SIZE_VERIFIED")
	if err != nil {
		return err
	}
	if !completed {
		return claim.ErrLost
	}
	if len(appendRes.DroppedKeywords) > 0 {
		return c.store.WarnRestoreItemContext(finishing, item.Lease(), item.RestoreRunID, "RESTORE_METADATA_UNSUPPORTED")
	}
	return nil
}

func (c *Coordinator) loadRestoreItemRecipes(
	ctx context.Context,
	item *db.RestoreItem,
	format backuprepo.Format,
	dataKeys map[string]*backuprepo.DataKey,
) ([]BlockRecipe, [sha256.Size]byte, error) {
	blocks, err := c.store.ListRestoreItemBlocksContext(ctx, item.ID, item.RestoreRunID)
	if err != nil {
		return nil, [sha256.Size]byte{}, err
	}
	recipes := make([]BlockRecipe, len(blocks))
	for i, block := range blocks {
		if len(block.PackSHA256) != sha256.Size || len(block.BlockSHA256) != sha256.Size {
			return nil, [sha256.Size]byte{}, errors.New("invalid restore block hash")
		}
		copy(recipes[i].PackSHA256[:], block.PackSHA256)
		copy(recipes[i].BlockSHA256[:], block.BlockSHA256)
		recipes[i].PackPath, recipes[i].PayloadOffset, recipes[i].PayloadLength, recipes[i].PlaintextSize = block.PackPath, block.PayloadOffset, block.PayloadLength, block.PlaintextSize
		if !format.Encrypted() {
			continue
		}
		if len(block.PackBlockID) != len(recipes[i].BlockID) {
			return nil, [sha256.Size]byte{}, errors.New("invalid restore block ID")
		}
		copy(recipes[i].BlockID[:], block.PackBlockID)
		if recipes[i].Key = dataKeys[block.DataKeyID]; recipes[i].Key == nil {
			return nil, [sha256.Size]byte{}, backuprepo.ErrDataKeyUnavailable
		}
	}
	var expected [sha256.Size]byte
	if len(item.FileSHA256) != sha256.Size {
		return nil, [sha256.Size]byte{}, errors.New("invalid restore file hash")
	}
	copy(expected[:], item.FileSHA256)
	return recipes, expected, nil
}
