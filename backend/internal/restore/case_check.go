package restore

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"

	"backend/internal/db"
	"backend/internal/observability"
	"backend/internal/storage"
)

// caseCheckTimeout keeps the check of the run well below the lease of planning,
// which nobody renews.
const caseCheckTimeout = 45 * time.Second

// caseCheckNames bounds the lookups in one folder.
const caseCheckNames = 3

// caseAnswer says whether a folder can hold names that differ only in case.
type caseAnswer int

const (
	caseUnclear caseAnswer = iota
	caseIgnored
	caseKept
)

// swapCase returns the name with the case of its ASCII letters swapped. Other
// letters stay, because servers disagree about them.
func swapCase(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z':
			return r - 'A' + 'a'
		}
		return r
	}, name)
}

// hasCase reports whether a name has letters with two cases, including those that
// swapCase leaves alone.
func hasCase(name string) bool {
	return strings.ToLower(name) != name || strings.ToUpper(name) != name
}

// checkCaseByLookup looks up existing entries of a folder in another case. It does
// not write to the target.
func checkCaseByLookup(ctx context.Context, target storage.FileExister, dir string, names []string) caseAnswer {
	names = slices.Sorted(slices.Values(names))
	for _, name := range names {
		if swapped := swapCase(name); swapped != name {
			if _, found := slices.BinarySearch(names, swapped); found {
				return caseKept
			}
		}
	}
	tried := 0
	for _, name := range names {
		if swapCase(name) == name {
			continue
		}
		if tried++; tried > caseCheckNames {
			break
		}
		if answer := lookUpSwapped(ctx, target, path.Join(dir, name)); answer != caseUnclear {
			return answer
		}
	}
	return caseUnclear
}

// lookUpSwapped expects an existing path of which only the last name is swapped. It
// is looked up unchanged as well: if that fails, a missing swapped name means nothing.
func lookUpSwapped(ctx context.Context, target storage.FileExister, existing string) caseAnswer {
	swapped := swapCase(path.Base(existing))
	if swapped == path.Base(existing) {
		return caseUnclear
	}
	if found, err := storage.PathResolves(ctx, target, existing); err != nil || !found {
		return caseUnclear
	}
	found, err := storage.PathResolves(ctx, target, path.Join(path.Dir(existing), swapped))
	switch {
	case err != nil:
		return caseUnclear
	case found:
		return caseIgnored
	}
	return caseKept
}

// nearestFolder returns root, or the folder in which the restore will create it.
func nearestFolder(ctx context.Context, target storage.FileExister, resourceType, root string) (string, error) {
	resourceType = restoreResourceType(resourceType)
	dir := path.Clean("/" + root)
	for dir != "/" {
		exists, _, err := target.FileExists(ctx, resourceType, dir)
		if err != nil {
			return "", err
		}
		if exists {
			break
		}
		dir = path.Dir(dir)
	}
	return dir, nil
}

func listNames(ctx context.Context, target previewTreeReader, resourceType, dir string) ([]string, error) {
	entries, err := target.GetDirectoryListing(ctx, restoreResourceType(resourceType), dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = path.Base(path.Clean("/" + entry.Path))
	}
	return names, nil
}

// previewKeepsCase reports whether the restore may keep names that differ only in
// case. It answers for the whole target, but mounted folders can behave differently,
// so every existing folder that receives items is checked. Anything unclear means no.
//
// An empty target folder is the exception: there, the preview goes by the name of the
// folder itself, and confirmKeepsCase has to check it before the run relies on it.
func previewKeepsCase(ctx context.Context, target previewTreeReader, resourceType string, preview *db.RestorePreview, items []db.RestorePreviewItem, tree map[string]storage.CloudResource) (bool, error) {
	if rules, _ := storage.NameRulesFor(preview.TargetProvider); !rules.CaseDependsOnServer {
		return false, nil
	}
	plan, err := planPaths(ctx, preview.TargetProvider, preview.TargetRoot, preview.ConflictStrategy, true, items)
	if err != nil {
		return false, err
	}
	root := path.Clean("/" + preview.TargetRoot)
	receiving, sharing := plan.foldersWithSharedNames(root)
	if len(sharing) == 0 {
		return false, nil // Nothing depends on the answer.
	}

	base, err := nearestFolder(ctx, target, resourceType, root)
	if err != nil {
		return false, nil
	}
	names := map[string][]string{}
	for entry := range tree {
		names[path.Dir(entry)] = append(names[path.Dir(entry)], path.Base(entry))
	}
	if base != root {
		if names[base], err = listNames(ctx, target, resourceType, base); err != nil {
			return false, nil
		}
	}
	// A folder that the restore creates behaves like the one it is created in. An entry
	// that is not a folder can be a link to one, which the preview does not look into.
	existing := func(dir string) (folder string, ok bool) {
		for ; dir != root; dir = path.Dir(dir) {
			if entry, found := tree[dir]; found {
				return dir, entry.IsDir
			}
		}
		return base, true
	}
	needed := map[string]bool{} // whether the folder must have a clear answer
	for dir := range receiving {
		folder, ok := existing(dir)
		if !ok {
			return false, nil
		}
		needed[folder] = needed[folder] || sharing[dir]
	}
	for dir, mustBeClear := range needed {
		answer := checkCaseByLookup(ctx, target, dir, names[dir])
		if answer == caseUnclear && dir == base {
			answer = lookUpSwapped(ctx, target, base)
		}
		// A folder without letters in its names cannot answer. That is harmless if no
		// items share a name there: an item is only renamed because of an existing entry,
		// and its new name has no letters either.
		letters := slices.ContainsFunc(names[dir], hasCase)
		if answer == caseIgnored || answer == caseUnclear && (mustBeClear || letters) {
			return false, nil
		}
	}
	return true, nil
}

