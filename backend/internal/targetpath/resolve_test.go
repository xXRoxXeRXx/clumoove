package targetpath

import (
	"context"
	"errors"
	"path"
	"strings"
	"testing"

	"backend/internal/storage"
)

type fakeTarget struct {
	resources       map[string]storage.CloudResource
	listings        map[string][]storage.CloudResource
	fileExistsCalls int
	listCalls       int
	existsErr       error
}

func (f *fakeTarget) FileExists(_ context.Context, _, targetPath string) (bool, int64, error) {
	f.fileExistsCalls++
	if f.existsErr != nil {
		return false, 0, f.existsErr
	}
	res, ok := f.resources[targetPath]
	return ok, res.Size, nil
}

func (f *fakeTarget) InspectResource(_ context.Context, _, targetPath string) (storage.CloudResource, error) {
	res, ok := f.resources[targetPath]
	if !ok {
		return storage.CloudResource{}, errors.New("not found")
	}
	return res, nil
}

func (f *fakeTarget) GetDirectoryListing(_ context.Context, _, dirPath string) ([]storage.CloudResource, error) {
	f.listCalls++
	return f.listings[dirPath], nil
}

type fakeReservations struct {
	ownerByCanonical map[string]string
	itemID           string
}

func canonicalPath(p string) string {
	c := strings.ToLower(strings.TrimPrefix(path.Clean(p), "/"))
	if c == "." || c == "" {
		return "/"
	}
	return c
}

func (r *fakeReservations) Reserve(_ context.Context, targetPath string) (bool, error) {
	key := canonicalPath(targetPath)
	if owner, taken := r.ownerByCanonical[key]; taken && owner != r.itemID {
		return false, nil
	}
	r.ownerByCanonical[key] = r.itemID
	return true, nil
}

func (r *fakeReservations) Move(_ context.Context, targetPath string) (bool, error) {
	key := canonicalPath(targetPath)
	if owner, taken := r.ownerByCanonical[key]; taken && owner != r.itemID {
		return false, nil
	}
	for k, owner := range r.ownerByCanonical {
		if owner == r.itemID {
			delete(r.ownerByCanonical, k)
		}
	}
	r.ownerByCanonical[key] = r.itemID
	return true, nil
}

func TestPlanSanitizesEverySegmentAndJoinsTargetDir(t *testing.T) {
	tests := []struct {
		name           string
		sourcePath     string
		targetDir      string
		targetProvider string
		want           string
	}{
		{
			name:           "joins targetDir unconditionally even when prefix matches",
			sourcePath:     "/docs/file.txt",
			targetDir:      "/docs",
			targetProvider: "nextcloud",
			want:           "/docs/docs/file.txt",
		},
		{
			name:           "sanitizes every segment for smb",
			sourcePath:     "/invalid?dir/bad:name.txt",
			targetDir:      "/targetDir",
			targetProvider: "smb",
			want:           "/targetDir/invalid_dir/bad_name.txt",
		},
		{
			name:           "fixpoint sanitization handles trailing space exposing reserved name",
			sourcePath:     "/nul /file.txt",
			targetDir:      "/dest",
			targetProvider: "smb",
			want:           "/dest/_nul/file.txt",
		},
		{
			name:           "virtual provider skips sanitization",
			sourcePath:     "/photo:1.jpg",
			targetDir:      "/Immich Target",
			targetProvider: "immich",
			want:           "/Immich Target/photo:1.jpg",
		},
		{
			name:           "empty targetDir preserves leading slash",
			sourcePath:     "/restored/bad:dir/file?.txt",
			targetDir:      "",
			targetProvider: "smb",
			want:           "/restored/bad_dir/file_.txt",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Plan(tc.sourcePath, tc.targetDir, tc.targetProvider); got != tc.want {
				t.Fatalf("Plan(%q, %q, %q) = %q, want %q", tc.sourcePath, tc.targetDir, tc.targetProvider, got, tc.want)
			}
		})
	}
}

