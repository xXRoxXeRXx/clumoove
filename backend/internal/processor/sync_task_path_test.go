package processor

import (
	"testing"

	"backend/internal/db"
)

func TestSyncTargetPathUsesThePathChosenByTheEngine(t *testing.T) {
	task := &db.Task{FilePath: "/a:b/x.txt", ResolvedTargetPath: "/backup/a_b/x.txt"}
	if got := syncTargetPath(task, "/backup"); got != "/backup/a_b/x.txt" {
		t.Errorf("syncTargetPath() = %q, want the resolved path", got)
	}
	task.ResolvedTargetPath = ""
	if got := syncTargetPath(task, "/backup"); got != "/backup/a:b/x.txt" {
		t.Errorf("syncTargetPath() = %q, want the joined path", got)
	}
}
