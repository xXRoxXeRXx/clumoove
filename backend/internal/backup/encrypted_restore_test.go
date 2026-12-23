package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"backend/internal/backuprepo"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/restore"
	"backend/internal/storage"

	"github.com/lib/pq"
)

// restoreTestInstallation is a deployed schema with one user and one backup job
// that real backup and restore workers process.
type restoreTestInstallation struct {
	*sql.DB
	t             *testing.T
	secret        string
	userID, jobID string
	source        *minimalBackupSource
	repository    *minimalBackupTarget
	target        *boxTestServer
}

// metadataTarget accepts metadata, so that a complete restore has no warnings.
type metadataTarget struct{ *storage.BoxProvider }

func (metadataTarget) ApplyMetadata(context.Context, string, string, storage.FileMetadata) error {
	return nil
}

func newRestoreTestInstallation(t *testing.T, formatVersion int) *restoreTestInstallation {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping backup and restore integration test")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schemaName := fmt.Sprintf("restore_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schemaName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schemaName + " CASCADE") })
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schemaName)
	parsed.RawQuery = query.Encode()
	schema, err := os.ReadFile(filepath.Join("..", "..", "..", "db", "schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	bootstrap, err := sql.Open("postgres", parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	defer bootstrap.Close()
	if _, err := bootstrap.Exec(string(schema)); err != nil {
		t.Fatalf("load schema.sql: %v", err)
	}
	database, err := db.InitDB(parsed.String(), db.DefaultMaxConns)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	i := &restoreTestInstallation{
		DB: database, t: t, secret: "the first encryption secret of 32+ bytes",
		source:     &minimalBackupSource{resources: map[string]storage.CloudResource{}, contents: map[string][]byte{}},
		repository: &minimalBackupTarget{files: map[string][]byte{}},
		target:     newBoxTestServer("target-token"),
	}
	t.Cleanup(i.target.close)
	i.scan(`INSERT INTO users (email, password_hash, display_name) VALUES ($1, 'hash', 'Restore Test') RETURNING id`, []any{schemaName + "@example.test"}, &i.userID)
	endpoint := func(name string) db.BackupConnectionSnapshot {
		snapshot := db.BackupConnectionSnapshot{Provider: "nextcloud", URL: "https://" + name + ".example.test", PasswordEncrypted: i.password()}
		i.scan(`INSERT INTO connection_profiles (user_id, name, provider) VALUES ($1, $2, 'nextcloud') RETURNING id`, []any{i.userID, name}, &snapshot.ProfileID)
		return snapshot
	}
	if i.jobID, err = db.NewBackupAPIStore(database).CreateBackupJobContext(context.Background(), db.CreateBackupJobParams{
		UserID: i.userID, Source: endpoint("source"), Target: endpoint("target"), SelectedPaths: db.StringArray{}, TargetDir: "/backup",
		CronExpression: "0 * * * *", Timezone: "UTC", RetentionCount: 7, Threads: 1, NextRun: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if formatVersion == 2 {
		var repositoryID string
		i.scan(`SELECT repository_id FROM backup_jobs WHERE id = $1`, []any{i.jobID}, &repositoryID)
		keys, err := backuprepo.GenerateKeyPair(repositoryID, []byte(encryptedTestPassphrase))
		if err != nil {
			t.Fatal(err)
		}
		// No API creates an encrypted job yet.
		i.exec(`UPDATE backup_jobs SET format_version = 2, encryption_public_key = $2, encrypted_private_key = $3, private_key_salt = $4,
			private_key_kdf_time = $5, private_key_kdf_memory_kib = $6, private_key_kdf_threads = $7 WHERE id = $1`,
			i.jobID, keys.PublicKey, keys.Private.Ciphertext, keys.Private.Salt, keys.Private.KDF.Time, keys.Private.KDF.MemoryKiB, keys.Private.KDF.Threads)
	}
	return i
}

func (i *restoreTestInstallation) exec(query string, args ...any) {
	i.t.Helper()
	if _, err := i.Exec(query, args...); err != nil {
		i.t.Fatal(err)
	}
}

func (i *restoreTestInstallation) scan(query string, args []any, destinations ...any) {
	i.t.Helper()
	if err := i.QueryRow(query, args...).Scan(destinations...); err != nil {
		i.t.Fatalf("%s: %v", query, err)
	}
}

func (i *restoreTestInstallation) password() string {
	i.t.Helper()
	encrypted, err := crypto.EncryptWithDomain("password", i.secret, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		i.t.Fatal(err)
	}
	return encrypted
}

// backUp adds a file to the source and runs the backup job.
func (i *restoreTestInstallation) backUp(name string, content []byte) {
	i.t.Helper()
	ctx, store := context.Background(), db.NewBackupStore(i.DB)
	i.source.resources["/"+name] = storage.CloudResource{Path: "/" + name, Size: int64(len(content)), LastModified: time.Date(2026, 4, 10, 9, 30, 0, 0, time.UTC)}
	i.source.contents["/"+name] = content
	i.exec(`UPDATE backup_jobs SET selected_paths = selected_paths || to_jsonb($2::text) WHERE id = $1`, i.jobID, "/"+name)
	if _, err := store.ClaimBackupJobPassContext(ctx, i.jobID, "manual", nil); err != nil {
		i.t.Fatal(err)
	}
	coord := mustNewTestCoordinator(i.t, Config{Store: store, ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
		return i.source, i.repository, nil
	}})
	for range 5 {
		if _, err := coord.PollOnce(ctx); err != nil {
			i.t.Fatal(err)
		}
		var state, code string
		i.scan(`SELECT state, COALESCE(error_code, '') FROM backup_runs WHERE backup_job_id = $1 ORDER BY generation DESC LIMIT 1`, []any{i.jobID}, &state, &code)
		if state == "COMPLETED" {
			return
		}
		if state == "FAILED" {
			i.t.Fatalf("backup run failed: %s", code)
		}
	}
	i.t.Fatal("backup run did not finish")
}

// preview lets a worker prepare a preview of the latest snapshot.
func (i *restoreTestInstallation) preview(paths ...string) string {
	i.t.Helper()
	var snapshotID, id string
	i.scan(`SELECT id FROM backup_snapshots WHERE backup_job_id = $1 AND state = 'READY' ORDER BY created_at DESC LIMIT 1`, []any{i.jobID}, &snapshotID)
	id, err := db.NewRestoreAPIStore(i.DB).CreateRestorePreviewContext(context.Background(), &db.RestorePreview{
		UserID: i.userID, BackupJobID: i.jobID, BackupSnapshotID: snapshotID, SelectedPaths: paths, TargetProvider: "webdav",
		TargetPasswordEncrypted: sql.NullString{String: i.password(), Valid: true}, TargetRoot: "/restored", ConflictStrategy: "RENAME", Threads: 1,
	})
	if err != nil {
		i.t.Fatal(err)
	}
	i.poll()
	var status string
	i.scan(`SELECT status FROM restore_previews WHERE id = $1`, []any{id}, &status)
	if status != "READY" {
		i.t.Fatalf("preview = %s, want READY", status)
	}
	return id
}

func (i *restoreTestInstallation) start(previewID, passphrase string) (string, error) {
	_, run, err := restore.StartRun(context.Background(), db.NewRestoreAPIStore(i.DB), backuprepo.NewDerivationLimiter(1, 0), i.secret, previewID, i.userID, []byte(passphrase))
	if err != nil {
		return "", err
	}
	return run.ID, nil
}

func (i *restoreTestInstallation) mustStart(paths ...string) string {
	i.t.Helper()
	runID, err := i.start(i.preview(paths...), encryptedTestPassphrase)
	if err != nil {
		i.t.Fatalf("StartRun() error = %v", err)
	}
	return runID
}

// poll lets a new restore worker do one step.
func (i *restoreTestInstallation) poll() bool {
	i.t.Helper()
	packReaders, err := restore.NewPackReaderLimiter(1)
	if err != nil {
		i.t.Fatal(err)
	}
	coord, err := restore.NewCoordinator(restore.Config{
		EncryptionKey: i.secret, OAuthLocker: stubLocker{}, Store: db.NewRestoreStore(i.DB), PackReaders: packReaders,
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.RepositorySource, error) {
			return i.repository, nil
		},
		PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.PreviewTargetClient, error) {
			return i.target.newProvider(i.t), nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.RestoreTarget, error) {
			return metadataTarget{i.target.newProvider(i.t)}, nil
		},
	})
	if err != nil {
		i.t.Fatal(err)
	}
	worked, err := coord.PollOnce(context.Background())
	if err != nil {
		i.t.Fatalf("PollOnce() error = %v", err)
	}
	return worked
}

