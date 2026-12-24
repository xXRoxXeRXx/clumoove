package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	"backend/internal/db"
	"backend/internal/restore"
	"backend/internal/storage"
)

const (
	formatTestRepositoryID   = "11111111-2222-3333-4444-555555555555"
	formatTestRepositoryRoot = "/backup/.clumoove-backup/" + formatTestRepositoryID
	formatTestMarkerPath     = formatTestRepositoryRoot + "/format-v1.json"
	formatTestMarker         = `{"repository_id":"11111111-2222-3333-4444-555555555555","format_version":1,"block_size":4194304,"target_pack_size":67108864,"compression":"none"}` + "\n"
)

// v1PackBytes spells out the v1 wire format independently of backuprepo, so a
// change to the stored bytes cannot go unnoticed.
func v1PackBytes(blocks ...string) []byte {
	pack := []byte("CLMPACK1\x00\x01\x00\x00\x00\x00\x00\x00")
	for _, block := range blocks {
		hash := sha256.Sum256([]byte(block))
		pack = append(pack, hash[:]...)
		pack = append(pack, 0, 0, 0, byte(len(block)))
		pack = append(pack, block...)
	}
	dataEnd := len(pack)
	pack = append(pack, "CLMEND01"...)
	pack = append(pack, 0, 0, 0, byte(len(blocks)))
	return append(pack, 0, 0, 0, 0, 0, 0, byte(dataEnd>>8), byte(dataEnd))
}

// storePack places pack bytes at their content-addressed path in the target.
func storePack(target *minimalBackupTarget, id string, data []byte) db.BackupPack {
	hash := sha256.Sum256(data)
	remotePath := formatTestRepositoryRoot + "/packs/" + hex.EncodeToString(hash[:]) + ".pack"
	target.files[remotePath] = data
	return db.BackupPack{ID: id, RemotePath: remotePath, SHA256: hash[:], SizeBytes: int64(len(data)), State: "READY"}
}

func formatTestJob(version int) *db.BackupJob {
	return &db.BackupJob{
		ID: "job-1", UserID: "user-1", SourceProvider: "nextcloud", TargetProvider: "nextcloud",
		SourceURL: "https://source.example.test", TargetURL: "https://target.example.test",
		SelectedPaths: db.StringArray{"/note.txt"}, TargetDir: "/backup",
		RepositoryID: formatTestRepositoryID, RepositoryRoot: formatTestRepositoryRoot,
		FormatVersion: version, RetentionCount: 7,
	}
}

func TestV1BackupRunWritesUnchangedMarkerAndPack(t *testing.T) {
	note := storage.CloudResource{Path: "/note.txt", Size: 4, LastModified: time.Date(2026, 4, 10, 9, 30, 0, 0, time.UTC)}
	source := &minimalBackupSource{
		resources: map[string]storage.CloudResource{"/note.txt": note},
		contents:  map[string][]byte{"/note.txt": []byte("note")},
	}
	target := &minimalBackupTarget{files: map[string][]byte{}}
	run := &db.BackupRun{ID: "run-1", Generation: 1, State: "SCANNING"}
	coord := mustNewTestCoordinator(t, Config{
		Store: newInMemoryBoxBackupStore(formatTestJob(1), run),
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			return source, target, nil
		},
	})

	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}

	if run.State != "COMPLETED" {
		t.Fatalf("run = (%q, %q), want COMPLETED", run.State, run.ErrorCode.String)
	}
	if got := string(target.files[formatTestMarkerPath]); got != formatTestMarker {
		t.Errorf("marker = %q, want %q", got, formatTestMarker)
	}
	want := v1PackBytes("note")
	packPath := fmt.Sprintf("%s/packs/%x.pack", formatTestRepositoryRoot, sha256.Sum256(want))
	if got := target.files[packPath]; !bytes.Equal(got, want) {
		t.Errorf("pack at %s = %x, want %x", packPath, got, want)
	}
	if len(target.files) != 2 {
		t.Errorf("target holds %d files, want only the marker and one pack", len(target.files))
	}
}

