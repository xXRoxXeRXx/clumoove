package restore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/storage"
	"backend/internal/throttle"
	"backend/internal/transfer"
)

const (
	claimTestTarget  = "/restored/file.txt"
	claimTestStaging = claimTestTarget + ".clumoove-restore-ritem-1-1"
	claimTestBackup  = claimTestTarget + ".clumoove-restore-backup-ritem-1"
)

// claimTestProvider is an atomic-rename target whose upload can be held open.
type claimTestProvider struct {
	*mockRestoreTarget
	// beforeRead runs once the upload has created the staging file.
	beforeRead func(ctx context.Context) error
	reader     io.Reader
	chunked    bool
	metadata   bool
}

func (p *claimTestProvider) StreamUpload(ctx context.Context, kind, path string, reader io.Reader, size int64) error {
	p.files[path] = []byte("partial")
	p.reader = reader
	if p.beforeRead != nil {
		if err := p.beforeRead(ctx); err != nil {
			return err
		}
	}
	return p.mockRestoreTarget.StreamUpload(ctx, kind, path, reader, size)
}

func (p *claimTestProvider) StreamUploadChunked(ctx context.Context, kind, path string, reader io.Reader, size int64, _ chan<- int64) error {
	p.chunked = true
	return p.StreamUpload(ctx, kind, path, reader, size)
}

func (p *claimTestProvider) ApplyMetadata(context.Context, string, string, storage.FileMetadata) error {
	p.metadata = true
	return nil
}

func waitUntilStopped(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
		return errors.New("upload was not stopped")
	}
}

// newClaimTest restores a file over an existing one with a fast heartbeat.
func newClaimTest(t *testing.T) (*Coordinator, *inMemoryBoxRestoreStore, *claimTestProvider) {
	t.Helper()
	repoSrv := newBoxRestoreFakeServer("box-repo-token")
	t.Cleanup(repoSrv.close)
	target := &claimTestProvider{mockRestoreTarget: newMockRestoreTarget()}
	target.files[claimTestTarget] = []byte("original")
	coord, store := newBoxRestoreTestSetupWithTargetFactory(t, repoSrv, nil, []byte("restored"), claimTestTarget, "OVERWRITE", func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
		return target, nil
	})
	store.item.SourceMTime = sql.NullTime{Time: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Valid: true}
	coord.itemClaimRenewal = 5 * time.Millisecond
	return coord, store, target
}

func pollClaimTest(t *testing.T, coord *Coordinator) {
	t.Helper()
	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
}

func requireUntouchedTarget(t *testing.T, target *claimTestProvider) {
	t.Helper()
	if got := string(target.files[claimTestTarget]); got != "original" {
		t.Errorf("target file = %q, want the original", got)
	}
	if target.metadata {
		t.Error("metadata was applied to the target")
	}
}

func TestRestoreItemStopsWithoutTouchingTheTargetWhenItsClaimIsGone(t *testing.T) {
	for name, heartbeat := range map[string]func() (db.RestoreClaimState, error){
		"claim lost":        func() (db.RestoreClaimState, error) { return db.RestoreClaimLost, nil },
		"renewals all fail": func() (db.RestoreClaimState, error) { return db.RestoreClaimLost, errors.New("database down") },
	} {
		t.Run(name, func(t *testing.T) {
			coord, store, target := newClaimTest(t)
			coord.itemLease = 50 * time.Millisecond
			store.heartbeat = heartbeat
			target.beforeRead = waitUntilStopped

			pollClaimTest(t, coord)

			requireUntouchedTarget(t, target)
			if _, ok := target.files[claimTestStaging]; !ok {
				t.Error("the staging file was removed although another worker may use it")
			}
			if store.completed || store.cancelled || store.retriedCode != "" || store.failedCode != "" {
				t.Errorf("a worker without a claim wrote an outcome: %+v", store)
			}
		})
	}
}

func TestRestoreItemSurvivesASingleFailedRenewal(t *testing.T) {
	coord, store, target := newClaimTest(t)
	var renewals atomic.Int64
	store.heartbeat = func() (db.RestoreClaimState, error) {
		if renewals.Add(1) == 1 {
			return db.RestoreClaimLost, errors.New("database hiccup")
		}
		return db.RestoreClaimHeld, nil
	}
	target.beforeRead = func(ctx context.Context) error {
		for renewals.Load() < 3 {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			time.Sleep(time.Millisecond)
		}
		return nil
	}

	pollClaimTest(t, coord)

	if !store.completed || string(target.files[claimTestTarget]) != "restored" || !target.metadata {
		t.Fatalf("completed=%v content=%q metadata=%v, want a finished restore", store.completed, target.files[claimTestTarget], target.metadata)
	}
}

