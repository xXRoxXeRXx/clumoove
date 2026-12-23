package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/sanitize"
	"backend/internal/storage"
)

// taskToCreate is the provider-independent result of delta calculation.
type taskToCreate struct {
	filePath           string
	fileSize           int64
	sourceHash         string
	resourceType       string
	action             string
	side               string // source or target
	id                 string
	prerequisiteTaskID string
}

// contentRewriters names the providers of both sides of a sync, some of which
// change certain files after an upload (see storage.TargetRewritesContent).
type contentRewriters struct {
	source, target string
}

// matchWithoutBaseline reports whether two files with different size or hash
// are taken as copies of each other when no earlier pass recorded them. That
// holds if the provider rewrites the file type and its copy is not older than
// the other side, so the other side has not changed since the copy was made.
func (r contentRewriters) matchWithoutBaseline(src, tgt fileState) bool {
	if src.Size <= 0 || tgt.Size <= 0 {
		return false
	}
	notOlder := func(rewritten, other fileState) bool {
		return rewritten.LastModified.IsZero() || other.LastModified.IsZero() ||
			other.LastModified.Sub(rewritten.LastModified) < 2*time.Second
	}
	if storage.TargetRewritesContent(r.target, tgt.Path) {
		return notOlder(tgt, src)
	}
	return storage.TargetRewritesContent(r.source, src.Path) && notOlder(src, tgt)
}

// dropReservedCounterparts removes the entries of one side whose path on the
// other side, given by counterpartPath, is reserved by that side's provider.
func dropReservedCounterparts(
	syncJobID, side, counterpartProvider string,
	files map[string]fileState, dirs map[string]bool, dirETags map[string]string,
	counterpartPath func(relPath string) string,
) {
	skipped, example, reason := 0, "", ""
	drop := func(relPath string, isDir bool) bool {
		why, reserved := storage.ReservedTargetPath(counterpartProvider, counterpartPath(relPath), isDir)
		if reserved {
			skipped++
			example, reason = relPath, why
		}
		return reserved
	}
	for relPath := range files {
		if drop(relPath, false) {
			delete(files, relPath)
		}
	}
	for relPath := range dirs {
		if drop(relPath, true) {
			delete(dirs, relPath)
			delete(dirETags, relPath)
		}
	}
	if skipped > 0 {
		slog.Warn("sync paths reserved by the other provider skipped", "sync_job_id", syncJobID, "side", side, "counterpart_provider", counterpartProvider, "count", skipped, "example_path", example, "reason", reason)
	}
}

// calculateFileDelta computes file transfer, conflict-copy, and deletion tasks
// from the current source/target scans and previous pass baselines.
func calculateFileDelta(
	syncJobID, direction, conflictStrategy string,
	deletePropagation bool,
	sourceMap, targetMap map[string]fileState,
	prevSource, prevTarget map[string]db.SyncState,
	rewriters contentRewriters,
) (renameTasks, tasks []taskToCreate) {
	allKeys := make(map[string]bool, len(sourceMap)+len(targetMap)+len(prevSource)+len(prevTarget))
	for k := range sourceMap {
		allKeys[k] = true
	}
	for k := range targetMap {
		allKeys[k] = true
	}
	for k := range prevSource {
		allKeys[k] = true
	}
	for k := range prevTarget {
		allKeys[k] = true
	}

	for S := range allKeys {
		srcFile, hasSrc := sourceMap[S]
		tgtFile, hasTgt := targetMap[S]
		pSrc, hasPrevSrc := prevSource[S]
		pTgt, hasPrevTgt := prevTarget[S]

		// Direct equality check between source and target file
		inSyncDirectMatch := hasSrc && hasTgt && isFileMatchingTarget(srcFile, tgtFile)
		if hasSrc && hasTgt && !hasPrevSrc && !hasPrevTgt && rewriters.matchWithoutBaseline(srcFile, tgtFile) {
			inSyncDirectMatch = true
		}

		// Source modified check
		srcModified := false
		if hasSrc {
			if inSyncDirectMatch {
				srcModified = false
			} else if hasPrevSrc {
				srcModified = isFileModified(srcFile, pSrc, true)
			} else {
				srcModified = true
			}
		}

		// Target modified check
		tgtModified := false
		if hasTgt {
			if inSyncDirectMatch {
				tgtModified = false
			} else if hasPrevTgt {
				tgtModified = isFileModified(tgtFile, pTgt, false)
			} else {
				tgtModified = true
			}
		}

		if direction == "one_way" {
			// One-Way: Source -> Target
			if hasSrc && (srcModified || !hasTgt) {
				tasks = append(tasks, taskToCreate{
					filePath:     S,
					fileSize:     srcFile.Size,
					sourceHash:   srcFile.Hash,
					resourceType: "files",
					action:       "upload",
				})
			} else if !hasSrc && hasPrevSrc {
				if deletePropagation && hasTgt {
					tasks = append(tasks, taskToCreate{
						filePath:     S,
						fileSize:     0,
						resourceType: "files",
						action:       "delete",
						side:         "target",
					})
				}
			}
			continue
		}

		// Two-Way: Bidirectional
		srcDeleted := !hasSrc && hasPrevSrc
		tgtDeleted := !hasTgt && hasPrevTgt

		if hasSrc && hasTgt && inSyncDirectMatch {
			continue
		}

		if hasSrc && srcModified && hasTgt && tgtModified {
			switch conflictStrategy {
			case "OVERWRITE":
				tasks = append(tasks, taskToCreate{
					filePath:     S,
					fileSize:     srcFile.Size,
					sourceHash:   srcFile.Hash,
					resourceType: "files",
					action:       "upload",
				})
			case "SKIP":
				// Do nothing.
			case "RENAME":
				prerequisiteTaskID := ""
				if conflictNeedsRename(conflictStrategy) {
					prerequisiteTaskID = uuid.NewString()
					renameTasks = append(renameTasks, taskToCreate{
						id:           prerequisiteTaskID,
						filePath:     S,
						fileSize:     0,
						resourceType: "files",
						action:       "conflict_copy",
						side:         "target",
					})
				}
				tasks = append(tasks, taskToCreate{
					filePath:           S,
					fileSize:           srcFile.Size,
					sourceHash:         srcFile.Hash,
					resourceType:       "files",
					action:             "upload",
					prerequisiteTaskID: prerequisiteTaskID,
				})
			default:
				slog.Warn("ignoring conflict with unsupported strategy", "sync_job_id", syncJobID, "conflict_strategy", conflictStrategy)
			}
		} else if hasSrc && (srcModified || (!hasTgt && !tgtDeleted)) {
			tasks = append(tasks, taskToCreate{
				filePath:     S,
				fileSize:     srcFile.Size,
				sourceHash:   srcFile.Hash,
				resourceType: "files",
				action:       "upload",
			})
		} else if hasTgt && (tgtModified || (!hasSrc && !srcDeleted)) {
			tasks = append(tasks, taskToCreate{
				filePath:     S,
				fileSize:     tgtFile.Size,
				sourceHash:   tgtFile.Hash,
				resourceType: "files",
				action:       "download",
			})
		} else if srcDeleted && (!hasTgt || !tgtModified) {
			if deletePropagation && hasTgt {
				tasks = append(tasks, taskToCreate{
					filePath:     S,
					fileSize:     0,
					resourceType: "files",
					action:       "delete",
					side:         "target",
				})
			}
		} else if tgtDeleted && (!hasSrc || !srcModified) {
			if deletePropagation && hasSrc {
				tasks = append(tasks, taskToCreate{
					filePath:     S,
					fileSize:     0,
					resourceType: "files",
					action:       "delete",
					side:         "source",
				})
			}
		}
	}

	return renameTasks, tasks
}

