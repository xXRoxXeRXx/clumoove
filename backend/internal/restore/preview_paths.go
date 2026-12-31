package restore

import (
	"context"
	"errors"
	"path"
	"strings"

	"backend/internal/db"
	"backend/internal/storage"
	"backend/internal/targetpath"
)

// restorePathRequest describes how a restore chooses the target path of an item.
// The preview and the run both use it, so that they apply the same rules.
func restorePathRequest(provider, root, conflictStrategy, itemPath string, isDir bool) targetpath.Request {
	targetRoot, relativePath := splitRestoreTarget(root, itemPath)
	return targetpath.Request{
		SourcePath:       relativePath,
		TargetDir:        targetRoot,
		TargetProvider:   provider,
		ConflictStrategy: conflictStrategy,
		IsDir:            isDir,
	}
}

// previewPaths resolves target paths like the restore run does, but against a
// listing of the target and with reservations in memory.
type previewPaths struct {
	provider, root, conflictStrategy string

	existing map[string]storage.CloudResource
	folded   map[string]string // path of an existing entry, by its folded path
	reserved map[string]struct{}
	dirs     map[string]string   // target path of each directory, by its path in the backup
	skipped  map[string]struct{} // skipped directories, by their path in the backup
}

func newPreviewPaths(provider, root, conflictStrategy string, tree map[string]storage.CloudResource) *previewPaths {
	folded := make(map[string]string, len(tree))
	for targetPath := range tree {
		key := targetpath.Fold(targetPath, provider)
		// The order of a map is random, but the preview must not be.
		if other, ok := folded[key]; !ok || targetPath < other {
			folded[key] = targetPath
		}
	}
	return &previewPaths{
		provider: provider, root: root, conflictStrategy: conflictStrategy,
		existing: tree, folded: folded, reserved: make(map[string]struct{}), dirs: make(map[string]string),
		skipped: make(map[string]struct{}),
	}
}

// lookup finds an existing entry. The exact name comes first, because Google Drive
// can hold names that differ only in case.
func (p *previewPaths) lookup(targetPath string) (storage.CloudResource, bool) {
	if resource, ok := p.existing[targetPath]; ok {
		return resource, true
	}
	resource, ok := p.existing[p.folded[targetpath.Fold(targetPath, p.provider)]]
	return resource, ok
}

// previewOutcome is what the restore run is expected to do with an item.
type previewOutcome struct {
	path     string                 // where the item would go without conflicts
	occupant *storage.CloudResource // what is already there, if anything
	skipped  bool
	// parentSkipped means that the run skips the item with a directory above it. The
	// other fields are empty then.
	parentSkipped bool
	// renamed means that another item of the same restore uses the name.
	renamed bool
}

// resolve must see the items in the order of the run, directories before their
// contents.
func (p *previewPaths) resolve(ctx context.Context, item db.RestorePreviewItem) (previewOutcome, error) {
	itemPath, err := p.itemPath(item.RelativePath)
	if err != nil {
		return previewOutcome{}, err
	}
	if p.parentSkipped(item.RelativePath) {
		return previewOutcome{parentSkipped: true}, nil
	}
	lookup := &previewLookup{paths: p, current: itemPath}
	req := restorePathRequest(p.provider, p.root, p.conflictStrategy, itemPath, item.IsDir)
	req.Target, req.Inspector, req.Reservations = lookup, lookup, lookup

	res, err := targetpath.Resolve(ctx, req)
	if errors.Is(err, targetpath.ErrInvalidConflictStrategy) {
		return previewOutcome{}, err
	}
	// Any other error, such as a type conflict, fails only this item in the run.
	// The lookup has seen the conflict that caused it.
	if item.IsDir {
		p.dirs[item.RelativePath] = lookup.current
		if res.Skipped() {
			p.skipped[item.RelativePath] = struct{}{}
		}
	}
	return previewOutcome{
		path:     targetpath.Plan(req.SourcePath, req.TargetDir, req.TargetProvider),
		occupant: lookup.occupant,
		skipped:  res.Skipped(),
		renamed:  lookup.renamed,
	}, nil
}

// parentSkipped reports whether any directory above the item is skipped. The run
// then never looks at the item, so it also reserves no path.
func (p *previewPaths) parentSkipped(relativePath string) bool {
	for dir := path.Dir(relativePath); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if _, ok := p.skipped[dir]; ok {
			return true
		}
	}
	return false
}

// itemPath returns the path the item has before its own name is resolved. Like in
// the run, the contents of a renamed directory follow it.
func (p *previewPaths) itemPath(relativePath string) (string, error) {
	itemPath, err := previewTargetPath(p.root, relativePath)
	if err != nil {
		return "", err
	}
	for dir := path.Dir(relativePath); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if target, ok := p.dirs[dir]; ok {
			return target + strings.TrimPrefix(relativePath, dir), nil
		}
	}
	return itemPath, nil
}

// previewLookup answers the questions of targetpath.Resolve for one item and
// remembers what the answers were.
type previewLookup struct {
	paths    *previewPaths
	current  string
	occupant *storage.CloudResource
	renamed  bool
}

func (l *previewLookup) FileExists(_ context.Context, _, targetPath string) (bool, int64, error) {
	resource, exists := l.paths.lookup(targetPath)
	return exists, resource.Size, nil
}

func (l *previewLookup) InspectResource(_ context.Context, _, targetPath string) (storage.CloudResource, error) {
	resource, _ := l.paths.lookup(targetPath)
	l.occupant = &resource
	return resource, nil
}

func (l *previewLookup) Reserve(_ context.Context, targetPath string) (bool, error) {
	if !l.reserve(targetPath) {
		l.renamed = true
		return false, nil
	}
	return true, nil
}

func (l *previewLookup) Move(_ context.Context, targetPath string) (bool, error) {
	previous := l.current
	if !l.reserve(targetPath) {
		return false, nil
	}
	delete(l.paths.reserved, l.key(previous))
	return true, nil
}

func (l *previewLookup) reserve(targetPath string) bool {
	key := l.key(targetPath)
	if _, taken := l.paths.reserved[key]; taken {
		return false
	}
	l.paths.reserved[key] = struct{}{}
	l.current = targetPath
	return true
}

// key identifies a reserved path, with the same rule as itemReservations.
func (l *previewLookup) key(targetPath string) string {
	return targetpath.ReservationKey(targetPath, l.paths.provider)
}
