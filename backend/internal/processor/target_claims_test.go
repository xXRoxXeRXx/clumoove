package processor

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"backend/internal/db"
)

func renameHarness() *transferHarness {
	h := newTransferHarness([]byte("one"), "nextcloud", "nextcloud")
	h.mig.ConflictStrategy = "RENAME"
	h.tgt.files["/dest/file.txt"] = []byte("existing")
	return h
}

// otherWorker returns a processor of another worker process: it shares the
// database and the target, but no locks.
func (h *transferHarness) otherWorker() *Processor {
	proc, err := NewProcessor(Config{
		WorkerID:      "w-other",
		Tasks:         h.tasks,
		Migrations:    h.migrations,
		MaxThreads:    1,
		ProviderSlots: make(chan struct{}, 1),
	})
	if err != nil {
		panic(err)
	}
	return proc
}

func (h *transferHarness) runAs(proc *Processor, task *db.Task, payload string) error {
	return proc.executeMigrationTransfer(context.Background(), func() {}, h.mig, task, &transferTestSource{data: []byte(payload)}, h.tgt, nil)
}

func neighbourTask(h *transferHarness) *db.Task {
	return &db.Task{ID: "task-2", MigrationID: h.mig.ID, ResourceType: "files", FilePath: "/file (1).txt", FileSize: 3, ClaimEpoch: 1}
}

func requireFiles(t *testing.T, h *transferHarness, want map[string]string) {
	t.Helper()
	if len(h.tgt.files) != len(want) {
		t.Errorf("target has %d files, want %d: %q", len(h.tgt.files), len(want), h.tgt.files)
	}
	for name, content := range want {
		if got := string(h.tgt.files[name]); got != content {
			t.Errorf("%s = %q, want %q", name, got, content)
		}
	}
}

func TestMigrationRenameKeepsPathFromAnotherWorker(t *testing.T) {
	h := renameHarness()
	other := h.otherWorker()
	neighbour := neighbourTask(h)
	// The other worker runs its whole task while the first upload is under way.
	h.tgt.beforeUpload = func(string) error {
		h.tgt.beforeUpload = nil
		return h.runAs(other, neighbour, "two")
	}
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	requireFiles(t, h, map[string]string{"/dest/file.txt": "existing", "/dest/file (1).txt": "one", "/dest/file (1) (1).txt": "two"})
}

func TestMigrationRenameKeepsPathWhileWaitingForRetry(t *testing.T) {
	h := renameHarness()
	h.tgt.beforeUpload = func(string) error { return errors.New("upload failed") }
	if err := h.run(); err == nil {
		t.Fatal("first attempt succeeded, want an upload error")
	}
	h.tgt.beforeUpload = nil
	if err := h.runAs(h.proc, neighbourTask(h), "two"); err != nil {
		t.Fatal(err)
	}
	h.task.ClaimEpoch++
	if err := h.runAs(h.otherWorker(), h.task, "one"); err != nil {
		t.Fatal(err)
	}
	if want := "/dest/file (1).txt"; h.task.ResolvedTargetPath != want {
		t.Errorf("resolved target after the retry = %q, want %q", h.task.ResolvedTargetPath, want)
	}
	requireFiles(t, h, map[string]string{"/dest/file.txt": "existing", "/dest/file (1).txt": "one", "/dest/file (1) (1).txt": "two"})
}

// A task from before the upgrade has a stored path but no reservation.
func TestMigrationRetryLeavesStoredPathThatAnotherTaskOwns(t *testing.T) {
	h := renameHarness()
	if err := h.runAs(h.proc, neighbourTask(h), "two"); err != nil {
		t.Fatal(err)
	}
	h.task.ResolvedTargetPath = "/dest/file (1).txt"
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if h.task.ResolvedTargetPath != h.tasks.resolvedTargetPath {
		t.Errorf("stored path = %q, want the new path %q", h.tasks.resolvedTargetPath, h.task.ResolvedTargetPath)
	}
	requireFiles(t, h, map[string]string{"/dest/file.txt": "existing", "/dest/file (1).txt": "two", "/dest/file (1) (1).txt": "one"})
}