func (i *restoreTestInstallation) pollAll() {
	i.t.Helper()
	for range 20 {
		if !i.poll() {
			return
		}
	}
	i.t.Fatal("restore did not settle")
}

func (i *restoreTestInstallation) dataKeys(runID string) db.RestoreDataKeys {
	i.t.Helper()
	keys, err := db.NewRestoreStore(i.DB).GetRestoreRunDataKeysContext(context.Background(), runID)
	if err != nil {
		i.t.Fatal(err)
	}
	return keys
}

// assertEnded checks the outcome of a run, that its keys are gone, and that the
// backup is still considered intact.
func (i *restoreTestInstallation) assertEnded(runID, wantStatus, wantCode string) {
	i.t.Helper()
	var status, code string
	i.scan(`SELECT status, COALESCE(error_code, '') FROM restore_runs WHERE id = $1`, []any{runID}, &status, &code)
	if status != wantStatus || code != wantCode {
		i.t.Errorf("run = (%s, %q), want (%s, %q)", status, code, wantStatus, wantCode)
	}
	if keys := i.dataKeys(runID); keys != nil {
		i.t.Errorf("%d data keys left after the run ended", len(keys))
	}
	var damaged int
	i.scan(`SELECT (SELECT COUNT(*) FROM backup_packs WHERE state = 'DAMAGED') + (SELECT COUNT(*) FROM backup_snapshots WHERE state = 'DAMAGED' OR integrity_state = 'DAMAGED')`, nil, &damaged)
	if damaged != 0 {
		i.t.Errorf("%d packs or snapshots were marked as damaged", damaged)
	}
}