func TestUnknownFormatVersionStopsBackupRunBeforeTouchingProviders(t *testing.T) {
	for _, version := range []int{0, 99} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			run := &db.BackupRun{ID: "run-1", Generation: 1, State: "SCANNING"}
			coord := mustNewTestCoordinator(t, Config{
				Store: newInMemoryBoxBackupStore(formatTestJob(version), run),
				ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
					t.Error("providers were opened for an unknown repository format")
					return nil, nil, context.Canceled
				},
			})

			if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
				t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
			}

			if run.State != "FAILED" || run.ErrorCode.String != "BACKUP_REPOSITORY_FORMAT_UNSUPPORTED" {
				t.Fatalf("run = (%q, %q), want FAILED with BACKUP_REPOSITORY_FORMAT_UNSUPPORTED", run.State, run.ErrorCode.String)
			}
		})
	}
}

// maintenanceStore serves one maintenance claim for one job. Marking a pack or
// verify target as damaged is recorded, so tests can assert that it never
// happened.
type maintenanceStore struct {
	stubStore
	job         *db.BackupJob
	maintenance *db.BackupMaintenance
	packs       []db.BackupPack
	liveBlocks  []db.BackupLiveBlock

	retryCode    string
	completed    bool
	damaged      []string
	checked      []string
	deletedPacks []string
	jobDeleted   bool
	replacement  []db.BackupPackBlock
}

func (s *maintenanceStore) RecoverStaleBackupRunsContext(context.Context) (int, error) { return 0, nil }
func (s *maintenanceStore) ClaimNextQueuedBackupRunContext(context.Context) (*db.BackupJob, *db.BackupRun, error) {
	return nil, nil, nil
}
func (s *maintenanceStore) ClaimNextBackupMaintenanceForWorkerContext(context.Context, string) (*db.BackupMaintenance, error) {
	return s.maintenance, nil
}
func (s *maintenanceStore) GetBackupJobForOwnerContext(context.Context, string, string) (*db.BackupJob, error) {
	return s.job, nil
}
func (s *maintenanceStore) RetryBackupMaintenanceContext(_ context.Context, _ db.Lease, code string) error {
	s.retryCode = code
	return nil
}
func (s *maintenanceStore) RenewBackupMaintenanceContext(context.Context, db.Lease) (bool, error) {
	return true, nil
}
func (s *maintenanceStore) CompleteBackupMaintenanceContext(context.Context, db.Lease) error {
	s.completed = true
	return nil
}
func (s *maintenanceStore) SnapshotBackupVerifyTargetsContext(context.Context, db.Lease, string) error {
	return nil
}
func (s *maintenanceStore) ClaimNextBackupVerifyTargetContext(context.Context, string, string) (*db.BackupVerifyTarget, error) {
	if len(s.packs) == 0 {
		return nil, nil
	}
	pack := s.packs[0]
	s.packs = s.packs[1:]
	return &db.BackupVerifyTarget{ID: "check-" + pack.ID, PackID: sql.NullString{String: pack.ID, Valid: true}, RemotePath: pack.RemotePath, SHA256: pack.SHA256, SizeBytes: pack.SizeBytes, ClaimEpoch: 1}, nil
}
func (s *maintenanceStore) IsBackupMaintenanceCancellingContext(context.Context, string) (bool, error) {
	return false, nil
}
func (s *maintenanceStore) CompleteBackupVerifyTargetContext(context.Context, db.Lease, bool, int64, int64) (string, error) {
	return "COMPLETED", nil
}
func (s *maintenanceStore) MarkBackupVerifyTargetReadContext(context.Context, db.Lease, int64) error {
	return nil
}
func (s *maintenanceStore) MarkBackupVerifyTargetDamagedContext(context.Context, db.Lease) error {
	return nil
}
func (s *maintenanceStore) AdvanceBackupVerifyCursorContext(context.Context, db.Lease, string) error {
	return nil
}
func (s *maintenanceStore) AddBackupVerifyProcessedBytesContext(context.Context, db.Lease, int64) error {
	return nil
}
func (s *maintenanceStore) CompleteBackupVerifyContext(context.Context, db.Lease) (bool, error) {
	return true, nil
}
func (s *maintenanceStore) MarkBackupPacksCheckedContext(_ context.Context, _ string, ids []string) error {
	s.checked = append(s.checked, ids...)
	return nil
}
func (s *maintenanceStore) MarkBackupPackDamagedContext(_ context.Context, _, id string) error {
	s.damaged = append(s.damaged, id)
	return nil
}
func (s *maintenanceStore) FindBackupCompactionCandidateContext(context.Context, string) (*db.BackupPack, error) {
	if len(s.packs) == 0 {
		return nil, nil
	}
	return &s.packs[0], nil
}
func (s *maintenanceStore) ListBackupLiveBlocksContext(context.Context, string, string) ([]db.BackupLiveBlock, error) {
	return s.liveBlocks, nil
}
func (s *maintenanceStore) ReplaceBackupPackLocatorsContext(_ context.Context, _, _, _ string, _ []byte, _ int64, blocks []db.BackupPackBlock, _ []string) (string, error) {
	s.replacement = blocks
	return "replacement", nil
}
func (s *maintenanceStore) ListBackupReclaimablePacksContext(context.Context, string, int) ([]db.BackupPack, error) {
	return append([]db.BackupPack(nil), s.packs...), nil
}
func (s *maintenanceStore) ListBackupPacksForDeletionContext(context.Context, string, int) ([]db.BackupPack, error) {
	return append([]db.BackupPack(nil), s.packs...), nil
}
func (s *maintenanceStore) MarkBackupPackDeletePendingContext(context.Context, db.Lease, string, string) (bool, error) {
	return true, nil
}
func (s *maintenanceStore) MarkBackupPackDeletedContext(_ context.Context, _, id string) error {
	s.deletedPacks = append(s.deletedPacks, id)
	s.packs = nil
	return nil
}
func (s *maintenanceStore) HasBackupPacksContext(context.Context, string) (bool, error) {
	return len(s.packs) > 0, nil
}
func (s *maintenanceStore) DeleteBackupJobAfterRepositoryCleanupContext(context.Context, string) (bool, error) {
	s.jobDeleted = true
	return true, nil
}

