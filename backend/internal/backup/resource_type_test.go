package backup

import (
	"context"
	"io"
	"slices"
	"testing"
	"time"

	"backend/internal/db"
	"backend/internal/storage"
)

type recordingBackupSource struct {
	*minimalBackupSource
	inspectTypes  []string
	listingTypes  []string
	downloadTypes []string
}

func (s *recordingBackupSource) InspectResource(ctx context.Context, resourceType, p string) (storage.CloudResource, error) {
	s.inspectTypes = append(s.inspectTypes, resourceType)
	return s.minimalBackupSource.InspectResource(ctx, resourceType, p)
}

func (s *recordingBackupSource) GetDirectoryListing(ctx context.Context, resourceType, p string) ([]storage.CloudResource, error) {
	s.listingTypes = append(s.listingTypes, resourceType)
	return s.minimalBackupSource.GetDirectoryListing(ctx, resourceType, p)
}

func (s *recordingBackupSource) StreamDownload(ctx context.Context, resourceType, p string) (io.ReadCloser, error) {
	s.downloadTypes = append(s.downloadTypes, resourceType)
	return s.minimalBackupSource.StreamDownload(ctx, resourceType, p)
}

type recordingBackupTarget struct {
	*minimalBackupTarget
	resourceTypes []string
}

func (t *recordingBackupTarget) GetDirectoryListing(ctx context.Context, resourceType, p string) ([]storage.CloudResource, error) {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	return t.minimalBackupTarget.GetDirectoryListing(ctx, resourceType, p)
}

func (t *recordingBackupTarget) FileExists(ctx context.Context, resourceType, p string) (bool, int64, error) {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	return t.minimalBackupTarget.FileExists(ctx, resourceType, p)
}

func (t *recordingBackupTarget) StreamDownload(ctx context.Context, resourceType, p string) (io.ReadCloser, error) {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	return t.minimalBackupTarget.StreamDownload(ctx, resourceType, p)
}

func (t *recordingBackupTarget) CreateParentDirectories(ctx context.Context, resourceType, p string) error {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	return t.minimalBackupTarget.CreateParentDirectories(ctx, resourceType, p)
}

func (t *recordingBackupTarget) StreamUpload(ctx context.Context, resourceType, p string, r io.Reader, size int64) error {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	return t.minimalBackupTarget.StreamUpload(ctx, resourceType, p, r, size)
}

func (t *recordingBackupTarget) DeleteFile(ctx context.Context, resourceType, p string) error {
	t.resourceTypes = append(t.resourceTypes, resourceType)
	return t.minimalBackupTarget.DeleteFile(ctx, resourceType, p)
}

func TestBackupRunUsesJobResourceTypeForSourceAndFilesForRepository(t *testing.T) {
	now := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
	content := []byte("BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n")

	for _, tc := range []struct {
		name         string
		resourceType string
		wantSource   string
	}{
		{name: "explicit non-files resource type", resourceType: "calendars", wantSource: "calendars"},
		{name: "legacy empty resource type defaults to files", resourceType: "", wantSource: "files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := formatTestJob(1)
			job.SourceProvider = "nextcloud"
			job.TargetProvider = "nextcloud"
			job.ResourceType = tc.resourceType
			job.SelectedPaths = db.StringArray{"/personal"}

			src := &recordingBackupSource{
				minimalBackupSource: &minimalBackupSource{
					resources: map[string]storage.CloudResource{
						"/personal":           {Path: "/personal", Name: "personal", IsDir: true, LastModified: now},
						"/personal/event.ics": {Path: "/personal/event.ics", Name: "event.ics", Size: int64(len(content)), LastModified: now},
					},
					children: map[string][]storage.CloudResource{
						"/personal": {
							{Path: "/personal/event.ics", Name: "event.ics", Size: int64(len(content)), LastModified: now},
						},
					},
					contents: map[string][]byte{
						"/personal/event.ics": content,
					},
				},
			}
			tgt := &recordingBackupTarget{
				minimalBackupTarget: &minimalBackupTarget{files: map[string][]byte{}},
			}

			run := &db.BackupRun{ID: "run-1", Generation: 1, State: "SCANNING"}
			store := newInMemoryBoxBackupStore(job, run)
			coord := mustNewTestCoordinator(t, Config{
				Store: store,
				ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
					return src, tgt, nil
				},
			})

			worked, err := coord.PollOnce(context.Background())
			if err != nil || !worked {
				t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
			}
			if run.State != "COMPLETED" {
				t.Fatalf("run.State = %q (error %v), want COMPLETED", run.State, run.ErrorCode)
			}

			if len(src.inspectTypes) == 0 || len(src.listingTypes) == 0 || len(src.downloadTypes) == 0 {
				t.Fatalf("expected source reads, got inspect=%v listing=%v download=%v", src.inspectTypes, src.listingTypes, src.downloadTypes)
			}
			for _, got := range slices.Concat(src.inspectTypes, src.listingTypes, src.downloadTypes) {
				if got != tc.wantSource {
					t.Errorf("source called with resourceType=%q, want %q", got, tc.wantSource)
				}
			}
			if len(tgt.resourceTypes) == 0 {
				t.Fatal("expected repository target calls")
			}
			for _, got := range tgt.resourceTypes {
				if got != "files" {
					t.Errorf("repository target called with resourceType=%q, want %q", got, "files")
				}
			}
		})
	}
}

