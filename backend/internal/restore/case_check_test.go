package restore

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/dbtest"
	"backend/internal/storage"
	"backend/internal/targetpath"
)

// caseTarget is a server that either ignores case or not. Below a folder in
// otherCase, it does the opposite.
type caseTarget struct {
	minimalWorkflowRestoreTarget
	ignoresCase bool
	otherCase   string
	entries     map[string]bool // whether the path is a folder
	lookupErr   error           // for names that are not in entries
	uploadErr   error
	writes      []string
}

func newCaseTarget(ignoresCase bool, entries ...string) *caseTarget {
	target := &caseTarget{ignoresCase: ignoresCase, entries: map[string]bool{"/": true}}
	for _, entry := range entries {
		target.entries[path.Clean(entry)] = strings.HasSuffix(entry, "/")
	}
	return target
}

func (c *caseTarget) FileExists(_ context.Context, _, filePath string) (bool, int64, error) {
	if _, ok := c.entries[filePath]; ok {
		return true, 0, nil
	}
	ignoresCase := c.ignoresCase
	if c.otherCase != "" && strings.HasPrefix(filePath, c.otherCase+"/") {
		ignoresCase = !ignoresCase
	}
	if ignoresCase {
		for entry := range c.entries {
			if strings.EqualFold(entry, filePath) {
				return true, 0, nil
			}
		}
	}
	return false, 0, c.lookupErr
}

func (c *caseTarget) GetDirectoryListing(_ context.Context, _, dir string) ([]storage.CloudResource, error) {
	var listing []storage.CloudResource
	for entry, isDir := range c.entries {
		if entry != "/" && path.Dir(entry) == dir {
			listing = append(listing, storage.CloudResource{Path: entry, Name: path.Base(entry), IsDir: isDir})
		}
	}
	return listing, nil
}

func (c *caseTarget) StreamUpload(_ context.Context, _, filePath string, _ io.Reader, _ int64) error {
	c.writes = append(c.writes, filePath)
	if c.uploadErr == nil {
		c.entries[filePath] = false
	}
	return c.uploadErr
}

func (c *caseTarget) DeleteFile(_ context.Context, _, filePath string) error {
	delete(c.entries, filePath)
	return nil
}

func caseTestCoordinator(t *testing.T, store Store, previewTarget PreviewTargetClient, runTarget RestoreTarget) (*Coordinator, sql.NullString) {
	t.Helper()
	const key = "test-restore-encryption-key"
	secret, err := crypto.EncryptWithDomain("secret", key, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatal(err)
	}
	return mustNewTestCoordinator(t, Config{
		EncryptionKey: key, Store: store,
		PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (PreviewTargetClient, error) {
			return previewTarget, nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
			return runTarget, nil
		},
	}), sql.NullString{String: secret, Valid: true}
}

func TestPreviewFindsOutWhetherTheTargetIgnoresCase(t *testing.T) {
	twins := []db.RestorePreviewItem{previewDir("d"), previewFile("A.txt"), previewFile("a.txt"), previewFile("d/x")}
	twinsBelow := []db.RestorePreviewItem{previewDir("d"), previewFile("d/A.txt"), previewFile("d/a.txt")}
	lookupFails := newCaseTarget(false, "/r/", "/r/old.txt")
	lookupFails.lookupErr = errors.New("permission denied")
	mounted := newCaseTarget(false, "/r/", "/r/old.txt", "/r/d/", "/r/d/old.txt")
	mounted.otherCase = "/r/d"
	otherLetters := newCaseTarget(false, "/r/", "/r/old.txt", "/r/d/", "/r/d/План")
	otherLetters.otherCase = "/r/d"
	for _, tt := range []struct {
		name     string
		provider string
		root     string
		items    []db.RestorePreviewItem
		target   *caseTarget
		want     bool
	}{
		{"case matters", "sftp", "/r", twins, newCaseTarget(false, "/r/", "/r/old.txt"), true},
		{"case is ignored", "sftp", "/r", twins, newCaseTarget(true, "/r/", "/r/old.txt"), false},
		{"both names are there already", "webdav", "/r", twins, newCaseTarget(false, "/r/", "/r/A.txt", "/r/a.txt"), true},
		{"empty folder, case matters", "ftp", "/r", twins, newCaseTarget(false, "/r/"), true},
		{"empty folder, case is ignored", "ftp", "/r", twins, newCaseTarget(true, "/r/"), false},
		{"new folder, case matters", "local", "/new/r", twins, newCaseTarget(false, "/old.txt"), true},
		{"new folder, case is ignored", "local", "/new/r", twins, newCaseTarget(true, "/old.txt"), false},
		{"empty server", "sftp", "/", twins, newCaseTarget(false), false},
		{"lookup fails", "sftp", "/r", twins, lookupFails, false},
		{"mounted folder ignores case", "sftp", "/r", twins, mounted, false},
		{"mounted folder has only other letters", "sftp", "/r", twins, otherLetters, false},
		{"link to a folder", "sftp", "/r", twins, newCaseTarget(false, "/r/", "/r/old.txt", "/r/d"), false},
		{"other folder without letters", "sftp", "/r", twins, newCaseTarget(false, "/r/", "/r/old.txt", "/r/d/", "/r/d/1"), true},
		{"shared names in an empty folder", "sftp", "/r", twinsBelow, newCaseTarget(false, "/r/", "/r/old.txt", "/r/d/"), false},
		{"shared names in a new folder", "sftp", "/r", twinsBelow, newCaseTarget(false, "/r/", "/r/old.txt"), true},
		{"provider ignores case", "dropbox", "/r", twins, newCaseTarget(false, "/r/", "/r/old.txt"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, secret := caseTestCoordinator(t, nil, tt.target, nil)
			if tt.provider == "dropbox" {
				encrypted, err := crypto.EncryptWithDomain("secret", c.encryptionKey, crypto.ConnectionCredentialDomain(true))
				if err != nil {
					t.Fatal(err)
				}
				secret.String = encrypted
			}
			stats, err := c.previewTargetWithItems(context.Background(), &db.RestorePreview{
				TargetProvider: tt.provider, TargetRoot: tt.root, ConflictStrategy: "RENAME", TargetPasswordEncrypted: secret,
			}, tt.items)
			if err != nil {
				t.Fatal(err)
			}
			if stats.TargetCaseSensitive != tt.want {
				t.Errorf("TargetCaseSensitive = %v, want %v", stats.TargetCaseSensitive, tt.want)
			}
			if len(tt.target.writes) > 0 {
				t.Errorf("preview wrote %q", tt.target.writes)
			}
		})
	}
}