func (i *restoreTestInstallation) assertRestored(name string) {
	i.t.Helper()
	provider := i.target.newProvider(i.t)
	defer provider.Close()
	reader, err := provider.StreamDownload(context.Background(), "files", "/restored/"+name)
	if err != nil {
		i.t.Fatal(err)
	}
	defer reader.Close()
	if got, err := io.ReadAll(reader); err != nil || !bytes.Equal(got, i.source.contents["/"+name]) {
		i.t.Errorf("%s: restored %d bytes (%v) that differ from the original", name, len(got), err)
	}
}

// packOf returns the target path of the pack that holds a block with content.
func (i *restoreTestInstallation) packOf(content []byte) (path string) {
	i.t.Helper()
	hash := sha256.Sum256(content)
	i.scan(`SELECT p.remote_rel_path FROM backup_packs p JOIN backup_blocks b ON b.backup_pack_id = p.id WHERE b.sha256 = $1`, []any{hash[:]}, &path)
	return path
}

// compact moves the only block of a pack to a new pack without its key, and
// removes the old pack's object as if nothing protected it.
func (i *restoreTestInstallation) compact(content []byte) {
	i.t.Helper()
	format, err := backuprepo.FormatForVersion(2)
	if err != nil {
		i.t.Fatal(err)
	}
	hash := sha256.Sum256(content)
	var blockID, packID, oldPath string
	var oldHash []byte
	i.scan(`SELECT b.id, p.id, p.remote_rel_path, p.sha256 FROM backup_blocks b JOIN backup_packs p ON p.id = b.backup_pack_id WHERE b.sha256 = $1`, []any{hash[:]}, &blockID, &packID, &oldPath, &oldHash)
	filler := backuprepo.StoredBlock{Payload: bytes.Repeat([]byte{1}, 100)}
	blocks := []backuprepo.StoredBlock{filler}
	if _, err := format.ValidatePack(bytes.NewReader(i.repository.files[oldPath]), [32]byte(oldHash), func(_ int64, block backuprepo.StoredBlock) error {
		block.Payload = bytes.Clone(block.Payload)
		blocks = append(blocks, block)
		return nil
	}); err != nil {
		i.t.Fatal(err)
	}
	var encoded bytes.Buffer
	pack, err := format.EncodePack(&encoded, blocks)
	if err != nil {
		i.t.Fatal(err)
	}
	var offset int64
	if _, err := format.ValidatePack(bytes.NewReader(encoded.Bytes()), pack.ID, func(at int64, _ backuprepo.StoredBlock) error { offset = at; return nil }); err != nil {
		i.t.Fatal(err)
	}
	newPath := filepath.ToSlash(filepath.Dir(oldPath)) + "/compacted.pack"
	i.repository.files[newPath] = encoded.Bytes()
	if _, err := db.NewBackupStore(i.DB).ReplaceBackupPackLocatorsContext(context.Background(), i.jobID, packID, newPath, pack.ID[:], int64(encoded.Len()),
		[]db.BackupPackBlock{{Hash: hash[:], PlaintextSize: len(content), PayloadOffset: offset, PayloadLength: format.PayloadLength(len(content))}}, []string{blockID}); err != nil {
		i.t.Fatal(err)
	}
}