// directoryCleanupCandidate is a directory deleted on the opposite side of a
// sync. It is intentionally handled after all queued file operations rather
// than as a delete task: some providers recursively delete collections.
type directoryCleanupCandidate struct {
	relPath string
	side    string
}

// calculateDirectoryDelta reconciles directory presence without asking a
// provider to recursively delete a collection. In two-way syncs, a directory
// that was present on the opposite side in the previous pass is a deletion,
// not a missing directory to recreate. Its surviving counterpart is checked
// for emptiness only after all descendant file operations finish. Directories
// that are new on the current side still produce mkdir tasks, so a new
// descendant safely wins over a simultaneous parent deletion.
func calculateDirectoryDelta(
	direction string,
	deletePropagation bool,
	sourceDirs, targetDirs, prevSourceDirs, prevTargetDirs map[string]bool,
) ([]taskToCreate, []directoryCleanupCandidate) {
	var tasks []taskToCreate
	var cleanupCandidates []directoryCleanupCandidate

	addMkdir := func(dirPath, side string) {
		tasks = append(tasks, taskToCreate{
			filePath:     dirPath,
			fileSize:     0,
			resourceType: "files",
			action:       "mkdir",
			side:         side,
		})
	}

	for dirPath := range sourceDirs {
		dirPath = cleanRelPath(dirPath)
		if dirPath == "/" || targetDirs[dirPath] {
			continue
		}
		if direction != "two_way" || !prevTargetDirs[dirPath] {
			// One-way sync, or a directory created on source since the previous
			// pass: create it on target.
			addMkdir(dirPath, "target")
			continue
		}
		if deletePropagation {
			// Target deliberately removed a directory that source still has.
			// Do not recreate it; empty-only cleanup after descendant deltas
			// preserves any changed or newly-created source descendants.
			cleanupCandidates = append(cleanupCandidates, directoryCleanupCandidate{
				relPath: dirPath,
				side:    "source",
			})
		}
	}

	if direction == "two_way" {
		for dirPath := range targetDirs {
			dirPath = cleanRelPath(dirPath)
			if dirPath == "/" || sourceDirs[dirPath] {
				continue
			}
			if !prevSourceDirs[dirPath] {
				// Directory created on target since the previous pass.
				addMkdir(dirPath, "source")
				continue
			}
			if deletePropagation {
				// Source deliberately removed a directory that target still has.
				cleanupCandidates = append(cleanupCandidates, directoryCleanupCandidate{
					relPath: dirPath,
					side:    "target",
				})
			}
		}
	}

	if direction == "one_way" && deletePropagation {
		for dirPath := range prevSourceDirs {
			dirPath = cleanRelPath(dirPath)
			if dirPath != "/" && !sourceDirs[dirPath] && targetDirs[dirPath] {
				cleanupCandidates = append(cleanupCandidates, directoryCleanupCandidate{
					relPath: dirPath,
					side:    "target",
				})
			}
		}
	}

	return tasks, cleanupCandidates
}

