package processor

import (
	"context"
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
	claims := &targetClaims{proc: h.proc, target: h.tgt, provider: "nextcloud", resourceType: "files", planned: "/dest/other.txt"}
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
		names := []string{"/file.txt", "/file (1).txt", "/file (2).txt", "/file (1) (1).txt"}
		errs := make([]error, len(names))
		var wg sync.WaitGroup
		for i, name := range names {
			payload := []byte(fmt.Sprintf("payload-%d", i))
			task := &db.Task{ID: fmt.Sprintf("task-%d", i), MigrationID: h.mig.ID, ResourceType: "files", FilePath: name, FileSize: int64(len(payload)), ClaimEpoch: 1}
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = h.proc.executeMigrationTransfer(context.Background(), func() {}, h.mig, task, &transferTestSource{data: payload}, h.tgt, nil)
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
