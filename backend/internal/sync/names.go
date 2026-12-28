package sync

import (
	"fmt"
	"path"
	"sort"
	"strings"

	"backend/internal/db"
	"backend/internal/sanitize"
	"backend/internal/storage"
)

// syncNames translates between the two sides of a sync. Everything in a pass
// is keyed by the source path; targets holds the path below targetDir of the
// entries whose name differs there because one side does not allow the other's.
type syncNames struct {
	targetDir string
	targets   map[string]string
}

// targetRel returns the path of a source path below the target directory.
func (n syncNames) targetRel(relPath string) string {
	relPath = cleanRelPath(relPath)
	if len(n.targets) == 0 || relPath == "/" {
		return relPath
	}
	if target, ok := n.targets[relPath]; ok {
		return target
	}
	return path.Join(n.targetRel(path.Dir(relPath)), path.Base(relPath))
}

// targetAbs returns the provider path of a source path on the target.
func (n syncNames) targetAbs(relPath string) string {
	return getTargetAbsPath(n.targetRel(relPath), n.targetDir)
}

// storeTargetPaths records differing target paths in the next baseline, so
// that later passes match them to their originals.
func (n syncNames) storeTargetPaths(states []*db.SyncState) {
	for _, state := range states {
		if state.Side != "target" {
			continue
		}
		if target := n.targetRel(state.RelPath); target != state.RelPath {
			state.TargetPath = target
		}
	}
}

// nameSkip is an entry left out of a pass, with everything below it, because
// its name on the other side belongs to a different entry.
type nameSkip struct {
	relPath string // on its own side
	side    string
	reason  string
}

type nameTree struct {
	isDir    bool
	children map[string]*nameTree
}

func buildNameTree(files map[string]fileState, dirs map[string]bool) *nameTree {
	root := &nameTree{isDir: true}
	insert := func(relPath string, isDir bool) {
		node := root
		for _, name := range strings.Split(strings.Trim(relPath, "/"), "/") {
			if name == "" {
				continue
			}
			node.isDir = true
			child := node.children[name]
			if child == nil {
				child = &nameTree{}
				if node.children == nil {
					node.children = make(map[string]*nameTree)
				}
				node.children[name] = child
			}
			node = child
		}
		node.isDir = node.isDir || isDir
	}
	for relPath := range files {
		insert(relPath, false)
	}
	for relPath := range dirs {
		insert(relPath, true)
	}
	return root
}

func (t *nameTree) child(name string) *nameTree {
	if t == nil {
		return nil
	}
	return t.children[name]
}

