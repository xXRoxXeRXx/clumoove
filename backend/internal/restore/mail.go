package restore

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/claim"
	"backend/internal/db"
	"backend/internal/storage"
	"backend/internal/throttle"
)

// resolveMailRestoreTargetPath computes the target mailbox path for a snapshot
// directory or message, applying mail folder mapping when configured.
func resolveMailRestoreTargetPath(targetRoot string, mapping map[string]string, relativePath string, isDir bool) (string, error) {
	cleanRoot := path.Clean(strings.TrimSpace(targetRoot))
	if cleanRoot == "" || cleanRoot == "." {
		cleanRoot = "/"
	}
	if len(mapping) == 0 {
		return previewTargetPath(cleanRoot, relativePath)
	}
	if isDir {
		srcFolder := storage.NormalizeMailFolderPath(relativePath)
		mappedFolder := storage.ResolveMailTargetFolder(srcFolder, mapping)
		if cleanRoot == "/" {
			return mappedFolder, nil
		}
		return previewTargetPath(cleanRoot, strings.TrimPrefix(mappedFolder, "/"))
	}
	relDir := path.Dir(relativePath)
	base := path.Base(relativePath)
	srcFolder := "/INBOX"
	if relDir != "." && relDir != "" && relDir != "/" {
		srcFolder = storage.NormalizeMailFolderPath(relDir)
	}
	mappedFolder := storage.ResolveMailTargetFolder(srcFolder, mapping)
	if cleanRoot == "/" {
		return path.Join(mappedFolder, base), nil
	}
	return previewTargetPath(cleanRoot, path.Join(strings.TrimPrefix(mappedFolder, "/"), base))
}

// planMailRestoreTargets computes deterministic target paths for every
// available item in a mail restore run, applying TargetRoot and
// MailFolderMapping without file-path reservations (multiple snapshot folders
// may legitimately merge into the same target folder).
func planMailRestoreTargets(rules mailPlacementRules, items []db.RestorePreviewItem) ([]db.RestoreTargetPath, error) {
	targets := make([]db.RestoreTargetPath, 0, len(items))
	for _, item := range items {
		if unavailable(item) {
			continue
		}
		tp, err := resolveMailRestoreTargetPath(rules.targetRoot, rules.mapping, item.RelativePath, item.IsDir)
		if err != nil {
			return nil, err
		}
		if !item.IsDir {
			meta, err := decodeMailMetadata(item.Metadata)
			if err != nil {
				return nil, err
			}
			if isGmailSnapshotItem(meta) {
				// The first place of several. The run decides with the folders of
				// the connected mailbox.
				tp = path.Join(rules.placements(item.RelativePath, meta)[0].folder, path.Base(item.RelativePath))
			}
		}
		targets = append(targets, db.RestoreTargetPath{
			RelativePath: item.RelativePath,
			TargetPath:   tp,
		})
	}
	return targets, nil
}

func decodeMailMetadata(raw json.RawMessage) (db.MailSnapshotMetadata, error) {
	var meta db.MailSnapshotMetadata
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &meta); err != nil {
			return meta, fmt.Errorf("decode mail snapshot metadata: %w", err)
		}
	}
	return meta, nil
}

func mailDuplicateQuery(meta db.MailSnapshotMetadata, sizeBytes int64) storage.MailDuplicateQuery {
	return storage.MailDuplicateQuery{
		MessageID: meta.MessageID,
		Date:      meta.SentDate,
		From:      meta.Sender,
		Subject:   meta.Subject,
		Size:      sizeBytes,
	}
}

func mailTargetFolderExists(existingFolders map[string]struct{}, targetFolder string) bool {
	norm := storage.NormalizeMailFolderPath(targetFolder)
	if _, ok := existingFolders[norm]; ok {
		return true
	}
	if strings.EqualFold(norm, "/INBOX") {
		for f := range existingFolders {
			if strings.EqualFold(f, "/INBOX") {
				return true
			}
		}
	}
	return false
}

