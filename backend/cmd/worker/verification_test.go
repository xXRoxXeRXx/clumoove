package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"backend/internal/db"
	"backend/internal/storage"
)

type verifierProvider struct {
	hash             string
	hashErr          error
	exists           bool
	size             int64
	fileExistsErr    error
	fileExistsCalls  int
	hashCalls        int
	verificationMode storage.VerificationMode
}

type connectableVerifierProvider struct {
	verifierProvider
	connected  bool
	connectErr error
	connects   int
}

func (*connectableVerifierProvider) Close() error { return nil }

func (p *connectableVerifierProvider) Connect(context.Context) (bool, error) {
	p.connects++
	return p.connected, p.connectErr
}

func (p *verifierProvider) FileExists(context.Context, string, string) (bool, int64, error) {
	p.fileExistsCalls++
	return p.exists, p.size, p.fileExistsErr
}

func (p *verifierProvider) GetFileHash(context.Context, string, string) (string, error) {
	p.hashCalls++
	return p.hash, p.hashErr
}

func (p *verifierProvider) VerificationMode() storage.VerificationMode {
	if p.verificationMode == "" {
		return storage.VerificationCryptographicHash
	}
	return p.verificationMode
}

func TestVerificationPassConnectsConstructedTargetProvider(t *testing.T) {
	provider := &connectableVerifierProvider{verifierProvider: verifierProvider{
		exists:           true,
		size:             3,
		verificationMode: storage.VerificationSizeOnly,
	}, connected: true}
	verified := 0
	(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
		EntityType:     "Migration",
		EntityID:       "connect-target",
		TargetProvider: "nextcloud",
		Threads:        1,
		NewTargetProvider: func(context.Context, string, string, string, string) (connectableVerificationTarget, error) {
			return provider, nil
		},
		GetTasks: func(context.Context) ([]*db.Task, error) {
			return []*db.Task{
				{ID: "task-1", ResourceType: "files", FilePath: "/file-1", FileSize: 3},
				{ID: "task-2", ResourceType: "files", FilePath: "/file-2", FileSize: 3},
			}, nil
		},
		ReconcileProgress: func() error { return nil },
		MarkVerified: func(context.Context, *db.Task, string) (bool, error) {
			verified++
			return true, nil
		},
	})
	if provider.connects != 1 {
		t.Fatalf("target Connect calls = %d, want 1", provider.connects)
	}
	if verified != 2 {
		t.Fatalf("verified count = %d, want 2", verified)
	}
}

func TestIsNonRetryableHashError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil error", nil, true},
		{"sentinel ErrChecksumNotAvailable", storage.ErrChecksumNotAvailable, true},
		{"sentinel ErrHashNotSupported", storage.ErrHashNotSupported, true},
		{"ErrNotFound remains retryable", storage.ErrNotFound, false},
		{"wrapped ErrChecksumNotAvailable", fmt.Errorf("provider error: %w", storage.ErrChecksumNotAvailable), true},
		{"substring checksum not available", errors.New("webdav: checksum not available"), true},
		{"substring hash not supported", errors.New("sftp: hash not supported for resource"), true},
		{"substring is a directory", errors.New("read bbb: is a directory"), true},
		{"transient 404 error (should retry)", errors.New("nextcloud 404 file not found"), false},
		{"transient network timeout (should retry)", errors.New("dial tcp 1.2.3.4:443: i/o timeout"), false},
		{"transient 502 Bad Gateway (should retry)", errors.New("502 bad gateway"), false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isNonRetryableHashError(tc.err); got != tc.want {
				t.Errorf("isNonRetryableHashError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestVerificationWorkerCount(t *testing.T) {
	for _, tc := range []struct {
		maxThreads, want int
	}{
		{0, 1},
		{1, 1},
		{2, 2},
		{4, 4},
		{16, 4},
	} {
		if got := verificationWorkerCount(tc.maxThreads); got != tc.want {
			t.Errorf("verificationWorkerCount(%d) = %d, want %d", tc.maxThreads, got, tc.want)
		}
	}
}

func TestVerificationDispatcherDeduplicatesQueuedEntity(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v := newChecksumVerifier(nil, "", 1, make(chan struct{}, 1), nil)
	v.startDispatcher(ctx)

	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32
	run := func(context.Context) {
		runs.Add(1)
		close(started)
		<-release
	}
	v.schedule(ctx, "migration", "same", run)
	v.schedule(ctx, "migration", "same", run)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("verification work did not start")
	}
	close(release)
	cancel()
	v.verificationWG.Wait()
	if got := runs.Load(); got != 1 {
		t.Fatalf("verification runs = %d, want 1", got)
	}
}

func TestVerificationDispatcherServesSyncWhileMigrationsAreQueued(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	v := newChecksumVerifier(nil, "", 1, make(chan struct{}, 1), nil)
	v.startDispatcher(ctx)

	started := make(chan string, 3)
	releaseFirstMigration := make(chan struct{})
	v.schedule(ctx, "migration", "first", func(context.Context) {
		started <- "migration:first"
		<-releaseFirstMigration
	})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first migration verification did not start")
	}
	v.schedule(ctx, "migration", "second", func(context.Context) { started <- "migration:second" })
	v.schedule(ctx, "sync", "waiting", func(context.Context) { started <- "sync:waiting" })
	close(releaseFirstMigration)

	select {
	case got := <-started:
		if got != "sync:waiting" {
			t.Fatalf("next verification = %q, want sync work to avoid starvation", got)
		}
	case <-time.After(time.Second):
		t.Fatal("sync verification was starved by queued migrations")
	}
	cancel()
	v.verificationWG.Wait()
}

