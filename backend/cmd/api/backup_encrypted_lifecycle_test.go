package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"backend/internal/backup"
	"backend/internal/crypto"
	"backend/internal/db"
	"backend/internal/oauth"
	"backend/internal/queue"
	"backend/internal/restore"
	"backend/internal/scheduler"
	"backend/internal/storage"
)

// memoryStorage is one storage account. It is the source, the backup target or
// the restore target, whichever a worker asks for.
type memoryStorage struct {
	mu    sync.Mutex
	files map[string][]byte
	dirs  map[string]bool
}

func newMemoryStorage() *memoryStorage {
	return &memoryStorage{files: map[string][]byte{}, dirs: map[string]bool{"/": true}}
}

func (m *memoryStorage) Close() error                          { return nil }
func (m *memoryStorage) Connect(context.Context) (bool, error) { return true, nil }

func (m *memoryStorage) resource(name string) (storage.CloudResource, bool) {
	content, isFile := m.files[name]
	return storage.CloudResource{
		Path: name, Name: path.Base(name), Size: int64(len(content)), IsDir: !isFile,
		LastModified: time.Date(2026, 4, 10, 9, 30, 0, 0, time.UTC),
	}, isFile || m.dirs[name]
}

func (m *memoryStorage) InspectResource(_ context.Context, _, name string) (storage.CloudResource, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	resource, ok := m.resource(name)
	if !ok {
		return storage.CloudResource{}, errors.New("not found")
	}
	return resource, nil
}

func (m *memoryStorage) GetDirectoryListing(_ context.Context, _, dir string) ([]storage.CloudResource, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var listing []storage.CloudResource
	add := func(name string) {
		if name != "/" && path.Dir(name) == dir {
			resource, _ := m.resource(name)
			listing = append(listing, resource)
		}
	}
	for name := range m.files {
		add(name)
	}
	for name := range m.dirs {
		add(name)
	}
	return listing, nil
}

func (m *memoryStorage) FileExists(_ context.Context, _, name string) (bool, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	resource, ok := m.resource(name)
	return ok, resource.Size, nil
}

func (m *memoryStorage) StreamDownload(_ context.Context, _, name string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	content, ok := m.files[name]
	if !ok {
		return nil, errors.New("not found")
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}

func (m *memoryStorage) StreamUpload(_ context.Context, _, name string, stream io.Reader, _ int64) error {
	content, err := io.ReadAll(stream)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[name] = content
	return nil
}

func (m *memoryStorage) StreamUploadChunked(ctx context.Context, kind, name string, stream io.Reader, size int64, _ chan<- int64) error {
	return m.StreamUpload(ctx, kind, name, stream, size)
}

func (m *memoryStorage) DeleteFile(_ context.Context, _, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.files, name)
	return nil
}

func (m *memoryStorage) RenameFile(_ context.Context, _, from, to string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[to] = m.files[from]
	delete(m.files, from)
	return nil
}

func (m *memoryStorage) CreateDirectory(_ context.Context, _, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ; name != "/" && name != "."; name = path.Dir(name) {
		m.dirs[name] = true
	}
	return nil
}

func (m *memoryStorage) CreateParentDirectories(ctx context.Context, resourceType, name string) error {
	return m.CreateDirectory(ctx, resourceType, path.Dir(name))
}

func (m *memoryStorage) ApplyMetadata(context.Context, string, string, storage.FileMetadata) error {
	return nil
}
func (m *memoryStorage) SupportsAtomicRename() bool { return true }
func (m *memoryStorage) VerificationMode() storage.VerificationMode {
	return storage.VerificationSizeOnly
}
func (m *memoryStorage) GetFileHash(context.Context, string, string) (string, error) {
	return "", nil
}

type noOAuthLocker struct{}

func (noOAuthLocker) TryClaimOAuthLock(context.Context, string, string, string, time.Duration) (string, bool, error) {
	return "", true, nil
}
func (noOAuthLocker) ReleaseOAuthLock(context.Context, string, string, string, string) error {
	return nil
}

