package sync

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"testing"
	"time"

	"backend/internal/db"
	"backend/internal/storage"
)

// memFS is one side of a sync. It refuses names containing a forbidden
// character, and its directory ETags change with anything below them, so passes
// also cover the reuse of unchanged subtrees.
type memFS struct {
	forbidden string
	dirs      map[string]bool
	files     map[string]string
	mtimes    map[string]time.Time
	clock     time.Time
}

func newMemFS(forbidden string) *memFS {
	return &memFS{
		forbidden: forbidden,
		dirs:      map[string]bool{"/": true},
		files:     map[string]string{},
		mtimes:    map[string]time.Time{},
		clock:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

func (m *memFS) mkdirAll(p string) error {
	if m.forbidden != "" && strings.ContainsAny(p, m.forbidden) {
		return fmt.Errorf("invalid name %q", p)
	}
	for ; p != "/"; p = path.Dir(p) {
		if _, isFile := m.files[p]; isFile {
			return fmt.Errorf("%q is a file", p)
		}
		m.dirs[p] = true
	}
	return nil
}

func (m *memFS) write(p, content string) error {
	if m.dirs[p] {
		return fmt.Errorf("%q is a directory", p)
	}
	if m.forbidden != "" && strings.ContainsAny(p, m.forbidden) {
		return fmt.Errorf("invalid name %q", p)
	}
	if err := m.mkdirAll(path.Dir(p)); err != nil {
		return err
	}
	m.clock = m.clock.Add(time.Minute)
	m.files[p], m.mtimes[p] = content, m.clock
	return nil
}

func (m *memFS) resource(p string) (storage.CloudResource, bool) {
	if content, ok := m.files[p]; ok {
		return storage.CloudResource{Path: p, Name: path.Base(p), Size: int64(len(content)), LastModified: m.mtimes[p],
			Hash: fmt.Sprintf("SHA256:%x", sha256.Sum256([]byte(content)))}, true
	}
	if !m.dirs[p] {
		return storage.CloudResource{}, false
	}
	var below []string
	for f, content := range m.files {
		if strings.HasPrefix(f, strings.TrimSuffix(p, "/")+"/") {
			below = append(below, f+"="+content)
		}
	}
	for d := range m.dirs {
		if strings.HasPrefix(d, strings.TrimSuffix(p, "/")+"/") {
			below = append(below, d)
		}
	}
	sort.Strings(below)
	return storage.CloudResource{Path: p, Name: path.Base(p), IsDir: true,
		ETag: fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(below, "\n"))))}, true
}

func (m *memFS) Close() error                          { return nil }
func (m *memFS) Connect(context.Context) (bool, error) { return true, nil }

func (m *memFS) InspectResource(_ context.Context, _, p string) (storage.CloudResource, error) {
	if res, ok := m.resource(p); ok {
		return res, nil
	}
	return storage.CloudResource{}, storage.ErrNotFound
}

func (m *memFS) GetDirectoryListing(_ context.Context, _, p string) ([]storage.CloudResource, error) {
	if !m.dirs[p] {
		return nil, storage.ErrNotFound
	}
	var out []storage.CloudResource
	add := func(child string) {
		if child != "/" && path.Dir(child) == p {
			res, _ := m.resource(child)
			out = append(out, res)
		}
	}
	for d := range m.dirs {
		add(d)
	}
	for f := range m.files {
		add(f)
	}
	return out, nil
}

func (m *memFS) DeleteFile(_ context.Context, _, p string) error {
	delete(m.files, p)
	delete(m.dirs, p)
	return nil
}

