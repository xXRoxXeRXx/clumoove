package transfer

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
)

type promotionProvider struct {
	fakeProvider
	files          map[string]string
	failRenameFrom string
	deleteFailures int
}

func (p *promotionProvider) FileExists(_ context.Context, _, filePath string) (bool, int64, error) {
	_, ok := p.files[filePath]
	return ok, 0, nil
}

func (p *promotionProvider) RenameFile(_ context.Context, _, oldPath, newPath string) error {
	if oldPath == p.failRenameFrom {
		return errors.New("rename failed")
	}
	contents, ok := p.files[oldPath]
	if !ok {
		return errors.New("source missing")
	}
	delete(p.files, oldPath)
	p.files[newPath] = contents
	return nil
}

func (p *promotionProvider) DeleteFile(_ context.Context, _, filePath string) error {
	if p.deleteFailures > 0 {
		p.deleteFailures--
		return errors.New("delete failed")
	}
	delete(p.files, filePath)
	return nil
}

func TestPromoteRestoresOriginalWhenPromotionFails(t *testing.T) {
	const (
		target = "/target.txt"
		temp   = "/target.txt.tmp"
		backup = "/target.txt.clumoove-backup-task"
	)
	p := &promotionProvider{
		files:          map[string]string{target: "original", temp: "replacement"},
		failRenameFrom: temp,
	}

	err := Promote(context.Background(), p, Promotion{ResourceType: "files", FinalPath: target, UploadPath: temp, BackupPath: backup, Replace: true})
	if err == nil {
		t.Fatal("Promote() succeeded despite a failed promotion")
	}
	if got := p.files[target]; got != "original" {
		t.Fatalf("target after rollback = %q, want original", got)
	}
	if _, ok := p.files[temp]; ok {
		t.Fatalf("temporary upload %q remained after failed promotion", temp)
	}
	if _, ok := p.files[backup]; ok {
		t.Fatalf("backup %q remained after successful rollback", backup)
	}
}

func TestPromoteRetainsBackupWhenCleanupFails(t *testing.T) {
	const (
		target = "/target.txt"
		temp   = "/target.txt.tmp"
		backup = "/target.txt.clumoove-backup-task"
	)
	p := &promotionProvider{
		files:          map[string]string{target: "original", temp: "replacement"},
		deleteFailures: 1,
	}

	if err := Promote(context.Background(), p, Promotion{ResourceType: "files", FinalPath: target, UploadPath: temp, BackupPath: backup, Replace: true}); err == nil {
		t.Fatal("Promote() succeeded despite a failed backup cleanup")
	}
	if got := p.files[target]; got != "replacement" {
		t.Fatalf("target = %q, want replacement", got)
	}
	if got := p.files[backup]; got != "original" {
		t.Fatalf("backup = %q, want original", got)
	}
}

func TestPromoteHappyPath(t *testing.T) {
	const (
		target = "/target.txt"
		temp   = "/target.txt.tmp"
		backup = "/target.txt.bak-task"
	)
	p := &promotionProvider{files: map[string]string{target: "original", temp: "replacement"}}

	if err := Promote(context.Background(), p, Promotion{ResourceType: "files", FinalPath: target, UploadPath: temp, BackupPath: backup, Replace: true}); err != nil {
		t.Fatalf("Promote() error = %v", err)
	}
	if got := p.files[target]; got != "replacement" {
		t.Fatalf("target = %q, want replacement", got)
	}
	if _, ok := p.files[backup]; ok {
		t.Fatalf("backup %q remained after successful promotion", backup)
	}
}

func TestPromoteWithoutExistingTarget(t *testing.T) {
	const (
		target = "/target.txt"
		temp   = "/target.txt.tmp"
		backup = "/target.txt.bak-task"
	)
	p := &promotionProvider{files: map[string]string{temp: "replacement"}}

	if err := Promote(context.Background(), p, Promotion{ResourceType: "files", FinalPath: target, UploadPath: temp, BackupPath: backup, Replace: true}); err != nil {
		t.Fatalf("Promote() error = %v", err)
	}
	if got := p.files[target]; got != "replacement" {
		t.Fatalf("target = %q, want replacement", got)
	}
	if _, ok := p.files[backup]; ok {
		t.Fatalf("unexpected backup %q", backup)
	}
}