type resourceInspector interface {
	InspectResource(ctx context.Context, resourceType, path string) (storage.CloudResource, error)
}

type emptyDirRemover interface {
	GetDirectoryListing(ctx context.Context, resourceType, path string) ([]storage.CloudResource, error)
	DeleteFile(ctx context.Context, resourceType, path string) error
}

type treeReader interface {
	resourceInspector
	GetDirectoryListing(ctx context.Context, resourceType, path string) ([]storage.CloudResource, error)
}

// cleanupEmptyDirectories deletes only directories that became empty after sync
// file deletions in bottom-up depth order so parents are removed after empty
// children, returning entries that were deleted or disappeared externally.
func cleanupEmptyDirectories(
	ctx context.Context,
	targetDir string,
	sourceClient, targetClient emptyDirRemover,
	candidates []directoryCleanupCandidate,
) []directoryCleanupCandidate {
	// directoryCleanupCandidate contains only comparable string fields; this
	// map-based deduplication relies on that remaining true.
	unique := make(map[directoryCleanupCandidate]struct{}, len(candidates))
	for _, candidate := range candidates {
		candidate.relPath = cleanRelPath(candidate.relPath)
		if candidate.relPath != "/" && (candidate.side == "source" || candidate.side == "target") {
			unique[candidate] = struct{}{}
		}
	}

	ordered := make([]directoryCleanupCandidate, 0, len(unique))
	for candidate := range unique {
		ordered = append(ordered, candidate)
	}
	sort.Slice(ordered, func(i, j int) bool {
		leftDepth := strings.Count(ordered[i].relPath, "/")
		rightDepth := strings.Count(ordered[j].relPath, "/")
		if leftDepth != rightDepth {
			return leftDepth > rightDepth
		}
		return ordered[i].relPath < ordered[j].relPath
	})

	removed := make([]directoryCleanupCandidate, 0, len(ordered))
	for _, candidate := range ordered {
		client := targetClient
		providerPath := getTargetAbsPath(candidate.relPath, targetDir)
		if candidate.side == "source" {
			client = sourceClient
			providerPath = candidate.relPath
		}

		items, err := client.GetDirectoryListing(ctx, "files", providerPath)
		if errors.Is(err, storage.ErrNotFound) {
			removed = append(removed, candidate)
			continue
		}
		if err != nil {
			slog.Warn("unable to inspect sync directory for empty-only cleanup", "path", candidate.relPath, "side", candidate.side, "error", err)
			continue
		}
		if len(items) != 0 {
			// A changed/new descendant survived or was created by a completed
			// download. Never issue a collection delete in this case.
			continue
		}
		if err := client.DeleteFile(ctx, "files", providerPath); err != nil {
			slog.Warn("unable to remove empty sync directory", "path", candidate.relPath, "side", candidate.side, "error", err)
			continue
		}
		removed = append(removed, candidate)
	}
	return removed
}

func applyDirectoryCleanupResults(
	removed []directoryCleanupCandidate,
	sourceDirMap, targetDirMap map[string]bool,
	sourceDirETags, targetDirETags map[string]string,
) {
	for _, candidate := range removed {
		if candidate.side == "source" {
			delete(sourceDirMap, candidate.relPath)
			delete(sourceDirETags, candidate.relPath)
			invalidateParentDirectoryETags(sourceDirETags, candidate.relPath)
			continue
		}
		delete(targetDirMap, candidate.relPath)
		delete(targetDirETags, candidate.relPath)
		invalidateParentDirectoryETags(targetDirETags, candidate.relPath)
	}
}

// cleanRelPath normalizes a relative path so that it always starts with a single leading slash
// and has no trailing slash (unless it is the root "/").
func cleanRelPath(p string) string {
	cleaned := path.Clean("/" + p)
	if cleaned == "." || cleaned == "" {
		return "/"
	}
	return cleaned
}

