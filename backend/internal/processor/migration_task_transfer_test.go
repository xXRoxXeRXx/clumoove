package processor

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"backend/internal/db"
	"backend/internal/storage"
)

type transferTestTaskStore struct {
	stubTaskStore
	mu                 sync.Mutex
	statuses           []string
	resolvedTargetPath string
	resolvedLease      db.Lease
	updatedMetadata    json.RawMessage
	metadataLease      db.Lease
	reservations       map[string]string // path key -> task ID
}

func (s *transferTestTaskStore) UpdateClaimedTaskStatus(_ context.Context, t *db.Task) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses = append(s.statuses, t.Status)
	return nil
}

func (s *transferTestTaskStore) UpdateClaimedTaskResolvedTargetPath(_ context.Context, lease db.Lease, targetPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resolvedLease = lease
	s.resolvedTargetPath = targetPath
	return nil
}

func (s *transferTestTaskStore) ReserveClaimedTaskTargetPath(_ context.Context, lease db.Lease, pathKey string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner, taken := s.reservations[pathKey]; taken {
		return owner == lease.ID, nil
	}
	if s.reservations == nil {
		s.reservations = make(map[string]string)
	}
	s.reservations[pathKey] = lease.ID
	return true, nil
}

func (s *transferTestTaskStore) UpdateClaimedTaskMetadata(_ context.Context, lease db.Lease, metadata json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.metadataLease = lease
	s.updatedMetadata = append(json.RawMessage(nil), metadata...)
	return nil
}

func (s *transferTestTaskStore) HeartbeatTaskClaim(context.Context, db.Lease) (bool, error) {
	return true, nil
}

type transferProgressUpdate struct {
	status           string
	processed        int
	bytes            int64
	skipped          int
	failed           int
	skippedBytes     int64
	workerHash       string
	targetHash       string
	checksumVerified bool
}

type transferTestMigrationStore struct {
	stubMigrationStore
	mu             sync.Mutex
	updates        []transferProgressUpdate
	liveBytesReset int
}

func (s *transferTestMigrationStore) UpdateMigrationTaskAndProgress(_ context.Context, t *db.Task, processed int, bytes int64, skipped, failed int, skippedBytes int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updates = append(s.updates, transferProgressUpdate{
		status:           t.Status,
		processed:        processed,
		bytes:            bytes,
		skipped:          skipped,
		failed:           failed,
		skippedBytes:     skippedBytes,
		workerHash:       t.WorkerHash.String,
		targetHash:       t.TargetHash.String,
		checksumVerified: t.ChecksumVerified,
	})
	return nil
}

func (s *transferTestMigrationStore) AddLiveBytes(context.Context, string, int64) error {
	return nil
}

func (s *transferTestMigrationStore) ResetLiveBytes(context.Context, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.liveBytesReset++
	return nil
}

type transferTestSource struct {
	data         []byte
	lastModified time.Time
}

func (s *transferTestSource) InspectResource(_ context.Context, _, filePath string) (storage.CloudResource, error) {
	return storage.CloudResource{
		Path:         filePath,
		Size:         int64(len(s.data)),
		LastModified: s.lastModified,
	}, nil
}

func (s *transferTestSource) StreamDownload(_ context.Context, _, _ string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.data)), nil
}

type transferTestTarget struct {
	fakeProvider
	mu               sync.Mutex
	files            map[string][]byte
	hashes           map[string]string
	verificationMode storage.VerificationMode
	uploadReceipt    storage.UploadReceipt
	applyMetadataErr error
	metadataCalls    int
	appliedMeta      storage.FileMetadata
	metaHasDeadline  bool
	beforeUpload     func(filePath string) error
}