func (m *memFS) tree() string {
	var out []string
	for f, content := range m.files {
		out = append(out, f+"="+content)
	}
	for d := range m.dirs {
		if d != "/" {
			out = append(out, d+"/")
		}
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

// syncHarness runs complete passes. Its store keeps the baseline between them
// and executes tasks the way the worker does.
type syncHarness struct {
	stubSyncStore
	stubTaskStore
	t              *testing.T
	job            *db.SyncJob
	source, target *memFS
	state          map[string]db.SyncState
	tasks          []*db.Task
	final          Finalization
}

func newSyncHarness(t *testing.T, direction string) *syncHarness {
	return &syncHarness{
		t: t,
		job: &db.SyncJob{ID: "sync-1", SourceProvider: "nextcloud", TargetProvider: "onedrive", TargetDir: "/backup",
			Direction: direction, ConflictStrategy: "OVERWRITE", DeletePropagation: true},
		source: newMemFS(""),
		target: newMemFS(`\:*?"<>|`),
		state:  map[string]db.SyncState{},
	}
}

func (h *syncHarness) LockPass(context.Context, string) (func(), error) { return func() {}, nil }

func (h *syncHarness) GetSyncJob(string) (*db.SyncJob, error) { job := *h.job; return &job, nil }

func (h *syncHarness) ListSyncStateByJob(string) ([]db.SyncState, error) {
	var out []db.SyncState
	for _, s := range h.state {
		out = append(out, s)
	}
	return out, nil
}

func (h *syncHarness) execute(task *db.Task) error {
	var meta struct{ Action, Side string }
	if err := json.Unmarshal(task.Metadata, &meta); err != nil {
		return err
	}
	targetPath := task.ResolvedTargetPath
	if targetPath == "" {
		targetPath = path.Join(h.job.TargetDir, task.FilePath)
	}
	switch meta.Action {
	case "upload":
		return h.target.write(targetPath, h.source.files[task.FilePath])
	case "download":
		return h.source.write(task.FilePath, h.target.files[targetPath])
	case "mkdir":
		if meta.Side == "source" {
			return h.source.mkdirAll(task.FilePath)
		}
		return h.target.mkdirAll(targetPath)
	case "delete":
		if meta.Side == "source" {
			return h.source.DeleteFile(context.Background(), "files", task.FilePath)
		}
		return h.target.DeleteFile(context.Background(), "files", targetPath)
	}
	return errors.New("unexpected action " + meta.Action)
}

func (h *syncHarness) BulkCreateSyncTasks(_ context.Context, tasks []*db.Task) error {
	h.tasks = tasks
	for _, task := range tasks {
		if task.Status != "PENDING" {
			continue
		}
		task.Status = "COMPLETED"
		if err := h.execute(task); err != nil {
			task.Status, task.ErrorMessage = "FAILED", sql.NullString{String: err.Error(), Valid: true}
		}
	}
	return nil
}

func (h *syncHarness) UpdateSyncJobTotals(string, int, int, int64) (bool, error) { return true, nil }
func (h *syncHarness) TransitionSyncJobToRunning(string, int) (bool, error) {
	h.job.Status = "RUNNING"
	return true, nil
}
func (h *syncHarness) FailSyncJobPass(_ string, _ int, msg string) (bool, error) {
	h.t.Errorf("pass failed: %s", msg)
	return true, nil
}
func (h *syncHarness) GetSyncJobOwnerID(string) (string, error)                { return "", nil }
func (h *syncHarness) NotifyTaskAvailable(context.Context) error               { return nil }
func (h *syncHarness) DeleteNonRunningSyncTasks(context.Context, string) error { return nil }
func (h *syncHarness) CountOpenSyncTasks(context.Context, string, int) (int, error) {
	return 0, nil
}
func (h *syncHarness) CountUnverifiedSyncTasks(context.Context, string, int) (int, error) {
	return 0, nil
}
func (h *syncHarness) HasRunningSyncTasks(context.Context, string) (bool, error) { return false, nil }
func (h *syncHarness) ListSyncPassTaskOutcomes(context.Context, string, int) ([]db.SyncTaskOutcome, error) {
	var out []db.SyncTaskOutcome
	for _, task := range h.tasks {
		out = append(out, db.SyncTaskOutcome{FilePath: task.FilePath, Status: task.Status, Metadata: task.Metadata})
	}
	return out, nil
}

func (h *syncHarness) finalize(status string, upserts []*db.SyncState, deletes []db.SyncStateDelete) (bool, error) {
	h.final = Finalization{Status: status}
	for _, s := range upserts {
		h.state[s.Side+s.RelPath] = *s
	}
	for _, d := range deletes {
		delete(h.state, d.Side+d.RelPath)
	}
	return true, nil
}

func (h *syncHarness) FinalizeSyncJobPassWithStates(_ string, _ int, status string, _ *string, _, _, _, _, _ int, upserts []*db.SyncState, deletes []db.SyncStateDelete) (bool, error) {
	return h.finalize(status, upserts, deletes)
}

func (h *syncHarness) FinalizeEmptySyncJobPassWithStates(_ string, _ int, status string, _ *string, _, _, _, _, _ int, upserts []*db.SyncState, deletes []db.SyncStateDelete) (bool, error) {
	return h.finalize(status, upserts, deletes)
}

// pass runs one sync pass and returns a sorted "action path status" summary.
func (h *syncHarness) pass() string {
	h.t.Helper()
	h.tasks, h.final = nil, Finalization{}
	h.job.Status = "INDEXING"
	e := NewEngine(Config{Syncs: h, Tasks: h, PassLocker: h, ProviderFactory: func(context.Context, *db.SyncJob) (PassClient, PassClient, error) {
		return h.source, h.target, nil
	}})
	e.runSyncPass(context.Background(), h.job.ID, 0)
	if h.final.Status == "" {
		h.t.Fatal("pass was not finalized")
	}
	var out []string
	for _, task := range h.tasks {
		var meta struct{ Action, Side string }
		_ = json.Unmarshal(task.Metadata, &meta)
		out = append(out, strings.TrimSpace(meta.Action+" "+meta.Side)+" "+task.FilePath+" "+task.Status)
	}
	sort.Strings(out)
	return strings.Join(out, "; ")
}

func (h *syncHarness) put(fs *memFS, p, content string) {
	h.t.Helper()
	if err := fs.write(p, content); err != nil {
		h.t.Fatal(err)
	}
}

func (h *syncHarness) expect(what, got, want string) {
	h.t.Helper()
	if got != want {
		h.t.Errorf("%s:\n got %s\nwant %s", what, got, want)
	}
}

func TestSyncAppliesTargetNameRulesToFilesAndDirectories(t *testing.T) {
	for _, direction := range []string{"one_way", "two_way"} {
		t.Run(direction, func(t *testing.T) {
			t.Parallel()
			h := newSyncHarness(t, direction)
			if err := h.target.mkdirAll("/backup"); err != nil {
				t.Fatal(err)
			}
			h.put(h.source, "/a:b/c?d/x.txt", "x")
			h.put(h.source, "/a:b/y.txt", "y")
			h.put(h.source, "/f:1.txt", "f")
			sourceTree := h.source.tree()

			h.pass()
			h.expect("target", h.target.tree(), "/backup/ /backup/a_b/ /backup/a_b/c_d/ /backup/a_b/c_d/x.txt=x /backup/a_b/y.txt=y /backup/f_1.txt=f")
			for i := 0; i < 3; i++ {
				h.expect("tasks of an unchanged pass", h.pass(), "")
			}
			h.expect("source", h.source.tree(), sourceTree)

			h.put(h.source, "/a:b/c?d/x.txt", "x2")
			h.expect("tasks after a change", h.pass(), "upload /a:b/c?d/x.txt COMPLETED")
			h.expect("changed file", h.target.files["/backup/a_b/c_d/x.txt"], "x2")

			_ = h.source.DeleteFile(context.Background(), "files", "/a:b/c?d/x.txt")
			_ = h.source.DeleteFile(context.Background(), "files", "/a:b/c?d")
			h.expect("tasks after a deletion", h.pass(), "delete target /a:b/c?d/x.txt COMPLETED")
			h.expect("target after a deletion", h.target.tree(), "/backup/ /backup/a_b/ /backup/a_b/y.txt=y /backup/f_1.txt=f")
			h.expect("tasks after the deletion pass", h.pass(), "")
		})
	}
}

func (h *syncHarness) skipReasons() []string {
	var out []string
	for _, task := range h.tasks {
		if task.Status == "SKIPPED" {
			out = append(out, task.ErrorMessage.String)
		}
	}
	return out
}

func TestSyncDoesNotMergeNamesThatBecomeEqual(t *testing.T) {
	for _, direction := range []string{"one_way", "two_way"} {
		t.Run(direction, func(t *testing.T) {
			t.Parallel()
			h := newSyncHarness(t, direction)
			_ = h.target.mkdirAll("/backup")
			h.put(h.source, "/a:b.txt", "colon")
			h.put(h.source, "/a*b.txt", "star")
			h.put(h.source, "/d:1/x.txt", "changed directory")
			h.put(h.source, "/d_1/x.txt", "plain directory")
			sourceTree := h.source.tree()

			h.pass()
			// '*' sorts before ':', and the plain directory name wins.
			const want = "/backup/ /backup/a_b.txt=star /backup/d_1/ /backup/d_1/x.txt=plain directory"
			const skipped = "skip_name source /a:b.txt SKIPPED; skip_name source /d:1 SKIPPED"
			h.expect("target", h.target.tree(), want)
			for i := 0; i < 2; i++ {
				h.expect("tasks of an unchanged pass", h.pass(), skipped)
				if reasons := h.skipReasons(); len(reasons) != 2 || !strings.Contains(reasons[0]+reasons[1], `"a_b.txt"`) {
					t.Errorf("skip reasons = %q", reasons)
				}
			}
			h.expect("target after unchanged passes", h.target.tree(), want)
			h.expect("source", h.source.tree(), sourceTree)

			// An entry that already owns the name keeps it.
			h.put(h.source, "/a_b.txt", "plain")
			h.pass()
			h.expect("owner of the name", h.target.files["/backup/a_b.txt"], "star")
			h.expect("source keeps the plain file", h.source.files["/a_b.txt"], "plain")

			// Once the owner is gone, the unchanged name moves up.
			_ = h.source.DeleteFile(context.Background(), "files", "/a*b.txt")
			h.pass()
			h.pass()
			h.expect("next owner of the name", h.target.files["/backup/a_b.txt"], "plain")
			h.expect("colon file on source", h.source.files["/a:b.txt"], "colon")
		})
	}
}

func TestSyncIgnoresCaseWhenAChangedNameIsTaken(t *testing.T) {
	t.Parallel()
	h := newSyncHarness(t, "one_way")
	h.put(h.source, "/A_b.txt", "plain")
	h.put(h.source, "/a:B.txt", "changed")
	_ = h.target.mkdirAll("/backup")
	h.expect("tasks", h.pass(), "skip_name source /a:B.txt SKIPPED; upload /A_b.txt COMPLETED")
}

func TestTwoWaySyncAppliesSourceNameRules(t *testing.T) {
	t.Parallel()
	h := newSyncHarness(t, "two_way")
	h.job.SourceProvider, h.job.TargetProvider = "onedrive", "nextcloud"
	h.source, h.target = h.target, h.source
	h.put(h.target, "/backup/a:b/x?.txt", "x")

	h.pass()
	const targetTree = "/backup/ /backup/a:b/ /backup/a:b/x?.txt=x"
	h.expect("source", h.source.tree(), "/a_b/ /a_b/x_.txt=x")
	h.expect("target", h.target.tree(), targetTree)
	h.expect("tasks of an unchanged pass", h.pass(), "")

	// Changes and deletions on either side reach the original names.
	h.put(h.source, "/a_b/x_.txt", "x2")
	h.put(h.source, "/a_b/new.txt", "n")
	h.expect("tasks after a change", h.pass(), "upload /a_b/new.txt COMPLETED; upload /a_b/x_.txt COMPLETED")
	h.expect("target after a change", h.target.tree(), "/backup/ /backup/a:b/ /backup/a:b/new.txt=n /backup/a:b/x?.txt=x2")
	_ = h.source.DeleteFile(context.Background(), "files", "/a_b/x_.txt")
	h.expect("tasks after a deletion", h.pass(), "delete target /a_b/x_.txt COMPLETED")
	h.expect("target after a deletion", h.target.tree(), "/backup/ /backup/a:b/ /backup/a:b/new.txt=n")
	h.expect("tasks at the end", h.pass(), "")
}

func TestTwoWaySyncPropagatesTargetChangesOfChangedNames(t *testing.T) {
	t.Parallel()
	h := newSyncHarness(t, "two_way")
	h.put(h.source, "/a:b/x.txt", "x")
	h.put(h.source, "/a:b/y.txt", "y")
	_ = h.target.mkdirAll("/backup")
	h.pass()

	h.put(h.target, "/backup/a_b/x.txt", "from target")
	h.put(h.target, "/backup/a_b/new.txt", "new")
	_ = h.target.DeleteFile(context.Background(), "files", "/backup/a_b/y.txt")
	h.expect("tasks", h.pass(), "delete source /a:b/y.txt COMPLETED; download /a:b/new.txt COMPLETED; download /a:b/x.txt COMPLETED")
	h.expect("source", h.source.tree(), "/a:b/ /a:b/new.txt=new /a:b/x.txt=from target")
	h.expect("tasks at the end", h.pass(), "")
}

// Without delete propagation, the copy of a deleted original keeps its place.
func TestSyncKeepsCopyOfDeletedOriginal(t *testing.T) {
	t.Parallel()
	h := newSyncHarness(t, "one_way")
	h.job.DeletePropagation = false
	_ = h.target.mkdirAll("/backup")
	h.put(h.source, "/a:b.txt", "colon")
	h.pass()
	_ = h.source.DeleteFile(context.Background(), "files", "/a:b.txt")
	h.put(h.source, "/a*b.txt", "star")
	for i := 0; i < 2; i++ {
		h.expect("tasks", h.pass(), "skip_name source /a*b.txt SKIPPED")
		h.expect("target", h.target.tree(), "/backup/ /backup/a_b.txt=colon")
	}
}

// Baselines written before target paths were stored contain the original
// directory name for the target, while the target has the changed one.
func TestSyncAdoptsDirectoryCreatedBeforeNamesWereStored(t *testing.T) {
	t.Parallel()
	h := newSyncHarness(t, "one_way")
	h.put(h.source, "/a:b/x.txt", "x")
	_ = h.target.mkdirAll("/backup/a_b")
	for _, s := range []db.SyncState{
		{Side: "source", RelPath: "/", Size: -1}, {Side: "source", RelPath: "/a:b", Size: -1},
		{Side: "target", RelPath: "/", Size: -1}, {Side: "target", RelPath: "/a:b", Size: -1}, {Side: "target", RelPath: "/a_b", Size: -1},
	} {
		h.state[s.Side+s.RelPath] = s
	}
	h.expect("tasks", h.pass(), "upload /a:b/x.txt COMPLETED")
	h.expect("target", h.target.tree(), "/backup/ /backup/a_b/ /backup/a_b/x.txt=x")
	h.expect("tasks of an unchanged pass", h.pass(), "")
}

// A name that the target accepted before is not changed afterwards.
func TestSyncKeepsNamesThatExistOnBothSides(t *testing.T) {
	t.Parallel()
	h := newSyncHarness(t, "two_way")
	h.put(h.source, "/com1.txt", "x")
	h.put(h.target, "/backup/com1.txt", "x")
	h.put(h.source, "/b:c.txt", "y")
	h.expect("tasks", h.pass(), "upload /b:c.txt COMPLETED")
	h.expect("target", h.target.tree(), "/backup/ /backup/b_c.txt=y /backup/com1.txt=x")
}

func (h *syncHarness) seedState(states ...db.SyncState) {
	for _, s := range states {
		h.state[s.Side+s.RelPath] = s
	}
}

// The copy of a deleted original is deleted before an entry with the plain
// name may use that name.
func TestSyncDeletesCopyBeforeReusingItsName(t *testing.T) {
	for _, direction := range []string{"one_way", "two_way"} {
		t.Run(direction, func(t *testing.T) {
			t.Parallel()
			h := newSyncHarness(t, direction)
			_ = h.target.mkdirAll("/backup")
			h.put(h.source, "/a:b/old.txt", "old")
			h.put(h.source, "/f:1.txt", "old file")
			h.pass()
			h.put(h.source, "/a_b/new.txt", "new")
			h.put(h.source, "/f_1.txt", "new file")
			h.expect("tasks while the names are taken", h.pass(), "skip_name source /a_b SKIPPED; skip_name source /f_1.txt SKIPPED")

			for _, p := range []string{"/a:b/old.txt", "/a:b", "/f:1.txt"} {
				_ = h.source.DeleteFile(context.Background(), "files", p)
			}
			h.expect("tasks after the deletion", h.pass(),
				"delete target /a:b/old.txt COMPLETED; delete target /f:1.txt COMPLETED; skip_name source /a_b SKIPPED; skip_name source /f_1.txt SKIPPED")
			h.pass()
			h.expect("target", h.target.tree(), "/backup/ /backup/a_b/ /backup/a_b/new.txt=new /backup/f_1.txt=new file")
			h.expect("source", h.source.tree(), "/a_b/ /a_b/new.txt=new /f_1.txt=new file")
			h.expect("tasks at the end", h.pass(), "")
		})
	}
}

func TestTwoWaySyncDeletesSourceCopyBeforeReusingItsName(t *testing.T) {
	t.Parallel()
	h := newSyncHarness(t, "two_way")
	h.job.SourceProvider, h.job.TargetProvider = "onedrive", "nextcloud"
	h.source, h.target = h.target, h.source
	h.put(h.target, "/backup/f:1.txt", "old")
	h.pass()
	h.put(h.target, "/backup/f_1.txt", "new")
	h.expect("tasks while the name is taken", h.pass(), "skip_name target /f_1.txt SKIPPED")
	_ = h.target.DeleteFile(context.Background(), "files", "/backup/f:1.txt")
	h.expect("tasks after the deletion", h.pass(), "delete source /f_1.txt COMPLETED; skip_name target /f_1.txt SKIPPED")
	h.expect("tasks after the name is free", h.pass(), "download /f_1.txt COMPLETED")
	h.expect("source", h.source.tree(), "/f_1.txt=new")
}

// renameTree moves an entry with everything below it.
func (m *memFS) renameTree(from, to string) {
	moved := func(p string) (string, bool) {
		return to + strings.TrimPrefix(p, from), p == from || strings.HasPrefix(p, from+"/")
	}
	files, dirs := map[string]string{}, map[string]bool{}
	for p, content := range m.files {
		if target, ok := moved(p); ok {
			files[target], m.mtimes[target] = content, m.mtimes[p]
			delete(m.files, p)
		}
	}
	for p := range m.dirs {
		if target, ok := moved(p); ok {
			dirs[target] = true
			delete(m.dirs, p)
		}
	}
	for p, content := range files {
		m.files[p] = content
	}
	for p := range dirs {
		m.dirs[p] = true
	}
}

func TestSyncFollowsCaseOnlyRenameOfAChangedName(t *testing.T) {
	for _, direction := range []string{"one_way", "two_way"} {
		t.Run("target "+direction, func(t *testing.T) {
			t.Parallel()
			h := newSyncHarness(t, direction)
			_ = h.target.mkdirAll("/backup")
			h.put(h.source, "/a:b/x.txt", "x")
			h.put(h.source, "/f:a.txt", "f")
			sourceTree := h.source.tree()
			h.pass()
			h.target.renameTree("/backup/a_b", "/backup/A_b")
			h.target.renameTree("/backup/f_a.txt", "/backup/F_a.txt")
			h.expect("tasks after the rename", h.pass(), "")
			h.expect("tasks of an unchanged pass", h.pass(), "")
			h.expect("source", h.source.tree(), sourceTree)
			h.put(h.source, "/a:b/x.txt", "x2")
			h.pass()
			h.expect("target", h.target.tree(), "/backup/ /backup/A_b/ /backup/A_b/x.txt=x2 /backup/F_a.txt=f")
		})
	}
	t.Run("source", func(t *testing.T) {
		t.Parallel()
		h := newSyncHarness(t, "two_way")
		h.job.SourceProvider, h.job.TargetProvider = "onedrive", "nextcloud"
		h.source, h.target = h.target, h.source
		h.put(h.target, "/backup/a:b/x.txt", "x")
		targetTree := h.target.tree()
		h.pass()
		h.source.renameTree("/a_b", "/A_b")
		h.expect("tasks after the rename", h.pass(), "")
		h.expect("tasks of an unchanged pass", h.pass(), "")
		h.expect("target", h.target.tree(), targetTree)
	})
}

// Files that earlier passes saw only on the target belong to someone else.
func TestSyncDoesNotAdoptKnownTargetOnlyFiles(t *testing.T) {
	t.Parallel()
	h := newSyncHarness(t, "one_way")
	h.put(h.target, "/backup/a_b.txt", "own")
	h.put(h.target, "/backup/d_1/x.txt", "own")
	h.put(h.source, "/other.txt", "o")
	h.pass()
	h.put(h.source, "/a:b.txt", "colon")
	h.put(h.source, "/d:1/x.txt", "colon")
	targetTree := h.target.tree()
	for i := 0; i < 3; i++ {
		h.expect("tasks", h.pass(), "skip_name source /a:b.txt SKIPPED; skip_name source /d:1 SKIPPED")
	}
	_ = h.source.DeleteFile(context.Background(), "files", "/a:b.txt")
	h.expect("tasks after a deletion", h.pass(), "skip_name source /d:1 SKIPPED")
	h.expect("target", h.target.tree(), targetTree)
}

// Before names were stored, two-way syncs created the changed directory on the
// other side and then copied it back, empty.
func TestTwoWaySyncAdoptsDirectoryCopiedBackBeforeNamesWereStored(t *testing.T) {
	legacy := func(original string) (states []db.SyncState) {
		for _, side := range []string{"source", "target"} {
			for _, p := range []string{"/", original, "/a_b"} {
				states = append(states, db.SyncState{Side: side, RelPath: p, Size: -1})
			}
		}
		return states
	}
	t.Run("original on source", func(t *testing.T) {
		t.Parallel()
		h := newSyncHarness(t, "two_way")
		h.put(h.source, "/a:b/x.txt", "x")
		_ = h.source.mkdirAll("/a_b")
		_ = h.target.mkdirAll("/backup/a_b")
		h.seedState(legacy("/a:b")...)
		h.expect("tasks", h.pass(), "skip_name source /a_b SKIPPED; upload /a:b/x.txt COMPLETED")
		h.expect("target", h.target.tree(), "/backup/ /backup/a_b/ /backup/a_b/x.txt=x")
		h.expect("tasks of the next pass", h.pass(), "skip_name source /a_b SKIPPED")
		_ = h.source.DeleteFile(context.Background(), "files", "/a_b")
		h.expect("tasks without the leftover", h.pass(), "")
		h.expect("source", h.source.tree(), "/a:b/ /a:b/x.txt=x")
	})
	t.Run("original on target", func(t *testing.T) {
		t.Parallel()
		h := newSyncHarness(t, "two_way")
		h.job.SourceProvider, h.job.TargetProvider = "onedrive", "nextcloud"
		h.source, h.target = h.target, h.source
		h.put(h.target, "/backup/a:b/x.txt", "x")
		_ = h.target.mkdirAll("/backup/a_b")
		_ = h.source.mkdirAll("/a_b")
		h.seedState(legacy("/a:b")...)
		h.expect("tasks", h.pass(), "download /a_b/x.txt COMPLETED; skip_name target /a_b SKIPPED")
		h.expect("tasks of the next pass", h.pass(), "skip_name target /a_b SKIPPED")
		h.expect("target", h.target.tree(), "/backup/ /backup/a:b/ /backup/a:b/x.txt=x /backup/a_b/")
	})
	t.Run("synced empty directory keeps its name", func(t *testing.T) {
		t.Parallel()
		h := newSyncHarness(t, "two_way")
		_ = h.target.mkdirAll("/backup")
		_ = h.source.mkdirAll("/a_b")
		h.pass()
		h.put(h.source, "/a:b/x.txt", "x")
		h.expect("tasks", h.pass(), "skip_name source /a:b SKIPPED")
		h.expect("tasks of the next pass", h.pass(), "skip_name source /a:b SKIPPED")
	})
}