// previewMailTarget enumerates a mail restore preview without calling
// file-only provider methods such as FileExists or InspectResource. When
// target folders already exist (such as restoring into original folders),
// existing messages are detected with the same read-only duplicate rules as
// mail migration so the preview reports added vs already-present counts.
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

	mailSrc, hasMailSrc := target.(storage.MailSource)
	mailTgt, hasMailTgt := target.(storage.MailTarget)
	folderCandidates := make(map[string][]storage.MailDuplicateQuery)

	findDuplicate := func(targetFolder string, q storage.MailDuplicateQuery) (bool, error) {
		normFolder := storage.NormalizeMailFolderPath(targetFolder)
		if !mailTargetFolderExists(existingFolders, normFolder) {
			return false, nil
		}
		if hasMailSrc {
			candidates, loaded := folderCandidates[normFolder]
			if !loaded {
				msgs, err := mailSrc.ListMailMessages(ctx, normFolder)
				if err != nil {
					return false, err
				}
				candidates = make([]storage.MailDuplicateQuery, 0, len(msgs))
				for _, m := range msgs {
					candidates = append(candidates, storage.MailDuplicateQuery{
						MessageID: m.MessageID,
						Date:      m.Date,
						From:      m.From,
						Subject:   m.Subject,
						Size:      m.Size,
					})
				}
				folderCandidates[normFolder] = candidates
			}
			for _, candidate := range candidates {
				if storage.MailDuplicateMatches(q, candidate) {
					return true, nil
				}
			}
			return false, nil
		}
		if hasMailTgt {
			return mailTgt.FindMailDuplicate(ctx, normFolder, q)
		}
		return false, nil
	}

	labelTarget, err := gmailLabelTarget(ctx, target)
	if err != nil {
		return db.RestorePreviewStats{}, err
	}
	rules, allMailFolder, err := connectedPlacementRules(ctx, target, labelTarget, preview.TargetRoot, preview.MailFolderMapping, preview.SelectedPaths)
	if err != nil {
		return db.RestorePreviewStats{}, err
	}
	// present reports whether a restore would skip the message.
	present := func(item db.RestorePreviewItem, meta db.MailSnapshotMetadata, targetPath string) (bool, error) {
		query := mailDuplicateQuery(meta, item.SizeBytes)
		if !isGmailSnapshotItem(meta) {
			return findDuplicate(targetFolderOf(targetPath), query)
		}
		if labelTarget != nil {
			for _, folder := range rules.gmailPlan(item.RelativePath, meta, allMailFolder).lookIn {
				if found, err := findDuplicate(folder, query); err != nil || found {
					return found, err
				}
			}
			return false, nil
		}
		for _, place := range rules.placements(item.RelativePath, meta) {
			if found, err := findDuplicate(place.folder, query); err != nil || !found {
				return false, err
			}
		}
		return true, nil
	}

	stats := db.RestorePreviewStats{
		TargetCaseSensitive: true,
	}
	examples := make([]conflictExample, 0)
	for _, item := range items {
		targetPath, err := resolveMailRestoreTargetPath(preview.TargetRoot, preview.MailFolderMapping, item.RelativePath, item.IsDir)
		if err != nil {
			return db.RestorePreviewStats{}, err
		}
		if item.IsDir {
			stats.Directories++
			if mailTargetFolderExists(existingFolders, targetPath) {
				stats.MergeableDirectories++
			}
			continue
		}
		stats.Files++
		stats.Bytes += item.SizeBytes
		if unavailable(item) {
			stats.UnavailableItems++
			continue
		}

		meta, err := decodeMailMetadata(item.Metadata)
		if err != nil {
			return db.RestorePreviewStats{}, err
		}
		dup, err := present(item, meta, targetPath)
		if err != nil {
			return db.RestorePreviewStats{}, err
		}
		if dup {
			stats.ExistingFiles++
			stats.ExpectedSkips++
			examples = append(examples, conflictExample{
				Path:    strings.TrimPrefix(targetPath, "/"),
				Outcome: "SKIP",
			})
		}
	}
	sort.SliceStable(examples, func(i, j int) bool { return examples[i].Path < examples[j].Path })
	examples = examples[:min(len(examples), 100)]
	encoded, err := json.Marshal(examples)
	if err != nil {
		return db.RestorePreviewStats{}, err
	}
	stats.ConflictExamples = encoded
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
	runTarget *db.RestoreRunTargetConnection,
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
		if !isGmailVirtualDirectory(item.SnapshotRelativePath) {
			if err := targetProvider.CreateDirectory(heldCtx, db.MailBackupResourceType, item.TargetPath); err != nil {
				return err
			}
		}
		return c.store.CompleteRestoreDirectoryContext(heldCtx, item.Lease(), item.RestoreRunID)
	}

	mailTarget, ok := targetProvider.(storage.MailTarget)
	if !ok {
		return fmt.Errorf("restore target does not support mail append: %w", storage.ErrUnsupportedResourceType)
	}
	meta, err := decodeMailMetadata(item.SourceMetadata)
	if err != nil {
		return err
	}

	// Once the message is in place, a cancelled run still records it.
	finishing, stopFinishing := context.WithCancel(heldCtx)
	defer stopFinishing()
	defer context.AfterFunc(shutdown, stopFinishing)()
	t := &mailItemTransfer{
		coordinator: c, finishing: finishing, held: held, item: item, meta: meta, target: mailTarget,
		repository: repositoryProvider, format: format, dataKeys: dataKeys, throttler: throttler,
	}

	if !isGmailSnapshotItem(meta) {
		return t.storeInFolders(ctx, []string{targetFolderOf(item.TargetPath)})
	}
	labelTarget, err := gmailLabelTarget(ctx, targetProvider)
	if err != nil {
		return err
	}
	var target db.RestoreRunTargetConnection
	if runTarget != nil {
		target = *runTarget
	}
	rules, allMailFolder, err := connectedPlacementRules(ctx, targetProvider, labelTarget, target.TargetRoot, target.MailFolderMapping, target.SelectedPaths)
	if err != nil {
		return err
	}
	if labelTarget != nil {
		return t.storeWithLabels(ctx, labelTarget, rules.gmailPlan(item.SnapshotRelativePath, meta, allMailFolder))
	}
	places := rules.placements(item.SnapshotRelativePath, meta)
	folders := make([]string, len(places))
	for i, place := range places {
		folders[i] = place.folder
	}
	return t.storeInFolders(ctx, folders)
}

