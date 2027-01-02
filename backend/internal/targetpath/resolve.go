// Package targetpath resolves the final destination path on a target storage
// provider for migration, sync, and restore operations.
//
// It centralizes path joining, per-segment filename sanitization, reserved
// target path checks, case-collision handling, parallel path reservations, and
// conflict resolution (SKIP, OVERWRITE, RENAME) so provider rules live in one
// place.
package targetpath

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"backend/internal/sanitize"
	"backend/internal/storage"
)

const maxRenameAttempts = 100

// ErrTypeConflict reports that OVERWRITE encountered a file/directory mismatch
// when type-conflict inspection is enabled (for example, restoring a file over
// an existing directory).
var ErrTypeConflict = errors.New("target path type conflict")

// ErrInvalidConflictStrategy reports an unrecognized conflict strategy.
var ErrInvalidConflictStrategy = errors.New("invalid conflict strategy")

// SkipKind categorizes why Resolve skipped a path so callers can map it to
// their own status or error codes.
type SkipKind string

const (
	SkipNone               SkipKind = ""
	SkipReserved           SkipKind = "RESERVED"
	SkipCaseCollision      SkipKind = "CASE_COLLISION"
	SkipTargetExists       SkipKind = "TARGET_EXISTS"
	SkipTargetFileConflict SkipKind = "TARGET_FILE_CONFLICT"
)

// ExistenceChecker checks whether a path already exists on the target provider.
type ExistenceChecker interface {
	FileExists(ctx context.Context, resourceType, targetPath string) (bool, int64, error)
}

// ResourceInspector inspects an existing target path to distinguish files from
// directories.
type ResourceInspector interface {
	InspectResource(ctx context.Context, resourceType, targetPath string) (storage.CloudResource, error)
}

// DirectoryLister lists entries in a target directory for case-collision checks.
type DirectoryLister = sanitize.DirectoryLister

// ReservationStore coordinates target path reservations across concurrent
// workers. Reserve claims the initial path and Move switches to a rename
// candidate; both return false when the path is taken.
type ReservationStore interface {
	Reserve(ctx context.Context, targetPath string) (bool, error)
	Move(ctx context.Context, targetPath string) (bool, error)
}

// Request describes a target path resolution request.
type Request struct {
	// SourcePath is the relative or absolute source path to map onto TargetDir.
	SourcePath string
	// TargetDir is the optional destination root directory on the target
	// provider. Its segments are assumed valid on the target and are not
	// re-sanitized.
	TargetDir string
	// TargetProvider is the target storage provider identifier (e.g. "smb",
	// "sharepoint", "box", "immich").
	TargetProvider string
	// ConflictStrategy is one of "SKIP", "OVERWRITE", or "RENAME". It is
	// required for file resolution and for directory resolution with an
	// Inspector; it may be empty for simple directory creation (mkdir).
	ConflictStrategy string
	// ResourceType is the storage resource type; defaults to "files" when empty.
	ResourceType string
	// IsDir indicates whether the entry being resolved is a directory.
	IsDir bool

	// PersistedPath, when non-empty, is a destination path already chosen by a
	// prior attempt or planner. Resolve reuses it directly instead of
	// re-sanitizing or re-running conflict resolution.
	PersistedPath string

	// Target checks whether candidate paths exist on the destination provider.
	Target ExistenceChecker
	// Inspector enables file/directory type-conflict checks on existing target
	// paths (used by restore). When set, OVERWRITE still probes Target so a
	// file never overwrites a directory and a directory can merge with an
	// existing directory or delete a blocking file.
	Inspector ResourceInspector
	// Lister checks for case-only collisions on case-insensitive providers.
	Lister DirectoryLister
	// Reservations claims target paths across parallel workers.
	Reservations ReservationStore

	// NativeDuplicateDetection skips filename-based conflict checks when the
	// target provider detects duplicates natively (e.g. Immich).
	NativeDuplicateDetection bool
}

