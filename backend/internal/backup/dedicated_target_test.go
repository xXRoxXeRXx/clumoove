package backup

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"backend/internal/storage"
)

const ownRepository, foreignRepository = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"

func TestDedicatedTargetInListingsWithRelativePaths(t *testing.T) {
	for name, test := range map[string]struct {
		files    []string
		accepted bool
	}{
		"empty":              {nil, true},
		"own repository":     {[]string{"/.clumoove-backup/" + ownRepository + "/format"}, true},
		"foreign repository": {[]string{"/.clumoove-backup/" + foreignRepository + "/format"}, false},
		"two repositories":   {[]string{"/.clumoove-backup/" + ownRepository + "/format", "/.clumoove-backup/" + foreignRepository + "/format"}, false},
		"other directory":    {[]string{"/photos/a.jpg"}, false},
		"further directory":  {[]string{"/.clumoove-backup/" + ownRepository + "/format", "/photos/a.jpg"}, false},
	} {
		files := map[string][]byte{}
		for _, file := range test.files {
			files["/backup"+file] = nil
		}
		err := ensureDedicatedTarget(context.Background(), relativeTarget{&minimalBackupTarget{files: files}}, "/backup", ownRepository)
		if (err == nil) != test.accepted {
			t.Errorf("%s: ensureDedicatedTarget() = %v, want accepted = %v", name, err, test.accepted)
		}
	}
}

func TestDedicatedTargetOnLocalStorage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local storage is not supported on Windows")
	}
	root := t.TempDir()
	t.Setenv("LOCAL_STORAGE_ROOT", root)
	target, err := storage.NewLocalProvider("user")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if err := os.MkdirAll(filepath.Join(root, "users", "user", "backup", ".clumoove-backup", ownRepository), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureDedicatedTarget(context.Background(), target, "/backup", ownRepository); err != nil {
		t.Errorf("own repository: %v", err)
	}
	if err := ensureDedicatedTarget(context.Background(), target, "/backup", foreignRepository); err == nil {
		t.Error("the repository of another job was accepted")
	}
}