func pollMaintenanceOnce(t *testing.T, store *maintenanceStore, factory ProviderFactoryFunc) {
	t.Helper()
	readers, err := restore.NewPackReaderLimiter(1)
	if err != nil {
		t.Fatal(err)
	}
	coord := mustNewTestCoordinator(t, Config{Store: store, PackReaders: readers, ProviderFactory: factory})
	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
}

func targetOnly(target TargetProvider) ProviderFactoryFunc {
	return func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
		return &minimalBackupSource{}, target, nil
	}
}

func TestUnknownFormatVersionStopsMaintenanceWithoutMarkingDamage(t *testing.T) {
	for _, kind := range []string{"VERIFY", "RETENTION", "COMPACTION", "DELETE_REPOSITORY"} {
		t.Run(kind, func(t *testing.T) {
			// The stored pack is valid v1 data: the recorded version decides, and
			// the contents must not be used to guess another format.
			target := &minimalBackupTarget{files: map[string][]byte{formatTestMarkerPath: []byte(formatTestMarker)}}
			pack := storePack(target, "pack-1", v1PackBytes("note"))
			store := &maintenanceStore{
				job:         formatTestJob(99),
				maintenance: &db.BackupMaintenance{ID: "maintenance-1", Kind: kind, VerifyMode: sql.NullString{String: db.BackupVerifyFull, Valid: true}},
				packs:       []db.BackupPack{pack},
			}

			pollMaintenanceOnce(t, store, targetOnly(target))

			if store.retryCode != "BACKUP_REPOSITORY_FORMAT_UNSUPPORTED" || store.completed {
				t.Errorf("maintenance = (code %q, completed %v), want BACKUP_REPOSITORY_FORMAT_UNSUPPORTED", store.retryCode, store.completed)
			}
			if len(store.damaged) != 0 || len(store.deletedPacks) != 0 || store.jobDeleted {
				t.Errorf("damaged=%v deleted=%v job deleted=%v, want the catalog untouched", store.damaged, store.deletedPacks, store.jobDeleted)
			}
			if len(target.files) != 2 {
				t.Errorf("target holds %d files, want the marker and pack untouched", len(target.files))
			}
		})
	}
}