func TestRunConfirmsTheAnswerOfThePreview(t *testing.T) {
	uploadFails := newCaseTarget(false, "/r/")
	uploadFails.uploadErr = errors.New("quota exceeded")
	// The folder is a mounted file system: its own name does not say how it behaves.
	mounted := newCaseTarget(false, "/r/")
	mounted.otherCase = "/r"
	for _, tt := range []struct {
		name   string
		target *caseTarget
		want   bool
		writes int
	}{
		{"existing entry", newCaseTarget(false, "/r/", "/r/old.txt"), true, 0},
		{"existing entry, case is ignored", newCaseTarget(true, "/r/", "/r/old.txt"), false, 0},
		{"empty folder", newCaseTarget(false, "/r/"), true, 1},
		{"empty mounted folder", mounted, false, 1},
		{"file cannot be written", uploadFails, false, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := &caseRunStore{}
			c, secret := caseTestCoordinator(t, store, nil, tt.target)
			store.connection = &db.RestoreRunTargetConnection{TargetProvider: "sftp", TargetRoot: "/r", TargetPasswordEncrypted: secret.String}
			before := len(tt.target.entries)
			if got := c.confirmKeepsCase(context.Background(), &db.RestoreJob{}, &db.RestoreRun{ID: "run"}); got != tt.want {
				t.Errorf("confirmKeepsCase() = %v, want %v", got, tt.want)
			}
			if len(tt.target.writes) != tt.writes || len(tt.target.entries) != before {
				t.Errorf("wrote %q and left %v", tt.target.writes, tt.target.entries)
			}
		})
	}
}

// A shutdown during the check must leave the run to another worker.
func TestShutdownDuringTheCaseCheckDoesNotFailTheRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := &shutdownStore{shutdown: cancel, fakeRestoreStore: fakeRestoreStore{
		job: &db.RestoreJob{ID: "job", TargetProvider: "sftp", TargetRoot: "/r"},
		run: &db.RestoreRun{ID: "run", RestoreJobID: "job", TargetCaseSensitive: true},
	}}
	c, _ := caseTestCoordinator(t, store, nil, nil)
	if _, err := c.PollOnce(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("PollOnce() error = %v, want context.Canceled", err)
	}
	if slices.Contains(store.calls, "plan-run") || slices.Contains(store.calls, "fail-planning") {
		t.Errorf("calls = %q, want neither a plan nor a failure", store.calls)
	}
}

type shutdownStore struct {
	fakeRestoreStore
	shutdown context.CancelFunc
}

func (s *shutdownStore) GetRestoreRunTargetConnectionContext(ctx context.Context, _ string) (*db.RestoreRunTargetConnection, error) {
	s.shutdown()
	return nil, ctx.Err()
}

type caseRunStore struct {
	stubStore
	connection *db.RestoreRunTargetConnection
}

func (s *caseRunStore) GetRestoreRunTargetConnectionContext(context.Context, string) (*db.RestoreRunTargetConnection, error) {
	return s.connection, nil
}