// connectedPlacementRules completes the rules with the folders of a connected
// target. labelTarget is nil if the target is not a Gmail mailbox.
func connectedPlacementRules(ctx context.Context, target any, labelTarget storage.MailLabelTarget, targetRoot string, mapping map[string]string, selected []string) (mailPlacementRules, string, error) {
	rules := mailPlacementRules{targetRoot: targetRoot, mapping: mapping, selected: selected, targetIsGmail: labelTarget != nil}
	roles, err := discoverTargetFoldersByRole(ctx, target)
	if err != nil {
		return rules, "", err
	}
	rules.roles = roles
	if labelTarget == nil {
		return rules, "", nil
	}
	allMailFolder, err := labelTarget.AllMailFolder(ctx)
	return rules, allMailFolder, err
}

// mailItemTransfer stores one message of a snapshot in a mailbox.
type mailItemTransfer struct {
	coordinator *Coordinator
	finishing   context.Context
	held        itemClaim
	item        *db.RestoreItem
	meta        db.MailSnapshotMetadata
	target      storage.MailTarget
	repository  RepositorySource
	format      backuprepo.Format
	dataKeys    map[string]*backuprepo.DataKey
	throttler   *throttle.MigrationThrottler

	recipes         []BlockRecipe
	expected        [sha256.Size]byte
	recipesLoaded   bool
	droppedKeywords bool
}

// storeInFolders puts a copy into every folder that does not contain the message.
func (t *mailItemTransfer) storeInFolders(ctx context.Context, folders []string) error {
	query := mailDuplicateQuery(t.meta, t.item.SizeBytes)
	missing := make([]string, 0, len(folders))
	for _, folder := range folders {
		duplicate, err := t.target.FindMailDuplicate(ctx, folder, query)
		if err != nil {
			return err
		}
		if !duplicate {
			missing = append(missing, folder)
		}
	}
	if len(missing) == 0 {
		return t.skip(ctx)
	}
	for _, folder := range missing {
		if _, err := t.append(ctx, folder); err != nil {
			return err
		}
	}
	return t.complete()
}

// storeWithLabels stores the message once in a Gmail mailbox with its labels. An
// existing message only gets the labels it lacks.
func (t *mailItemTransfer) storeWithLabels(ctx context.Context, labels storage.MailLabelTarget, plan gmailStorePlan) error {
	query := mailDuplicateQuery(t.meta, t.item.SizeBytes)
	for _, folder := range plan.lookIn {
		match, err := labels.FindMailDuplicateWithLabels(ctx, folder, query)
		if err != nil {
			return err
		}
		if !match.Found {
			continue
		}
		if missing := storage.MissingGmailLabels(plan.labels, match.Labels); len(missing) > 0 {
			if _, _, err := labels.ApplyMailLabels(ctx, match.Mailbox, match.UIDValidity, match.UID, missing); err != nil {
				return err
			}
		}
		return t.skip(ctx)
	}

	stored, err := t.append(ctx, plan.folder)
	if err != nil {
		return err
	}
	var present []string
	if label := storage.GmailLabelForFolder(plan.folder, plan.role); label != "" {
		present = []string{label}
	}
	if missing := storage.MissingGmailLabels(plan.labels, present); len(missing) > 0 {
		if _, _, err := labels.ApplyMailLabels(ctx, stored.Mailbox, stored.UIDValidity, stored.UID, missing); err != nil {
			return err
		}
	}
	return t.complete()
}