// Result is the outcome of Resolve.
type Result struct {
	// TargetPath is the resolved destination path on the target provider.
	TargetPath string
	// SkipKind is non-empty when the entry should be skipped rather than
	// transferred or created.
	SkipKind SkipKind
	// SkipReason is a human-readable explanation when SkipKind is non-empty.
	SkipReason string
	// OverwriteExisting is true when the caller should replace an existing
	// target file (or remove a blocking file before creating a directory).
	OverwriteExisting bool
	// ExistingDirectory is true when IsDir is true and an existing directory
	// was found at TargetPath (the caller can merge into it).
	ExistingDirectory bool
	// CaseCollisionWith records the conflicting sibling name when a file case
	// collision was resolved by renaming.
	CaseCollisionWith string
	// CaseCollisionErr records a non-fatal error from CheckCaseCollision.
	CaseCollisionErr error
}

// Skipped reports whether Resolve decided the entry must be skipped.
func (r Result) Skipped() bool {
	return r.SkipKind != SkipNone
}

// SanitizeSegment returns the cleaned single path segment allowed by
// targetProvider. Virtual providers (such as Immich) are returned unchanged.
func SanitizeSegment(name, targetProvider string) string {
	if name == "" || name == "." || name == ".." || storage.IsVirtualProvider(targetProvider) {
		return name
	}
	// One pass can expose another forbidden name (e.g. "nul " -> "nul" -> "_nul").
	for i := 0; i < 4; i++ {
		res := sanitize.SanitizeFilename(name, targetProvider)
		if !res.Changed {
			break
		}
		name = res.SanitizedName
	}
	return name
}

// Plan computes the static target path by sanitizing every segment of
// sourcePath for targetProvider and joining it under targetDir. ".." segments
// cannot lead out of targetDir.
func Plan(sourcePath, targetDir, targetProvider string) string {
	relativePath := sourcePath
	if !storage.IsVirtualProvider(targetProvider) {
		parts := strings.Split(relativePath, "/")
		for i, part := range parts {
			if part != "" && part != "." && part != ".." {
				parts[i] = SanitizeSegment(part, targetProvider)
			}
		}
		relativePath = strings.Join(parts, "/")
	}

	anchored := path.Clean("/" + relativePath)
	if targetDir != "" && targetDir != "/" {
		return path.Join(targetDir, anchored)
	}
	if strings.HasPrefix(relativePath, "/") {
		return anchored
	}
	return path.Clean(strings.TrimPrefix(anchored, "/"))
}

// Fold returns the form in which two paths on provider are compared. Paths that
// differ only in case are the same on providers that ignore case.
func Fold(targetPath, provider string) string {
	if sanitize.IsCaseInsensitive(provider) {
		return strings.ToLower(targetPath)
	}
	return targetPath
}

// ReservationKey returns the form in which a restore compares the paths that it
// writes itself. Unlike Fold, it also ignores case when only the server knows
// whether names that differ in case are the same file. Otherwise one restored file
// could replace the other. caseSensitive means that this server was checked and
// keeps them apart; it has no effect on other providers.
func ReservationKey(targetPath, provider string, caseSensitive bool) string {
	if sanitize.IsCaseInsensitive(provider) || !caseSensitive && sanitize.MayIgnoreCase(provider) {
		return strings.ToLower(targetPath)
	}
	return targetPath
}

// RenameCandidate builds the counter-th renamed path using the unified
// "name (1).ext" scheme (or "name (1)" for directories). Long names are
// shortened before the counter, so that every candidate stays distinct.
func RenameCandidate(targetPath string, counter int, isDir bool, targetProvider string) string {
	dir := path.Dir(targetPath)
	base := path.Base(targetPath)

	stem, ext := base, ""
	if idx := strings.LastIndex(base, "."); !isDir && idx > 0 {
		stem, ext = base[:idx], base[idx:]
	}
	suffix := fmt.Sprintf(" (%d)%s", counter, ext)

	if storage.IsVirtualProvider(targetProvider) {
		return path.Join(dir, stem+suffix)
	}
	return path.Join(dir, SanitizeSegment(sanitize.AppendSuffix(stem, suffix, targetProvider), targetProvider))
}