func TestPromoteCleansStaleBackupFromPreviousAttempt(t *testing.T) {
	const (
		target = "/target.txt"
		temp   = "/target.txt.tmp"
		backup = "/target.txt.bak-task"
	)
	p := &promotionProvider{files: map[string]string{
		target: "previous replacement",
		temp:   "current replacement",
		backup: "original before previous attempt",
	}}

	if err := Promote(context.Background(), p, Promotion{ResourceType: "files", FinalPath: target, UploadPath: temp, BackupPath: backup, Replace: true}); err != nil {
		t.Fatalf("Promote() error = %v", err)
	}
	if got := p.files[target]; got != "current replacement" {
		t.Fatalf("target = %q, want current replacement", got)
	}
	if _, ok := p.files[backup]; ok {
		t.Fatalf("stale backup %q remained after retry", backup)
	}
}

func TestPromoteReportsAFailedRollback(t *testing.T) {
	p := &promotionProvider{files: map[string]string{"/a": "original", "/a.tmp": "new"}}
	refused := errors.New("rename refused")
	target := &hookedPromoter{p, func(_, to string) error {
		if to == "/a" {
			return refused
		}
		return nil
	}}

	err := Promote(context.Background(), target, testPromotion(true))

	var rollback *RollbackError
	if !errors.As(err, &rollback) || rollback.PreservedPath != "/a.bak" || !errors.Is(err, refused) {
		t.Fatalf("Promote() error = %v, want a RollbackError for /a.bak", err)
	}
	if !strings.Contains(err.Error(), `"/a.bak"`) {
		t.Errorf("error %q does not name the preserved file", err)
	}
	if p.files["/a.bak"] != "original" {
		t.Errorf("files = %v, want the original at /a.bak", p.files)
	}
}

func TestPromoteWithoutReplaceKeepsNoBackup(t *testing.T) {
	var renames []string
	p := &promotionProvider{files: map[string]string{"/a.tmp": "new"}}
	target := &hookedPromoter{p, func(from, to string) error {
		renames = append(renames, from+"->"+to)
		return nil
	}}
	if err := Promote(context.Background(), target, testPromotion(false)); err != nil {
		t.Fatal(err)
	}
	if p.files["/a"] != "new" || len(renames) != 1 {
		t.Errorf("files = %v, renames = %v", p.files, renames)
	}
}

func TestPromoteFinishesASwapWhenTheContextEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		files map[string]string
		want  map[string]string
	}{
		"the new file is put in place and the backup is left": {
			map[string]string{"/a": "old", "/a.tmp": "new"}, map[string]string{"/a": "new", "/a.bak": "old"},
		},
		"the original is put back": { // The staging file is missing, so the second rename fails.
			map[string]string{"/a": "old"}, map[string]string{"/a": "old"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			p := &promotionProvider{files: tc.files}
			target := &hookedPromoter{p, func(_, _ string) error { cancel(); return nil }}
			if err := Promote(ctx, target, testPromotion(true)); err == nil {
				t.Fatal("Promote() succeeded")
			}
			if !maps.Equal(p.files, tc.want) {
				t.Errorf("files = %v, want %v", p.files, tc.want)
			}
		})
	}
}

func TestPromoteLeavesTheTargetAloneWhenTheContextHasEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := &promotionProvider{files: map[string]string{"/a": "old", "/a.tmp": "new"}}
	if err := Promote(ctx, p, testPromotion(true)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Promote() error = %v, want context.Canceled", err)
	}
	if p.files["/a"] != "old" {
		t.Errorf("files = %v, want the original untouched", p.files)
	}
}

func testPromotion(replace bool) Promotion {
	return Promotion{ResourceType: "files", FinalPath: "/a", UploadPath: "/a.tmp", BackupPath: "/a.bak", Replace: replace}
}

// hookedPromoter calls onRename before every rename and fails it with its error.
// It passes on the end of the context like a real provider.
type hookedPromoter struct {
	*promotionProvider
	onRename func(from, to string) error
}

func (p *hookedPromoter) RenameFile(ctx context.Context, kind, from, to string) error {
	if err := p.onRename(from, to); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return p.promotionProvider.RenameFile(ctx, kind, from, to)
}