func TestVerificationDispatcherAcquiresSharedProviderSlotAndDrainsOnCancel(t *testing.T) {
	slots := make(chan struct{}, 1)
	slots <- struct{}{} // hold the only shared provider slot

	v := newChecksumVerifier(nil, "", 1, slots, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- v.Run(ctx)
	}()

	passStarted := make(chan struct{})
	passRelease := make(chan struct{})
	v.schedule(ctx, "migration", "slot-test", func(context.Context) {
		close(passStarted)
		<-passRelease
	})

	// While the shared slot is held externally, the verification pass cannot start.
	select {
	case <-passStarted:
		t.Fatal("verification pass started before acquiring shared provider slot")
	case <-time.After(40 * time.Millisecond):
	}

	// Releasing the external slot allows the verification pass to enter.
	<-slots
	select {
	case <-passStarted:
	case <-time.After(time.Second):
		t.Fatal("verification pass did not start after shared provider slot was released")
	}

	// Cancelling the verifier ctx must wait until the in-flight pass returns.
	cancel()
	select {
	case err := <-done:
		t.Fatalf("Run returned before in-flight verification pass finished: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	close(passRelease)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Run did not drain after pass finished")
	}
}

func TestVerificationPassMarksDirectoryAsVerified(t *testing.T) {
	provider := &verifierProvider{
		hashErr: errors.New("read bbb: is a directory"),
		exists:  true,
		size:    4096,
	}
	task := &db.Task{ID: "dir-task", ResourceType: "files", FilePath: "/bbb", FileSize: 0}
	verified := false
	mismatched := false
	(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
		EntityType:        "Migration",
		EntityID:          "dir-test",
		Threads:           1,
		TargetClient:      provider,
		GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
		ReconcileProgress: func() error { return nil },
		MarkVerified: func(context.Context, *db.Task, string) (bool, error) {
			verified = true
			return true, nil
		},
		MarkMismatch: func(_ context.Context, _ *db.Task) (bool, error) {
			mismatched = true
			return true, nil
		},
	})

	if !verified {
		t.Fatal("expected directory task returning 'is a directory' error to be marked verified")
	}
	if mismatched {
		t.Fatal("directory task should not have been marked as mismatched")
	}
}

func TestVerificationFallbackRejectsMissingOrTruncatedTarget(t *testing.T) {
	for _, tc := range []struct {
		name       string
		hash       string
		hashErr    error
		sourceHash sql.NullString
		exists     bool
		size       int64
	}{
		{name: "hash unavailable, missing target", hashErr: storage.ErrHashNotSupported, exists: false, size: 0},
		{name: "hash unavailable, truncated target", hashErr: storage.ErrHashNotSupported, exists: true, size: 7},
		{name: "different algorithms, truncated target", hash: "MD5:target-md5", sourceHash: sql.NullString{String: "SHA1:source-sha1", Valid: true}, exists: true, size: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &verifierProvider{
				hash:    tc.hash,
				hashErr: tc.hashErr,
				exists:  tc.exists,
				size:    tc.size,
			}
			task := &db.Task{ID: "task", ResourceType: "files", FilePath: "/file", FileSize: 10, SourceHash: tc.sourceHash}
			verified := false
			mismatched := false
			(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
				EntityType:        "Migration",
				EntityID:          tc.name,
				Threads:           1,
				TargetClient:      provider,
				GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
				ReconcileProgress: func() error { return nil },
				MarkVerified: func(context.Context, *db.Task, string) (bool, error) {
					verified = true
					return true, nil
				},
				MarkMismatch: func(_ context.Context, got *db.Task) (bool, error) {
					mismatched = got.Status == "FAILED"
					return true, nil
				},
			})

			if verified {
				t.Fatal("fallback verified a missing or truncated target")
			}
			if !mismatched {
				t.Fatal("fallback did not mark the invalid target as mismatched")
			}
		})
	}
}