// syncStateChanges aligns sync_state entries with the post-operation listings,
// preserving the old states of paths whose work did not complete. The caller
// persists the returned changes with lifecycle finalization in one transaction.
func syncStateChanges(
	jobID string,
	sourceMap, targetMap map[string]fileState,
	prevSource, prevTarget map[string]db.SyncState,
	sourceDirETags, targetDirETags map[string]string,
	sourceDirMap, targetDirMap map[string]bool,
	prevSourceDirs, prevTargetDirs map[string]bool,
	protectedPaths map[string]bool,
) ([]*db.SyncState, []db.SyncStateDelete) {
	allPaths := make(map[string]bool)
	for k := range sourceMap {
		allPaths[cleanRelPath(k)] = true
	}
	for k := range targetMap {
		allPaths[cleanRelPath(k)] = true
	}
	for k := range prevSource {
		allPaths[cleanRelPath(k)] = true
	}
	for k := range prevTarget {
		allPaths[cleanRelPath(k)] = true
	}

	var upserts []*db.SyncState
	var deletes []db.SyncStateDelete

	for relPath := range allPaths {
		sourceFile, hasSource := sourceMap[relPath]
		targetFile, hasTarget := targetMap[relPath]
		// Keep the old baseline for failed work and for completed work whose
		// destination metadata could not be reconciled. This is deliberately a
		// separate set from successful operations: a conflict-copy may complete
		// while the paired upload fails on the same path.
		if protectedPaths[relPath] {
			continue
		}

		cleanPath := cleanRelPath(relPath)

		// Source side
		if hasSource {
			upserts = append(upserts, &db.SyncState{
				SyncJobID:  jobID,
				Side:       "source",
				RelPath:    cleanPath,
				Size:       sourceFile.Size,
				Mtime:      sql.NullTime{Time: sourceFile.LastModified, Valid: !sourceFile.LastModified.IsZero()},
				SourceHash: sourceFile.Hash,
				ETag:       sourceFile.ETag,
			})
		} else {
			deletes = append(deletes, db.SyncStateDelete{SyncJobID: jobID, Side: "source", RelPath: cleanPath})
		}

		// Target side
		if hasTarget {
			upserts = append(upserts, &db.SyncState{
				SyncJobID:  jobID,
				Side:       "target",
				RelPath:    cleanPath,
				Size:       targetFile.Size,
				Mtime:      sql.NullTime{Time: targetFile.LastModified, Valid: !targetFile.LastModified.IsZero()},
				TargetHash: targetFile.Hash,
				ETag:       targetFile.ETag,
			})
		} else {
			deletes = append(deletes, db.SyncStateDelete{SyncJobID: jobID, Side: "target", RelPath: cleanPath})
		}
	}

	// Persist directory ETags with Size: -1
	for dirPath, etag := range sourceDirETags {
		if etag != "" {
			upserts = append(upserts, &db.SyncState{
				SyncJobID: jobID,
				Side:      "source",
				RelPath:   cleanRelPath(dirPath),
				Size:      -1,
				ETag:      etag,
			})
		}
	}
	for dirPath, etag := range targetDirETags {
		if etag != "" {
			upserts = append(upserts, &db.SyncState{
				SyncJobID: jobID,
				Side:      "target",
				RelPath:   cleanRelPath(dirPath),
				Size:      -1,
				ETag:      etag,
			})
		}
	}

	// Persist directory presence with Size: -1 (no ETag) for dirs that have no
	// ETag, so we can detect new/deleted directories across sync passes.
	for dirPath := range sourceDirMap {
		cdir := cleanRelPath(dirPath)
		if _, hasETag := sourceDirETags[cdir]; !hasETag {
			upserts = append(upserts, &db.SyncState{
				SyncJobID: jobID,
				Side:      "source",
				RelPath:   cdir,
				Size:      -1,
			})
		}
	}
	for dirPath := range targetDirMap {
		cdir := cleanRelPath(dirPath)
		if _, hasETag := targetDirETags[cdir]; !hasETag {
			upserts = append(upserts, &db.SyncState{
				SyncJobID: jobID,
				Side:      "target",
				RelPath:   cdir,
				Size:      -1,
			})
		}
	}

	// Clean up stale directory entries: directories that were in the previous
	// sync_state but no longer appear in the current scan (neither in dirMap
	// nor dirETags) must be deleted to prevent unbounded table growth and
	// spurious delete-propagation for already-removed directories.
	for dirPath := range prevSourceDirs {
		cdir := cleanRelPath(dirPath)
		if !sourceDirMap[cdir] {
			if _, hasETag := sourceDirETags[cdir]; !hasETag {
				deletes = append(deletes, db.SyncStateDelete{SyncJobID: jobID, Side: "source", RelPath: cdir})
			}
		}
	}
	for dirPath := range prevTargetDirs {
		cdir := cleanRelPath(dirPath)
		if !targetDirMap[cdir] {
			if _, hasETag := targetDirETags[cdir]; !hasETag {
				deletes = append(deletes, db.SyncStateDelete{SyncJobID: jobID, Side: "target", RelPath: cdir})
			}
		}
	}

	return upserts, deletes
}

// completedTaskOperation is the minimum durable task information needed to
// advance the listing snapshot after a successful sync operation.
type completedTaskOperation struct {
	filePath string
	action   string
	side     string
}