func TestRestoreOfAnEncryptedBackup(t *testing.T) {
	i := newRestoreTestInstallation(t, 2)
	first := bytes.Repeat([]byte("a"), backuprepo.BlockSize)
	i.backUp("a.bin", first)
	i.backUp("b.bin", append(bytes.Clone(first), "new tail"...))
	i.backUp("other.txt", []byte("not selected"))

	// The operator replaced the secret, so the credentials were entered again.
	i.secret = "the second encryption secret, 32+ bytes"
	i.exec(`UPDATE backup_jobs SET target_password_encrypted = $2 WHERE id = $1`, i.jobID, i.password())

	previewID := i.preview("b.bin")
	if _, err := i.start(previewID, "incorrect horse battery staple"); !errors.Is(err, backuprepo.ErrWrongPassphrase) {
		t.Errorf("start with a wrong passphrase = %v, want ErrWrongPassphrase", err)
	}
	if _, _, err := db.NewRestoreAPIStore(i.DB).ConsumeRestorePreviewContext(context.Background(), previewID, i.userID, nil); !errors.Is(err, db.ErrRestoreDataKeysMissing) {
		t.Errorf("consume without keys = %v, want ErrRestoreDataKeysMissing", err)
	}
	if _, _, err := restore.StartRun(context.Background(), db.NewRestoreAPIStore(i.DB), backuprepo.NewDerivationLimiter(1, 0), i.secret, previewID, "00000000-0000-0000-0000-000000000009", []byte(encryptedTestPassphrase)); !errors.Is(err, db.ErrRestorePreviewNotFound) {
		t.Errorf("start by another user = %v, want ErrRestorePreviewNotFound", err)
	}
	runID, err := i.start(previewID, encryptedTestPassphrase)
	if err != nil {
		t.Fatalf("start after refused attempts: %v", err)
	}

	var needed []string
	firstHash, tailHash := sha256.Sum256(first), sha256.Sum256([]byte("new tail"))
	i.scan(`SELECT array_agg(data_key_id::text ORDER BY data_key_id::text) FROM backup_blocks WHERE sha256 IN ($1, $2)`, []any{firstHash[:], tailHash[:]}, pq.Array(&needed))
	var stored []string
	for id := range i.dataKeys(runID) {
		stored = append(stored, id)
	}
	slices.Sort(stored)
	if len(needed) != 2 || !slices.Equal(stored, needed) {
		t.Errorf("stored data keys = %v, want exactly %v", stored, needed)
	}
	var row string
	i.scan(`SELECT to_jsonb(r)::text || (SELECT to_jsonb(p)::text FROM restore_previews p WHERE p.id = $2) FROM restore_runs r WHERE r.id = $1`, []any{runID, previewID}, &row)
	for id, encrypted := range i.dataKeys(runID) {
		raw, err := crypto.DecryptBytesWithDomain(encrypted, i.secret, crypto.DomainRestoreDataKey)
		if err != nil || len(raw) != 32 {
			t.Fatalf("data key %s = %d bytes, %v", id, len(raw), err)
		}
		if strings.Contains(row, hex.EncodeToString(raw)) || strings.Contains(row, encryptedTestPassphrase) {
			t.Error("plaintext secret stored with the run or preview")
		}
	}

	i.poll() // plans the run
	i.compact([]byte("new tail"))
	i.pollAll()

	i.assertEnded(runID, "COMPLETED", "")
	i.assertRestored("b.bin")

	// The catalog now points to the compacted pack.
	i.target.close()
	i.target = newBoxTestServer("target-token")
	t.Cleanup(i.target.close)
	runID = i.mustStart("b.bin")
	i.pollAll()
	i.assertEnded(runID, "COMPLETED", "")
	i.assertRestored("b.bin")
}