func (t *transferTestTarget) CreateDirectory(context.Context, string, string) error { return nil }
func (t *transferTestTarget) CreateParentDirectories(context.Context, string, string) error {
	return nil
}
func (t *transferTestTarget) ListDirectory(context.Context, string, string) ([]storage.CloudResource, error) {
	return nil, nil
}
func (t *transferTestTarget) GetDirectoryListing(context.Context, string, string) ([]storage.CloudResource, error) {
	return nil, nil
}
func (t *transferTestTarget) FileExists(_ context.Context, _, filePath string) (bool, int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	data, ok := t.files[filePath]
	return ok, int64(len(data)), nil
}
func (t *transferTestTarget) RenameFile(_ context.Context, _, oldPath, newPath string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.files[newPath] = t.files[oldPath]
	delete(t.files, oldPath)
	return nil
}
func (t *transferTestTarget) DeleteFile(_ context.Context, _, filePath string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.files, filePath)
	return nil
}
func (t *transferTestTarget) StreamUpload(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64) error {
	_, err := t.StreamUploadWithOptions(ctx, resourceType, filePath, stream, size, storage.UploadOptions{})
	return err
}
func (t *transferTestTarget) StreamUploadWithOptions(_ context.Context, _, filePath string, stream io.Reader, _ int64, _ storage.UploadOptions) (storage.UploadResult, error) {
	if t.beforeUpload != nil {
		if err := t.beforeUpload(filePath); err != nil {
			return storage.UploadResult{}, err
		}
	}
	data, err := io.ReadAll(stream)
	if err != nil {
		return storage.UploadResult{}, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.files == nil {
		t.files = make(map[string][]byte)
	}
	t.files[filePath] = data
	return storage.UploadResult{Receipt: t.uploadReceipt}, nil
}
func (t *transferTestTarget) StreamUploadChunked(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64, _ chan<- int64) error {
	return t.StreamUpload(ctx, resourceType, filePath, stream, size)
}
func (t *transferTestTarget) StreamUploadChunkedWithOptions(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64, _ chan<- int64, opts storage.UploadOptions) (storage.UploadResult, error) {
	return t.StreamUploadWithOptions(ctx, resourceType, filePath, stream, size, opts)
}
func (t *transferTestTarget) VerificationMode() storage.VerificationMode { return t.verificationMode }
func (t *transferTestTarget) GetFileHash(_ context.Context, _, filePath string) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if hash, ok := t.hashes[filePath]; ok {
		return hash, nil
	}
	return "", fmt.Errorf("missing hash for %s", filePath)
}
func (t *transferTestTarget) ApplyMetadata(ctx context.Context, _, _ string, meta storage.FileMetadata) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.metadataCalls++
	t.appliedMeta = meta
	_, t.metaHasDeadline = ctx.Deadline()
	return t.applyMetadataErr
}

type transferHarness struct {
	tasks      *transferTestTaskStore
	migrations *transferTestMigrationStore
	proc       *Processor
	src        *transferTestSource
	tgt        *transferTestTarget
	mig        *db.Migration
	task       *db.Task
}

func newTransferHarness(payload []byte, srcProvider, tgtProvider string) *transferHarness {
	tasks := &transferTestTaskStore{}
	migrations := &transferTestMigrationStore{}
	mig := &db.Migration{
		ID:               "mig-1",
		SourceProvider:   srcProvider,
		TargetProvider:   tgtProvider,
		TargetDir:        "/dest",
		ConflictStrategy: "SKIP",
	}
	proc, err := NewProcessor(Config{
		WorkerID:      "w-transfer-test",
		Tasks:         tasks,
		Migrations:    migrations,
		MaxThreads:    1,
		ProviderSlots: make(chan struct{}, 1),
	})
	if err != nil {
		panic(err)
	}
	return &transferHarness{
		tasks:      tasks,
		migrations: migrations,
		proc:       proc,
		src: &transferTestSource{data: payload},
		tgt: &transferTestTarget{
			files:            make(map[string][]byte),
			verificationMode: storage.VerificationSizeOnly,
		},
		mig: mig,
		task: &db.Task{
			ID:           "task-1",
			MigrationID:  mig.ID,
			ResourceType: "files",
			FilePath:     "/file.txt",
			FileSize:     int64(len(payload)),
			ClaimEpoch:   4,
		},
	}
}

func (h *transferHarness) run() error {
	return h.proc.executeMigrationTransfer(context.Background(), func() {}, h.mig, h.task, h.src, h.tgt, nil)
}