func TestRestoreItemStopsWhenTheRunIsCancelled(t *testing.T) {
	for name, tc := range map[string]struct {
		beforeRead func(context.Context) error
		size       int64
	}{
		"during the upload":               {waitUntilStopped, 0},
		"during a chunked upload":         {waitUntilStopped, storage.DefaultChunkedUploadThreshold + 1},
		"before the file is put in place": {nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			coord, store, target := newClaimTest(t)
			if tc.beforeRead == nil {
				// Only the check before the promotion can notice the cancellation.
				coord.itemClaimRenewal = time.Hour
			}
			if tc.size > 0 {
				store.item.SizeBytes = tc.size
			}
			store.heartbeat = func() (db.RestoreClaimState, error) { return db.RestoreClaimCancelling, nil }
			target.beforeRead = tc.beforeRead

			pollClaimTest(t, coord)

			requireUntouchedTarget(t, target)
			if _, ok := target.files[claimTestStaging]; ok {
				t.Error("the staging file was left behind")
			}
			if !store.cancelled || store.completed || store.retriedCode != "" || store.failedCode != "" {
				t.Errorf("cancelled=%v completed=%v retried=%q failed=%q, want only cancelled", store.cancelled, store.completed, store.retriedCode, store.failedCode)
			}
		})
	}
}

func TestRestoreItemWithoutAClaimAppliesNoMetadata(t *testing.T) {
	coord, store, target := newClaimTest(t)
	store.claimTakenOver = true

	pollClaimTest(t, coord)

	if target.metadata {
		t.Error("metadata was applied although the item could not be completed")
	}
	if store.retriedCode != "" || store.failedCode != "" {
		t.Errorf("a worker without a claim wrote an outcome: retried=%q failed=%q", store.retriedCode, store.failedCode)
	}
}

func TestNextClaimRecoversAnInterruptedPromotion(t *testing.T) {
	for name, tc := range map[string]struct {
		uploadErr error
		want      string
	}{
		"restore succeeds":                       {nil, "restored"},
		"restore fails and the original is kept": {errors.New("upload failed"), "original"},
	} {
		t.Run(name, func(t *testing.T) {
			coord, store, target := newClaimTest(t)
			store.item.ClaimEpoch = 2
			delete(target.files, claimTestTarget)
			target.files[claimTestBackup] = []byte("original")
			target.files[claimTestStaging] = []byte("left by the first claim")
			target.beforeRead = func(context.Context) error {
				if _, ok := target.files[claimTestStaging]; ok {
					t.Error("the old staging file was still there during the upload")
				}
				return tc.uploadErr
			}

			pollClaimTest(t, coord)

			if len(target.files) != 1 || string(target.files[claimTestTarget]) != tc.want {
				t.Errorf("target files = %q, want only %s with %q", target.files, claimTestTarget, tc.want)
			}
			if store.completed != (tc.uploadErr == nil) {
				t.Errorf("completed = %v", store.completed)
			}
		})
	}
}

func TestRestoreItemUploadsLargeFilesInThrottledChunks(t *testing.T) {
	for name, tc := range map[string]struct {
		size    int64
		chunked bool
	}{
		"at the threshold":    {storage.DefaultChunkedUploadThreshold, false},
		"above the threshold": {storage.DefaultChunkedUploadThreshold + 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			coord, store, target := newClaimTest(t)
			store.item.SizeBytes = tc.size
			target.beforeRead = func(context.Context) error { return errors.New("stop before any data") }

			_ = coord.restoreItem(context.Background(), store.item)

			if target.chunked != tc.chunked {
				t.Errorf("chunked = %v, want %v", target.chunked, tc.chunked)
			}
			if _, ok := target.reader.(*throttle.ThrottledReader); !ok {
				t.Errorf("upload reader = %T, want the bandwidth-limited reader", target.reader)
			}
		})
	}
}

