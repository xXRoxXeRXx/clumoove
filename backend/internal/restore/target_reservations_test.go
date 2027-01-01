package restore

import (
	"context"
	"errors"
	"path"
	"slices"
	"strings"
	"testing"

	"backend/internal/claim"
	"backend/internal/db"
	"backend/internal/storage"
	"backend/internal/targetpath"
)

// pathKeyStore keeps reservations like the database does: by run-wide key, one
// for each item.
type pathKeyStore struct {
	stubStore
	owners map[string]string
	dirs   map[string]string
}

func (s *pathKeyStore) ReserveRestoreTargetPathContext(_ context.Context, lease db.Lease, _, _, pathKey string) (bool, error) {
	itemID := lease.ID
	if owner, taken := s.owners[pathKey]; taken && owner != itemID {
		return false, nil
	}
	for key, owner := range s.owners {
		if owner == itemID {
			delete(s.owners, key)
		}
	}
	s.owners[pathKey] = itemID
	return true, nil
}

func (s *pathKeyStore) SetRestoreItemTargetPathContext(context.Context, db.Lease, string, string) error {
	return nil
}

func (s *pathKeyStore) SetRestoreDirectoryTargetPathContext(_ context.Context, _ db.Lease, _, snapshotPath, targetPath string) error {
	s.dirs[snapshotPath] = targetPath
	return nil
}

func TestNamesThatDifferOnlyInCaseFollowTheTarget(t *testing.T) {
	items := []db.RestorePreviewItem{
		previewDir("Docs"), previewDir("docs"),
		previewFile("A.txt"), previewFile("a.txt"), previewFile("Docs/x"), previewFile("docs/x"),
	}
	unchanged := []string{"/r/Docs", "/r/docs", "/r/A.txt", "/r/a.txt", "/r/Docs/x", "/r/docs/x"}
	renamed := []string{"/r/Docs", "/r/docs (1)", "/r/A.txt", "/r/a (1).txt", "/r/Docs/x", "/r/docs (1)/x"}
	for provider, want := range map[string][]string{
		"nextcloud": unchanged, "seafile": unchanged, "dropbox": renamed, "onedrive": renamed,
		// Only the server knows whether these ignore case, and nobody has asked it.
		"webdav": renamed, "sftp": renamed, "ftp": renamed, "local": renamed,
	} {
		for _, strategy := range []string{"SKIP", "OVERWRITE", "RENAME"} {
			t.Run(provider+" "+strategy, func(t *testing.T) {
				ctx := context.Background()
				store := &pathKeyStore{owners: map[string]string{}, dirs: map[string]string{}}
				c := mustNewTestCoordinator(t, Config{Store: store})
				preview, err := planPaths(ctx, provider, "/r", strategy, false, items)
				if err != nil {
					t.Fatal(err)
				}
				preview.useTarget(map[string]storage.CloudResource{})

				var run, previewed []string
				for _, planned := range items {
					item := &db.RestoreItem{
						ID: planned.RelativePath, RestoreRunID: "run", ClaimEpoch: 1, IsDir: planned.IsDir,
						SnapshotRelativePath: planned.RelativePath, TargetPath: path.Join("/r", planned.RelativePath),
					}
					if dir, ok := store.dirs[path.Dir(planned.RelativePath)]; ok {
						item.TargetPath = path.Join(dir, path.Base(planned.RelativePath))
					}
					req := restorePathRequest(provider, "/r", strategy, item.TargetPath, item.IsDir)
					req.Reservations = itemReservations{coordinator: c, item: item, provider: provider}
					res, err := targetpath.Resolve(ctx, req)
					if err != nil {
						t.Fatal(err)
					}
					if res.TargetPath != item.TargetPath {
						t.Errorf("resolved %q, but the item stores %q", res.TargetPath, item.TargetPath)
					}
					run = append(run, res.TargetPath)

					outcome, err := preview.resolve(ctx, planned)
					if err != nil {
						t.Fatal(err)
					}
					if outcome.renamed {
						previewed = append(previewed, planned.RelativePath)
					}
				}
				if !slices.Equal(run, want) {
					t.Errorf("run restores to %q, want %q", run, want)
				}
				wantPreviewed := ""
				if want[1] != unchanged[1] {
					wantPreviewed = "docs|a.txt"
				}
				if got := strings.Join(previewed, "|"); got != wantPreviewed {
					t.Errorf("preview renames %q, want %q", got, wantPreviewed)
				}
			})
		}
	}
}

type lostClaimStore struct{ stubStore }

func (lostClaimStore) ReserveRestoreTargetPathContext(context.Context, db.Lease, string, string, string) (bool, error) {
	return false, db.ErrRestoreItemClaimLost
}

func TestReservationWithoutTheClaimEndsTheWork(t *testing.T) {
	item := &db.RestoreItem{ID: "item", RestoreRunID: "run", ClaimEpoch: 1, TargetPath: "/a"}
	reservations := itemReservations{coordinator: mustNewTestCoordinator(t, Config{Store: lostClaimStore{}}), item: item, provider: "nextcloud"}
	if ok, err := reservations.Reserve(context.Background(), "/a"); ok || !errors.Is(err, claim.ErrLost) {
		t.Fatalf("Reserve() = (%v, %v), want claim.ErrLost", ok, err)
	}
}