// newGrantingQueue connects to a Redis stand-in that grants every lock.
func newGrantingQueue(t *testing.T) *queue.Queue {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				for {
					var fields int
					if _, err := fmt.Fscanf(reader, "*%d\r\n", &fields); err != nil {
						return
					}
					var command string
					for i := range fields {
						var size int
						if _, err := fmt.Fscanf(reader, "$%d\r\n", &size); err != nil {
							return
						}
						value := make([]byte, size+2)
						if _, err := io.ReadFull(reader, value); err != nil {
							return
						}
						if i == 0 {
							command = strings.ToUpper(string(value[:size]))
						}
					}
					reply := "+OK\r\n"
					if command == "HELLO" {
						reply = "-ERR unknown command\r\n"
					}
					if _, err := io.WriteString(conn, reply); err != nil {
						return
					}
				}
			}()
		}
	}()
	q, err := queue.NewQueue(listener.Addr().String(), "a-test-only-redis-password")
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// lifecycle is an installation with one user, whose requests go through the
// HTTP routes, and with the scheduler and the workers of a deployment.
type lifecycle struct {
	t                          *testing.T
	db                         *sql.DB
	secret                     string
	mux                        *http.ServeMux
	userID, sourceID, targetID string
	source, target             *memoryStorage
	// account answers who an OAuth access token belongs to.
	account func(token string) (oauth.Account, error)
	// connected counts the connections that requests opened.
	connected int
}

func newLifecycle(t *testing.T) *lifecycle {
	t.Helper()
	return newLifecycleWith(t, testAPISecret, newMemoryStorage())
}

// newLifecycleWith is an installation with its own secret and database, whose
// backup target may already hold something.
func newLifecycleWith(t *testing.T, secret string, target *memoryStorage) *lifecycle {
	t.Helper()
	database := setupChangePassword2FATestDB(t)
	t.Cleanup(func() { _ = database.Close() })
	l := &lifecycle{t: t, db: database, secret: secret, source: newMemoryStorage(), target: target}
	l.scan(`INSERT INTO users (email, password_hash, display_name) VALUES ('lifecycle@example.test', 'hash', 'Lifecycle') RETURNING id`, &l.userID)
	password, err := crypto.EncryptWithDomain("password", secret, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]*string{"source": &l.sourceID, "target": &l.targetID} {
		if err := database.QueryRow(`INSERT INTO connection_profiles (user_id, name, provider, url, username, password_encrypted) VALUES ($1, $2, 'nextcloud', $3, 'alice', $4) RETURNING id`,
			l.userID, name, "https://"+name+".example.test", password).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	l.serve(secret)
	return l
}

// serve starts the API with a secret, which may differ from the one before.
func (l *lifecycle) serve(secret string) {
	l.secret, l.mux = secret, http.NewServeMux()
	server := &APIServer{db: l.db, encryptionKey: secret, rateLimiter: allowAllFileRateLimiter{}}
	server.providerFactory = func(_ context.Context, _, url, _, password string, _ ...storage.ProviderOption) (profileProvider, error) {
		l.connected++
		if password == "outdated" {
			return nil, errors.New("401 unauthorized")
		}
		if strings.Contains(url, "target") {
			return l.target, nil
		}
		return l.source, nil
	}
	api := server.backups()
	api.profiles.fetchAccount = func(_ context.Context, _, token string) (oauth.Account, error) { return l.account(token) }
	api.registerRoutes(l.mux, headerAuthMiddleware)
}

func (l *lifecycle) scan(query string, destination any, args ...any) {
	l.t.Helper()
	if err := l.db.QueryRow(query, args...).Scan(destination); err != nil {
		l.t.Fatalf("%s: %v", query, err)
	}
}

// request sends a request of the user and decodes the answer into result.
func (l *lifecycle) request(method, target string, body map[string]any, status int, result any) {
	l.t.Helper()
	encoded := ""
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			l.t.Fatal(err)
		}
		encoded = string(raw)
	}
	rec := performBackupModuleRequest(l.mux, method, target, l.userID, encoded)
	if rec.Code != status {
		l.t.Fatalf("%s %s = %d %s, want %d", method, target, rec.Code, rec.Body, status)
	}
	if strings.Contains(rec.Body.String(), "battery") {
		l.t.Errorf("%s %s answers with a passphrase: %s", method, target, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), result); err != nil {
		l.t.Fatalf("%s %s = %s: %v", method, target, rec.Body, err)
	}
}

