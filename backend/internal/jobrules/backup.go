package jobrules

import (
	"path"
	"slices"
	"strings"
	"time"

	"backend/internal/scheduler"
	"backend/internal/storage"
)

const maxBackupRetention = 365

// BackupTuning holds the settings of a backup job that can be edited later.
// None of them has a default.
type BackupTuning struct {
	CronExpression string
	Timezone       string
	RetentionCount int
	Threads        int
}

// Backup holds the settings of a new backup job.
type Backup struct {
	Source, Target Endpoint
	// ResourceType is the kind of data backed up from Source. An empty value
	// defaults to "files"; only "files" is selectable for now.
	ResourceType string
	// SameAccount tells whether both endpoints may lead to the same storage
	// account. The backup must then not write into a selected path.
	SameAccount   bool
	SelectedPaths []string
	TargetDir     string
	BackupTuning
}

// NewBackup validates a new backup job and returns it with normalized paths,
// together with its first run.
func NewBackup(b Backup, now time.Time) (Backup, time.Time, error) {
	fail := func(err error) (Backup, time.Time, error) { return Backup{}, time.Time{}, err }

	b.ResourceType = strings.ToLower(strings.TrimSpace(b.ResourceType))
	if b.ResourceType == "" {
		if storage.IsMailProvider(b.Source.Provider) {
			b.ResourceType = "mails"
		} else {
			b.ResourceType = "files"
		}
	}
	if b.ResourceType != "files" && b.ResourceType != "mails" {
		return fail(ErrInvalidResourceType)
	}
	unsupported := ErrProviderUnsupported
	if b.Source.Provider == "immich" || b.Target.Provider == "immich" {
		unsupported = ErrImmichBackupUnsupported
	}
	if err := checkProviders(b.Source, b.Target, storage.JobKindBackup, unsupported); err != nil {
		return fail(err)
	}
	if !storage.ProviderSupportsResourceType(b.Source.Provider, b.ResourceType) || !storage.ProviderSupportsResourceType(b.Target.Provider, "files") {
		return fail(ErrProviderUnsupported)
	}
	if err := checkRefreshTokens(b.Source, b.Target); err != nil {
		return fail(err)
	}
	var ok bool
	if b.SelectedPaths, ok = normalizeBackupPaths(b.SelectedPaths); !ok {
		return fail(ErrBackupPathsInvalid)
	}
	if b.TargetDir, ok = NormalizePath(b.TargetDir); !ok {
		return fail(ErrFolderPathInvalid)
	}
	if b.SameAccount && slices.ContainsFunc(b.SelectedPaths, func(selected string) bool {
		return PathContains(selected, b.TargetDir) || PathContains(b.TargetDir, selected)
	}) {
		return fail(ErrBackupSourceTargetOverlap)
	}
	nextRun, err := CheckBackupTuning(b.BackupTuning, now)
	if err != nil {
		return fail(err)
	}
	return b, nextRun, nil
}

// CheckBackupTuning validates the schedule, retention, and threads of a new or
// existing backup job and returns the next run after now.
func CheckBackupTuning(t BackupTuning, now time.Time) (time.Time, error) {
	if err := scheduler.ValidateCronExpression(t.CronExpression); err != nil {
		return time.Time{}, ErrBackupCronInvalid
	}
	if _, err := time.LoadLocation(t.Timezone); err != nil {
		return time.Time{}, ErrBackupTimezoneInvalid
	}
	if t.RetentionCount < 1 || t.RetentionCount > maxBackupRetention {
		return time.Time{}, ErrBackupRetentionInvalid
	}
	if err := CheckThreads(t.Threads); err != nil {
		return time.Time{}, err
	}
	nextRun, err := scheduler.NextRunInLocation(t.CronExpression, t.Timezone, now)
	if err != nil {
		return time.Time{}, ErrBackupCronInvalid
	}
	return nextRun, nil
}

// normalizeBackupPaths cleans the selected paths. It rejects an empty
// selection, duplicates, and paths that contain each other.
func normalizeBackupPaths(paths []string) ([]string, bool) {
	if len(paths) == 0 {
		return nil, false
	}
	normalized := make([]string, 0, len(paths))
	for _, candidate := range paths {
		clean, ok := NormalizePath(candidate)
		if !ok {
			return nil, false
		}
		normalized = append(normalized, clean)
	}
	for i, candidate := range normalized {
		for j, other := range normalized {
			if i != j && PathContains(candidate, other) {
				return nil, false
			}
		}
	}
	return normalized, true
}

// NormalizePath cleans an absolute slash-separated path. It rejects relative
// paths, backslashes, and parent references.
func NormalizePath(value string) (string, bool) {
	if !strings.HasPrefix(value, "/") || strings.Contains(value, "\\") {
		return "", false
	}
	if slices.Contains(strings.Split(value, "/"), "..") {
		return "", false
	}
	return path.Clean(value), true
}

// PathContains reports whether candidate is parent or lies below it. Both must
// be normalized.
func PathContains(parent, candidate string) bool {
	return parent == "/" || candidate == parent || strings.HasPrefix(candidate, parent+"/")
}