func (t *nameTree) sortedNames() []string {
	if t == nil {
		return nil
	}
	names := make([]string, 0, len(t.children))
	for name := range t.children {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// collectPaths adds relPath and everything below it to paths.
func (t *nameTree) collectPaths(relPath string, paths map[string]bool) {
	paths[relPath] = true
	for name, child := range t.children {
		child.collectPaths(path.Join(relPath, name), paths)
	}
}

// claimedNames tracks the names in use within one directory. On a provider that
// ignores case, a changed name must also not differ from another only in case.
type claimedNames struct {
	ignoreCase bool
	exact      map[string]bool
	folded     map[string]bool // whether a changed name is among the claims
}

func newClaimedNames(provider string) claimedNames {
	return claimedNames{ignoreCase: sanitize.IsCaseInsensitive(provider), exact: map[string]bool{}, folded: map[string]bool{}}
}

func (c claimedNames) taken(name string, changed bool) bool {
	if c.exact[name] {
		return true
	}
	heldByChanged, held := c.folded[strings.ToLower(name)]
	return c.ignoreCase && held && (changed || heldByChanged)
}

func (c claimedNames) claim(name string, changed bool) {
	c.exact[name] = true
	folded := strings.ToLower(name)
	c.folded[folded] = c.folded[folded] || changed
}

// allowedName returns the name an entry gets on provider.
func allowedName(name, provider string) string {
	if storage.IsVirtualProvider(provider) {
		return name
	}
	// One change can produce another forbidden name ("nul " becomes "nul").
	for i := 0; i < 4; i++ {
		result := sanitize.SanitizeFilename(name, provider)
		if !result.Changed {
			break
		}
		name = result.SanitizedName
	}
	return name
}

func hasForbiddenName(files map[string]fileState, dirs map[string]bool, provider string) bool {
	checked := make(map[string]bool)
	forbidden := func(relPath string) bool {
		for p := cleanRelPath(relPath); p != "/" && !checked[p]; p = path.Dir(p) {
			checked[p] = true
			if name := path.Base(p); allowedName(name, provider) != name {
				return true
			}
		}
		return false
	}
	for relPath := range files {
		if forbidden(relPath) {
			return true
		}
	}
	for relPath := range dirs {
		if forbidden(relPath) {
			return true
		}
	}
	return false
}

// nameMatcher pairs the entries of both sides, directory by directory.
type nameMatcher struct {
	sourceProvider, targetProvider string
	twoWay                         bool
	prevTargets                    map[string]string   // source path -> target path
	prevChildren                   map[string][]string // source directory -> names in prevTargets
	prevSource                     map[string]bool
	prevTargetOnly                 map[string]bool // files that the baseline has only on the target

	names                    syncNames
	sourceOf                 map[string]string // target path -> differing source path
	sourceDrops, targetDrops map[string]bool
	skips                    []nameSkip
}

// matchNames decides which target entry belongs to which source entry. Earlier
// pairs and equal names come first, then names that need no change, and finally
// changed names. An entry whose name is already used by another one, or by a
// file that earlier passes saw only on the target, is skipped.
func matchNames(
	sourceProvider, targetProvider, targetDir string, twoWay bool,
	sourceFiles, targetFiles map[string]fileState,
	sourceDirs, targetDirs map[string]bool,
	prevStates []db.SyncState,
) *nameMatcher {
	m := &nameMatcher{
		sourceProvider: sourceProvider,
		targetProvider: targetProvider,
		twoWay:         twoWay,
		prevTargets:    make(map[string]string),
		prevChildren:   make(map[string][]string),
		prevSource:     make(map[string]bool),
		prevTargetOnly: make(map[string]bool),
		names:          syncNames{targetDir: targetDir, targets: make(map[string]string)},
		sourceOf:       make(map[string]string),
		sourceDrops:    make(map[string]bool),
		targetDrops:    make(map[string]bool),
	}
	hasStoredName := false
	for _, state := range prevStates {
		hasStoredName = hasStoredName || state.TargetPath != ""
	}
	if !hasStoredName && !hasForbiddenName(sourceFiles, sourceDirs, targetProvider) &&
		!(twoWay && hasForbiddenName(targetFiles, targetDirs, sourceProvider)) {
		return m
	}

	addPrevious := func(state db.SyncState) {
		relPath, target := cleanRelPath(state.RelPath), previousTargetRel(state)
		for p := relPath; p != "/" && target != "/"; p, target = path.Dir(p), path.Dir(target) {
			if _, known := m.prevTargets[p]; known {
				break
			}
			m.prevTargets[p] = target
			m.prevChildren[path.Dir(p)] = append(m.prevChildren[path.Dir(p)], path.Base(p))
		}
	}
	for _, state := range prevStates {
		if state.Side == "source" {
			for p := cleanRelPath(state.RelPath); p != "/" && !m.prevSource[p]; p = path.Dir(p) {
				m.prevSource[p] = true
			}
		} else if state.TargetPath != "" {
			addPrevious(state)
		}
	}
	for _, state := range prevStates {
		if state.Side == "target" && state.TargetPath == "" {
			addPrevious(state)
			if relPath := cleanRelPath(state.RelPath); state.Size != -1 && !m.prevSource[relPath] {
				m.prevTargetOnly[relPath] = true
			}
		}
	}
	m.matchDir(buildNameTree(sourceFiles, sourceDirs), buildNameTree(targetFiles, targetDirs), "/", "/")
	return m
}

// previousTargetRel returns the path below the target directory that a target
// entry of the baseline had.
func previousTargetRel(state db.SyncState) string {
	if state.TargetPath != "" {
		return cleanRelPath(state.TargetPath)
	}
	return cleanRelPath(state.RelPath)
}

// isForeign reports whether a target entry is or contains a file that earlier
// passes saw only on the target. Such a file was not written for sourcePath,
// unless the baseline also has a target entry under that very path: some
// providers store a forbidden name differently without reporting an error.
func (m *nameMatcher) isForeign(target *nameTree, sourcePath, targetPath string) bool {
	if _, written := m.prevTargets[sourcePath]; !target.isDir && m.prevTargetOnly[targetPath] && !written {
		return true
	}
	for name, child := range target.children {
		if m.isForeign(child, path.Join(sourcePath, name), path.Join(targetPath, name)) {
			return true
		}
	}
	return false
}

// previousPair is a pair of the baseline within one directory.
type previousPair struct {
	source, target     string
	inSource, inTarget bool
}

// previousPairs returns the pairs of the baseline in one directory. When a
// provider that ignores case lists a changed name with different case, the pair
// follows it: the entry was renamed, not deleted.
func (m *nameMatcher) previousPairs(source, target *nameTree, sourceDir, targetDir string) []previousPair {
	stored := append([]string(nil), m.prevChildren[sourceDir]...)
	sort.Strings(stored)
	var pairs []previousPair
	knownSource, knownTarget := make(map[string]bool), make(map[string]bool)
	for _, s := range stored {
		prev := m.prevTargets[path.Join(sourceDir, s)]
		if path.Dir(prev) == targetDir {
			pairs = append(pairs, previousPair{source: s, target: path.Base(prev)})
			knownSource[s], knownTarget[path.Base(prev)] = true, true
		}
	}
	current := func(tree *nameTree, provider, name string, known map[string]bool) string {
		if tree.child(name) == nil && sanitize.IsCaseInsensitive(provider) {
			for _, other := range tree.sortedNames() {
				if !known[other] && strings.EqualFold(other, name) {
					return other
				}
			}
		}
		return name
	}
	for i := range pairs {
		p := &pairs[i]
		if p.source != p.target {
			p.source, p.target = current(source, m.sourceProvider, p.source, knownSource), current(target, m.targetProvider, p.target, knownTarget)
		}
		p.inSource, p.inTarget = source.child(p.source) != nil, target.child(p.target) != nil
	}
	return pairs
}

func (m *nameMatcher) matchDir(source, target *nameTree, sourceDir, targetDir string) {
	sourceNames, targetNames := source.sortedNames(), target.sortedNames()
	sourceClaims, targetClaims := newClaimedNames(m.sourceProvider), newClaimedNames(m.targetProvider)
	sourceDone, targetDone := make(map[string]bool), make(map[string]bool)

	pair := func(s, t string) bool {
		changed := s != t
		if sourceDone[s] || targetDone[t] || sourceClaims.taken(s, changed) || targetClaims.taken(t, changed) {
			return false
		}
		sourceClaims.claim(s, changed)
		targetClaims.claim(t, changed)
		sourceDone[s], targetDone[t] = true, true

		sourcePath, targetPath := path.Join(sourceDir, s), path.Join(targetDir, t)
		if sourcePath != targetPath {
			m.names.targets[sourcePath] = targetPath
			m.sourceOf[targetPath] = sourcePath
		}
		if sourceChild, targetChild := source.child(s), target.child(t); len(sourceChild.sortedNames())+len(targetChild.sortedNames()) > 0 {
			m.matchDir(sourceChild, targetChild, sourcePath, targetPath)
		}
		return true
	}
	// counterpart finds an unpaired entry by the name it should have.
	counterpart := func(names []string, done map[string]bool, provider, want string) string {
		found := ""
		for _, name := range names {
			if name == want && !done[name] {
				return name
			}
			if found == "" && !done[name] && sanitize.IsCaseInsensitive(provider) && strings.EqualFold(name, want) {
				found = name
			}
		}
		return found
	}

	if m.twoWay {
		// Before names were stored, a changed directory was created on the other
		// side and copied back, so that both sides have it, empty. It stands for
		// the original, which the baseline contains without a counterpart.
		isLeftover := func(name string) bool {
			s, t := source.child(name), target.child(name)
			return s != nil && t != nil && s.isDir && t.isDir && len(s.children)+len(t.children) == 0
		}
		for _, s := range sourceNames {
			sourcePath := path.Join(sourceDir, s)
			prev, stored := m.prevTargets[sourcePath]
			want := allowedName(s, m.targetProvider)
			if want != s && m.prevSource[sourcePath] && (!stored || path.Base(prev) == s) &&
				source.child(s).isDir && target.child(s) == nil && isLeftover(want) {
				pair(s, want)
			}
		}
		for _, t := range targetNames {
			targetPath := path.Join(targetDir, t)
			want := allowedName(t, m.sourceProvider)
			if want != t && m.prevTargets[targetPath] == targetPath &&
				target.child(t).isDir && source.child(t) == nil && isLeftover(want) {
				pair(want, t)
			}
		}
	}

	previous := m.previousPairs(source, target, sourceDir, targetDir)
	for _, changed := range []bool{false, true} {
		for _, p := range previous {
			if (p.source != p.target) == changed && p.inSource && p.inTarget {
				pair(p.source, p.target)
			}
		}
	}
	// One side of an earlier pair is gone. Keep the pair, so that the deletion
	// reaches the right entry and no other entry takes over the remaining one.
	keepPair := func(p previousPair) {
		changed := p.source != p.target
		if p.inTarget && !p.inSource && (changed || m.prevSource[path.Join(sourceDir, p.source)]) {
			pair(p.source, p.target)
		} else if p.inSource && !p.inTarget && changed && allowedName(p.target, m.targetProvider) == p.target {
			pair(p.source, p.target)
		}
	}
	// This comes before equal names, except for a copy that a one-way sync
	// retains after its original was deleted: an equal name may replace it.
	for _, p := range previous {
		if p.source != p.target && (m.twoWay || m.prevSource[path.Join(sourceDir, p.source)]) {
			keepPair(p)
		}
	}
	for _, s := range sourceNames {
		if target.child(s) != nil {
			pair(s, s)
		}
	}
	for _, p := range previous {
		keepPair(p)
	}
	if m.twoWay {
		// A source entry may be the changed copy of a target entry.
		for _, t := range targetNames {
			if want := allowedName(t, m.sourceProvider); want != t && !targetDone[t] {
				if s := counterpart(sourceNames, sourceDone, m.sourceProvider, want); s != "" && source.child(s).isDir == target.child(t).isDir &&
					!m.isForeign(target.child(t), path.Join(sourceDir, s), path.Join(targetDir, t)) {
					pair(s, t)
				}
			}
		}
	}

	skipSource := func(s, want string) {
		relPath := path.Join(sourceDir, s)
		source.child(s).collectPaths(relPath, m.sourceDrops)
		m.skips = append(m.skips, nameSkip{relPath: relPath, side: "source",
			reason: fmt.Sprintf("Skipped: the name on the target, %q, is already used by another entry", want)})
	}
	for _, s := range sourceNames {
		if !sourceDone[s] && allowedName(s, m.targetProvider) == s && !pair(s, s) {
			skipSource(s, s)
		}
	}
	for _, s := range sourceNames {
		want := allowedName(s, m.targetProvider)
		if sourceDone[s] || want == s {
			continue
		}
		t := counterpart(targetNames, targetDone, m.targetProvider, want)
		if t == "" {
			t = want
		} else if target.child(t).isDir != source.child(s).isDir ||
			m.isForeign(target.child(t), path.Join(sourceDir, s), path.Join(targetDir, t)) {
			skipSource(s, want)
			continue
		}
		if !pair(s, t) {
			skipSource(s, want)
		}
	}

	if !m.twoWay {
		// Entries that exist only on the target take no part in a one-way sync.
		for _, t := range targetNames {
			if !targetDone[t] && !pair(t, t) {
				target.child(t).collectPaths(path.Join(targetDir, t), m.targetDrops)
			}
		}
		return
	}
	skipTarget := func(t, want string) {
		relPath := path.Join(targetDir, t)
		target.child(t).collectPaths(relPath, m.targetDrops)
		m.skips = append(m.skips, nameSkip{relPath: relPath, side: "target",
			reason: fmt.Sprintf("Skipped: the name on the source, %q, is already used by another entry", want)})
	}
	for _, unchanged := range []bool{true, false} {
		for _, t := range targetNames {
			want := allowedName(t, m.sourceProvider)
			if targetDone[t] || m.targetDrops[path.Join(targetDir, t)] || (want == t) != unchanged {
				continue
			}
			// A source entry that was itself skipped still occupies its name.
			if source.child(want) != nil || !pair(want, t) {
				skipTarget(t, want)
			}
		}
	}
}

// apply removes skipped entries and returns the target listing keyed by source
// path.
func (m *nameMatcher) apply(
	sourceFiles, targetFiles map[string]fileState,
	sourceDirs, targetDirs map[string]bool,
	sourceETags, targetETags map[string]string,
) (map[string]fileState, map[string]bool, map[string]string) {
	for relPath := range m.sourceDrops {
		delete(sourceFiles, relPath)
		delete(sourceDirs, relPath)
		delete(sourceETags, relPath)
	}
	for _, skip := range m.skips {
		// The baseline does not contain skipped entries, so the next pass must
		// list their directories again instead of reusing it.
		if skip.side == "source" {
			invalidateParentDirectoryETags(sourceETags, skip.relPath)
		} else {
			invalidateParentDirectoryETags(targetETags, skip.relPath)
		}
	}
	if len(m.sourceOf) == 0 && len(m.targetDrops) == 0 {
		return targetFiles, targetDirs, targetETags
	}

	sourceKey := func(relPath string) string {
		if key, ok := m.sourceOf[relPath]; ok {
			return key
		}
		return relPath
	}
	files := make(map[string]fileState, len(targetFiles))
	for relPath, file := range targetFiles {
		if !m.targetDrops[relPath] {
			file.Path = sourceKey(relPath)
			files[file.Path] = file
		}
	}
	dirs := make(map[string]bool, len(targetDirs))
	for relPath := range targetDirs {
		if !m.targetDrops[relPath] {
			dirs[sourceKey(relPath)] = true
		}
	}
	etags := make(map[string]string, len(targetETags))
	for relPath, etag := range targetETags {
		if !m.targetDrops[relPath] {
			etags[sourceKey(relPath)] = etag
		}
	}
	return files, dirs, etags
}