func (l *lifecycle) createBackup(encryption map[string]any) (jobID string) {
	l.t.Helper()
	body := map[string]any{
		"source_profile_id": l.sourceID, "target_profile_id": l.targetID, "selected_paths": []string{"/Docs"}, "target_dir": "/Backups",
		"cron_expression": "0 2 * * *", "timezone": "Europe/Berlin", "retention_count": 7, "threads": 2,
	}
	for key, value := range encryption {
		body[key] = value
	}
	var created struct{ ID string }
	l.request(http.MethodPost, "/api/backup", body, http.StatusOK, &created)
	return created.ID
}

// runOnSchedule lets the time of the next run come. The scheduler queues the
// run, and a worker executes it.
func (l *lifecycle) runOnSchedule(jobID string) {
	l.t.Helper()
	var before int
	l.scan(`SELECT COUNT(*) FROM backup_runs WHERE backup_job_id = $1`, &before, jobID)
	// The scheduler skips a minute it already ran, so every run needs its own.
	if _, err := l.db.Exec(`UPDATE schedules SET next_run_at = now() - make_interval(mins => $2) WHERE task_type = 'backup' AND task_id = $1`, jobID, 1+10*before); err != nil {
		l.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go scheduler.NewScheduler(scheduler.Config{
		Backups: db.NewBackupStore(l.db), Migrations: db.NewMigrationStore(l.db), Schedules: db.NewScheduleStore(l.db),
		Syncs: db.NewSyncStore(l.db), AuditLog: db.NewAuditStore(l.db), Queue: newGrantingQueue(l.t),
	}).Run(ctx)

	coordinator := l.backupWorker()
	l.until("the scheduled backup", func() bool {
		if _, err := coordinator.PollOnce(ctx); err != nil {
			l.t.Fatal(err)
		}
		var runs []struct {
			State     string
			ErrorCode string `json:"error_code"`
		}
		l.request(http.MethodGet, "/api/backup/"+jobID+"/runs", nil, http.StatusOK, &runs)
		if len(runs) <= before {
			return false
		}
		if runs[0].State == "FAILED" {
			l.t.Fatalf("backup run = %+v", runs[0])
		}
		return runs[0].State == "COMPLETED"
	})
	var trigger string
	l.scan(`SELECT trigger FROM backup_runs WHERE backup_job_id = $1 ORDER BY created_at DESC LIMIT 1`, &trigger, jobID)
	if trigger != "schedule" {
		l.t.Errorf("run was triggered by %q, want the schedule", trigger)
	}
}

func (l *lifecycle) backupWorker() *backup.Coordinator {
	l.t.Helper()
	readers, err := restore.NewPackReaderLimiter(1)
	if err != nil {
		l.t.Fatal(err)
	}
	coordinator, err := backup.NewCoordinator(backup.Config{
		EncryptionKey: l.secret, OAuthLocker: noOAuthLocker{}, Store: db.NewBackupStore(l.db), AuditLog: db.NewAuditStore(l.db), Locker: backup.NewSQLAdvisoryLocker(l.db), MaxPackWriters: 1, PackReaders: readers,
		ProviderFactory: func(_ context.Context, job *db.BackupJob) (backup.SourceProvider, backup.TargetProvider, error) {
			for provider, encrypted := range map[string]string{job.SourceProvider: job.SourcePasswordEncrypted, job.TargetProvider: job.TargetPasswordEncrypted} {
				if provider == "" {
					continue // an import has no source
				}
				if _, err := crypto.DecryptWithDomain(encrypted, l.secret, crypto.ConnectionCredentialDomain(oauth.IsProvider(provider))); err != nil {
					return nil, nil, err
				}
			}
			return l.source, l.target, nil
		},
	})
	if err != nil {
		l.t.Fatal(err)
	}
	return coordinator
}

// job polls a backup worker until the job satisfies the condition.
func (l *lifecycle) job(jobID, what string, done func(job lifecycleJob) bool) {
	l.t.Helper()
	coordinator := l.backupWorker()
	l.until(what, func() bool {
		if _, err := coordinator.PollOnce(context.Background()); err != nil {
			l.t.Fatal(err)
		}
		var job lifecycleJob
		l.request(http.MethodGet, "/api/backup/"+jobID, nil, http.StatusOK, &job)
		return done(job)
	})
}

type lifecycleJob struct {
	Status          string
	Imported        bool
	Encrypted       bool
	ErrorCode       string   `json:"error_code"`
	CatalogCopiedAt string   `json:"catalog_copied_at"`
	AllowedActions  []string `json:"allowed_actions"`
}

func (l *lifecycle) refused(target string, body map[string]any, status int, want APIErrorCode) {
	l.t.Helper()
	var refusal struct {
		Code APIErrorCode `json:"error_code"`
	}
	l.request(http.MethodPost, target, body, status, &refusal)
	if refusal.Code != want {
		l.t.Errorf("POST %s = %s, want %s", target, refusal.Code, want)
	}
}

func (l *lifecycle) until(what string, done func() bool) {
	l.t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if done() {
			return
		}
	}
	l.t.Fatalf("%s did not finish", what)
}