func TestVerificationSizeOnlySkipsHashQueryAndRejectsSizeMismatch(t *testing.T) {
	provider := &verifierProvider{
		verificationMode: storage.VerificationSizeOnly,
		exists:           true,
		size:             7,
	}
	task := &db.Task{ID: "task", ResourceType: "files", FilePath: "/file", FileSize: 10}
	verified, mismatched := false, false
	(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
		EntityType: "Migration", EntityID: "size-only", Threads: 1, TargetClient: provider,
		GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
		ReconcileProgress: func() error { return nil },
		MarkVerified:      func(context.Context, *db.Task, string) (bool, error) { verified = true; return true, nil },
		MarkMismatch:      func(context.Context, *db.Task) (bool, error) { mismatched = true; return true, nil },
	})
	if provider.hashCalls != 0 {
		t.Fatalf("GetFileHash calls = %d, want 0 for size_only target", provider.hashCalls)
	}
	if provider.fileExistsCalls != 1 {
		t.Fatalf("FileExists calls = %d, want 1", provider.fileExistsCalls)
	}
	if verified || !mismatched {
		t.Fatal("size_only target with wrong size must be marked mismatched")
	}
}

func TestVerificationNoneSkipsAllChecksAndLeavesTaskUnverified(t *testing.T) {
	provider := &verifierProvider{verificationMode: storage.VerificationNone}
	task := &db.Task{ID: "task", ResourceType: "files", FilePath: "/file", FileSize: 5}
	verified, mismatched := false, false
	(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
		EntityType: "Migration", EntityID: "none", Threads: 1, TargetClient: provider,
		GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
		ReconcileProgress: func() error { return nil },
		MarkVerified:      func(context.Context, *db.Task, string) (bool, error) { verified = true; return true, nil },
		MarkMismatch:      func(context.Context, *db.Task) (bool, error) { mismatched = true; return true, nil },
	})
	if provider.hashCalls != 0 || provider.fileExistsCalls != 0 {
		t.Fatal("VerificationNone must not make provider calls")
	}
	if verified || mismatched {
		t.Fatal("VerificationNone must not mutate task state")
	}
}

func TestVerificationDifferentAlgorithmsRequiresSizeAndPersistsTargetHash(t *testing.T) {
	provider := &verifierProvider{hash: "MD5:target-md5", exists: true, size: 10}
	task := &db.Task{
		ID:           "task",
		ResourceType: "files",
		FilePath:     "/file",
		FileSize:     10,
		SourceHash:   sql.NullString{String: "SHA1:source-sha1", Valid: true},
	}
	var persistedTargetHash string
	(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
		EntityType:        "Migration",
		EntityID:          "different-algorithms",
		Threads:           1,
		TargetClient:      provider,
		GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
		ReconcileProgress: func() error { return nil },
		MarkVerified: func(_ context.Context, got *db.Task, targetHash string) (bool, error) {
			if got.SourceHash.String != "SHA1:source-sha1" {
				t.Fatalf("source hash changed before persistence: %q", got.SourceHash.String)
			}
			persistedTargetHash = targetHash
			return true, nil
		},
	})

	if persistedTargetHash != "MD5:target-md5" {
		t.Fatalf("persisted target hash = %q, want provider hash", persistedTargetHash)
	}
	if provider.fileExistsCalls == 0 {
		t.Fatal("different-algorithm fallback marked verified without a target size query")
	}
}

func TestVerificationFallbackLeavesTaskUnverifiedWhenSizeQueryFails(t *testing.T) {
	provider := &verifierProvider{
		hashErr:       storage.ErrHashNotSupported,
		fileExistsErr: errors.New("target unavailable"),
	}
	task := &db.Task{ID: "task", ResourceType: "files", FilePath: "/file", FileSize: 10}
	verified := false
	mismatched := false
	(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
		EntityType:        "Migration",
		EntityID:          "size-query-failure",
		Threads:           1,
		TargetProvider:    "webdav",
		TargetClient:      provider,
		GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
		ReconcileProgress: func() error { return nil },
		MarkVerified: func(context.Context, *db.Task, string) (bool, error) {
			verified = true
			return true, nil
		},
		MarkMismatch: func(context.Context, *db.Task) (bool, error) {
			mismatched = true
			return true, nil
		},
	})

	if provider.fileExistsCalls != 3 {
		t.Fatalf("FileExists calls = %d, want 3 retries", provider.fileExistsCalls)
	}
	if verified || mismatched {
		t.Fatal("failed fallback size query must leave the task unverified")
	}
}