// reconcileSuccessfulOperations updates the listing maps used for sync_state
// persistence with metadata read from each verified operation's destination.
// The initial maps describe the pre-transfer scan, so persisting them directly
// would make an immediately-following pass treat a completed transfer as a new
// change. If destination metadata cannot be read, the path is protected and
// its previous baseline is retained rather than recording an unsafe snapshot.
//
// Directory ETags cache complete subtrees. Every mutation invalidates the
// destination parent chain so a later pass cannot reuse a pre-transfer cache.
func reconcileSuccessfulOperations(
	ctx context.Context,
	targetDir string,
	sourceClient, targetClient resourceInspector,
	sourceMap, targetMap map[string]fileState,
	sourceDirMap, targetDirMap map[string]bool,
	sourceDirETags, targetDirETags map[string]string,
	operations []completedTaskOperation,
	protectedPaths map[string]bool,
) {
	for _, operation := range operations {
		relPath := cleanRelPath(operation.filePath)
		if protectedPaths[relPath] {
			continue
		}

		switch operation.action {
		case "upload", "download":
			destinationClient := targetClient
			destinationPath := getTargetAbsPath(relPath, targetDir)
			destinationMap := targetMap
			destinationDirETags := targetDirETags
			if operation.action == "download" {
				destinationClient = sourceClient
				destinationPath = relPath
				destinationMap = sourceMap
				destinationDirETags = sourceDirETags
			}

			resource, err := destinationClient.InspectResource(ctx, "files", destinationPath)
			if err != nil || resource.IsDir {
				// A completed task has already verified the transfer, but without
				// provider metadata we cannot safely replace the old baseline.
				slog.Warn("sync destination metadata unavailable during finalization", "path", relPath, "action", operation.action, "error", err)
				protectedPaths[relPath] = true
				continue
			}
			destinationMap[relPath] = fileState{
				Path:         relPath,
				Size:         resource.Size,
				LastModified: resource.LastModified,
				Hash:         resource.Hash,
				ETag:         resource.ETag,
			}
			invalidateParentDirectoryETags(destinationDirETags, relPath)

		case "delete":
			if operation.side == "source" {
				delete(sourceMap, relPath)
				delete(sourceDirMap, relPath)
				delete(sourceDirETags, relPath)
				invalidateParentDirectoryETags(sourceDirETags, relPath)
			} else {
				delete(targetMap, relPath)
				delete(targetDirMap, relPath)
				delete(targetDirETags, relPath)
				invalidateParentDirectoryETags(targetDirETags, relPath)
			}

		case "mkdir":
			if operation.side == "source" {
				sourceDirMap[relPath] = true
				delete(sourceDirETags, relPath)
				invalidateParentDirectoryETags(sourceDirETags, relPath)
			} else {
				targetDirMap[relPath] = true
				delete(targetDirETags, relPath)
				invalidateParentDirectoryETags(targetDirETags, relPath)
			}

		case "conflict_copy":
			// conflict_copy chooses a new name in the worker, so its listing
			// entry cannot be addressed here. Force a fresh listing of its
			// parent directory on the next pass.
			invalidateParentDirectoryETags(targetDirETags, relPath)
		}
	}
}

func invalidateParentDirectoryETags(dirETags map[string]string, relPath string) {
	for dirPath := path.Dir(cleanRelPath(relPath)); ; dirPath = path.Dir(dirPath) {
		delete(dirETags, dirPath)
		if dirPath == "/" {
			return
		}
	}
}

// invalidateProtectedPathDirectoryETags removes reusable subtree cache entries
// for paths whose work did not establish a durable file baseline. A failed,
// skipped, or unreconciled operation can leave either side changed (for example
// after a partial direct upload), so both listings must be refreshed before a
// later pass is allowed to skip an unchanged directory ETag.
func invalidateProtectedPathDirectoryETags(
	sourceDirETags, targetDirETags map[string]string,
	protectedPaths map[string]bool,
) {
	for relPath := range protectedPaths {
		invalidateParentDirectoryETags(sourceDirETags, relPath)
		invalidateParentDirectoryETags(targetDirETags, relPath)
	}
}