func TestExecuteMigrationTransferRecordsWorkerHashesAndCompletesTask(t *testing.T) {
	payload := []byte("migration transfer payload")
	wantSHA1 := fmt.Sprintf("SHA1:%x", sha1.Sum(payload))
	wantMD5 := fmt.Sprintf("MD5:%x", md5.Sum(payload))

	cases := []struct {
		name             string
		sourceProvider   string
		targetProvider   string
		verificationMode storage.VerificationMode
		targetHashes     map[string]string
		wantHash         string
		wantVerified     bool
	}{
		{
			name:             "same hash algorithm with size-only verification",
			sourceProvider:   "nextcloud",
			targetProvider:   "nextcloud",
			verificationMode: storage.VerificationSizeOnly,
			wantHash:         wantSHA1,
			wantVerified:     true,
		},
		{
			name:             "different target hash algorithm with inline crypto verification",
			sourceProvider:   "nextcloud",
			targetProvider:   "google",
			verificationMode: storage.VerificationCryptographicHash,
			targetHashes:     map[string]string{"/dest/file.txt": wantMD5},
			wantHash:         wantMD5,
			wantVerified:     true,
		},
		{
			name:             "inline crypto verification mismatch leaves task unverified for verifier daemon",
			sourceProvider:   "nextcloud",
			targetProvider:   "google",
			verificationMode: storage.VerificationCryptographicHash,
			targetHashes:     map[string]string{"/dest/file.txt": "MD5:0000"},
			wantHash:         wantMD5,
			wantVerified:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTransferHarness(payload, tc.sourceProvider, tc.targetProvider)
			h.tgt.hashes = tc.targetHashes
			h.tgt.verificationMode = tc.verificationMode

			if err := h.run(); err != nil {
				t.Fatalf("executeMigrationTransfer() error = %v", err)
			}

			if len(h.tasks.statuses) != 1 || h.tasks.statuses[0] != "RUNNING" {
				t.Fatalf("status updates = %v, want [RUNNING]", h.tasks.statuses)
			}
			if h.tasks.resolvedTargetPath != "/dest/file.txt" || h.tasks.resolvedLease != (db.Lease{ID: "task-1", Epoch: 4}) {
				t.Fatalf("resolved target = (%q, %+v), want (/dest/file.txt, {task-1 4})", h.tasks.resolvedTargetPath, h.tasks.resolvedLease)
			}
			if !h.task.WorkerHash.Valid || h.task.WorkerHash.String != tc.wantHash {
				t.Fatalf("task.WorkerHash = %+v, want %q", h.task.WorkerHash, tc.wantHash)
			}
			if !h.task.TargetHash.Valid || h.task.TargetHash.String != tc.wantHash {
				t.Fatalf("task.TargetHash = %+v, want %q", h.task.TargetHash, tc.wantHash)
			}
			if h.task.ChecksumVerified != tc.wantVerified {
				t.Fatalf("task.ChecksumVerified = %v, want %v", h.task.ChecksumVerified, tc.wantVerified)
			}
			if len(h.migrations.updates) != 1 {
				t.Fatalf("migration progress updates = %d, want 1", len(h.migrations.updates))
			}
			u := h.migrations.updates[0]
			if u.status != "COMPLETED" || u.processed != 1 || u.bytes != int64(len(payload)) || u.workerHash != tc.wantHash || u.checksumVerified != tc.wantVerified {
				t.Fatalf("progress update = %+v", u)
			}
			if h.migrations.liveBytesReset != 1 {
				t.Fatalf("ResetLiveBytes calls = %d, want 1", h.migrations.liveBytesReset)
			}
		})
	}
}

func TestExecuteMigrationTransferMetadataFailureIsNonFatalAndSuppressesUnsupported(t *testing.T) {
	payload := []byte("metadata test payload")
	mtime := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name           string
		applyErr       error
		wantLogMessage bool
	}{
		{
			name:           "generic metadata error is non-fatal and logged",
			applyErr:       errors.New("metadata write rejected"),
			wantLogMessage: true,
		},
		{
			name:           "auth metadata error is non-fatal in migration and logged",
			applyErr:       storage.ErrAuth,
			wantLogMessage: true,
		},
		{
			name:           "unsupported platform error is non-fatal and not logged",
			applyErr:       fmt.Errorf("wrapped: %w", storage.ErrUnsupportedOnPlatform),
			wantLogMessage: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			prevLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})))
			t.Cleanup(func() { slog.SetDefault(prevLogger) })

			h := newTransferHarness(payload, "nextcloud", "dropbox")
			h.src.lastModified = mtime
			h.tgt.applyMetadataErr = tc.applyErr
			h.task.FilePath = "/photo.jpg"

			if err := h.run(); err != nil {
				t.Fatalf("executeMigrationTransfer() error = %v, want non-fatal nil", err)
			}
			if h.tgt.metadataCalls != 1 {
				t.Fatalf("ApplyMetadata calls = %d, want 1", h.tgt.metadataCalls)
			}
			if h.tgt.metaHasDeadline {
				t.Fatalf("ApplyMetadata context unexpectedly had a deadline; migrationMetadataPolicy must run without a timeout")
			}
			if !h.tgt.appliedMeta.ModifiedTime.Equal(mtime) {
				t.Fatalf("applied ModifiedTime = %v, want %v", h.tgt.appliedMeta.ModifiedTime, mtime)
			}
			if h.task.Status != "COMPLETED" {
				t.Fatalf("task.Status = %q, want COMPLETED", h.task.Status)
			}

			logged := logBuf.String()
			hasWarning := strings.Contains(logged, "metadata propagation failed")
			if hasWarning != tc.wantLogMessage {
				t.Fatalf("metadata warning logged = %v (logs=%q), want %v", hasWarning, logged, tc.wantLogMessage)
			}
		})
	}
}