func TestVerificationRetriesNonImmichNotFoundHash(t *testing.T) {
	provider := &verifierProvider{
		hashErr: storage.ErrNotFound,
		exists:  true,
		size:    10,
	}
	task := &db.Task{ID: "task", ResourceType: "files", FilePath: "/file", FileSize: 10}
	verified := false
	(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
		EntityType: "Migration", EntityID: "retry-not-found", TargetProvider: "nextcloud", Threads: 1, TargetClient: provider,
		GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
		ReconcileProgress: func() error { return nil },
		MarkVerified:      func(context.Context, *db.Task, string) (bool, error) { verified = true; return true, nil },
	})
	if provider.hashCalls != 3 {
		t.Fatalf("GetFileHash calls = %d, want 3", provider.hashCalls)
	}
	if !verified {
		t.Fatal("non-Immich not-found hash fallback should verify the target size")
	}
}

func TestVerificationPassImmichTargetPathResolution(t *testing.T) {
	var requestedPath string
	provider := &verifierProvider{
		hash:   "SHA1:abcd1234efgh5678",
		exists: true,
		size:   2000,
	}
	trackProvider := &pathTrackingVerifierProvider{
		verifierProvider: provider,
		onHash: func(p string) {
			requestedPath = p
		},
	}

	task := &db.Task{
		ID:           "immich-task-1",
		ResourceType: "files",
		FilePath:     "/asset-uuid-456",
		FileSize:     2000,
		Metadata:     []byte(`{"immich_filename":"sunset.jpg"}`),
		SourceHash:   sql.NullString{String: "SHA1:abcd1234efgh5678", Valid: true},
	}

	verified := false
	(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
		EntityType:        "Migration",
		EntityID:          "immich-verification-test",
		Threads:           1,
		SourceProvider:    "immich",
		TargetProvider:    "nextcloud",
		TargetDir:         "/Immich Alben",
		TargetClient:      trackProvider,
		GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
		ReconcileProgress: func() error { return nil },
		MarkVerified: func(_ context.Context, _ *db.Task, _ string) (bool, error) {
			verified = true
			return true, nil
		},
	})

	if !verified {
		t.Fatal("expected Immich task to be marked verified")
	}

	wantPath := "/Immich Alben/sunset.jpg"
	if requestedPath != wantPath {
		t.Fatalf("verifier requested path %q, want %q", requestedPath, wantPath)
	}
}