// foldersWithSharedNames returns the target folders in which planned items go, and
// those of them in which names differ only in case.
func (p *restorePaths) foldersWithSharedNames(root string) (receiving, sharing map[string]bool) {
	receiving, sharing = map[string]bool{}, map[string]bool{}
	seen := map[string]string{}
	for _, target := range p.planned {
		for target != root && target != "/" {
			key := path.Join(path.Dir(target), strings.ToLower(path.Base(target)))
			other, known := seen[key]
			if known && other == target {
				break // The folders above are known as well.
			}
			seen[key] = target
			receiving[path.Dir(target)] = true
			if known {
				sharing[path.Dir(target)] = true
			}
			target = path.Dir(target)
		}
	}
	return receiving, sharing
}

// confirmKeepsCase checks the answer of the preview before the run relies on it. An
// empty folder needs a temporary file, which only the run may write. If the answer is
// not confirmed, the run renames.
func (c *Coordinator) confirmKeepsCase(ctx context.Context, job *db.RestoreJob, run *db.RestoreRun) bool {
	ctx, cancel := context.WithTimeout(ctx, caseCheckTimeout)
	defer cancel()
	answer, err := c.checkCaseForRun(ctx, job, run)
	if err != nil || answer != caseKept {
		attrs := []any{slog.String("restore_run_id", run.ID), slog.Bool("ignores_case", answer == caseIgnored)}
		if err != nil {
			attrs = append(attrs, observability.Error(err))
		}
		slog.WarnContext(ctx, "restore_case_check_not_confirmed", attrs...)
		return false
	}
	return true
}

func (c *Coordinator) checkCaseForRun(ctx context.Context, job *db.RestoreJob, run *db.RestoreRun) (caseAnswer, error) {
	connection, err := c.store.GetRestoreRunTargetConnectionContext(ctx, run.ID)
	if err != nil {
		return caseUnclear, fmt.Errorf("load restore target: %w", err)
	}
	if connection.TargetPasswordEncrypted == "" && connection.TargetProvider != "local" {
		return caseUnclear, errors.New("restore target credential snapshot is unavailable")
	}
	// Providers whose server decides about case use neither OAuth nor MEGA sessions.
	target, err := c.newRestoreTarget(storage.WithLocalUserScope(ctx, job.UserID), connection.TargetProvider, connection.TargetURL,
		connection.TargetUsername, connection.TargetPasswordEncrypted, encryptedMegaSession{})
	if err != nil {
		return caseUnclear, err
	}
	defer target.Close()
	if ok, err := target.Connect(ctx); err != nil || !ok {
		return caseUnclear, errors.New("restore target connection failed")
	}
	resourceType := restoreResourceType(connection.ResourceType)
	base, err := nearestFolder(ctx, target, resourceType, connection.TargetRoot)
	if err != nil {
		return caseUnclear, err
	}
	names, err := listNames(ctx, target, resourceType, base)
	if err != nil {
		return caseUnclear, err
	}
	if answer := checkCaseByLookup(ctx, target, base, names); answer != caseUnclear {
		return answer, nil
	}
	return checkCaseByWriting(ctx, target, resourceType, base)
}

// checkCaseByWriting looks up a temporary file in another case.
func checkCaseByWriting(ctx context.Context, target RestoreTarget, resourceType, dir string) (caseAnswer, error) {
	resourceType = restoreResourceType(resourceType)
	file := path.Join(dir, ".clumoove-case-check-"+strings.ToLower(rand.Text()))
	defer func() {
		// Even a failed upload can leave a file behind.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if err := target.DeleteFile(cleanup, resourceType, file); err != nil {
			slog.WarnContext(cleanup, "restore_case_check_file_not_deleted", observability.Error(err))
		}
	}()
	if err := target.StreamUpload(ctx, resourceType, file, strings.NewReader("x"), 1); err != nil {
		return caseUnclear, fmt.Errorf("write case check file: %w", err)
	}
	return lookUpSwapped(ctx, target, file), nil
}
