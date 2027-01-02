package restore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"io"
	"testing"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/db"
	"backend/internal/storage"
)

type recordingRepoSource struct {
	packs         map[string][]byte
	resourceTypes []string
}

func (r *recordingRepoSource) Close() error                       { return nil }
func (r *recordingRepoSource) Connect(context.Context) (bool, error) { return true, nil }
func (r *recordingRepoSource) StreamDownload(_ context.Context, resourceType, p string) (io.ReadCloser, error) {
	r.resourceTypes = append(r.resourceTypes, resourceType)
	return io.NopCloser(bytes.NewReader(r.packs[p])), nil
}

type recordingRestoreTarget struct {
	existing      map[string]storage.CloudResource
	listings      map[string][]storage.CloudResource
	uploaded      map[string][]byte
	resourceTypes []string
}

func (t *recordingRestoreTarget) Close() error                       { return nil }
func (t *recordingRestoreTarget) Connect(context.Context) (bool, error) { return true, nil }
func (t *recordingRestoreTarget) FileExists(_ context.Context, resourceType, p string) (bool, int64, error) {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	res, ok := t.existing[p]
	return ok, res.Size, nil
}
func (t *recordingRestoreTarget) InspectResource(_ context.Context, resourceType, p string) (storage.CloudResource, error) {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	res, ok := t.existing[p]
	if !ok {
		return storage.CloudResource{}, storage.ErrNotFound
	}
	return res, nil
}
func (t *recordingRestoreTarget) GetDirectoryListing(_ context.Context, resourceType, p string) ([]storage.CloudResource, error) {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	return t.listings[p], nil
}
func (t *recordingRestoreTarget) CreateParentDirectories(_ context.Context, resourceType, _ string) error {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	return nil
}
func (t *recordingRestoreTarget) CreateDirectory(_ context.Context, resourceType, _ string) error {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	return nil
}
func (t *recordingRestoreTarget) DeleteFile(_ context.Context, resourceType, _ string) error {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	return nil
}
func (t *recordingRestoreTarget) RenameFile(_ context.Context, resourceType, _, _ string) error {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	return nil
}
func (t *recordingRestoreTarget) StreamUpload(_ context.Context, resourceType, p string, r io.Reader, _ int64) error {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if t.uploaded == nil {
		t.uploaded = map[string][]byte{}
	}
	if t.existing == nil {
		t.existing = map[string]storage.CloudResource{}
	}
	t.uploaded[p] = data
	t.existing[p] = storage.CloudResource{Path: p, Size: int64(len(data))}
	return nil
}
func (t *recordingRestoreTarget) StreamUploadChunked(ctx context.Context, resourceType, p string, r io.Reader, size int64, _ chan<- int64) error {
	return t.StreamUpload(ctx, resourceType, p, r, size)
}
func (t *recordingRestoreTarget) GetFileHash(_ context.Context, resourceType, _ string) (string, error) {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	return "", storage.ErrHashNotSupported
}
func (t *recordingRestoreTarget) SupportsAtomicRename() bool { return false }
func (t *recordingRestoreTarget) VerificationMode() storage.VerificationMode {
	return storage.VerificationSizeOnly
}

func TestRestorePreviewUsesJobResourceTypeForTarget(t *testing.T) {
	for _, tc := range []struct {
		name         string
		resourceType string
		wantTarget   string
	}{
		{name: "explicit non-files resource type", resourceType: "calendars", wantTarget: "calendars"},
		{name: "legacy empty resource type defaults to files", resourceType: "", wantTarget: "files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &recordingRestoreTarget{
				existing: map[string]storage.CloudResource{
					"/restored": {Path: "/restored", Name: "restored", IsDir: true},
				},
				listings: map[string][]storage.CloudResource{
					"/restored": {},
				},
			}
			coord := mustNewTestCoordinator(t, Config{
				Store:         &inMemoryBoxRestoreStore{},
				EncryptionKey: encryptedTestSecret,
				PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (PreviewTargetClient, error) {
					return target, nil
				},
			})
			preview := &db.RestorePreview{
				ID:                      "preview-1",
				UserID:                  "user-1",
				BackupJobID:             "job-1",
				BackupSnapshotID:        "snap-1",
				ResourceType:            tc.resourceType,
				TargetProvider:          "local",
				TargetURL:               "local:///",
				TargetRoot:              "/restored",
				ConflictStrategy:        "SKIP",
				TargetPasswordEncrypted: sql.NullString{},
			}
			items := []db.RestorePreviewItem{
				{RelativePath: "personal/event.ics", SizeBytes: 12, State: "AVAILABLE"},
			}

			stats, err := coord.previewTargetWithItems(context.Background(), preview, items)
			if err != nil {
				t.Fatalf("previewTargetWithItems() error = %v", err)
			}
			if stats.Files != 1 {
				t.Fatalf("stats.Files = %d, want 1", stats.Files)
			}
			if len(target.resourceTypes) == 0 {
				t.Fatal("expected target calls during preview")
			}
			for _, got := range target.resourceTypes {
				if got != tc.wantTarget {
					t.Errorf("preview target called with resourceType=%q, want %q", got, tc.wantTarget)
				}
			}
		})
	}
}