func TestMigrationSkipAndOverwriteDoNotReservePlannedPath(t *testing.T) {
	for strategy, want := range map[string]string{"SKIP": "one", "OVERWRITE": "two"} {
		t.Run(strategy, func(t *testing.T) {
			h := newTransferHarness([]byte("one"), "nextcloud", "nextcloud")
			h.mig.ConflictStrategy = strategy
			if err := h.run(); err != nil {
				t.Fatal(err)
			}
			second := neighbourTask(h)
			second.FilePath = h.task.FilePath
			if err := h.runAs(h.otherWorker(), second, "two"); err != nil {
				t.Fatal(err)
			}
			requireFiles(t, h, map[string]string{"/dest/file.txt": want})
			if len(h.tasks.reservations) != 0 {
				t.Errorf("reservations = %v, want none", h.tasks.reservations)
			}
		})
	}
}

func TestMigrationRenameAvoidsPathLockedByAnotherTask(t *testing.T) {
	h := renameHarness()
	unlock := h.proc.lockTargetFile("/dest/file (1).txt")
	defer unlock()

	if err := h.run(); err != nil {
		t.Fatalf("executeMigrationTransfer() error = %v", err)
	}
	if want := "/dest/file (2).txt"; h.task.ResolvedTargetPath != want {
		t.Fatalf("resolved target = %q, want %q", h.task.ResolvedTargetPath, want)
	}
	if got := h.proc.targetFileLocks.entryCount(); got != 1 {
		t.Fatalf("locks held after the task = %d, want only the one of the other task", got)
	}
}

func TestTargetClaimsRejectPathWrittenBeforeTheLock(t *testing.T) {
	h := renameHarness()
	claims := &targetClaims{proc: h.proc, target: h.tgt, lease: h.task.Lease(), provider: "nextcloud", resourceType: "files", planned: "/dest/other.txt"}
	if ok, err := claims.Move(context.Background(), "/dest/file.txt"); ok || err != nil {
		t.Fatalf("Move(existing) = (%v, %v), want (false, nil)", ok, err)
	}
	if got := h.proc.targetFileLocks.entryCount(); got != 0 {
		t.Fatalf("locks held = %d, want 0", got)
	}
}

func TestTargetLockKeyFoldsCaseOnlyWhereTheProviderDoes(t *testing.T) {
	if targetLockKey("/A.txt", "smb") != targetLockKey("/a.txt", "smb") {
		t.Error("smb paths that differ only in case have different keys")
	}
	if targetLockKey("/A.txt", "nextcloud") == targetLockKey("/a.txt", "nextcloud") {
		t.Error("nextcloud paths that differ in case share a key")
	}
}

func TestParallelMigrationRenamesKeepEveryFile(t *testing.T) {
	for round := 0; round < 50; round++ {
		h := renameHarness()
		workers := []*Processor{h.proc, h.otherWorker()}
		names := []string{"/file.txt", "/file (1).txt", "/file (2).txt", "/file (1) (1).txt"}
		errs := make([]error, len(names))
		var wg sync.WaitGroup
		for i, name := range names {
			payload := []byte(fmt.Sprintf("payload-%d", i))
			task := &db.Task{ID: fmt.Sprintf("task-%d", i), MigrationID: h.mig.ID, ResourceType: "files", FilePath: name, FileSize: int64(len(payload)), ClaimEpoch: 1}
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = workers[i%2].executeMigrationTransfer(context.Background(), func() {}, h.mig, task, &transferTestSource{data: payload}, h.tgt, nil)
			}()
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("task %d: %v", i, err)
			}
		}
		contents := map[string]bool{}
		for _, data := range h.tgt.files {
			contents[string(data)] = true
		}
		if len(contents) != len(names)+1 {
			t.Fatalf("round %d: target has %d distinct files, want %d: %v", round, len(contents), len(names)+1, h.tgt.files)
		}
	}
}