func TestReconstructFileReportsAFailedPackReadAsTransient(t *testing.T) {
	recipes := []BlockRecipe{{PackPath: "a", PayloadLength: 1, PlaintextSize: 1}}
	for name, tc := range map[string]struct {
		pack    io.Reader
		corrupt bool
	}{
		"timeout":      {iotest.ErrReader(context.DeadlineExceeded), false},
		"short pack":   {strings.NewReader("x"), true},
		"invalid pack": {strings.NewReader(strings.Repeat("x", 4096)), true},
	} {
		err := ReconstructFile(context.Background(), mustFormatV1(t), io.Discard, recipes, 1, [32]byte{}, func(context.Context, string) (io.ReadCloser, error) {
			return io.NopCloser(tc.pack), nil
		})
		if err == nil || errors.Is(err, ErrRepositoryCorrupt) != tc.corrupt || isPermanentRestoreError(err) != tc.corrupt {
			t.Errorf("%s: error = %v, want corrupt = %v", name, err, tc.corrupt)
		}
	}
}

func TestRestoreItemKeepsTheTargetWhenTheRebuiltFileIsWrong(t *testing.T) {
	coord, store, target := newClaimTest(t)
	store.item.FileSHA256 = make([]byte, 32) // The size still matches.

	if err := coord.restoreItem(context.Background(), store.item); !errors.Is(err, ErrRepositoryCorrupt) {
		t.Errorf("restoreItem() error = %v, want ErrRepositoryCorrupt", err)
	}
	requireUntouchedTarget(t, target)
	if len(target.files) != 1 {
		t.Errorf("target files = %q, want only the original", target.files)
	}
}

func TestRestoreItemReportsWhyTheUploadFailed(t *testing.T) {
	coord, store, target := newClaimTest(t)
	target.beforeRead = func(context.Context) error { return storage.ErrAuth }

	pollClaimTest(t, coord)

	if store.failedCode == "" || store.retriedCode != "" {
		t.Errorf("failed=%q retried=%q, want rejected credentials to fail the item", store.failedCode, store.retriedCode)
	}
	requireUntouchedTarget(t, target)
}

// stuckRenameTarget refuses every rename to the target path, so neither the
// promotion nor the rollback works.
type stuckRenameTarget struct{ *claimTestProvider }

func (p stuckRenameTarget) RenameFile(ctx context.Context, kind, from, to string) error {
	if to == claimTestTarget {
		return errors.New("rename refused")
	}
	return p.claimTestProvider.RenameFile(ctx, kind, from, to)
}

func TestRestoreItemReportsAFailedRollback(t *testing.T) {
	coord, _, target := newClaimTest(t)
	rollback := &transfer.RollbackError{PreservedPath: "/My Folder/Steuer Müller.pdf.bak", Err: errors.New("x"), RollbackErr: errors.New("y")}
	coord.restoreTargetFactory = func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
		return stuckRenameTarget{target}, nil
	}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(previous)

	pollClaimTest(t, coord)
	logItemFailure(context.Background(), &db.RestoreItem{ID: "item", TargetPath: "/My Folder/Steuer Müller.pdf"}, rollback)

	for line := range strings.Lines(logs.String()) {
		if !strings.Contains(line, `"level":"DEBUG"`) && (strings.Contains(line, "Folder") || strings.Contains(line, "Müller")) {
			t.Errorf("a file name is logged above debug level: %s", line)
		}
	}
	if string(target.files[claimTestBackup]) != "original" {
		t.Errorf("target files = %q, want the original at %s", target.files, claimTestBackup)
	}
	for _, want := range []string{
		`"preserved_file_suffix":".clumoove-restore-backup-ritem-1"`,
		`"preserved_path":"` + claimTestBackup + `"`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs miss %s:\n%s", want, logs.String())
		}
	}
}

func TestRepositoryBytes(t *testing.T) {
	recipes := []BlockRecipe{{PackPath: "a", PayloadLength: 1}, {PackPath: "a", PayloadLength: 2}, {PackPath: "b", PayloadLength: 3}, {PackPath: "a", PayloadLength: 4}}
	if got := repositoryBytes(recipes, true); got != 10 {
		t.Errorf("with ranges = %d, want the payloads", got)
	}
	if got := repositoryBytes(recipes, false); got != 3*backuprepo.MaxPackSize {
		t.Errorf("without ranges = %d, want three full packs", got)
	}
}