func TestExecuteMigrationTransferPersistsImmichAssetID(t *testing.T) {
	payload := []byte("immich jpeg bytes")
	wantSHA1 := fmt.Sprintf("SHA1:%x", sha1.Sum(payload))

	t.Run("persists target asset ID in task metadata and completes", func(t *testing.T) {
		h := newTransferHarness(payload, "nextcloud", "immich")
		h.mig.TargetDir = "/Albums"
		h.tgt.verificationMode = storage.VerificationCryptographicHash
		h.tgt.hashes = map[string]string{"/Albums/photo.jpg": wantSHA1}
		h.tgt.uploadReceipt = storage.UploadReceipt{TargetResourceID: "asset-42"}
		h.task.ID = "task-immich-1"
		h.task.FilePath = "/photo.jpg"
		h.task.Metadata = json.RawMessage(`{"custom_props":{"immich_filename":"photo.jpg"}}`)
		h.task.ClaimEpoch = 9

		if err := h.run(); err != nil {
			t.Fatalf("executeMigrationTransfer() error = %v", err)
		}

		if h.tasks.metadataLease != (db.Lease{ID: "task-immich-1", Epoch: 9}) {
			t.Fatalf("metadataLease = %+v, want {task-immich-1 9}", h.tasks.metadataLease)
		}
		var persistedMeta storage.FileMetadata
		if err := json.Unmarshal(h.tasks.updatedMetadata, &persistedMeta); err != nil {
			t.Fatalf("Unmarshal(updatedMetadata): %v", err)
		}
		if gotAssetID := persistedMeta.CustomProps["immich_target_asset_id"]; gotAssetID != "asset-42" {
			t.Fatalf("persisted immich_target_asset_id = %q from %s, want asset-42", gotAssetID, string(h.tasks.updatedMetadata))
		}
		if gotFilename := immichFilenameFromMetadata(h.task.Metadata); gotFilename != "photo.jpg" {
			t.Fatalf("immichFilenameFromMetadata = %q, want photo.jpg preserved", gotFilename)
		}
		if !h.task.ChecksumVerified || h.task.WorkerHash.String != wantSHA1 {
			t.Fatalf("task hash/verified = (%q, %v), want (%q, true)", h.task.WorkerHash.String, h.task.ChecksumVerified, wantSHA1)
		}
		if len(h.migrations.updates) != 1 || h.migrations.updates[0].status != "COMPLETED" {
			t.Fatalf("migration updates = %+v, want 1 COMPLETED update", h.migrations.updates)
		}
	})

	t.Run("fails when immich upload returns no target asset ID", func(t *testing.T) {
		h := newTransferHarness(payload, "nextcloud", "immich")
		h.mig.TargetDir = "/Albums"
		h.task.FilePath = "/photo.jpg"

		err := h.run()
		if err == nil || !strings.Contains(err.Error(), "without target asset ID") {
			t.Fatalf("executeMigrationTransfer() error = %v, want missing target asset ID error", err)
		}
		if len(h.tasks.updatedMetadata) != 0 {
			t.Fatalf("UpdateClaimedTaskMetadata unexpectedly called with %s", string(h.tasks.updatedMetadata))
		}
		if len(h.migrations.updates) != 0 {
			t.Fatalf("UpdateMigrationTaskAndProgress unexpectedly called: %+v", h.migrations.updates)
		}
	})
}

func TestExecuteMigrationTransferSkipsReservedTargetPaths(t *testing.T) {
	cases := []struct {
		name       string
		target     string
		filePath   string
		wantStored bool
	}{
		{"sharepoint reserved folder", "sharepoint", "/Forms/report.pdf", false},
		{"onedrive has no reserved forms folder", "onedrive", "/Forms/report.pdf", true},
		{"sharepoint ordinary folder", "sharepoint", "/Reports/report.pdf", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTransferHarness([]byte("payload"), "nextcloud", tc.target)
			h.mig.TargetDir = "/"
			h.task.FilePath = tc.filePath
			if err := h.run(); err != nil {
				t.Fatalf("executeMigrationTransfer() error = %v", err)
			}
			if stored := len(h.tgt.files) == 1; stored != tc.wantStored {
				t.Fatalf("stored = %v (files %v), want %v", stored, h.tgt.files, tc.wantStored)
			}
			if !tc.wantStored && (h.task.Status != "SKIPPED" || !strings.Contains(h.task.ErrorMessage.String, "Reserved on the target")) {
				t.Fatalf("status = %q, message = %q, want a SKIPPED task naming the reserved path", h.task.Status, h.task.ErrorMessage.String)
			}
		})
	}
}