func TestVerificationPassImmichUsesPersistedTargetAssetID(t *testing.T) {
	checksum := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xab}, 20))
	canonicalHash := "SHA1:" + "abababababababababababababababababababab"
	for _, tc := range []struct {
		name       string
		status     int
		checksum   string
		sourceHash sql.NullString
		workerHash sql.NullString
		wantVerify bool
		wantFail   bool
		wantCalls  int
	}{
		{
			name:       "sha1 match",
			status:     http.StatusOK,
			checksum:   checksum,
			sourceHash: sql.NullString{String: canonicalHash, Valid: true},
			wantVerify: true,
			wantCalls:  1,
		},
		{
			name:       "sha1 mismatch",
			status:     http.StatusOK,
			checksum:   checksum,
			sourceHash: sql.NullString{String: "SHA1:0000000000000000000000000000000000000000", Valid: true},
			wantFail:   true,
			wantCalls:  1,
		},
		{
			name:       "checksum unavailable uses size",
			status:     http.StatusOK,
			sourceHash: sql.NullString{String: canonicalHash, Valid: true},
			wantVerify: true,
			wantCalls:  2,
		},
		{
			name:      "missing target asset mismatches",
			status:    http.StatusNotFound,
			wantFail:  true,
			wantCalls: 2,
		},
		{
			name:       "worker sha1 preferred over source md5",
			status:     http.StatusOK,
			checksum:   checksum,
			sourceHash: sql.NullString{String: "MD5:source-md5", Valid: true},
			workerHash: sql.NullString{String: canonicalHash, Valid: true},
			wantVerify: true,
			wantCalls:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/assets/target-asset" {
					t.Errorf("request path = %q", r.URL.Path)
				}
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_, _ = w.Write([]byte(`{"id":"target-asset","checksum":"` + tc.checksum + `","exifInfo":{"fileSizeInByte":10}}`))
				}
			}))
			defer server.Close()

			provider := &storage.ImmichProvider{BaseURL: server.URL, HTTPClient: server.Client()}
			task := &db.Task{
				ID:           "immich-task",
				ResourceType: "files",
				FilePath:     "/photo.jpg",
				FileSize:     10,
				Metadata:     []byte(`{"custom_props":{"immich_target_asset_id":"target-asset"}}`),
				SourceHash:   tc.sourceHash,
				WorkerHash:   tc.workerHash,
			}
			verified, failed := false, false
			(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
				EntityType: "Migration", EntityID: tc.name, TargetProvider: "immich", Threads: 1, TargetClient: provider,
				GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
				ReconcileProgress: func() error { return nil },
				MarkVerified:      func(context.Context, *db.Task, string) (bool, error) { verified = true; return true, nil },
				MarkMismatch:      func(context.Context, *db.Task) (bool, error) { failed = true; return true, nil },
			})
			if verified != tc.wantVerify || failed != tc.wantFail {
				t.Fatalf("verified = %v, failed = %v; want %v, %v", verified, failed, tc.wantVerify, tc.wantFail)
			}
			if calls != tc.wantCalls {
				t.Fatalf("Immich asset requests = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

func TestVerificationPassImmichWithoutTargetAssetIDLeavesTaskUnverified(t *testing.T) {
	provider := &verifierProvider{hash: "SHA1:target", exists: true, size: 10}
	task := &db.Task{ID: "immich-task", ResourceType: "files", FilePath: "/photo.jpg", FileSize: 10, Metadata: []byte(`{"custom_props":{}}`)}
	verified, failed := false, false
	(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
		EntityType: "Migration", EntityID: "immich-missing-id", TargetProvider: "immich", Threads: 1, TargetClient: provider,
		GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
		ReconcileProgress: func() error { return nil },
		MarkVerified:      func(context.Context, *db.Task, string) (bool, error) { verified = true; return true, nil },
		MarkMismatch:      func(context.Context, *db.Task) (bool, error) { failed = true; return true, nil },
	})
	if verified || failed || provider.hashCalls != 0 || provider.fileExistsCalls != 0 {
		t.Fatal("Immich task without a target asset ID must remain unverified without provider lookups")
	}
}

type pathTrackingVerifierProvider struct {
	*verifierProvider
	onHash func(path string)
}

func (p *pathTrackingVerifierProvider) GetFileHash(ctx context.Context, resourceType, filePath string) (string, error) {
	if p.onHash != nil {
		p.onHash(filePath)
	}
	return p.verifierProvider.GetFileHash(ctx, resourceType, filePath)
}

var _ verificationTarget = (storage.StorageProvider)(nil)
var _ connectableVerificationTarget = (storage.StorageProvider)(nil)

type minimalVerificationTarget struct {
	hash string
	size int64
	mode storage.VerificationMode
}

func (m *minimalVerificationTarget) FileExists(_ context.Context, _, _ string) (bool, int64, error) {
	return true, m.size, nil
}

func (m *minimalVerificationTarget) GetFileHash(_ context.Context, _, _ string) (string, error) {
	return m.hash, nil
}

func (m *minimalVerificationTarget) VerificationMode() storage.VerificationMode {
	return m.mode
}

type minimalConnectableVerificationTarget struct {
	minimalVerificationTarget
	connected bool
	closed    bool
}

func (m *minimalConnectableVerificationTarget) Connect(context.Context) (bool, error) {
	m.connected = true
	return true, nil
}

func (m *minimalConnectableVerificationTarget) Close() error {
	m.closed = true
	return nil
}

func TestVerificationPassAcceptsMinimalTargetAdapters(t *testing.T) {
	task := &db.Task{
		ID:           "verify-minimal",
		ResourceType: "files",
		FilePath:     "/doc.txt",
		FileSize:     12,
		SourceHash:   sql.NullString{String: "SHA1:deadbeef", Valid: true},
	}

	t.Run("injected TargetClient requires only verification operations", func(t *testing.T) {
		target := &minimalVerificationTarget{
			hash: "SHA1:deadbeef",
			size: 12,
			mode: storage.VerificationCryptographicHash,
		}
		verified := false
		(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
			EntityType: "Migration", EntityID: "mig-1", TargetProvider: "nextcloud", Threads: 1, TargetClient: target,
			GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
			ReconcileProgress: func() error { return nil },
			MarkVerified:      func(context.Context, *db.Task, string) (bool, error) { verified = true; return true, nil },
			MarkMismatch:      func(context.Context, *db.Task) (bool, error) { t.Fatal("unexpected mismatch"); return true, nil },
		})
		if !verified {
			t.Fatal("expected verification to succeed with minimal TargetClient")
		}
	})

	t.Run("NewTargetProvider requires only Connect/Close plus verification operations", func(t *testing.T) {
		target := &minimalConnectableVerificationTarget{
			minimalVerificationTarget: minimalVerificationTarget{
				hash: "SHA1:deadbeef",
				size: 12,
				mode: storage.VerificationCryptographicHash,
			},
		}
		verified := false
		(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
			EntityType: "Migration", EntityID: "mig-2", TargetProvider: "nextcloud", Threads: 1,
			NewTargetProvider: func(context.Context, string, string, string, string) (connectableVerificationTarget, error) {
				return target, nil
			},
			GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
			ReconcileProgress: func() error { return nil },
			MarkVerified:      func(context.Context, *db.Task, string) (bool, error) { verified = true; return true, nil },
			MarkMismatch:      func(context.Context, *db.Task) (bool, error) { t.Fatal("unexpected mismatch"); return true, nil },
		})
		if !verified || !target.connected || !target.closed {
			t.Fatalf("verified=%v connected=%v closed=%v, want all true", verified, target.connected, target.closed)
		}
	})

	t.Run("TargetResourceVerifier routes persisted target resource ID without context values", func(t *testing.T) {
		target := &minimalResourceVerifierTarget{
			minimalVerificationTarget: minimalVerificationTarget{
				mode: storage.VerificationCryptographicHash,
			},
			byIDSize: 10,
			byIDHash: "",
		}
		task := &db.Task{
			ID:           "immich-resource-task",
			ResourceType: "files",
			FilePath:     "/photo.jpg",
			FileSize:     10,
			Metadata:     []byte(`{"custom_props":{"immich_target_asset_id":"target-asset-42"}}`),
			SourceHash:   sql.NullString{String: "SHA1:deadbeef", Valid: true},
		}
		verified := false
		(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
			EntityType: "Migration", EntityID: "mig-resource-id", TargetProvider: "immich", Threads: 1, TargetClient: target,
			GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
			ReconcileProgress: func() error { return nil },
			MarkVerified:      func(context.Context, *db.Task, string) (bool, error) { verified = true; return true, nil },
			MarkMismatch:      func(context.Context, *db.Task) (bool, error) { t.Fatal("unexpected mismatch"); return true, nil },
		})
		if !verified {
			t.Fatal("expected verification via TargetResourceVerifier to succeed")
		}
		if target.lastHashResourceID != "target-asset-42" || target.lastExistsResourceID != "target-asset-42" {
			t.Fatalf("got resourceIDs hash=%q exists=%q, want target-asset-42", target.lastHashResourceID, target.lastExistsResourceID)
		}
	})
}