type stubChangeDetector struct {
	calls int
}

func (d *stubChangeDetector) Reusable(_ context.Context, _ sourceInspector, _ string, item scannedFile, previous map[string]db.BackupSnapshotCatalogItem) (db.BackupSnapshotCatalogItem, bool) {
	d.calls++
	prev, ok := previous[item.relativePath]
	return prev, ok
}

type incrementalBackupStore struct {
	*inMemoryBoxBackupStore
	prevSnapshotID string
	prevCatalog    map[string]db.BackupSnapshotCatalogItem
}

func (s *incrementalBackupStore) GetLatestValidBackupSnapshotIDContext(context.Context, string) (string, error) {
	return s.prevSnapshotID, nil
}

func (s *incrementalBackupStore) GetBackupSnapshotFileCatalogContext(context.Context, string) (map[string]db.BackupSnapshotCatalogItem, error) {
	return s.prevCatalog, nil
}

func TestBackupChangeDetectionIsSeparatedFromRun(t *testing.T) {
	now := time.Date(2026, 4, 15, 10, 0, 0, 0, time.UTC)
	content := []byte("immutable message payload")

	job := formatTestJob(1)
	job.SourceProvider = "nextcloud"
	job.TargetProvider = "nextcloud"
	job.ResourceType = "files"
	job.SelectedPaths = db.StringArray{"/docs/msg.txt"}

	src := &recordingBackupSource{
		minimalBackupSource: &minimalBackupSource{
			resources: map[string]storage.CloudResource{
				"/docs/msg.txt": {Path: "/docs/msg.txt", Name: "msg.txt", Size: int64(len(content)), LastModified: now},
			},
			contents: map[string][]byte{
				"/docs/msg.txt": content,
			},
		},
	}
	tgt := &recordingBackupTarget{
		minimalBackupTarget: &minimalBackupTarget{files: map[string][]byte{}},
	}

	baseStore := newInMemoryBoxBackupStore(job, &db.BackupRun{ID: "run-1", Generation: 1, State: "SCANNING"})
	store := &incrementalBackupStore{inMemoryBoxBackupStore: baseStore}
	coord := mustNewTestCoordinator(t, Config{
		Store: store,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return src, tgt, nil
		},
	})
	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("run 1 PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}

	// Capture run 1's snapshot item so run 2 has a previous catalog to check against.
	var snapID string
	var prevItem db.BatchSnapshotItem
	for id, items := range baseStore.items {
		snapID = id
		prevItem = items[0]
	}
	var hash [32]byte
	copy(hash[:], prevItem.FileSHA256)
	store.prevSnapshotID = snapID
	store.prevCatalog = map[string]db.BackupSnapshotCatalogItem{
		prevItem.RelativePath: {
			RelativePath: prevItem.RelativePath,
			SizeBytes:    prevItem.SizeBytes,
			Mtime:        prevItem.Mtime,
			FileSHA256:   hash,
			BlockIDs:     prevItem.BlockIDs,
		},
	}

	// Run 2: clear mtime so fileChangeDetector would NOT reuse the item, and
	// plug in a custom changeDetector that reuses by path without calling
	// InspectResource.
	src.resources["/docs/msg.txt"] = storage.CloudResource{Path: "/docs/msg.txt", Name: "msg.txt", Size: int64(len(content))}
	src.inspectTypes = nil
	src.downloadTypes = nil

	run2 := &db.BackupRun{ID: "run-2", Generation: 2, State: "SCANNING"}
	baseStore.run, baseStore.runClaimed = run2, false
	detector := &stubChangeDetector{}
	coord.changeDetectors = func(string) changeDetector { return detector }

	worked, err := coord.PollOnce(context.Background())
	if err != nil || !worked {
		t.Fatalf("run 2 PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if run2.State != "COMPLETED" {
		t.Fatalf("run2.State = %q (error %v), want COMPLETED", run2.State, run2.ErrorCode)
	}
	if detector.calls != 1 {
		t.Fatalf("custom changeDetector calls = %d, want 1", detector.calls)
	}
	if len(src.downloadTypes) != 0 {
		t.Fatalf("StreamDownload called %d times, want 0 when detector reuses item", len(src.downloadTypes))
	}
	// Only the initial scan InspectResource should have run, not a per-item reuse InspectResource.
	if len(src.inspectTypes) != 1 {
		t.Fatalf("InspectResource called %d times, want 1 (scan only)", len(src.inspectTypes))
	}
}