func TestV1RepositoryCheckReadsPacksAndDetectsDamage(t *testing.T) {
	target := &minimalBackupTarget{files: map[string][]byte{}}
	intact := storePack(target, "intact", v1PackBytes("intact"))
	changed := storePack(target, "changed", v1PackBytes("changed"))
	target.files[changed.RemotePath] = v1PackBytes("CHANGED")
	store := &maintenanceStore{
		job:         formatTestJob(1),
		maintenance: &db.BackupMaintenance{ID: "maintenance-1", Kind: "VERIFY", VerifyMode: sql.NullString{String: db.BackupVerifyFull, Valid: true}},
		packs:       []db.BackupPack{intact, changed},
	}

	pollMaintenanceOnce(t, store, targetOnly(target))

	if !store.completed {
		t.Fatalf("repository check did not complete: %q", store.retryCode)
	}
	if fmt.Sprint(store.checked) != "[intact]" || fmt.Sprint(store.damaged) != "[changed]" {
		t.Errorf("checked=%v damaged=%v, want [intact] and [changed]", store.checked, store.damaged)
	}
}

func TestV1CompactionKeepsOnlyLiveBlocks(t *testing.T) {
	target := &minimalBackupTarget{files: map[string][]byte{}}
	pack := storePack(target, "pack-1", v1PackBytes("dead", "alive"))
	liveHash := sha256.Sum256([]byte("alive"))
	store := &maintenanceStore{
		job:         formatTestJob(1),
		maintenance: &db.BackupMaintenance{ID: "maintenance-1", Kind: "COMPACTION"},
		packs:       []db.BackupPack{pack},
		liveBlocks:  []db.BackupLiveBlock{{ID: "block-1", Hash: liveHash[:], Size: 5}},
	}

	pollMaintenanceOnce(t, store, targetOnly(target))

	if !store.completed {
		t.Fatalf("compaction did not complete: %q", store.retryCode)
	}
	want := v1PackBytes("alive")
	packPath := fmt.Sprintf("%s/packs/%x.pack", formatTestRepositoryRoot, sha256.Sum256(want))
	if got := target.files[packPath]; !bytes.Equal(got, want) || len(target.files) != 1 {
		t.Errorf("target = %d files with replacement %x, want only %x", len(target.files), got, want)
	}
	if len(store.replacement) != 1 || store.replacement[0].PayloadOffset != 16+32+4 || store.replacement[0].PayloadLength != 5 {
		t.Errorf("replacement locators = %+v, want one 5-byte block at offset 52", store.replacement)
	}
}

func TestV1RepositoryDeletionRemovesPacksAndMarker(t *testing.T) {
	target := &minimalBackupTarget{files: map[string][]byte{formatTestMarkerPath: []byte(formatTestMarker)}}
	pack := storePack(target, "pack-1", v1PackBytes("note"))
	store := &maintenanceStore{
		job:         formatTestJob(1),
		maintenance: &db.BackupMaintenance{ID: "maintenance-1", Kind: "DELETE_REPOSITORY"},
		packs:       []db.BackupPack{pack},
	}

	pollMaintenanceOnce(t, store, targetOnly(target))

	if !store.completed || !store.jobDeleted || len(target.files) != 0 {
		t.Errorf("completed=%v (%q) job deleted=%v files left=%d, want everything removed", store.completed, store.retryCode, store.jobDeleted, len(target.files))
	}
}

// packInUseStore has a pack that a restore from an import reads.
type packInUseStore struct{ *maintenanceStore }

func (packInUseStore) ListBackupPacksForDeletionContext(context.Context, string, int) ([]db.BackupPack, error) {
	return nil, nil
}

func TestRepositoryDeletionWaitsForPacksInUse(t *testing.T) {
	target := &minimalBackupTarget{files: map[string][]byte{formatTestMarkerPath: []byte(formatTestMarker)}}
	pack := storePack(target, "pack-1", v1PackBytes("note"))
	store := &maintenanceStore{
		job:         formatTestJob(1),
		maintenance: &db.BackupMaintenance{ID: "maintenance-1", Kind: "DELETE_REPOSITORY"},
		packs:       []db.BackupPack{pack},
	}
	coord := mustNewTestCoordinator(t, Config{Store: packInUseStore{store}, ProviderFactory: targetOnly(target)})
	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
	if store.jobDeleted || len(target.files) != 2 {
		t.Errorf("job deleted=%v files left=%d, want the marker and the pack untouched", store.jobDeleted, len(target.files))
	}
}
