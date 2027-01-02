package restore

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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
func planMailRestoreTargets(targetRoot string, mapping map[string]string, items []db.RestorePreviewItem) ([]db.RestoreTargetPath, error) {
	targets := make([]db.RestoreTargetPath, 0, len(items))
	for _, item := range items {
		if unavailable(item) {
			continue
		}
		tp, err := resolveMailRestoreTargetPath(targetRoot, mapping, item.RelativePath, item.IsDir)
		if err != nil {
			return nil, err
		}
		targets = append(targets, db.RestoreTargetPath{
			RelativePath: item.RelativePath,
			TargetPath:   tp,
		})
	}
	return targets, nil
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

		var meta db.MailSnapshotMetadata
		if len(item.Metadata) > 0 && string(item.Metadata) != "null" {
			if err := json.Unmarshal(item.Metadata, &meta); err != nil {
				return db.RestorePreviewStats{}, fmt.Errorf("decode mail snapshot metadata: %w", err)
			}
		}
		targetFolder := path.Dir(targetPath)
		if targetFolder == "." || targetFolder == "" {
			targetFolder = "/INBOX"
		}
		dup, err := findDuplicate(targetFolder, storage.MailDuplicateQuery{
			MessageID: meta.MessageID,
			Date:      meta.SentDate,
			From:      meta.Sender,
			Subject:   meta.Subject,
			Size:      item.SizeBytes,
		})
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

	var meta db.MailSnapshotMetadata
	if len(item.SourceMetadata) > 0 && string(item.SourceMetadata) != "null" {
		if err := json.Unmarshal(item.SourceMetadata, &meta); err != nil {
			return fmt.Errorf("decode mail snapshot metadata: %w", err)
		}
	}

	var targetRoot string
	if runTarget != nil {
		targetRoot = runTarget.TargetRoot
	}

	if isGmailSnapshotItem(meta) {
		if lt, ok := targetProvider.(storage.MailLabelTarget); ok {
			if supported, capErr := lt.SupportsGmailLabels(ctx); capErr == nil && supported {
				return c.transferGmailItemToGmail(ctx, shutdown, held, heldCtx, item, meta, targetRoot, repositoryProvider, mailTarget, lt, targetProvider, format, dataKeys, throttler)
			}
		}
		return c.transferGmailItemToOtherMailbox(ctx, shutdown, held, heldCtx, item, meta, targetRoot, repositoryProvider, mailTarget, targetProvider, format, dataKeys, throttler)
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

	appendOpts := mailAppendOptionsForItem(item, meta)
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

func datedRestorePrefix(targetRoot string) string {
	return strings.Trim(strings.TrimSpace(targetRoot), "/")
}

func gmailLabelSubfolderName(label string) string {
	lbl := strings.TrimSpace(label)
	switch strings.ToLower(lbl) {
	case `\inbox`:
		return "INBOX"
	case `\sent`:
		return "Sent"
	case `\draft`, `\drafts`:
		return "Drafts"
	case `\starred`, `\flagged`:
		return "Starred"
	case `\important`:
		return "Important"
	case `\junk`:
		return "Spam"
	case `\trash`:
		return "Trash"
	default:
		return strings.Trim(lbl, "/")
	}
}

func cleanGmailLabels(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, r := range raw {
		lbl := strings.TrimSpace(r)
		if lbl == "" || strings.EqualFold(lbl, `\All`) {
			continue
		}
		key := lbl
		if strings.HasPrefix(lbl, `\`) {
			key = strings.ToLower(lbl)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, lbl)
	}
	return out
}

func discoverTargetFoldersByRole(ctx context.Context, target RestoreTarget) map[string]string {
	byRole := make(map[string]string)
	lister, ok := target.(storage.MailFolderLister)
	if !ok {
		return byRole
	}
	folders, err := lister.ListMailFolders(ctx)
	if err != nil {
		return byRole
	}
	for _, f := range folders {
		if f.NoSelect {
			continue
		}
		norm := storage.NormalizeMailFolderPath(f.Path)
		role := f.Role
		if role == "" {
			role = storage.DetectMailFolderRole(norm, f.SpecialUse)
		}
		if role != "" {
			if _, exists := byRole[role]; !exists {
				byRole[role] = norm
			}
		}
	}
	return byRole
}

func (c *Coordinator) transferGmailItemToGmail(
	ctx context.Context,
	shutdown context.Context,
	held itemClaim,
	heldCtx context.Context,
	item *db.RestoreItem,
	meta db.MailSnapshotMetadata,
	targetRoot string,
	repositoryProvider RepositorySource,
	mailTarget storage.MailTarget,
	labelTarget storage.MailLabelTarget,
	targetProvider RestoreTarget,
	format backuprepo.Format,
	dataKeys map[string]*backuprepo.DataKey,
	throttler *throttle.MigrationThrottler,
) error {
	dupQuery := storage.MailDuplicateQuery{
		MessageID: meta.MessageID,
		Date:      meta.SentDate,
		From:      meta.Sender,
		Subject:   meta.Subject,
		Size:      item.SizeBytes,
	}

	datedRoot := datedRestorePrefix(targetRoot)
	var (
		appendFolder   string
		appendRole     string
		desiredLabels  []string
		dupCheckFolder string
	)

	if datedRoot != "" {
		rawLabels := cleanGmailLabels(meta.Labels)
		if len(rawLabels) == 0 {
			desiredLabels = []string{datedRoot + "/Archive"}
		} else {
			seen := make(map[string]bool, len(rawLabels))
			for _, lbl := range rawLabels {
				sub := gmailLabelSubfolderName(lbl)
				if sub == "" {
					continue
				}
				prefixed := datedRoot + "/" + sub
				if !seen[prefixed] {
					seen[prefixed] = true
					desiredLabels = append(desiredLabels, prefixed)
				}
			}
			if len(desiredLabels) == 0 {
				desiredLabels = []string{datedRoot + "/Archive"}
			}
		}
		appendFolder = "/" + desiredLabels[0]
		dupCheckFolder = appendFolder
	} else {
		roles := discoverTargetFoldersByRole(ctx, targetProvider)
		allMailFolder := roles[storage.MailRoleAll]
		if allMailFolder == "" {
			allMailFolder = "/[Gmail]/All Mail"
		}
		desiredLabels = cleanGmailLabels(meta.Labels)
		appendFolder, appendRole = pickGmailAppendFolder(desiredLabels, roles, allMailFolder)
		dupCheckFolder = allMailFolder
	}

	match, err := labelTarget.FindMailDuplicateWithLabels(ctx, dupCheckFolder, dupQuery)
	if err != nil {
		return err
	}
	if !match.Found && storage.NormalizeMailFolderPath(appendFolder) != storage.NormalizeMailFolderPath(dupCheckFolder) {
		match, err = labelTarget.FindMailDuplicateWithLabels(ctx, appendFolder, dupQuery)
		if err != nil {
			return err
		}
	}
	if match.Found {
		missing := storage.MissingGmailLabels(desiredLabels, match.Labels)
		if len(missing) > 0 {
			if _, _, applyErr := labelTarget.ApplyMailLabels(ctx, match.Mailbox, match.UIDValidity, match.UID, missing); applyErr != nil {
				return applyErr
			}
		}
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

	appendOpts := mailAppendOptionsForItem(item, meta)
	appendRes, appendErr := mailTarget.AppendMailMessage(ctx, appendFolder, reader, item.SizeBytes, appendOpts)
	_ = reader.Close()
	if source.err != nil {
		return source.err
	}
	if appendErr != nil {
		return appendErr
	}

	var existingOnAppend []string
	if lbl := storage.GmailLabelForFolder(appendFolder, appendRole); lbl != "" {
		existingOnAppend = []string{lbl}
	}
	remaining := storage.MissingGmailLabels(desiredLabels, existingOnAppend)
	if len(remaining) > 0 {
		if _, _, applyErr := labelTarget.ApplyMailLabels(ctx, appendRes.Mailbox, appendRes.UIDValidity, appendRes.UID, remaining); applyErr != nil {
			return applyErr
		}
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

func pickGmailAppendFolder(labels []string, targetRoles map[string]string, allMailFolder string) (folder string, role string) {
	roleFor := func(r, fallback string) string {
		if f := targetRoles[r]; f != "" {
			return f
		}
		return fallback
	}
	for _, l := range labels {
		if strings.EqualFold(l, `\Sent`) {
			return roleFor(storage.MailRoleSent, "/[Gmail]/Sent Mail"), storage.MailRoleSent
		}
	}
	for _, l := range labels {
		if strings.EqualFold(l, `\Draft`) || strings.EqualFold(l, `\Drafts`) {
			return roleFor(storage.MailRoleDrafts, "/[Gmail]/Drafts"), storage.MailRoleDrafts
		}
	}
	for _, l := range labels {
		if strings.EqualFold(l, `\Inbox`) {
			return "/INBOX", storage.MailRoleInbox
		}
	}
	for _, l := range labels {
		if !strings.HasPrefix(l, `\`) {
			return storage.NormalizeMailFolderPath(l), ""
		}
	}
	for _, l := range labels {
		switch strings.ToLower(l) {
		case `\junk`:
			return roleFor(storage.MailRoleJunk, "/[Gmail]/Spam"), storage.MailRoleJunk
		case `\trash`:
			return roleFor(storage.MailRoleTrash, "/[Gmail]/Trash"), storage.MailRoleTrash
		case `\starred`, `\flagged`:
			return roleFor(storage.MailRoleFlagged, "/[Gmail]/Starred"), storage.MailRoleFlagged
		case `\important`:
			return roleFor(storage.MailRoleImportant, "/[Gmail]/Important"), storage.MailRoleImportant
		}
	}
	return allMailFolder, storage.MailRoleAll
}

func resolveGmailTargetFoldersForNonGmail(ctx context.Context, targetProvider RestoreTarget, meta db.MailSnapshotMetadata, targetRoot string) []string {
	datedRoot := datedRestorePrefix(targetRoot)
	labels := cleanGmailLabels(meta.Labels)

	var folders []string
	seen := make(map[string]bool)
	addFolder := func(f string) {
		norm := storage.NormalizeMailFolderPath(f)
		if norm == "" || norm == "/" || seen[norm] {
			return
		}
		seen[norm] = true
		folders = append(folders, norm)
	}

	if datedRoot != "" {
		if len(labels) == 0 {
			addFolder("/" + datedRoot + "/Archive")
			return folders
		}
		for _, lbl := range labels {
			if sub := gmailLabelSubfolderName(lbl); sub != "" {
				addFolder("/" + datedRoot + "/" + sub)
			}
		}
		if len(folders) == 0 {
			addFolder("/" + datedRoot + "/Archive")
		}
		return folders
	}

	roles := discoverTargetFoldersByRole(ctx, targetProvider)
	roleOr := func(role, fallback string) string {
		if f := roles[role]; f != "" {
			return f
		}
		return fallback
	}
	archiveFolder := roleOr(storage.MailRoleArchive, "/Archive")
	if len(labels) == 0 {
		addFolder(archiveFolder)
		return folders
	}
	for _, lbl := range labels {
		switch strings.ToLower(lbl) {
		case `\inbox`:
			addFolder("/INBOX")
		case `\sent`:
			addFolder(roleOr(storage.MailRoleSent, "/Sent"))
		case `\draft`, `\drafts`:
			addFolder(roleOr(storage.MailRoleDrafts, "/Drafts"))
		case `\starred`, `\flagged`:
			addFolder(roleOr(storage.MailRoleFlagged, "/Starred"))
		case `\important`:
			addFolder(roleOr(storage.MailRoleImportant, "/Important"))
		case `\junk`:
			addFolder(roleOr(storage.MailRoleJunk, "/Junk"))
		case `\trash`:
			addFolder(roleOr(storage.MailRoleTrash, "/Trash"))
		default:
			addFolder(lbl)
		}
	}
	if len(folders) == 0 {
		addFolder(archiveFolder)
	}
	return folders
}

func (c *Coordinator) transferGmailItemToOtherMailbox(
	ctx context.Context,
	shutdown context.Context,
	held itemClaim,
	heldCtx context.Context,
	item *db.RestoreItem,
	meta db.MailSnapshotMetadata,
	targetRoot string,
	repositoryProvider RepositorySource,
	mailTarget storage.MailTarget,
	targetProvider RestoreTarget,
	format backuprepo.Format,
	dataKeys map[string]*backuprepo.DataKey,
	throttler *throttle.MigrationThrottler,
) error {
	targetFolders := resolveGmailTargetFoldersForNonGmail(ctx, targetProvider, meta, targetRoot)
	dupQuery := storage.MailDuplicateQuery{
		MessageID: meta.MessageID,
		Date:      meta.SentDate,
		From:      meta.Sender,
		Subject:   meta.Subject,
		Size:      item.SizeBytes,
	}

	pendingFolders := make([]string, 0, len(targetFolders))
	for _, folder := range targetFolders {
		duplicate, err := mailTarget.FindMailDuplicate(ctx, folder, dupQuery)
		if err != nil {
			return err
		}
		if !duplicate {
			pendingFolders = append(pendingFolders, folder)
		}
	}
	if len(pendingFolders) == 0 {
		return c.store.SkipRestoreItemContext(ctx, item.Lease(), item.RestoreRunID, "RESTORE_TARGET_EXISTS")
	}

	recipes, expected, err := c.loadRestoreItemRecipes(ctx, item, format, dataKeys)
	if err != nil {
		return err
	}

	finishing, stopFinishing := context.WithCancel(heldCtx)
	defer stopFinishing()
	defer context.AfterFunc(shutdown, stopFinishing)()

	appendOpts := mailAppendOptionsForItem(item, meta)
	droppedAnyKeywords := false
	for _, folder := range pendingFolders {
		source := c.newBackupSource(repositoryProvider, format, recipes, item.SizeBytes, expected, throttler)
		reader, err := source.StreamDownload(ctx, db.MailBackupResourceType, item.SnapshotRelativePath)
		if err != nil {
			if source.err != nil {
				return source.err
			}
			return err
		}
		appendRes, appendErr := mailTarget.AppendMailMessage(ctx, folder, reader, item.SizeBytes, appendOpts)
		_ = reader.Close()
		if source.err != nil {
			return source.err
		}
		if appendErr != nil {
			return appendErr
		}
		if len(appendRes.DroppedKeywords) > 0 {
			droppedAnyKeywords = true
		}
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
	if droppedAnyKeywords {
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