func TestRestoreItemUsesJobResourceTypeForTargetAndFilesForRepository(t *testing.T) {
	payload := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nEND:VCALENDAR\r\n")
	payloadHash := sha256.Sum256(payload)
	format, err := backuprepo.FormatForVersion(1)
	if err != nil {
		t.Fatal(err)
	}
	storedBlock, err := format.SealBlock(backuprepo.Entry{Hash: payloadHash, Data: payload}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var packBuf bytes.Buffer
	packInfo, err := format.EncodePack(&packBuf, []backuprepo.StoredBlock{storedBlock})
	if err != nil {
		t.Fatal(err)
	}
	var blockOffset int64
	if _, err := format.ValidatePack(bytes.NewReader(packBuf.Bytes()), packInfo.ID, func(offset int64, _ backuprepo.StoredBlock) error {
		blockOffset = offset
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name         string
		resourceType string
		wantTarget   string
	}{
		{name: "explicit non-files resource type", resourceType: "calendars", wantTarget: "calendars"},
		{name: "legacy empty resource type defaults to files", resourceType: "", wantTarget: "files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &recordingRepoSource{
				packs: map[string][]byte{
					"/repo/packs/p1.pack": packBuf.Bytes(),
				},
			}
			target := &recordingRestoreTarget{
				existing: map[string]storage.CloudResource{},
				uploaded: map[string][]byte{},
			}
			store := &inMemoryBoxRestoreStore{
				runTarget: &db.RestoreRunTargetConnection{
					BackupJobID:      "job-1",
					ResourceType:     tc.resourceType,
					TargetProvider:   "local",
					TargetURL:        "local:///",
					TargetRoot:       "/restored",
					ConflictStrategy: "SKIP",
				},
				repoConn: &db.BackupRepositoryConnection{
					BackupJobID:   "job-1",
					FormatVersion: 1,
					RepositoryID:  "repo-1",
					UserID:        "user-1",
					Provider:      "local",
					URL:           "local:///",
				},
				blocks: []db.RestoreItemBlock{
					{
						Ordinal:       0,
						PackPath:      "/repo/packs/p1.pack",
						PackSHA256:    packInfo.ID[:],
						PackSizeBytes: packInfo.Size,
						PayloadOffset: blockOffset,
						PayloadLength: len(storedBlock.Payload),
						BlockSHA256:   payloadHash[:],
						PlaintextSize: len(payload),
					},
				},
			}
			coord := mustNewTestCoordinator(t, Config{
				Store:         store,
				EncryptionKey: encryptedTestSecret,
				RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RepositorySource, error) {
					return repo, nil
				},
				RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
					return target, nil
				},
			})

			item := &db.RestoreItem{
				ID:                   "item-1",
				RestoreRunID:         "run-1",
				SnapshotRelativePath: "personal/event.ics",
				IsDir:                false,
				SizeBytes:            int64(len(payload)),
				FileSHA256:           payloadHash[:],
				SourceMTime:          sql.NullTime{Time: time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC), Valid: true},
				TargetPath:           "/restored/personal/event.ics",
				ClaimEpoch:           1,
			}

			if err := coord.restoreItem(context.Background(), item); err != nil {
				t.Fatalf("restoreItem() error = %v", err)
			}
			if !bytes.Equal(target.uploaded["/restored/personal/event.ics"], payload) {
				t.Fatalf("uploaded payload mismatch: got %q", target.uploaded["/restored/personal/event.ics"])
			}
			if len(repo.resourceTypes) == 0 {
				t.Fatal("expected repository reads")
			}
			for _, got := range repo.resourceTypes {
				if got != "files" {
					t.Errorf("repository called with resourceType=%q, want %q", got, "files")
				}
			}
			if len(target.resourceTypes) == 0 {
				t.Fatal("expected restore target writes")
			}
			for _, got := range target.resourceTypes {
				if got != tc.wantTarget {
					t.Errorf("restore target called with resourceType=%q, want %q", got, tc.wantTarget)
				}
			}
		})
	}
}