func (l *lifecycle) pollRestore() {
	l.t.Helper()
	readers, err := restore.NewPackReaderLimiter(1)
	if err != nil {
		l.t.Fatal(err)
	}
	coordinator, err := restore.NewCoordinator(restore.Config{
		EncryptionKey: l.secret, OAuthLocker: noOAuthLocker{}, Store: db.NewRestoreStore(l.db), PackReaders: readers,
		RepositorySourceFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.RepositorySource, error) {
			return l.target, nil
		},
		PreviewTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.PreviewTargetClient, error) {
			return l.source, nil
		},
		RestoreTargetFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (restore.RestoreTarget, error) {
			return l.source, nil
		},
	})
	if err != nil {
		l.t.Fatal(err)
	}
	if _, err := coordinator.PollOnce(context.Background()); err != nil {
		l.t.Fatal(err)
	}
}

// previewRestore previews restoring everything into /Restored of the source.
func (l *lifecycle) previewRestore(jobID string) (previewID string) {
	l.t.Helper()
	var snapshots []struct{ ID string }
	l.request(http.MethodGet, "/api/backup/"+jobID+"/snapshots", nil, http.StatusOK, &snapshots)
	if len(snapshots) != 1 {
		l.t.Fatalf("%d snapshots, want 1", len(snapshots))
	}
	var preview struct{ ID, Status string }
	l.request(http.MethodPost, "/api/backup/"+jobID+"/snapshots/"+snapshots[0].ID+"/restore/previews",
		map[string]any{"target_profile_id": l.sourceID, "selected_paths": []string{"Docs"}, "target_root": "/Restored"}, http.StatusAccepted, &preview)
	previewID = preview.ID
	l.until("the preview", func() bool {
		l.pollRestore()
		l.request(http.MethodGet, "/api/restore/previews/"+previewID, nil, http.StatusOK, &preview)
		return preview.Status == "READY"
	})
	return previewID
}

func (l *lifecycle) restore(previewID string, body map[string]any) {
	l.t.Helper()
	var started struct {
		RunID string `json:"restore_run_id"`
	}
	l.request(http.MethodPost, "/api/restore/previews/"+previewID+"/consume", body, http.StatusAccepted, &started)
	var run struct{ Status string }
	l.until("the restore", func() bool {
		l.pollRestore()
		l.request(http.MethodGet, "/api/restore/runs/"+started.RunID, nil, http.StatusOK, &run)
		return run.Status == "COMPLETED"
	})
}