type minimalResourceVerifierTarget struct {
	minimalVerificationTarget
	byIDSize             int64
	byIDHash             string
	lastHashResourceID   string
	lastExistsResourceID string
}

func (m *minimalResourceVerifierTarget) FileExists(_ context.Context, _, _ string) (bool, int64, error) {
	return false, 0, fmt.Errorf("unexpected path-based FileExists")
}

func (m *minimalResourceVerifierTarget) GetFileHash(_ context.Context, _, _ string) (string, error) {
	return "", fmt.Errorf("unexpected path-based GetFileHash")
}

func (m *minimalResourceVerifierTarget) FileExistsByResourceID(_ context.Context, _, resourceID string) (bool, int64, error) {
	m.lastExistsResourceID = resourceID
	return true, m.byIDSize, nil
}

func (m *minimalResourceVerifierTarget) GetFileHashByResourceID(_ context.Context, _, resourceID string) (string, error) {
	m.lastHashResourceID = resourceID
	if m.byIDHash == "" {
		return "", storage.ErrChecksumNotAvailable
	}
	return m.byIDHash, nil
}

func TestVerificationPassOneDriveMissingHashFallbackAndLogging(t *testing.T) {
	okHasher := storage.NewQuickXorHasher()
	_, _ = okHasher.Write([]byte("verified-business-file"))
	okQuickXor := base64.StdEncoding.EncodeToString(okHasher.Sum(nil))

	wrongHasher := storage.NewQuickXorHasher()
	_, _ = wrongHasher.Write([]byte("corrupted-business-fil"))
	wrongQuickXor := base64.StdEncoding.EncodeToString(wrongHasher.Sum(nil))

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/drive/root:/coauthored-mismatch.docx:":
			_, _ = io.WriteString(w, `{"id":"f-mismatch","name":"coauthored-mismatch.docx","size":99,"file":{}}`)
		case "/v1.0/me/drive/root:/coauthored-ok.docx:":
			_, _ = io.WriteString(w, `{"id":"f-ok","name":"coauthored-ok.docx","size":128,"file":{}}`)
		case "/v1.0/me/drive/root:/hashed-ok.txt:":
			_, _ = io.WriteString(w, `{"id":"f-hashed-ok","name":"hashed-ok.txt","size":22,"file":{"hashes":{"quickXorHash":"`+okQuickXor+`"}}}`)
		case "/v1.0/me/drive/root:/hashed-corrupt.txt:":
			_, _ = io.WriteString(w, `{"id":"f-hashed-bad","name":"hashed-corrupt.txt","size":22,"file":{"hashes":{"quickXorHash":"`+wrongQuickXor+`"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	var provider storage.StorageProvider
	provider, err := storage.NewOneDriveTestProvider("biz-token", server.URL+"/v1.0/me/drive", server.Client())
	if err != nil {
		t.Fatalf("NewOneDriveTestProvider() error = %v", err)
	}
	defer provider.Close()

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	tasks := []*db.Task{
		{
			ID:           "task-mismatch",
			ResourceType: "files",
			FilePath:     "/coauthored-mismatch.docx",
			FileSize:     128,
			WorkerHash:   sql.NullString{String: "QUICKXOR:" + okQuickXor, Valid: true},
		},
		{
			ID:           "task-ok-fallback",
			ResourceType: "files",
			FilePath:     "/coauthored-ok.docx",
			FileSize:     128,
			WorkerHash:   sql.NullString{String: "QUICKXOR:" + okQuickXor, Valid: true},
		},
		{
			ID:           "task-hashed-ok",
			ResourceType: "files",
			FilePath:     "/hashed-ok.txt",
			FileSize:     22,
			WorkerHash:   sql.NullString{String: "QUICKXOR:" + okQuickXor, Valid: true},
		},
		{
			ID:           "task-hashed-corrupt",
			ResourceType: "files",
			FilePath:     "/hashed-corrupt.txt",
			FileSize:     22,
			WorkerHash:   sql.NullString{String: "QUICKXOR:" + okQuickXor, Valid: true},
		},
	}

	verifiedHashes := make(map[string]string)
	mismatchErrors := make(map[string]string)

	(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
		EntityType:        "Migration",
		EntityID:          "mig-onedrive-fallback",
		TargetProvider:    "onedrive",
		Threads:           1,
		TargetClient:      provider,
		GetTasks:          func(context.Context) ([]*db.Task, error) { return tasks, nil },
		ReconcileProgress: func() error { return nil },
		MarkVerified: func(_ context.Context, task *db.Task, targetHash string) (bool, error) {
			verifiedHashes[task.ID] = targetHash
			return true, nil
		},
		MarkMismatch: func(_ context.Context, task *db.Task) (bool, error) {
			mismatchErrors[task.ID] = task.ErrorMessage.String
			return true, nil
		},
	})

	if _, ok := verifiedHashes["task-ok-fallback"]; !ok {
		t.Fatalf("task-ok-fallback was not verified; verified=%v mismatched=%v", verifiedHashes, mismatchErrors)
	}
	if _, ok := mismatchErrors["task-ok-fallback"]; ok {
		t.Fatalf("task-ok-fallback should not be marked mismatched: %v", mismatchErrors["task-ok-fallback"])
	}

	if _, ok := verifiedHashes["task-mismatch"]; ok {
		t.Fatal("task-mismatch must not be verified when target size differs")
	}
	if msg, ok := mismatchErrors["task-mismatch"]; !ok || !strings.Contains(msg, "target size mismatch") {
		t.Fatalf("task-mismatch error = (%q, %v), want target size mismatch", msg, ok)
	}

	if gotHash, ok := verifiedHashes["task-hashed-ok"]; !ok || gotHash != "QUICKXOR:"+okQuickXor {
		t.Fatalf("task-hashed-ok verified hash = (%q, %v), want %q", gotHash, ok, "QUICKXOR:"+okQuickXor)
	}

	if _, ok := verifiedHashes["task-hashed-corrupt"]; ok {
		t.Fatal("task-hashed-corrupt must not be verified when cryptographic hash mismatches")
	}
	if msg, ok := mismatchErrors["task-hashed-corrupt"]; !ok || !strings.Contains(msg, "checksum mismatch") {
		t.Fatalf("task-hashed-corrupt error = (%q, %v), want checksum mismatch", msg, ok)
	}

	var fallbackLogLines []string
	for _, line := range strings.Split(strings.TrimSpace(logBuf.String()), "\n") {
		if strings.Contains(strings.ToLower(line), "verified by size only") {
			fallbackLogLines = append(fallbackLogLines, line)
		}
	}
	if len(fallbackLogLines) != 1 {
		t.Fatalf("expected exactly 1 'verified by size only' log entry, got %d:\n%s", len(fallbackLogLines), logBuf.String())
	}
	if !strings.Contains(fallbackLogLines[0], "/coauthored-ok.docx") || !strings.Contains(fallbackLogLines[0], "mig-onedrive-fallback") {
		t.Fatalf("fallback log entry = %s, want path /coauthored-ok.docx and entity mig-onedrive-fallback", fallbackLogLines[0])
	}
}

func TestVerifierToleratesSharePointOfficeRewrites(t *testing.T) {
	for _, tc := range []struct {
		name, path, hash string
		size             int64
		want             bool
	}{
		{"rewritten office file", "/Budget.xlsx", "SHA1:other", 49004, true},
		{"rewritten office file without hash", "/Budget.xlsx", "", 49004, true},
		{"empty office file", "/Budget.xlsx", "SHA1:other", 0, false},
		{"other file with changed hash", "/notes.txt", "SHA1:other", 48213, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := &db.Task{ID: "t", ResourceType: "files", FilePath: tc.path, FileSize: 48213, SourceHash: sql.NullString{String: "SHA1:source", Valid: true}}
			verified, mismatched := false, false
			(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
				EntityType: "Migration", EntityID: "mig", TargetProvider: "sharepoint", Threads: 1,
				TargetClient:      &minimalVerificationTarget{hash: tc.hash, size: tc.size, mode: storage.VerificationCryptographicHash},
				GetTasks:          func(context.Context) ([]*db.Task, error) { return []*db.Task{task}, nil },
				ReconcileProgress: func() error { return nil },
				MarkVerified:      func(context.Context, *db.Task, string) (bool, error) { verified = true; return true, nil },
				MarkMismatch:      func(context.Context, *db.Task) (bool, error) { mismatched = true; return true, nil },
			})
			if verified != tc.want || mismatched == tc.want {
				t.Errorf("verified = %v, mismatched = %v, want verified %v", verified, mismatched, tc.want)
			}
		})
	}
}

type strictFilesOnlyVerificationTarget struct {
	minimalVerificationTarget
	lastResourceType string
}

func (s *strictFilesOnlyVerificationTarget) GetFileHash(_ context.Context, resourceType, _ string) (string, error) {
	s.lastResourceType = resourceType
	if resourceType != "files" {
		return "", fmt.Errorf("unexpected resource type %q", resourceType)
	}
	return s.hash, nil
}

func (s *strictFilesOnlyVerificationTarget) FileExists(_ context.Context, resourceType, _ string) (bool, int64, error) {
	s.lastResourceType = resourceType
	if resourceType != "files" {
		return false, 0, fmt.Errorf("unexpected resource type %q", resourceType)
	}
	return true, s.size, nil
}

func TestVerificationPassMailExportUsesFilesResourceType(t *testing.T) {
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	okTask := &db.Task{
		ID:                 "mail-export-ok",
		ResourceType:       "mails",
		FilePath:           "/INBOX/10:1",
		ResolvedTargetPath: "/MailExport/INBOX/2026-04-15_1430_TopSecretSubject_12345678.eml",
		FileSize:           128,
		WorkerHash:         sql.NullString{String: "MD5:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Valid: true},
	}
	badTask := &db.Task{
		ID:                 "mail-export-bad",
		ResourceType:       "mails",
		FilePath:           "/INBOX/10:2",
		ResolvedTargetPath: "/MailExport/INBOX/2026-04-15_1431_AnotherSecret_87654321.eml",
		FileSize:           128,
		WorkerHash:         sql.NullString{String: "MD5:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Valid: true},
	}

	target := &strictFilesOnlyVerificationTarget{
		minimalVerificationTarget: minimalVerificationTarget{
			mode: storage.VerificationCryptographicHash,
			hash: "MD5:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			size: 128,
		},
	}

	verified := make(map[string]string)
	mismatched := make(map[string]string)
	(&checksumVerifier{}).runPass(context.Background(), verificationPassConfig{
		EntityType:     "Migration",
		EntityID:       "mig-mail-export-verify",
		SourceProvider: "imap",
		TargetProvider: "google",
		Threads:        1,
		TargetClient:   target,
		GetTasks:       func(context.Context) ([]*db.Task, error) { return []*db.Task{okTask, badTask}, nil },
		ReconcileProgress: func() error { return nil },
		MarkVerified: func(_ context.Context, task *db.Task, h string) (bool, error) {
			verified[task.ID] = h
			return true, nil
		},
		MarkMismatch: func(_ context.Context, task *db.Task) (bool, error) {
			mismatched[task.ID] = task.ErrorMessage.String
			return true, nil
		},
	})

	if target.lastResourceType != "files" {
		t.Fatalf("lastResourceType = %q, want files", target.lastResourceType)
	}
	if verified["mail-export-ok"] != "MD5:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("mail-export-ok verified hash = %q, want matching MD5", verified["mail-export-ok"])
	}
	if _, ok := verified["mail-export-bad"]; ok {
		t.Fatal("mail-export-bad must not be verified on MD5 mismatch")
	}
	if !strings.Contains(mismatched["mail-export-bad"], "checksum mismatch") {
		t.Fatalf("mail-export-bad mismatch = %q, want checksum mismatch", mismatched["mail-export-bad"])
	}
	if strings.Contains(logBuf.String(), "TopSecretSubject") || strings.Contains(logBuf.String(), "AnotherSecret") {
		t.Fatalf("server logs leaked mail subject:\n%s", logBuf.String())
	}
}
