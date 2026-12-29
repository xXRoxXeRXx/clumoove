package restore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/db"
	"backend/internal/storage"
	"backend/internal/throttle"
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
	coord.itemHeartbeatInterval = 5 * time.Millisecond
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
			coord.itemClaimGrace = 50 * time.Millisecond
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
				coord.itemHeartbeatInterval = time.Hour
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

// losingPromoter loses the claim while the original is moved aside.
type losingPromoter struct {
	minimalUploadPromoter
	lose context.CancelFunc
}

func (p *losingPromoter) RenameFile(ctx context.Context, kind, from, to string) error {
	defer p.lose()
	return p.minimalUploadPromoter.RenameFile(ctx, kind, from, to)
}

func TestPromoteRestoreUploadFinishesASwapWhenTheClaimIsLost(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	target := &losingPromoter{minimalUploadPromoter{files: map[string]string{"/a": "old", "/a.tmp": "new"}}, cancel}

	if err := promoteRestoreUpload(ctx, target, "/a.tmp", "/a", "/a.bak", true); !errors.Is(err, context.Canceled) {
		t.Fatalf("promoteRestoreUpload() error = %v, want context.Canceled", err)
	}
	if target.files["/a"] != "new" || target.files["/a.bak"] != "old" {
		t.Fatalf("files = %v, want the new file in place and the backup left to the next claim", target.files)
	}
}

func TestPromoteRestoreUploadPutsTheOriginalBackWhenTheClaimIsLost(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	// The staging file is missing, so the second rename fails.
	target := &losingPromoter{minimalUploadPromoter{files: map[string]string{"/a": "old"}}, cancel}

	if err := promoteRestoreUpload(ctx, target, "/a.tmp", "/a", "/a.bak", true); err == nil {
		t.Fatal("promoteRestoreUpload() succeeded without a staging file")
	}
	if target.files["/a"] != "old" {
		t.Fatalf("files = %v, want the original back in place", target.files)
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

type resumingUploader struct{ claimTestProvider }

func (*resumingUploader) ResumesChunkedUploads() bool { return true }

func TestRestoreNeverResumesAPartialUpload(t *testing.T) {
	target := &resumingUploader{claimTestProvider{mockRestoreTarget: newMockRestoreTarget()}}
	if err := uploadRestoreFile(context.Background(), target, "/a", strings.NewReader("x"), storage.DefaultChunkedUploadThreshold+1); err != nil {
		t.Fatal(err)
	}
	if target.chunked {
		t.Error("a target that resumes by path got a chunked upload")
	}
	if !storage.ResumesChunkedUploads(&storage.SeafileProvider{}) {
		t.Error("Seafile must report that it resumes chunked uploads")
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

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestRestoreUploadsToDropboxAboveTheSingleRequestLimitUseASession(t *testing.T) {
	var calls []string
	provider := &storage.DropboxProvider{HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.URL.Path)
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"session_id":"s1"}`)), Request: req}, nil
	})}}

	// The declared size picks the endpoint, so the content can stay small.
	if err := uploadRestoreFile(context.Background(), provider, "/a.bin", bytes.NewReader([]byte("content")), 151<<20); err != nil {
		t.Fatalf("uploadRestoreFile() error = %v", err)
	}
	joined := strings.Join(calls, " ")
	if !strings.Contains(joined, "/2/files/upload_session/start") || !strings.Contains(joined, "/2/files/upload_session/finish") {
		t.Errorf("requests = %v, want an upload session", calls)
	}
	for _, call := range calls {
		if call == "/2/files/upload" {
			t.Errorf("requests = %v, want no single-request upload", calls)
		}
	}
}