func TestBackupCreatedThroughTheAPIRunsOnScheduleAndIsRestored(t *testing.T) {
	const secretContent = "The merger is announced on Friday."
	const wrong = "incorrect horse battery staple"
	for name, test := range map[string]struct {
		encryption map[string]any
		encrypted  bool
	}{
		"encrypted":   {map[string]any{"passphrase": testPassphrase, "passphrase_loss_acknowledged": true}, true},
		"unencrypted": {map[string]any{"unencrypted": true}, false},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			defer slog.SetDefault(previous)

			l := newLifecycle(t)
			l.source.dirs["/Docs"] = true
			l.source.files["/Docs/memo.txt"] = []byte(secretContent)
			jobID := l.createBackup(test.encryption)

			// Editing the job cannot switch its encryption.
			var job struct{ Encrypted bool }
			l.request(http.MethodPut, "/api/backup/"+jobID, map[string]any{
				"cron_expression": "0 3 * * *", "timezone": "Europe/Berlin", "retention_count": 5, "threads": 1,
				"unencrypted": test.encrypted, "passphrase": testPassphrase, "passphrase_loss_acknowledged": true,
			}, http.StatusOK, &job)
			if job.Encrypted != test.encrypted {
				t.Fatalf("encrypted after an edit = %v, want %v", job.Encrypted, test.encrypted)
			}

			l.runOnSchedule(jobID)
			var readable bool
			for _, content := range l.target.files {
				readable = readable || bytes.Contains(content, []byte("merger"))
			}
			if len(l.target.files) == 0 || readable == test.encrypted {
				t.Errorf("%d objects at the target, contents readable = %v", len(l.target.files), readable)
			}

			preview, start := l.previewRestore(jobID), map[string]any(nil)
			if test.encrypted {
				var refusal struct {
					Code APIErrorCode `json:"error_code"`
				}
				l.request(http.MethodPost, "/api/restore/previews/"+preview+"/consume", map[string]any{"passphrase": wrong}, http.StatusBadRequest, &refusal)
				if refusal.Code != ErrBackupPassphraseWrong {
					t.Errorf("restore with a wrong passphrase = %s, want %s", refusal.Code, ErrBackupPassphraseWrong)
				}
				start = map[string]any{"passphrase": testPassphrase}
			}
			l.restore(preview, start)
			if got := string(l.source.files["/Restored/Docs/memo.txt"]); got != secretContent {
				t.Errorf("restored file = %q, want the original (files: %d)", got, len(l.source.files))
			}

			var stored string
			l.scan(`SELECT COALESCE((SELECT string_agg(a::text, ' ') FROM audit_log a), '') || COALESCE((SELECT string_agg(j::text, ' ') FROM backup_jobs j), '')`, &stored)
			if !strings.Contains(stored, "BACKUP_CREATED") {
				t.Error("the audit log does not mention the new backup")
			}
			if strings.Contains(stored, "battery") || strings.Contains(logs.String(), "battery") {
				t.Error("a passphrase was logged, audited or stored")
			}
		})
	}
}

// The first installation is lost with its database and its secrets. What is left
// is the target and the passphrase.
func TestBackupIsRestoredByAnotherInstallation(t *testing.T) {
	const content = "The merger is announced on Friday."
	first := newLifecycle(t)
	first.source.dirs["/Docs"] = true
	first.source.files["/Docs/memo.txt"] = []byte(content)
	jobID := first.createBackup(map[string]any{"passphrase": testPassphrase, "passphrase_loss_acknowledged": true})
	first.runOnSchedule(jobID)
	first.job(jobID, "the catalog copy", func(job lifecycleJob) bool { return job.CatalogCopiedAt != "" })
	_ = first.db.Close()

	second := newLifecycleWith(t, "another-encryption-secret-of-32-bytes!", first.target)
	location := map[string]any{"target_profile_id": second.targetID, "target_dir": "/Backups"}
	var found []struct {
		ID         string `json:"repository_id"`
		Importable bool
		CopiedAt   time.Time `json:"copied_at"`
	}
	second.request(http.MethodPost, "/api/backup/import/find", location, http.StatusOK, &found)
	if len(found) != 1 || !found[0].Importable || found[0].CopiedAt.IsZero() {
		t.Fatalf("found repositories = %+v, want one that can be imported", found)
	}
	with := func(changes map[string]any) map[string]any {
		body := map[string]any{"repository_id": found[0].ID, "passphrase": testPassphrase}
		for _, values := range []map[string]any{location, changes} {
			for key, value := range values {
				body[key] = value
			}
		}
		return body
	}
	second.refused("/api/backup/import", with(map[string]any{"passphrase": "incorrect horse battery staple"}), http.StatusBadRequest, ErrBackupPassphraseWrong)
	second.refused("/api/backup/import", with(map[string]any{"passphrase": ""}), http.StatusBadRequest, ErrBackupPassphraseRequired)
	second.refused("/api/backup/import", with(map[string]any{"repository_id": "../../etc"}), http.StatusBadRequest, ErrBackupImportNoCopy)

	var created struct{ ID string }
	second.request(http.MethodPost, "/api/backup/import", with(nil), http.StatusAccepted, &created)
	second.refused("/api/backup/import", with(nil), http.StatusConflict, ErrBackupImportExists)
	second.job(created.ID, "the import", func(job lifecycleJob) bool {
		if job.Status == "IMPORT_FAILED" || !job.Imported || !job.Encrypted || len(job.AllowedActions) != 0 {
			t.Fatalf("import = %+v", job)
		}
		return job.Status == "IMPORTED"
	})
	var refusal struct {
		Code APIErrorCode `json:"error_code"`
	}
	second.request(http.MethodPut, "/api/backup/"+created.ID+"/passphrase", map[string]any{"current_passphrase": testPassphrase, "new_passphrase": "a different passphrase"}, http.StatusConflict, &refusal)
	if refusal.Code != ErrBackupImportRestoreOnly {
		t.Errorf("passphrase change = %s, want %s", refusal.Code, ErrBackupImportRestoreOnly)
	}

	second.restore(second.previewRestore(created.ID), map[string]any{"passphrase": testPassphrase})
	if got := string(second.source.files["/Restored/Docs/memo.txt"]); got != content {
		t.Errorf("restored file = %q, want the original", got)
	}
	var stored string
	second.scan(`SELECT string_agg(a::text, ' ') FROM audit_log a`, &stored)
	for _, action := range []string{"BACKUP_IMPORT_STARTED", "BACKUP_IMPORTED"} {
		if !strings.Contains(stored, action) {
			t.Errorf("the audit log lacks %s", action)
		}
	}
}