func validConflictStrategy(strategy string) bool {
	switch strategy {
	case "SKIP", "OVERWRITE", "RENAME":
		return true
	default:
		return false
	}
}

// Resolve computes the final target path (or a skip reason) for a file or
// directory transfer.
func Resolve(ctx context.Context, req Request) (Result, error) {
	resourceType := req.ResourceType
	if resourceType == "" {
		resourceType = "files"
	}

	persisted := req.PersistedPath != ""
	var targetPath string
	if persisted {
		targetPath = req.PersistedPath
	} else {
		targetPath = Plan(req.SourcePath, req.TargetDir, req.TargetProvider)
	}

	var res Result

	// 1. Reserved target path check (e.g. SharePoint /Forms). Checked before
	// remote directory listings so reserved paths skip without network calls.
	if reason, reserved := storage.ReservedTargetPath(req.TargetProvider, targetPath, req.IsDir); reserved {
		return Result{
			TargetPath: targetPath,
			SkipKind:   SkipReserved,
			SkipReason: "Reserved on the target: " + reason,
		}, nil
	}

	// 2. Case-collision check / resolution on case-insensitive providers.
	// Skipped for persisted file paths so retries reuse the chosen destination.
	if (!persisted || req.IsDir) && req.Lister != nil && !storage.IsVirtualProvider(req.TargetProvider) && sanitize.IsCaseInsensitive(req.TargetProvider) {
		collision, err := sanitize.CheckCaseCollision(ctx, req.Lister, resourceType, path.Dir(targetPath), path.Base(targetPath))
		if err != nil {
			res.CaseCollisionErr = err
		} else if collision != "" {
			if req.IsDir {
				return Result{
					TargetPath: targetPath,
					SkipKind:   SkipCaseCollision,
					SkipReason: fmt.Sprintf("Directory skipped due to case collision with %s", collision),
				}, nil
			}
			resolved, resolveErr := sanitize.ResolveCollision(ctx, req.Lister, resourceType, path.Dir(targetPath), path.Base(targetPath), req.TargetProvider)
			if resolveErr != nil {
				return Result{}, fmt.Errorf("failed to resolve case collision: %w", resolveErr)
			}
			targetPath = path.Join(path.Dir(targetPath), resolved)
			res.CaseCollisionWith = collision
		}
	}

	// 3. Path reservation across parallel items.
	if req.Reservations != nil {
		reservedPath, err := reservePath(ctx, req.Reservations, targetPath, req.IsDir, req.TargetProvider)
		if err != nil {
			return Result{}, err
		}
		targetPath = reservedPath
	}

	// 4. Simple directory creation (mkdir) without conflict inspection stops here.
	if req.IsDir && req.Inspector == nil {
		res.TargetPath = targetPath
		return res, nil
	}

	if !validConflictStrategy(req.ConflictStrategy) {
		return Result{}, fmt.Errorf("%w: %q", ErrInvalidConflictStrategy, req.ConflictStrategy)
	}

	// 5. Reused persisted paths and native duplicate detectors skip preflight
	// existence / conflict resolution.
	if persisted || req.NativeDuplicateDetection {
		res.TargetPath = targetPath
		return res, nil
	}

	// 6. Fast path for file OVERWRITE when type-conflict inspection is not
	// required: skip the preflight FileExists round-trip.
	if !req.IsDir && req.ConflictStrategy == "OVERWRITE" && req.Inspector == nil {
		res.TargetPath = targetPath
		res.OverwriteExisting = true
		return res, nil
	}

	if req.Target == nil {
		res.TargetPath = targetPath
		return res, nil
	}

	// 7. Preflight existence and conflict resolution.
	exists, _, err := req.Target.FileExists(ctx, resourceType, targetPath)
	if err != nil {
		return Result{}, fmt.Errorf("failed to check if target path exists: %w", err)
	}
	if !exists {
		res.TargetPath = targetPath
		return res, nil
	}

	if req.IsDir {
		return resolveDirectoryConflict(ctx, req, resourceType, targetPath, res)
	}
	return resolveFileConflict(ctx, req, resourceType, targetPath, res)
}