func TestResolveUnifiedRenameScheme(t *testing.T) {
	ctx := context.Background()
	tgt := &fakeTarget{
		resources: map[string]storage.CloudResource{
			"/Docs/report.txt":     {Path: "/Docs/report.txt", Name: "report.txt"},
			"/Docs/report (1).txt": {Path: "/Docs/report (1).txt", Name: "report (1).txt"},
		},
	}

	res, err := Resolve(ctx, Request{
		SourcePath:       "/Docs/report.txt",
		TargetDir:        "/",
		TargetProvider:   "box",
		ConflictStrategy: "RENAME",
		Target:           tgt,
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if res.Skipped() {
		t.Fatalf("Resolve() unexpectedly skipped: %+v", res)
	}
	if res.TargetPath != "/Docs/report (2).txt" {
		t.Fatalf("TargetPath = %q, want /Docs/report (2).txt", res.TargetPath)
	}
}

func TestResolveRenameDotfileAndDirectory(t *testing.T) {
	if got := RenameCandidate("/dir/.env", 1, false, "nextcloud"); got != "/dir/.env (1)" {
		t.Fatalf("RenameCandidate(dotfile) = %q, want /dir/.env (1)", got)
	}
	if got := RenameCandidate("/dir/sub.v1", 2, true, "nextcloud"); got != "/dir/sub.v1 (2)" {
		t.Fatalf("RenameCandidate(dir) = %q, want /dir/sub.v1 (2)", got)
	}
}

func TestResolveSkipOnExistingTarget(t *testing.T) {
	ctx := context.Background()
	tgt := &fakeTarget{
		resources: map[string]storage.CloudResource{
			"/Docs/report.txt": {Path: "/Docs/report.txt", Name: "report.txt"},
		},
	}

	res, err := Resolve(ctx, Request{
		SourcePath:       "/Docs/report.txt",
		TargetDir:        "/",
		TargetProvider:   "nextcloud",
		ConflictStrategy: "SKIP",
		Target:           tgt,
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if !res.Skipped() || res.SkipKind != SkipTargetExists {
		t.Fatalf("Resolve() = %+v, want SkipTargetExists", res)
	}
}

func TestResolveOverwriteFastPathWithoutInspector(t *testing.T) {
	ctx := context.Background()
	tgt := &fakeTarget{}

	res, err := Resolve(ctx, Request{
		SourcePath:       "/Docs/report.txt",
		TargetDir:        "/",
		TargetProvider:   "nextcloud",
		ConflictStrategy: "OVERWRITE",
		Target:           tgt,
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if !res.OverwriteExisting {
		t.Fatalf("OverwriteExisting = false, want true")
	}
	if tgt.fileExistsCalls != 0 {
		t.Fatalf("FileExists called %d times, want 0 for OVERWRITE fast path", tgt.fileExistsCalls)
	}
}

func TestResolveRetryReusesPersistedTargetPath(t *testing.T) {
	ctx := context.Background()
	tgt := &fakeTarget{
		resources: map[string]storage.CloudResource{
			"/dest/report (1).txt": {Path: "/dest/report (1).txt", Name: "report (1).txt"},
		},
		listings: map[string][]storage.CloudResource{
			"/dest": {{Path: "/dest/Report (1).txt", Name: "Report (1).txt"}},
		},
	}

	res, err := Resolve(ctx, Request{
		SourcePath:       "/report.txt",
		TargetDir:        "/dest",
		TargetProvider:   "smb",
		ConflictStrategy: "RENAME",
		PersistedPath:    "/dest/report (1).txt",
		Target:           tgt,
		Lister:           tgt,
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if res.TargetPath != "/dest/report (1).txt" {
		t.Fatalf("TargetPath = %q, want persisted /dest/report (1).txt", res.TargetPath)
	}
	if tgt.fileExistsCalls != 0 || tgt.listCalls != 0 {
		t.Fatalf("expected zero remote checks on retry, got exists=%d list=%d", tgt.fileExistsCalls, tgt.listCalls)
	}
}

func TestResolveReservedTargetPathsSkipped(t *testing.T) {
	ctx := context.Background()
	tgt := &fakeTarget{}

	cases := []struct {
		name     string
		provider string
		path     string
		isDir    bool
		wantSkip bool
	}{
		{"sharepoint reserved file", "sharepoint", "/Forms/report.pdf", false, true},
		{"sharepoint reserved dir", "sharepoint", "/Forms", true, true},
		{"onedrive allows forms", "onedrive", "/Forms/report.pdf", false, false},
		{"sharepoint ordinary path", "sharepoint", "/Reports/report.pdf", false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := Resolve(ctx, Request{
				SourcePath:       tc.path,
				TargetDir:        "/",
				TargetProvider:   tc.provider,
				ConflictStrategy: "OVERWRITE",
				IsDir:            tc.isDir,
				Target:           tgt,
				Lister:           tgt,
			})
			if err != nil {
				t.Fatalf("Resolve() error = %v", err)
			}
			if res.Skipped() != tc.wantSkip {
				t.Fatalf("Skipped = %v (res=%+v), want %v", res.Skipped(), res, tc.wantSkip)
			}
			if tc.wantSkip && res.SkipKind != SkipReserved {
				t.Fatalf("SkipKind = %q, want %q", res.SkipKind, SkipReserved)
			}
		})
	}
}

func TestResolveCaseCollisionsForFilesAndDirectories(t *testing.T) {
	ctx := context.Background()
	tgt := &fakeTarget{
		listings: map[string][]storage.CloudResource{
			"/dest": {{Path: "/dest/Report.txt", Name: "Report.txt"}},
		},
	}

	// File case collision on case-insensitive provider resolves to a distinct name.
	fileRes, err := Resolve(ctx, Request{
		SourcePath:       "/report.txt",
		TargetDir:        "/dest",
		TargetProvider:   "smb",
		ConflictStrategy: "OVERWRITE",
		Target:           tgt,
		Lister:           tgt,
	})
	if err != nil {
		t.Fatalf("Resolve(file) error = %v", err)
	}
	if fileRes.Skipped() || fileRes.TargetPath == "/dest/report.txt" || fileRes.CaseCollisionWith != "Report.txt" {
		t.Fatalf("Resolve(file) = %+v, want resolved non-colliding path with CaseCollisionWith=Report.txt", fileRes)
	}

	// Directory case collision with an existing sibling file skips the directory.
	dirRes, err := Resolve(ctx, Request{
		SourcePath:     "/report.txt",
		TargetDir:      "/dest",
		TargetProvider: "smb",
		IsDir:          true,
		Lister:         tgt,
	})
	if err != nil {
		t.Fatalf("Resolve(dir) error = %v", err)
	}
	if !dirRes.Skipped() || dirRes.SkipKind != SkipCaseCollision {
		t.Fatalf("Resolve(dir) = %+v, want SkipCaseCollision", dirRes)
	}
}

func TestResolveParallelReservationsAndRenameMove(t *testing.T) {
	ctx := context.Background()
	sharedOwners := map[string]string{}

	tgt := &fakeTarget{
		resources: map[string]storage.CloudResource{
			"/restored/Report (1).txt": {Path: "/restored/Report (1).txt", Name: "Report (1).txt"},
		},
	}

	// Item A reserves /restored/report.txt.
	resA, err := Resolve(ctx, Request{
		SourcePath:       "/restored/report.txt",
		TargetProvider:   "smb",
		ConflictStrategy: "RENAME",
		Target:           tgt,
		Inspector:        tgt,
		Reservations:     &fakeReservations{ownerByCanonical: sharedOwners, itemID: "item-a"},
	})
	if err != nil {
		t.Fatalf("Resolve(A) error = %v", err)
	}
	if resA.TargetPath != "/restored/report.txt" {
		t.Fatalf("A TargetPath = %q, want /restored/report.txt", resA.TargetPath)
	}

	// Item B collides case-insensitively with A's reservation, moves to "Report (1).txt",
	// finds that path already exists on the target, and moves its reservation to "Report (1) (1).txt".
	resB, err := Resolve(ctx, Request{
		SourcePath:       "/restored/Report.txt",
		TargetProvider:   "smb",
		ConflictStrategy: "RENAME",
		Target:           tgt,
		Inspector:        tgt,
		Reservations:     &fakeReservations{ownerByCanonical: sharedOwners, itemID: "item-b"},
	})
	if err != nil {
		t.Fatalf("Resolve(B) error = %v", err)
	}
	if resB.TargetPath != "/restored/Report (1) (1).txt" {
		t.Fatalf("B TargetPath = %q, want /restored/Report (1) (1).txt", resB.TargetPath)
	}
	if sharedOwners[canonicalPath("/restored/report.txt")] != "item-a" {
		t.Fatalf("item-a lost its reservation: %+v", sharedOwners)
	}
	if sharedOwners[canonicalPath(resB.TargetPath)] != "item-b" {
		t.Fatalf("item-b reservation not moved to %q: %+v", resB.TargetPath, sharedOwners)
	}
	if _, stale := sharedOwners[canonicalPath("/restored/Report (1).txt")]; stale {
		t.Fatalf("stale intermediate reservation retained: %+v", sharedOwners)
	}
}

func TestResolveTypeConflictsWithInspector(t *testing.T) {
	ctx := context.Background()
	tgt := &fakeTarget{
		resources: map[string]storage.CloudResource{
			"/restored/dir":          {Path: "/restored/dir", Name: "dir", IsDir: true},
			"/restored/blockingFile": {Path: "/restored/blockingFile", Name: "blockingFile", IsDir: false},
		},
	}

	// File OVERWRITE over existing directory must fail with ErrTypeConflict.
	_, err := Resolve(ctx, Request{
		SourcePath:       "/restored/dir",
		TargetProvider:   "nextcloud",
		ConflictStrategy: "OVERWRITE",
		Target:           tgt,
		Inspector:        tgt,
	})
	if !errors.Is(err, ErrTypeConflict) {
		t.Fatalf("Resolve(file over dir OVERWRITE) err = %v, want ErrTypeConflict", err)
	}

	// Directory over existing directory merges.
	dirMerge, err := Resolve(ctx, Request{
		SourcePath:       "/restored/dir",
		TargetProvider:   "nextcloud",
		ConflictStrategy: "OVERWRITE",
		IsDir:            true,
		Target:           tgt,
		Inspector:        tgt,
	})
	if err != nil || !dirMerge.ExistingDirectory || dirMerge.OverwriteExisting {
		t.Fatalf("Resolve(dir over dir) = (%+v, %v), want ExistingDirectory=true", dirMerge, err)
	}

	// Directory OVERWRITE over blocking file sets OverwriteExisting.
	dirOverwrite, err := Resolve(ctx, Request{
		SourcePath:       "/restored/blockingFile",
		TargetProvider:   "nextcloud",
		ConflictStrategy: "OVERWRITE",
		IsDir:            true,
		Target:           tgt,
		Inspector:        tgt,
	})
	if err != nil || !dirOverwrite.OverwriteExisting {
		t.Fatalf("Resolve(dir over file OVERWRITE) = (%+v, %v), want OverwriteExisting=true", dirOverwrite, err)
	}

	// Directory SKIP over blocking file returns SkipTargetFileConflict.
	dirSkip, err := Resolve(ctx, Request{
		SourcePath:       "/restored/blockingFile",
		TargetProvider:   "nextcloud",
		ConflictStrategy: "SKIP",
		IsDir:            true,
		Target:           tgt,
		Inspector:        tgt,
	})
	if err != nil || dirSkip.SkipKind != SkipTargetFileConflict {
		t.Fatalf("Resolve(dir over file SKIP) = (%+v, %v), want SkipTargetFileConflict", dirSkip, err)
	}

	// Directory RENAME over blocking file renames to "blockingFile (1)".
	dirRename, err := Resolve(ctx, Request{
		SourcePath:       "/restored/blockingFile",
		TargetProvider:   "nextcloud",
		ConflictStrategy: "RENAME",
		IsDir:            true,
		Target:           tgt,
		Inspector:        tgt,
	})
	if err != nil || dirRename.TargetPath != "/restored/blockingFile (1)" {
		t.Fatalf("Resolve(dir over file RENAME) = (%+v, %v), want /restored/blockingFile (1)", dirRename, err)
	}
}

func TestResolveNativeDuplicateDetectionSkipsFileExists(t *testing.T) {
	ctx := context.Background()
	tgt := &fakeTarget{
		resources: map[string]storage.CloudResource{
			"/album/photo.jpg": {Path: "/album/photo.jpg", Name: "photo.jpg"},
		},
	}

	res, err := Resolve(ctx, Request{
		SourcePath:               "/album/photo.jpg",
		TargetDir:                "/",
		TargetProvider:           "immich",
		ConflictStrategy:         "SKIP",
		Target:                   tgt,
		NativeDuplicateDetection: true,
	})
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if res.Skipped() || res.TargetPath != "/album/photo.jpg" {
		t.Fatalf("Resolve() = %+v, want unskipped /album/photo.jpg", res)
	}
	if tgt.fileExistsCalls != 0 {
		t.Fatalf("FileExists called %d times, want 0 for native duplicate detection", tgt.fileExistsCalls)
	}
}

func TestResolveRejectsInvalidConflictStrategy(t *testing.T) {
	_, err := Resolve(context.Background(), Request{
		SourcePath:       "/a.txt",
		TargetProvider:   "nextcloud",
		ConflictStrategy: "DROP",
	})
	if !errors.Is(err, ErrInvalidConflictStrategy) {
		t.Fatalf("Resolve() err = %v, want ErrInvalidConflictStrategy", err)
	}
}

func TestRenameCandidateKeepsCounterOnLongNames(t *testing.T) {
	for _, provider := range []string{"google", "hidrive", "sharepoint"} {
		for _, original := range []string{
			"/" + strings.Repeat("a", 251) + ".txt",
			"/" + strings.Repeat("ä", 251) + ".txt",
			"/" + strings.Repeat("a", 255),
		} {
			original = Plan(original, "", provider)
			seen := map[string]bool{original: true}
			for counter := 1; counter <= maxRenameAttempts; counter++ {
				candidate := RenameCandidate(original, counter, false, provider)
				if seen[candidate] {
					t.Fatalf("%s: candidate %d repeats %q", provider, counter, candidate)
				}
				seen[candidate] = true
				if allowed := SanitizeSegment(path.Base(candidate), provider); allowed != path.Base(candidate) {
					t.Fatalf("%s: candidate %q is not a valid name", provider, candidate)
				}
				if path.Ext(candidate) != path.Ext(original) {
					t.Fatalf("%s: candidate %q lost the extension", provider, candidate)
				}
			}
		}
	}
}
