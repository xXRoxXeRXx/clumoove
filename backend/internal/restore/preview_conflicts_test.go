package restore

import (
	"context"
	"database/sql"
	"encoding/json"
	"path"
	"reflect"
	"testing"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/storage"
)

// listingOnlyTarget fails the test when the preview checks single files.
type listingOnlyTarget struct {
	minimalWorkflowPreviewTarget
	t *testing.T
	// mayLookUp allows the lookups that find out whether the server ignores case. This
	// target does.
	mayLookUp bool
}

func (l *listingOnlyTarget) FileExists(_ context.Context, _, filePath string) (bool, int64, error) {
	if filePath != "/restore" && !l.mayLookUp {
		l.t.Errorf("preview checked %q with its own request", filePath)
	}
	return true, 0, nil
}

func previewFile(relativePath string) db.RestorePreviewItem {
	return db.RestorePreviewItem{RelativePath: relativePath, SizeBytes: 1, State: "AVAILABLE"}
}

func previewDir(relativePath string) db.RestorePreviewItem {
	return db.RestorePreviewItem{RelativePath: relativePath, IsDir: true, State: "AVAILABLE"}
}

func TestPreviewConflictsMatchTheRestoreRun(t *testing.T) {
	const encKey = "test-restore-encryption-key"
	unavailable := previewFile("A.txt")
	unavailable.State = "UNAVAILABLE"

	type counts struct{ files, dirs, existing, merge, typeConflicts, skips, renames int }
	tests := []struct {
		name     string
		provider string
		strategy string
		items    []db.RestorePreviewItem
		// Below /restore. A trailing slash marks a directory.
		target   []string
		want     counts
		examples []string // path and outcome
	}{
		{"case differs, overwrite", "dropbox", "OVERWRITE", []db.RestorePreviewItem{previewFile("Report.txt")}, []string{"report.txt"},
			counts{files: 1, existing: 1}, nil},
		{"case differs, skip", "dropbox", "SKIP", []db.RestorePreviewItem{previewFile("Report.txt")}, []string{"report.txt"},
			counts{files: 1, existing: 1, skips: 1}, []string{"restore/Report.txt SKIP"}},
		{"case differs, rename", "dropbox", "RENAME", []db.RestorePreviewItem{previewFile("Report.txt")}, []string{"report.txt"},
			counts{files: 1, existing: 1, renames: 1}, []string{"restore/Report.txt RENAME"}},
		{"forbidden character, overwrite", "onedrive", "OVERWRITE", []db.RestorePreviewItem{previewFile("a:b.txt")}, []string{"a_b.txt"},
			counts{files: 1, existing: 1}, nil},
		{"forbidden character, skip", "onedrive", "SKIP", []db.RestorePreviewItem{previewFile("a:b.txt")}, []string{"a_b.txt"},
			counts{files: 1, existing: 1, skips: 1}, []string{"restore/a_b.txt SKIP"}},
		{"forbidden character, rename", "onedrive", "RENAME", []db.RestorePreviewItem{previewFile("a:b.txt")}, []string{"a_b.txt"},
			counts{files: 1, existing: 1, renames: 1}, []string{"restore/a_b.txt RENAME"}},
		{"backslash is part of the name", "onedrive", "SKIP", []db.RestorePreviewItem{previewFile(`a\b.txt`)}, []string{"a_b.txt"},
			counts{files: 1, existing: 1, skips: 1}, []string{"restore/a_b.txt SKIP"}},
		{"directories merge", "onedrive", "SKIP", []db.RestorePreviewItem{previewDir("My:Docs"), previewFile("My:Docs/A.txt")}, []string{"my_docs/", "my_docs/a.txt"},
			counts{files: 1, dirs: 1, existing: 1, merge: 1, skips: 1}, []string{"restore/My_Docs/A.txt SKIP"}},
		{"file over directory", "dropbox", "OVERWRITE", []db.RestorePreviewItem{previewFile("Report")}, []string{"report/"},
			counts{files: 1, typeConflicts: 1}, []string{"restore/Report TYPE_OVERWRITE"}},
		{"file beside directory", "dropbox", "RENAME", []db.RestorePreviewItem{previewFile("Report")}, []string{"report/"},
			counts{files: 1, typeConflicts: 1, renames: 1}, []string{"restore/Report TYPE_RENAME"}},
		{"directory over file", "onedrive", "SKIP", []db.RestorePreviewItem{previewDir("a:b")}, []string{"A_B"},
			counts{dirs: 1, typeConflicts: 1, skips: 1}, []string{"restore/a_b TYPE_SKIP"}},
		{"exact name wins over another case", "google", "OVERWRITE", []db.RestorePreviewItem{previewFile("Report"), previewFile("Notes")}, []string{"Report", "report/", "NOTES/", "Notes"},
			counts{files: 2, existing: 2}, nil},

		// The run gives the second file another name, whatever the strategy is.
		{"same name twice, nothing there", "dropbox", "OVERWRITE", []db.RestorePreviewItem{previewFile("A.txt"), previewFile("a.txt")}, nil,
			counts{files: 2, renames: 1}, []string{"restore/a.txt RENAME"}},
		{"same name twice, skip", "dropbox", "SKIP", []db.RestorePreviewItem{previewFile("A.txt"), previewFile("a.txt")}, []string{"a.txt"},
			counts{files: 2, existing: 1, skips: 1, renames: 1}, []string{"restore/A.txt SKIP", "restore/a.txt RENAME"}},
		{"same name twice, rename", "dropbox", "RENAME", []db.RestorePreviewItem{previewFile("A.txt"), previewFile("a.txt")}, []string{"a.txt"},
			counts{files: 2, existing: 1, renames: 2}, []string{"restore/A.txt RENAME", "restore/a.txt RENAME"}},
		{"same name after cleaning", "onedrive", "OVERWRITE", []db.RestorePreviewItem{previewFile("a:b.txt"), previewFile("a?b.txt")}, []string{"a_b.txt"},
			counts{files: 2, existing: 1, renames: 1}, []string{"restore/a_b.txt RENAME"}},
		{"second name is taken as well", "dropbox", "SKIP", []db.RestorePreviewItem{previewFile("A.txt"), previewFile("a.txt")}, []string{"a.txt", "a (1).txt"},
			counts{files: 2, existing: 2, skips: 2}, []string{"restore/A.txt SKIP", "restore/a.txt SKIP"}},
		{"unavailable file takes no name", "dropbox", "SKIP", []db.RestorePreviewItem{unavailable, previewFile("a.txt")}, nil,
			counts{files: 2}, nil},
		{"files follow a renamed directory", "dropbox", "SKIP",
			[]db.RestorePreviewItem{previewDir("Docs"), previewDir("docs"), previewFile("Docs/x"), previewFile("docs/x")}, []string{"docs/", "docs/x"},
			counts{files: 2, dirs: 2, existing: 1, merge: 1, skips: 1, renames: 1}, []string{"restore/Docs/x SKIP", "restore/docs RENAME"}},
		{"files follow a directory renamed because of a file", "dropbox", "RENAME",
			[]db.RestorePreviewItem{previewDir("Docs"), previewFile("Docs/x")}, []string{"docs"},
			counts{files: 1, dirs: 1, typeConflicts: 1, renames: 1}, []string{"restore/Docs TYPE_RENAME"}},

		{"case-sensitive target, no conflict", "nextcloud", "SKIP", []db.RestorePreviewItem{previewFile("Report.txt"), previewFile("a:b.txt")}, []string{"report.txt", "a_b.txt"},
			counts{files: 2}, nil},
		{"case-sensitive target, two files", "nextcloud", "SKIP", []db.RestorePreviewItem{previewFile("A.txt"), previewFile("a.txt")}, []string{"a.txt"},
			counts{files: 2, existing: 1, skips: 1}, []string{"restore/a.txt SKIP"}},
		{"server ignores case, two files", "webdav", "OVERWRITE", []db.RestorePreviewItem{previewFile("A.txt"), previewFile("a.txt")}, []string{"a.txt"},
			counts{files: 2, renames: 1}, []string{"restore/a.txt RENAME"}},
		{"case-sensitive target, blocked directory", "nextcloud", "SKIP", []db.RestorePreviewItem{previewDir("d"), previewFile("d/x")}, []string{"d"},
			counts{files: 1, dirs: 1, typeConflicts: 1, skips: 2}, []string{"restore/d TYPE_SKIP"}},
		{"contents of a reserved directory", "sharepoint", "OVERWRITE", []db.RestorePreviewItem{previewDir("Docs"), previewDir("Docs/_vti_x"), previewFile("Docs/_vti_x/a"), previewFile("Docs/b")}, nil,
			counts{files: 2, dirs: 2, skips: 2}, []string{"restore/Docs/_vti_x SKIP"}},
		{"contents of a replaced directory", "nextcloud", "OVERWRITE", []db.RestorePreviewItem{previewDir("d"), previewFile("d/x")}, []string{"d"},
			counts{files: 1, dirs: 1, typeConflicts: 1}, []string{"restore/d TYPE_OVERWRITE"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			secret, err := crypto.EncryptWithDomain("preview-plaintext", encKey, crypto.ConnectionCredentialDomain(oauth.IsProvider(tt.provider)))
			if err != nil {
				t.Fatal(err)
			}
			listings := map[string][]storage.CloudResource{}
			for _, entry := range tt.target {
				full := path.Join("/restore", entry)
				listings[path.Dir(full)] = append(listings[path.Dir(full)], storage.CloudResource{
					Name: path.Base(full), Path: full, IsDir: entry[len(entry)-1] == '/',
				})
			}
			target := &listingOnlyTarget{t: t, mayLookUp: tt.provider == "webdav", minimalWorkflowPreviewTarget: minimalWorkflowPreviewTarget{minimalPreviewReader: minimalPreviewReader{dirs: listings}}}
			c := mustNewTestCoordinator(t, Config{
				EncryptionKey: encKey,
				PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (PreviewTargetClient, error) {
					return target, nil
				},
			})
			stats, err := c.previewTargetWithItems(context.Background(), &db.RestorePreview{
				TargetProvider: tt.provider, TargetRoot: "/restore", ConflictStrategy: tt.strategy,
				TargetPasswordEncrypted: sql.NullString{String: secret, Valid: true},
			}, tt.items)
			if err != nil {
				t.Fatal(err)
			}
			got := counts{stats.Files, stats.Directories, stats.ExistingFiles, stats.MergeableDirectories, stats.TypeConflicts, stats.ExpectedSkips, stats.ExpectedRenames}
			if got != tt.want {
				t.Errorf("counts = %+v, want %+v", got, tt.want)
			}
			var examples []struct{ Path, Outcome string }
			if err := json.Unmarshal(stats.ConflictExamples, &examples); err != nil {
				t.Fatal(err)
			}
			var gotExamples []string
			for _, example := range examples {
				gotExamples = append(gotExamples, example.Path+" "+example.Outcome)
			}
			if !reflect.DeepEqual(gotExamples, tt.examples) {
				t.Errorf("examples = %q, want %q", gotExamples, tt.examples)
			}
		})
	}
}

func TestPreviewCountsReservedTargetPathsAsSkipped(t *testing.T) {
	paths, err := planPaths(context.Background(), "sharepoint", "/", "OVERWRITE", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := paths.resolve(context.Background(), previewFile("Forms/template.dotx"))
	if err != nil || !outcome.skipped {
		t.Fatalf("resolve() = (%+v, %v), want a skipped file", outcome, err)
	}
}
