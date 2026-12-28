package processor

import (
	"context"
	"testing"

	"backend/internal/db"
	"backend/internal/targetpath"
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

func TestSyncWritesToTheSourceUnderTheExactName(t *testing.T) {
	job := &db.SyncJob{SourceProvider: "seafile", TargetProvider: "nextcloud", TargetDir: "/backup"}
	task := &db.Task{ResourceType: "files", FilePath: "/📷 Fotos/a.jpg", ResolvedTargetPath: "/backup/📷 Fotos/a.jpg"}
	for _, isDir := range []bool{false, true} {
		req := syncTargetRequest(task, job, true)
		req.IsDir = isDir
		req.ConflictStrategy = "OVERWRITE"
		res, err := targetpath.Resolve(context.Background(), req)
		if err != nil {
			t.Fatalf("Resolve(isDir=%v) error = %v", isDir, err)
		}
		if res.TargetPath != task.FilePath {
			t.Errorf("Resolve(isDir=%v) = %q, want %q", isDir, res.TargetPath, task.FilePath)
		}
	}
	if got := syncTargetRequest(task, job, false).PersistedPath; got != task.ResolvedTargetPath {
		t.Errorf("target side path = %q, want %q", got, task.ResolvedTargetPath)
	}
}
