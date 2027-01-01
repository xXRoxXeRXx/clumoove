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

// restorePaths resolves target paths like the restore run does, but with
// reservations in memory. planPaths first gives every item its name as if the target
// were empty; the run stores these names before it starts. The preview then resolves
// the items again against a listing of the target, as the workers do.
type restorePaths struct {
	provider, root, conflictStrategy string
	// caseSensitive is the answer of previewKeepsCase.
	caseSensitive bool

	existing map[string]storage.CloudResource
	folded   map[string]string // path of an existing entry, by its folded path

	// The keys of these maps are paths in the backup, except for reserved.
	planned  map[string]string   // target path from planPaths
	renamed  map[string]struct{} // items that lost a shared name in planPaths
	reserved map[string]string   // item that has reserved a key
	keys     map[string]string   // key that an item has reserved
	dirs     map[string]string   // target path of each resolved directory
	skipped  map[string]struct{} // skipped directories
}

// planPaths chooses the target names of a restore. When several items get the same
// one, the first item keeps it. The items must be in the order in which
// ListRestorePreviewItemsContext returns them, directories before their contents.
func planPaths(ctx context.Context, provider, root, conflictStrategy string, caseSensitive bool, items []db.RestorePreviewItem) (*restorePaths, error) {
	p := &restorePaths{
		provider: provider, root: root, conflictStrategy: conflictStrategy, caseSensitive: caseSensitive,
		renamed: make(map[string]struct{}), reserved: make(map[string]string), keys: make(map[string]string),
		dirs: make(map[string]string), skipped: make(map[string]struct{}),
	}
	planned := make(map[string]string, len(items))
	for _, item := range items {
		if unavailable(item) {
			continue
		}
		outcome, err := p.resolve(ctx, item)
		if err != nil {
			return nil, err
		}
		if outcome.parentSkipped {
			continue
		}
		planned[item.RelativePath] = outcome.target
		if outcome.renamed {
			p.renamed[item.RelativePath] = struct{}{}
		}
	}
	p.planned = planned
	return p, nil
}

// unavailable reports whether the backup lacks the contents of a file. The run
// skips it from the start, so it takes no name.
func unavailable(item db.RestorePreviewItem) bool {
	return !item.IsDir && item.State != "AVAILABLE"
}

// targets returns the planned paths in the form in which the run stores them.
func (p *restorePaths) targets(items []db.RestorePreviewItem) []db.RestoreTargetPath {
	targets := make([]db.RestoreTargetPath, 0, len(p.planned))
	for _, item := range items {
		if target, ok := p.planned[item.RelativePath]; ok {
			targets = append(targets, db.RestoreTargetPath{RelativePath: item.RelativePath, TargetPath: target, PathKey: p.keys[item.RelativePath]})
		}
	}
	return targets
}

// useTarget makes resolve see what is at the target. The items have to be resolved
// again from the first one on.
func (p *restorePaths) useTarget(tree map[string]storage.CloudResource) {
	p.existing, p.folded = tree, make(map[string]string, len(tree))
	for targetPath := range tree {
		key := targetpath.Fold(targetPath, p.provider)
		// The order of a map is random, but the preview must not be.
		if other, ok := p.folded[key]; !ok || targetPath < other {
			p.folded[key] = targetPath
		}
	}
	clear(p.dirs)
	clear(p.skipped)
}

// lookup finds an existing entry. The exact name comes first, because Google Drive
// can hold names that differ only in case.
func (p *restorePaths) lookup(targetPath string) (storage.CloudResource, bool) {
	if resource, ok := p.existing[targetPath]; ok {
		return resource, true
	}
	resource, ok := p.existing[p.folded[targetpath.Fold(targetPath, p.provider)]]
	return resource, ok
}

// previewOutcome is what the restore run is expected to do with an item.
type previewOutcome struct {
	path     string                 // where the item would go without conflicts
	target   string                 // where it goes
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
func (p *restorePaths) resolve(ctx context.Context, item db.RestorePreviewItem) (previewOutcome, error) {
	itemPath, err := p.itemPath(item.RelativePath)
	if err != nil {
		return previewOutcome{}, err
	}
	if p.parentSkipped(item.RelativePath) {
		return previewOutcome{parentSkipped: true}, nil
	}
	lookup := &previewLookup{paths: p, item: item.RelativePath, current: itemPath}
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
	_, renamed := p.renamed[item.RelativePath]
	return previewOutcome{
		path:     path.Join(path.Dir(itemPath), targetpath.SanitizeSegment(path.Base(item.RelativePath), p.provider)),
		target:   lookup.current,
		occupant: lookup.occupant,
		skipped:  res.Skipped(),
		renamed:  renamed || lookup.renamed,
	}, nil
}

// parentSkipped reports whether any directory above the item is skipped. The run
// then never looks at the item, so it also reserves no path.
func (p *restorePaths) parentSkipped(relativePath string) bool {
	for dir := path.Dir(relativePath); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if _, ok := p.skipped[dir]; ok {
			return true
		}
	}
	return false
}

// itemPath returns the path the item has before its own name is resolved: the
// planned one, if there is one. Like in the run, the contents of a renamed directory
// follow it.
func (p *restorePaths) itemPath(relativePath string) (string, error) {
	itemPath, err := previewTargetPath(p.root, relativePath)
	if err != nil {
		return "", err
	}
	planned, isPlanned := p.planned[relativePath]
	if isPlanned {
		itemPath = planned
	}
	for dir := path.Dir(relativePath); dir != "." && dir != "/"; dir = path.Dir(dir) {
		target, ok := p.dirs[dir]
		if !ok {
			continue
		}
		if isPlanned {
			return target + strings.TrimPrefix(planned, p.planned[dir]), nil
		}
		return target + strings.TrimPrefix(relativePath, dir), nil
	}
	return itemPath, nil
}

// previewLookup answers the questions of targetpath.Resolve for one item and
// remembers what the answers were.
type previewLookup struct {
	paths    *restorePaths
	item     string // its path in the backup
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
	return l.reserve(targetPath), nil
}

// reserve compares paths with the same rule as itemReservations. As in the
// database, a new reservation replaces the old one of the item.
func (l *previewLookup) reserve(targetPath string) bool {
	key := targetpath.ReservationKey(targetPath, l.paths.provider, l.paths.caseSensitive)
	if owner, taken := l.paths.reserved[key]; taken && owner != l.item {
		return false
	}
	if previous, ok := l.paths.keys[l.item]; ok {
		delete(l.paths.reserved, previous)
	}
	l.paths.reserved[key], l.paths.keys[l.item] = l.item, key
	l.current = targetPath
	return true
}