func (t *mailItemTransfer) skip(ctx context.Context) error {
	return t.coordinator.store.SkipRestoreItemContext(ctx, t.item.Lease(), t.item.RestoreRunID, "RESTORE_TARGET_EXISTS")
}

// open streams the message from the backup. failure returns why the backup could
// not be read, which explains an error of the target better than its own text.
func (t *mailItemTransfer) open(ctx context.Context) (body io.ReadCloser, failure func() error, err error) {
	if !t.recipesLoaded {
		t.recipes, t.expected, err = t.coordinator.loadRestoreItemRecipes(ctx, t.item, t.format, t.dataKeys)
		if err != nil {
			return nil, nil, err
		}
		t.recipesLoaded = true
	}
	source := t.coordinator.newBackupSource(t.repository, t.format, t.recipes, t.item.SizeBytes, t.expected, t.throttler)
	body, err = source.StreamDownload(ctx, db.MailBackupResourceType, t.item.SnapshotRelativePath)
	if source.err != nil {
		err = source.err
	}
	return body, func() error { return source.err }, err
}

func (t *mailItemTransfer) append(ctx context.Context, folder string) (storage.MailAppendResult, error) {
	body, failure, err := t.open(ctx)
	if err != nil {
		return storage.MailAppendResult{}, err
	}
	stored, err := t.target.AppendMailMessage(ctx, folder, body, t.item.SizeBytes, mailAppendOptionsForItem(t.item, t.meta))
	_ = body.Close()
	if sourceErr := failure(); sourceErr != nil {
		return stored, sourceErr
	}
	if err != nil {
		return stored, err
	}
	t.droppedKeywords = t.droppedKeywords || len(stored.DroppedKeywords) > 0
	if stored.StoredSize != t.item.SizeBytes {
		err = t.verify(ctx, folder, stored)
	}
	return stored, err
}

// verify compares the content of a message whose size changed, because servers may
// rewrite line endings or headers.
func (t *mailItemTransfer) verify(ctx context.Context, folder string, stored storage.MailAppendResult) error {
	reader, ok := t.target.(storage.MailSource)
	if !ok {
		return fmt.Errorf("restore target cannot read messages back: %w", storage.ErrUnsupportedResourceType)
	}
	mailbox := stored.Mailbox
	if mailbox == "" {
		mailbox = strings.Trim(folder, "/")
	}
	_, err := storage.VerifyStoredMail(ctx,
		func(ctx context.Context) (io.ReadCloser, error) {
			return reader.StreamMailMessage(ctx, mailbox, stored.UIDValidity, stored.UID)
		},
		func(ctx context.Context) (io.ReadCloser, error) {
			body, _, err := t.open(ctx)
			return body, err
		})
	return err
}

func (t *mailItemTransfer) complete() error {
	if err := t.held.Settle(); err != nil {
		return err
	}
	store, lease, runID := t.coordinator.store, t.item.Lease(), t.item.RestoreRunID
	completed, err := store.CompleteRestoreItemContext(t.finishing, lease, runID, t.item.SizeBytes, "SIZE_VERIFIED")
	if err != nil {
		return err
	}
	if !completed {
		return claim.ErrLost
	}
	if t.droppedKeywords {
		return store.WarnRestoreItemContext(t.finishing, lease, runID, "RESTORE_METADATA_UNSUPPORTED")
	}
	return nil
}

func mailAppendOptionsForItem(item *db.RestoreItem, meta db.MailSnapshotMetadata) storage.MailAppendOptions {
	var internalDate time.Time
	if meta.ReceivedAt != nil && !meta.ReceivedAt.IsZero() {
		internalDate = meta.ReceivedAt.UTC()
	} else if item.SourceMTime.Valid {
		internalDate = item.SourceMTime.Time.UTC()
	}
	return storage.MailAppendOptions{
		InternalDate: internalDate,
		Flags:        meta.Flags,
		Keywords:     meta.Keywords,
	}
}

func isGmailSnapshotItem(meta db.MailSnapshotMetadata) bool {
	return meta.GmailMsgID != 0 || len(meta.Labels) > 0
}

func isGmailVirtualDirectory(snapshotRelPath string) bool {
	trimmed := strings.Trim(strings.TrimSpace(snapshotRelPath), "/")
	if trimmed == "" {
		return false
	}
	first := trimmed
	if idx := strings.IndexByte(trimmed, '/'); idx >= 0 {
		first = trimmed[:idx]
	}
	if strings.EqualFold(first, "[Gmail]") || strings.EqualFold(first, "[Google Mail]") {
		return true
	}
	return storage.DetectMailFolderRole("/"+trimmed, "") == storage.MailRoleAll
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