// The installation still has the job but cannot use it, because its secret was
// replaced. Its owner and other users can restore with only the target and the
// passphrase, and that leaves the job alone.
func TestBackupIsRestoredNextToItsOwnJob(t *testing.T) {
	const content = "The merger is announced on Friday."
	l := newLifecycle(t)
	l.source.dirs["/Docs"] = true
	l.source.files["/Docs/memo.txt"] = []byte(content)
	jobID := l.createBackup(map[string]any{"passphrase": testPassphrase, "passphrase_loss_acknowledged": true})
	l.runOnSchedule(jobID)
	l.job(jobID, "the catalog copy", func(job lifecycleJob) bool { return job.CatalogCopiedAt != "" })
	l.serve(replacedSecret)
	var repositoryID, otherUser string
	l.scan(`SELECT repository_id FROM backup_jobs WHERE id = $1`, &repositoryID, jobID)
	l.scan(`INSERT INTO users (email, password_hash, display_name) VALUES ('other@example.test', 'hash', 'Other') RETURNING id`, &otherUser)
	credentials := l.credentials(jobID)

	for _, userID := range []string{l.userID, otherUser} {
		l.userID = userID
		l.sourceID = l.saveProfile(userID, "source again", "nextcloud", "https://source.example.test", "alice", "new")
		l.targetID = l.saveProfile(userID, "target again", "nextcloud", "https://target.example.test", "alice", "new")
		request := map[string]any{"target_profile_id": l.targetID, "target_dir": "/Backups", "repository_id": repositoryID, "passphrase": testPassphrase}
		var created struct{ ID string }
		l.request(http.MethodPost, "/api/backup/import", request, http.StatusAccepted, &created)
		l.refused("/api/backup/import", request, http.StatusConflict, ErrBackupImportExists)
		l.job(created.ID, "the import", func(job lifecycleJob) bool {
			if job.Status == "IMPORT_FAILED" {
				t.Fatalf("import = %+v", job)
			}
			return job.Status == "IMPORTED"
		})
		delete(l.source.files, "/Restored/Docs/memo.txt")
		l.restore(l.previewRestore(created.ID), map[string]any{"passphrase": testPassphrase})
		if got := string(l.source.files["/Restored/Docs/memo.txt"]); got != content {
			t.Errorf("restored file = %q, want the original", got)
		}
		stored := len(l.target.files)
		l.request(http.MethodDelete, "/api/backup/"+created.ID, nil, http.StatusAccepted, new(struct{}))
		worker := l.backupWorker()
		l.until("the removal of the import", func() bool {
			if _, err := worker.PollOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			var jobs int
			l.scan(`SELECT COUNT(*) FROM backup_jobs WHERE id = $1`, &jobs, created.ID)
			return jobs == 0
		})
		if len(l.target.files) != stored {
			t.Error("removing the import changed the target")
		}
	}
	if l.credentials(jobID) != credentials {
		t.Error("an import changed the original job")
	}
}