func TestRestoreOfAnUnencryptedBackupStoresNoKeys(t *testing.T) {
	i := newRestoreTestInstallation(t, 1)
	i.backUp("a.txt", []byte("plain"))
	runID, err := i.start(i.preview(""), "")
	if err != nil {
		t.Fatal(err)
	}
	if keys := i.dataKeys(runID); keys != nil {
		t.Errorf("data keys = %v, want none", keys)
	}
	i.pollAll()
	i.assertEnded(runID, "COMPLETED", "")
	i.assertRestored("a.txt")
}

func TestEncryptedRestoreDeletesItsKeysHoweverItEnds(t *testing.T) {
	first, second := []byte("first file"), []byte("second file")
	cancel := func(i *restoreTestInstallation, runID string) {
		if ok, err := db.NewRestoreAPIStore(i.DB).CancelRestoreRunForOwnerContext(context.Background(), runID, i.userID); err != nil || !ok {
			i.t.Fatalf("cancel = (%v, %v)", ok, err)
		}
	}
	for _, test := range []struct {
		name         string
		end          func(i *restoreTestInstallation, runID string)
		status, code string
	}{
		{name: "partial success", status: "PARTIAL", end: func(i *restoreTestInstallation, _ string) {
			i.repository.files[i.packOf(second)][40] ^= 1
		}},
		{name: "failure", status: "FAILED", end: func(i *restoreTestInstallation, _ string) {
			i.repository.files[i.packOf(first)][40] ^= 1
			i.repository.files[i.packOf(second)][40] ^= 1
		}},
		{name: "failed planning", status: "FAILED", code: "RESTORE_PLANNING_FAILED", end: func(i *restoreTestInstallation, _ string) {
			i.exec(`UPDATE backup_snapshots SET state = 'EXPIRED'`)
		}},
		{name: "missing key", status: "FAILED", code: "RESTORE_KEY_UNAVAILABLE", end: func(i *restoreTestInstallation, runID string) {
			i.exec(`UPDATE restore_runs SET data_keys_encrypted = data_keys_encrypted - (SELECT data_key_id::text FROM backup_blocks LIMIT 1) WHERE id = $1`, runID)
		}},
		{name: "cancellation in the queue", status: "CANCELLED", end: cancel},
		{name: "cancellation while a worker restores a file", status: "CANCELLED", end: func(i *restoreTestInstallation, runID string) {
			i.poll()
			store := db.NewRestoreStore(i.DB)
			item, err := store.ClaimNextRestoreItemForWorkerContext(context.Background(), "worker")
			if err != nil || item == nil {
				i.t.Fatalf("claim item = (%v, %v)", item, err)
			}
			cancel(i, runID)
			if len(i.dataKeys(runID)) != 2 {
				i.t.Error("keys were deleted while a worker still needs them")
			}
			if _, err := store.CompleteRestoreItemContext(context.Background(), item.Lease(), runID, item.SizeBytes, "SIZE_VERIFIED"); err != nil {
				i.t.Fatal(err)
			}
		}},
		{name: "user deactivation", status: "CANCELLED", end: func(i *restoreTestInstallation, _ string) {
			i.poll()
			i.exec(`INSERT INTO users (email, password_hash, display_name, role) VALUES ('admin@example.test', 'hash', 'Admin', 'ADMIN')`)
			if _, err := db.NewUserStore(i.DB).SuspendUser(i.userID); err != nil {
				i.t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			i := newRestoreTestInstallation(t, 2)
			i.backUp("first.txt", first)
			i.backUp("second.txt", second)
			runID := i.mustStart("")
			if got := len(i.dataKeys(runID)); got != 2 {
				t.Fatalf("stored data keys = %d, want 2", got)
			}

			test.end(i, runID)
			i.pollAll()

			i.assertEnded(runID, test.status, test.code)
		})
	}
}