func resolveDirectoryConflict(ctx context.Context, req Request, resourceType, targetPath string, res Result) (Result, error) {
	resource, err := req.Inspector.InspectResource(ctx, resourceType, targetPath)
	if err != nil {
		return Result{}, err
	}
	if resource.IsDir {
		res.TargetPath = targetPath
		res.ExistingDirectory = true
		return res, nil
	}

	switch req.ConflictStrategy {
	case "SKIP":
		res.TargetPath = targetPath
		res.SkipKind = SkipTargetFileConflict
		res.SkipReason = "Target path is occupied by a file (SKIP)"
		return res, nil
	case "OVERWRITE":
		res.TargetPath = targetPath
		res.OverwriteExisting = true
		return res, nil
	case "RENAME":
		renamed, err := findAvailableRename(ctx, req, resourceType, targetPath, true)
		if err != nil {
			return Result{}, err
		}
		res.TargetPath = renamed
		return res, nil
	default:
		return Result{}, fmt.Errorf("%w: %q", ErrInvalidConflictStrategy, req.ConflictStrategy)
	}
}

func resolveFileConflict(ctx context.Context, req Request, resourceType, targetPath string, res Result) (Result, error) {
	if req.Inspector != nil {
		resource, err := req.Inspector.InspectResource(ctx, resourceType, targetPath)
		if err != nil {
			return Result{}, err
		}
		if resource.IsDir && req.ConflictStrategy == "OVERWRITE" {
			return Result{}, ErrTypeConflict
		}
	}

	switch req.ConflictStrategy {
	case "SKIP":
		res.TargetPath = targetPath
		res.SkipKind = SkipTargetExists
		res.SkipReason = "File already exists in target (SKIP)"
		return res, nil
	case "OVERWRITE":
		res.TargetPath = targetPath
		res.OverwriteExisting = true
		return res, nil
	case "RENAME":
		renamed, err := findAvailableRename(ctx, req, resourceType, targetPath, false)
		if err != nil {
			return Result{}, err
		}
		res.TargetPath = renamed
		return res, nil
	default:
		return Result{}, fmt.Errorf("%w: %q", ErrInvalidConflictStrategy, req.ConflictStrategy)
	}
}

func reservePath(ctx context.Context, store ReservationStore, targetPath string, isDir bool, targetProvider string) (string, error) {
	candidate := targetPath
	for suffix := 0; suffix <= maxRenameAttempts; suffix++ {
		reserved, err := store.Reserve(ctx, candidate)
		if err != nil {
			return "", err
		}
		if reserved {
			return candidate, nil
		}
		candidate = RenameCandidate(targetPath, suffix+1, isDir, targetProvider)
	}
	return "", fmt.Errorf("target path reservations exhausted after %d attempts", maxRenameAttempts)
}

func findAvailableRename(ctx context.Context, req Request, resourceType, original string, isDir bool) (string, error) {
	for counter := 1; counter <= maxRenameAttempts; counter++ {
		candidate := RenameCandidate(original, counter, isDir, req.TargetProvider)
		exists, _, err := req.Target.FileExists(ctx, resourceType, candidate)
		if err != nil {
			return "", fmt.Errorf("failed to check existence of rename candidate: %w", err)
		}
		if exists {
			continue
		}
		if req.Reservations != nil {
			moved, err := req.Reservations.Move(ctx, candidate)
			if err != nil {
				return "", err
			}
			if !moved {
				continue
			}
		}
		return candidate, nil
	}
	return "", fmt.Errorf("failed to rename target path after %d attempts", maxRenameAttempts)
}