// listFiles traverses paths recursively using a parallel worker pool. When a
// directory ETag is unchanged, its previous subtree is retained without a
// provider listing.
func (e *Engine) listFiles(
	ctx context.Context,
	client treeReader,
	startPaths []string,
	prevDirETags map[string]string,
	prevFileStates map[string]fileState,
) (map[string]fileState, map[string]bool, map[string]string, []db.IndexingErrorInput, error) {
	fileMap := make(map[string]fileState)
	dirMap := make(map[string]bool) // all directory relative paths seen
	dirETagMap := make(map[string]string)
	var indexErrors []db.IndexingErrorInput

	var mu sync.Mutex
	var errsMu sync.Mutex

	addFile := func(fs fileState) {
		fs.Path = cleanRelPath(fs.Path)
		mu.Lock()
		fileMap[fs.Path] = fs
		mu.Unlock()
	}

	addDirETag := func(dirPath, etag string) {
		if etag == "" {
			return
		}
		cdir := cleanRelPath(dirPath)
		mu.Lock()
		dirETagMap[cdir] = etag
		mu.Unlock()
	}

	addDir := func(dirPath string) {
		cdir := cleanRelPath(dirPath)
		mu.Lock()
		dirMap[cdir] = true
		mu.Unlock()
	}

	copyPreviousSubtree := func(dirPath string) {
		// prevFileStates is populated only from Size != -1 rows; directory
		// entries live exclusively in prevDirETags.
		cdir := cleanRelPath(dirPath)
		prefix := cdir
		if prefix != "/" {
			prefix += "/"
		}
		for filePath, fs := range prevFileStates {
			if cdir == "/" || filePath == cdir || strings.HasPrefix(filePath, prefix) {
				addFile(fs)
			}
		}
		for previousDir, etag := range prevDirETags {
			if cdir == "/" || previousDir == cdir || strings.HasPrefix(previousDir, prefix) {
				addDir(previousDir)
				addDirETag(previousDir, etag)
			}
		}
	}

	// A directory whose contents could not be listed is not part of a
	// complete snapshot. Keep it out of the maps used for directory state and
	// ETag skipping; callers must treat the accompanying indexing error as a
	// failed scan rather than persist these partial results.
	removeDir := func(dirPath string) {
		cdir := cleanRelPath(dirPath)
		mu.Lock()
		delete(dirMap, cdir)
		delete(dirETagMap, cdir)
		mu.Unlock()
	}

	addError := func(path, msg string) {
		errsMu.Lock()
		indexErrors = append(indexErrors, db.IndexingErrorInput{
			Path:         path,
			ResourceType: "files",
			ErrorMessage: sanitize.SanitizeError(msg),
		})
		errsMu.Unlock()
	}

	type listJob struct {
		dirPath string
		etag    string
	}

	// The coordinator owns pending work. Workers only report completed listings;
	// they never submit child directories directly. This is important for wide
	// trees: if every worker were blocked sending children to a full jobs channel,
	// no worker would remain to receive work and drain that channel.
	const numWorkers = 16
	jobsChan := make(chan listJob)
	type listResult struct {
		job   listJob
		files []storage.CloudResource
		err   error
	}
	resultsChan := make(chan listResult, numWorkers*2)
	var pending []listJob
	pendingHead := 0
	visited := make(map[string]bool)

	enqueueDir := func(dirPath, etag string) {
		cdir := cleanRelPath(dirPath)
		if visited[cdir] {
			return
		}
		visited[cdir] = true
		if etag != "" && prevDirETags[cdir] == etag {
			copyPreviousSubtree(cdir)
			return
		}
		pending = append(pending, listJob{dirPath: dirPath, etag: etag})
	}

	for _, startPath := range startPaths {
		if startPath == "" {
			continue
		}
		res, err := client.InspectResource(ctx, "files", startPath)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				slog.Debug("sync start path not found; treating as empty")
				continue
			}
			addError(startPath, err.Error())
			continue
		}

		if _, skip := res.NonTransferableReason(); skip {
			continue
		}

		if !res.IsDir {
			addFile(fileState{
				Path:         startPath,
				Size:         res.Size,
				LastModified: res.LastModified,
				Hash:         res.Hash,
				ETag:         res.ETag,
			})
			continue
		}

		addDirETag(startPath, res.ETag)
		addDir(startPath)
		enqueueDir(startPath, res.ETag)
	}

	var workers sync.WaitGroup
	workers.Add(numWorkers)
	for i := 0; i < numWorkers; i++ {
		go func() {
			defer workers.Done()
			for job := range jobsChan {
				files, err := client.GetDirectoryListing(ctx, "files", job.dirPath)
				select {
				case resultsChan <- listResult{job: job, files: files, err: err}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	inFlight := 0
	for pendingHead < len(pending) || inFlight > 0 {
		var nextJob listJob
		var sendJob chan listJob
		if pendingHead < len(pending) {
			nextJob = pending[pendingHead]
			sendJob = jobsChan
		}
		// sendJob is nil (and therefore disabled in select) when no work is pending.

		select {
		case sendJob <- nextJob:
			pending[pendingHead] = listJob{} // release references held by completed work
			pendingHead++
			if pendingHead >= 1024 && pendingHead*2 >= len(pending) {
				copy(pending, pending[pendingHead:])
				pending = pending[:len(pending)-pendingHead]
				pendingHead = 0
			}
			inFlight++
		case result := <-resultsChan:
			inFlight--
			if result.err != nil {
				removeDir(result.job.dirPath)
				addError(result.job.dirPath, result.err.Error())
				continue
			}
			for _, file := range result.files {
				if _, skip := file.NonTransferableReason(); skip {
					continue
				}
				cpath := cleanRelPath(file.Path)
				if file.IsDir {
					addDirETag(cpath, file.ETag)
					addDir(cpath)
					enqueueDir(file.Path, file.ETag)
					continue
				}
				addFile(fileState{Path: cpath, Size: file.Size, LastModified: file.LastModified, Hash: file.Hash, ETag: file.ETag})
			}
		case <-ctx.Done():
			close(jobsChan)
			workers.Wait()
			return fileMap, dirMap, dirETagMap, indexErrors, ctx.Err()
		}
	}
	close(jobsChan)
	workers.Wait()

	if err := ctx.Err(); err != nil {
		return fileMap, dirMap, dirETagMap, indexErrors, err
	}
	return fileMap, dirMap, dirETagMap, indexErrors, nil
}

// isFileModified determines whether a file has changed compared to its stored SyncState.
func isFileModified(curr fileState, prev db.SyncState, isSource bool) bool {
	if curr.Size != prev.Size {
		return true
	}

	prevHash := prev.SourceHash
	if !isSource {
		prevHash = prev.TargetHash
		// Older rows stored the target hash in source_hash. Preserve their
		// change-detection behavior until the next successful reconciliation
		// rewrites them with the side-correct field.
		if prevHash == "" {
			prevHash = prev.SourceHash
		}
	}

	if curr.Hash != "" && prevHash != "" {
		_, cleanCurr := storage.ParseHashString(curr.Hash)
		_, cleanPrev := storage.ParseHashString(prevHash)
		if cleanCurr != "" && cleanPrev != "" {
			return cleanCurr != cleanPrev
		}
	}

	if curr.ETag != "" && prev.ETag != "" {
		cleanCurrETag := strings.Trim(curr.ETag, `"`)
		cleanPrevETag := strings.Trim(prev.ETag, `"`)
		if cleanCurrETag != "" && cleanPrevETag != "" {
			return cleanCurrETag != cleanPrevETag
		}
	}

	if !curr.LastModified.IsZero() && prev.Mtime.Valid {
		diff := curr.LastModified.Sub(prev.Mtime.Time)
		if diff < 0 {
			diff = -diff
		}
		if diff >= 2*time.Second {
			return true
		}
	}

	return false
}

type finalTaskStats struct {
	total, completed, skipped, failed int
	changed, deleted                  int
	completedOperations               []completedTaskOperation
	// protectedPaths contains normalized task resource paths. File tasks always
	// contribute file paths; failed mkdir tasks contribute the directory path
	// they could not create. Both require invalidating their parent ETag chain.
	protectedPaths map[string]bool
}

// readFinalTaskOutcomes collects statistics and the durable state outcome map
// in one cancellable query, so finalization cannot observe mismatched task
// snapshots.
func (e *Engine) readFinalTaskOutcomes(ctx context.Context, jobID string, generation int) (finalTaskStats, error) {
	stats := finalTaskStats{protectedPaths: make(map[string]bool)}
	outcomes, err := e.tasks.ListSyncPassTaskOutcomes(ctx, jobID, generation)
	if err != nil {
		return stats, err
	}
	for _, outcome := range outcomes {
		filePath, status, metadata := outcome.FilePath, outcome.Status, outcome.Metadata
		stats.total++
		switch status {
		case "COMPLETED":
			stats.completed++
		case "SKIPPED":
			stats.skipped++
			// A skipped task did not establish a verified post-operation
			// destination snapshot. Retain its previous baseline rather than
			// persisting the potentially stale pre-transfer listing.
			stats.protectedPaths[cleanRelPath(filePath)] = true
		case "FAILED", "CANCELLED":
			stats.failed++
			stats.protectedPaths[cleanRelPath(filePath)] = true
		default:
			// The polling loop should have drained non-terminal tasks. Preserve
			// their old baseline if a race or future status extension violates
			// that assumption.
			stats.protectedPaths[cleanRelPath(filePath)] = true
		}
		if status != "COMPLETED" && status != "SKIPPED" {
			continue
		}
		var meta struct {
			Action string `json:"action"`
			Side   string `json:"side"`
		}
		if json.Unmarshal(metadata, &meta) != nil {
			continue
		}
		if status == "COMPLETED" {
			stats.completedOperations = append(stats.completedOperations, completedTaskOperation{
				filePath: filePath,
				action:   meta.Action,
				side:     meta.Side,
			})
		}
		switch meta.Action {
		case "delete":
			stats.deleted++
		case "upload", "download", "conflict_copy":
			stats.changed++
		}
	}
	return stats, nil
}

// isFileMatchingTarget determines whether a source file and a target file are identical in content/metadata.
func isFileMatchingTarget(src, tgt fileState) bool {
	if src.Size != tgt.Size {
		return false
	}

	if src.Hash != "" && tgt.Hash != "" {
		srcAlgo, cleanSrc := storage.ParseHashString(src.Hash)
		tgtAlgo, cleanTgt := storage.ParseHashString(tgt.Hash)
		if cleanSrc != "" && cleanTgt != "" && (srcAlgo == tgtAlgo || srcAlgo == "UNKNOWN" || tgtAlgo == "UNKNOWN") {
			return cleanSrc == cleanTgt
		}
	}

	if !src.LastModified.IsZero() && !tgt.LastModified.IsZero() {
		diff := src.LastModified.Sub(tgt.LastModified)
		if diff < 0 {
			diff = -diff
		}
		if diff >= 2*time.Second {
			return false
		}
	}

	return true
}

// conflictNeedsRename reports whether a two-way conflict with the given strategy
// must rename the target copy before uploading the source version.
func conflictNeedsRename(strategy string) bool {
	return strategy == "RENAME"
}

// getSourceRelPath maps a target path back to its source-side relative path by stripping the target dir prefix.
func getSourceRelPath(targetPath, targetDir string) string {
	targetPath = cleanRelPath(targetPath)
	targetDir = cleanRelPath(targetDir)

	if targetDir == "/" {
		return targetPath
	}

	prefix := targetDir + "/"
	if strings.HasPrefix(targetPath, prefix) {
		return cleanRelPath(targetPath[len(prefix):])
	}
	if targetPath == targetDir {
		return "/"
	}
	return targetPath
}

// getTargetAbsPath is the inverse of getSourceRelPath: it maps a source-relative
// path to the physical target path by prepending targetDir. This is used to
// convert prevTargetFiles / prevTargetDirETags (stored source-relative in
// sync_state) back to raw target paths before passing them to listFiles, so
// that copyPreviousSubtree can match against provider-returned paths correctly.
func getTargetAbsPath(relPath, targetDir string) string {
	relPath = cleanRelPath(relPath)
	targetDir = cleanRelPath(targetDir)
	if targetDir == "/" {
		return relPath
	}
	if relPath == "/" {
		return targetDir
	}
	return targetDir + relPath
}

// shouldRefreshToken reports whether the stored OAuth token should be rotated
// before use. It refreshes only when an expiry is known and the token is within
// 2 minutes of expiry (or already expired). A missing expiry is treated as
// "do not refresh" to preserve the pre-existing behaviour.
func shouldRefreshToken(expiry sql.NullTime) bool {
	return expiry.Valid && !time.Now().Before(expiry.Time.Add(-2*time.Minute))
}

// refresher returns the engine's shared OAuth refresher.
func (e *Engine) refresher() *oauth.Refresher {
	if e.oauthRefresher != nil {
		return e.oauthRefresher
	}
	return oauth.NewRefresher(oauth.RefresherConfig{
		Credentials:   e.oauthCredentials,
		Rotations:     e.rotations,
		Locker:        e.queue,
		EncryptionKey: e.encryptionKey,
	})
}

// ensureFreshToken refreshes OAuth credentials for a sync job if they are expired or near expiry.
func (e *Engine) ensureFreshToken(ctx context.Context, syncJobID string, job *db.SyncJob, role string, currentToken string) (string, error) {
	tokenSet := func(j *db.SyncJob) (sql.NullTime, string, string, string) {
		if role == "source" {
			return j.SourceTokenExpiresAt, j.SourceProvider, j.SourceRefreshTokenEncrypted.String, j.SourcePasswordEncrypted
		}
		return j.TargetTokenExpiresAt, j.TargetProvider, j.TargetRefreshTokenEncrypted.String, j.TargetPasswordEncrypted
	}

	expiry, provider, refreshTokenEnc, _ := tokenSet(job)

	if !shouldRefreshToken(expiry) || refreshTokenEnc == "" {
		return currentToken, nil
	}

	expectedRefreshEnc := refreshTokenEnc
	refreshToken, err := crypto.DecryptWithDomain(expectedRefreshEnc, e.encryptionKey, crypto.DomainOAuthRefreshToken)
	if err != nil {
		return "", fmt.Errorf("failed to decrypt refresh token: %w", err)
	}
	defer crypto.ZeroString(&refreshToken)

	var emptyRefresh bool
	refresher := e.refresher()
	res, err := refresher.Refresh(ctx, oauth.OwnerRefresh{
		UserID:          job.UserID,
		Provider:        provider,
		RefreshToken:    refreshToken,
		Label:           "sync job " + syncJobID + " " + role,
		Sink:            e.syncs.SyncJobTokenSink(syncJobID, role),
		ExpectedRefresh: expectedRefreshEnc,
		OnWait: func(context.Context) (string, bool) {
			if latestJob, lerr := e.syncs.GetSyncJob(syncJobID); lerr == nil {
				latestExpiry, _, _, latestAccessEnc := tokenSet(latestJob)
				if !shouldRefreshToken(latestExpiry) {
					if latestAccess, derr := crypto.DecryptWithDomain(latestAccessEnc, e.encryptionKey, crypto.DomainOAuthAccessToken); derr == nil {
						return latestAccess, true
					}
				}
			}
			return "", false
		},
		OnLocked: func(_ context.Context, target string) (oauth.LockedState, error) {
			latestJob, lerr := e.syncs.GetSyncJob(syncJobID)
			if lerr != nil {
				return oauth.LockedState{}, nil
			}
			latestExpiry, _, latestRefreshEnc, latestAccessEnc := tokenSet(latestJob)
			if latestAccess, derr := crypto.DecryptWithDomain(latestAccessEnc, e.encryptionKey, crypto.DomainOAuthAccessToken); derr == nil {
				currentToken = latestAccess
			}
			if !shouldRefreshToken(latestExpiry) {
				return oauth.LockedState{Adopt: true, AdoptedAccess: currentToken}, nil
			}
			if latestRefreshEnc == "" {
				emptyRefresh = true
				return oauth.LockedState{Adopt: true, AdoptedAccess: currentToken}, nil
			}
			if latestRefreshEnc != expectedRefreshEnc {
				expectedRefreshEnc = latestRefreshEnc
				updatedPlain, decErr := crypto.DecryptWithDomain(expectedRefreshEnc, e.encryptionKey, crypto.DomainOAuthRefreshToken)
				if decErr != nil {
					return oauth.LockedState{}, fmt.Errorf("failed to decrypt refresh token: %w", decErr)
				}
				if updatedPlain != "" && updatedPlain != target {
					refreshToken = updatedPlain
					return oauth.LockedState{UpdatedRefreshToken: updatedPlain, ExpectedRefresh: expectedRefreshEnc}, nil
				}
				return oauth.LockedState{ExpectedRefresh: expectedRefreshEnc}, nil
			}
			return oauth.LockedState{}, nil
		},
		AdoptSuperseded: refresher.AdoptDecryptedWinner(func(persistCtx context.Context) (string, error) {
			slog.Info("sync OAuth token update conflicted; adopting stored winner", "sync_job_id", syncJobID, "role", role)
			latestJob, lerr := e.syncs.GetSyncJobContext(persistCtx, syncJobID)
			if lerr != nil {
				return "", lerr
			}
			_, _, _, latestAccessEnc := tokenSet(latestJob)
			return latestAccessEnc, nil
		}),
	})
	if err != nil {
		return "", fmt.Errorf("oauth refresh failed for %s (%s): %w", role, provider, err)
	}
	if emptyRefresh {
		return currentToken, nil
	}
	if res.Adopted {
		return res.AdoptedAccess, nil
	}
	return res.Token.AccessToken, nil
}