// The answer has to get from the preview to the workers.
func TestPreviewAndRunUseTheSameCaseRule(t *testing.T) {
	kept := []string{"/r/A.txt", "/r/Docs", "/r/Docs/x", "/r/a.txt", "/r/docs", "/r/docs/x"}
	renamed := []string{"/r/A.txt", "/r/Docs", "/r/Docs/x", "/r/a (1).txt", "/r/docs (1)", "/r/docs (1)/x"}
	mounted := newCaseTarget(false, "/r/")
	mounted.otherCase = "/r"
	for _, tt := range []struct {
		name            string
		target          *caseTarget
		previewedRename int
		want            []string
	}{
		{"case matters", newCaseTarget(false, "/r/"), 0, kept},
		{"case is ignored", newCaseTarget(true, "/r/"), 2, renamed},
		{"run finds out that the preview was wrong", mounted, 0, renamed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			database, err := db.InitDB(dbtest.New(t), db.DefaultMaxConns)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = database.Close() })
			ctx := context.Background()
			store := db.NewRestoreStore(database)
			c, secret := caseTestCoordinator(t, store, tt.target, tt.target)
			userID, jobID, snapshotID := newRestorableSnapshot(t, database, secret.String, map[string]string{
				"Docs/": "AVAILABLE", "docs/": "AVAILABLE", "Docs/x": "AVAILABLE", "docs/x": "AVAILABLE", "A.txt": "AVAILABLE", "a.txt": "AVAILABLE",
			})
			var previewID string
			if err := database.QueryRow(`INSERT INTO restore_previews (user_id, backup_job_id, backup_snapshot_id, selected_paths, target_provider, target_password_encrypted, target_root, conflict_strategy, config_fingerprint)
				VALUES ($1, $2, $3, '[""]', 'sftp', $4, '/r', 'OVERWRITE', decode(repeat('00', 32), 'hex')) RETURNING id`, userID, jobID, snapshotID, secret.String).Scan(&previewID); err != nil {
				t.Fatal(err)
			}
			if worked, err := c.PollOnce(ctx); err != nil || !worked {
				t.Fatalf("preview: PollOnce() = (%v, %v)", worked, err)
			}
			preview, err := db.NewRestoreAPIStore(database).GetRestorePreviewForOwnerContext(ctx, previewID, userID)
			if err != nil || preview.Status != "READY" || preview.ExpectedRenames != tt.previewedRename {
				t.Fatalf("preview = (%+v, %v), want READY with %d renames", preview, err, tt.previewedRename)
			}
			_, run, err := db.NewRestoreAPIStore(database).ConsumeRestorePreviewContext(ctx, previewID, userID, nil)
			if err != nil {
				t.Fatal(err)
			}
			if worked, err := c.PollOnce(ctx); err != nil || !worked {
				t.Fatalf("planning: PollOnce() = (%v, %v)", worked, err)
			}

			connection, err := store.GetRestoreRunTargetConnectionContext(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for {
				item, err := store.ClaimNextRestoreItemForWorkerContext(ctx, "worker")
				if err != nil {
					t.Fatal(err)
				}
				if item == nil {
					break
				}
				req := restorePathRequest("sftp", "/r", "OVERWRITE", item.TargetPath, item.IsDir)
				req.Reservations = itemReservations{coordinator: c, item: item, provider: "sftp", caseSensitive: connection.TargetCaseSensitive}
				res, err := targetpath.Resolve(ctx, req)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, res.TargetPath)
				if _, err := database.Exec(`UPDATE restore_items SET status = 'COMPLETED' WHERE id = $1`, item.ID); err != nil {
					t.Fatal(err)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("run restores to %q, want %q", got, tt.want)
			}
		})
	}
}

// The expected answer comes from the file system on which the test runs.
func TestCaseCheckOnRealLocalStorage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the local provider does not write on Windows")
	}
	root := t.TempDir()
	t.Setenv("LOCAL_STORAGE_ROOT", root)
	target, err := storage.NewLocalProvider("user")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })
	ctx := context.Background()

	if err := os.WriteFile(filepath.Join(root, "probe"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want := caseKept
	if _, err := os.Stat(filepath.Join(root, "PROBE")); err == nil {
		want = caseIgnored
	}
	if got, err := checkCaseByWriting(ctx, target, "files", "/"); err != nil || got != want {
		t.Errorf("checkCaseByWriting() = (%v, %v), want %v", got, err, want)
	}
	if names, err := listNames(ctx, target, "files", "/"); err != nil || len(names) > 0 {
		t.Errorf("left %q (%v)", names, err)
	}
	if err := target.StreamUpload(ctx, "files", "/Report.txt", strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	if got := checkCaseByLookup(ctx, target, "/", []string{"Report.txt"}); got != want {
		t.Errorf("checkCaseByLookup() = %v, want %v", got, want)
	}
}
