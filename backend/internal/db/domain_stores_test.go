package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Recording driver: a stand-in for PostgreSQL that captures statements so the
// domain stores can be checked for faithful delegation without a database.

type recordedStatement struct {
	query string
	args  []driver.Value
}

type recordingDriver struct {
	statements []recordedStatement
	allowTx    bool
	// queryColumns/queryRow override the default single-column row returned by queries.
	queryColumns []string
	queryRow     []driver.Value
}

type recordingConn struct{ owner *recordingDriver }

type recordingStmt struct {
	conn  *recordingConn
	query string
}

type recordedRows struct {
	done    bool
	columns []string
	row     []driver.Value
}

var recordingDriverSeq atomic.Int64

func (d *recordingDriver) Open(string) (driver.Conn, error) { return &recordingConn{owner: d}, nil }

func (c *recordingConn) Prepare(query string) (driver.Stmt, error) {
	return &recordingStmt{conn: c, query: query}, nil
}
func (c *recordingConn) Close() error { return nil }
func (c *recordingConn) Begin() (driver.Tx, error) {
	if !c.owner.allowTx {
		return nil, driver.ErrSkip
	}
	return recordingTx{}, nil
}

type recordingTx struct{}

func (recordingTx) Commit() error   { return nil }
func (recordingTx) Rollback() error { return nil }

func (s *recordingStmt) Close() error  { return nil }
func (s *recordingStmt) NumInput() int { return -1 }
func (s *recordingStmt) record(args []driver.Value) {
	s.conn.owner.statements = append(s.conn.owner.statements, recordedStatement{query: s.query, args: args})
}
func (s *recordingStmt) Exec(args []driver.Value) (driver.Result, error) {
	s.record(args)
	return driver.RowsAffected(1), nil
}
func (s *recordingStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.record(args)
	if d := s.conn.owner; d.queryColumns != nil {
		return &recordedRows{columns: d.queryColumns, row: d.queryRow}, nil
	}
	return &recordedRows{}, nil
}

func (r *recordedRows) Columns() []string {
	if r.columns != nil {
		return r.columns
	}
	return []string{"id"}
}
func (r *recordedRows) Close() error { return nil }
func (r *recordedRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	if r.row != nil {
		copy(dest, r.row)
		return nil
	}
	dest[0] = "row-id"
	return nil
}

func openRecordingDB(t *testing.T) (*sql.DB, *recordingDriver) {
	t.Helper()
	rec := &recordingDriver{}
	name := "recording-" + strings.ReplaceAll(t.Name(), "/", "-") + "-" + string(rune('a'+recordingDriverSeq.Add(1)%26))
	sql.Register(name, rec)
	database, err := sql.Open(name, "")
	if err != nil {
		t.Fatalf("open recording db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database, rec
}

func requireSingleStatement(t *testing.T, rec *recordingDriver, wantQuery string, wantArgs ...any) {
	t.Helper()
	if len(rec.statements) != 1 {
		t.Fatalf("recorded %d statements, want 1: %+v", len(rec.statements), rec.statements)
	}
	got := rec.statements[0]
	if !strings.Contains(got.query, wantQuery) {
		t.Errorf("query = %q, want it to contain %q", got.query, wantQuery)
	}
	if len(got.args) != len(wantArgs) {
		t.Fatalf("args = %v, want %v", got.args, wantArgs)
	}
	for i, want := range wantArgs {
		if got.args[i] != driver.Value(want) {
			t.Errorf("arg[%d] = %#v, want %#v", i, got.args[i], want)
		}
	}
}

func TestBackupStoreDelegatesToBackupPersistence(t *testing.T) {
	database, rec := openRecordingDB(t)
	var store BackupStore = NewBackupStore(database)

	if _, err := store.TouchBackupRunContext(context.Background(), "job-1", 7, "run-1"); err != nil {
		t.Fatalf("touchBackupRunContext() error: %v", err)
	}

	requireSingleStatement(t, rec, "UPDATE backup_runs", "run-1", "job-1", int64(7))
}

func TestRestoreStoreDelegatesToRestorePersistence(t *testing.T) {
	database, rec := openRecordingDB(t)
	var store RestoreStore = NewRestoreStore(database)

	if err := store.ExpireRestorePreviewsContext(context.Background()); err != nil {
		t.Fatalf("ExpireRestorePreviewsContext() error: %v", err)
	}

	requireSingleStatement(t, rec, "UPDATE restore_previews")
}

func TestRestoreStoreForwardsClaimEpoch(t *testing.T) {
	database, rec := openRecordingDB(t)
	store := NewRestoreStore(database)

	if _, err := store.HeartbeatRestoreItemContext(context.Background(), Lease{ID: "item-1", Epoch: 4}, "run-1", "worker-1"); err != nil {
		t.Fatalf("HeartbeatRestoreItemContext() error: %v", err)
	}

	if len(rec.statements) != 1 {
		t.Fatalf("recorded %d statements, want 1", len(rec.statements))
	}
	found := false
	for _, arg := range rec.statements[0].args {
		if arg == driver.Value(int64(4)) {
			found = true
		}
	}
	if !found {
		t.Errorf("claim epoch 4 not forwarded to SQL, args = %v", rec.statements[0].args)
	}
}

func TestSyncStoreDelegatesToSyncPersistence(t *testing.T) {
	database, rec := openRecordingDB(t)
	var store SyncStore = NewSyncStore(database)

	updated, err := store.UpdateSyncJobTotals("sync-1", 3, 10, 2048)
	if err != nil {
		t.Fatalf("UpdateSyncJobTotals() error: %v", err)
	}
	if !updated {
		t.Error("UpdateSyncJobTotals() = false, want true when the row is returned")
	}

	requireSingleStatement(t, rec, "UPDATE sync_jobs", int64(10), int64(2048), "sync-1", int64(3))
}

func TestSharedBackupRepositoryCredentialsAreReachableFromBothDomains(t *testing.T) {
	database, _ := openRecordingDB(t)

	var _ BackupRepositoryCredentials = NewBackupStore(database)
	var _ BackupRepositoryCredentials = NewRestoreStore(database)
}

func TestDomainStoreConstructorsRejectNilDatabase(t *testing.T) {
	for name, construct := range map[string]func(){
		"backup":    func() { NewBackupStore(nil) },
		"restore":   func() { NewRestoreStore(nil) },
		"sync":      func() { NewSyncStore(nil) },
		"profile":   func() { NewProfileStore(nil) },
		"migration": func() { NewMigrationStore(nil) },
		"task":      func() { NewTaskStore(nil) },
		"schedule":  func() { NewScheduleStore(nil) },
		"user":      func() { NewUserStore(nil) },
		"settings":  func() { NewSettingsStore(nil) },
		"token":     func() { NewAuthTokenStore(nil) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("New%sStore(nil) did not panic", name)
				}
			}()
			construct()
		})
	}
}

func TestRestoreStoreLoadsRestoreRunTargetConnection(t *testing.T) {
	database, rec := openRecordingDB(t)
	rec.queryColumns = []string{"backup_job_id", "resource_type", "target_provider", "target_url", "target_username", "target_root", "conflict_strategy", "bandwidth_mbps", "target_password", "refresh", "expires", "mega_session", "mega_master", "case_sensitive", "selected_paths", "mail_folder_mapping"}
	expires := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	rec.queryRow = []driver.Value{"backup-1", "files", "nextcloud", "https://cloud.example", "alice", "/restore", "RENAME", int64(25), "enc-pass", "enc-refresh", expires, nil, "enc-master", true, []byte(`["docs"]`), []byte(`{"/INBOX":"/Old"}`)}
	var store RestoreStore = NewRestoreStore(database)

	got, err := store.GetRestoreRunTargetConnectionContext(context.Background(), "run-1")
	if err != nil {
		t.Fatalf("GetRestoreRunTargetConnectionContext() error: %v", err)
	}

	requireSingleStatement(t, rec, "LEFT JOIN backup_jobs b ON b.id = j.backup_job_id", "run-1")
	want := &RestoreRunTargetConnection{
		BackupJobID: "backup-1", ResourceType: "files", TargetProvider: "nextcloud", TargetURL: "https://cloud.example", TargetUsername: "alice",
		TargetRoot: "/restore", ConflictStrategy: "RENAME", BandwidthMbps: 25, TargetPasswordEncrypted: "enc-pass",
		TargetRefreshEncrypted:       sql.NullString{String: "enc-refresh", Valid: true},
		TargetTokenExpiresAt:         sql.NullTime{Time: expires, Valid: true},
		TargetMegaSessionEncrypted:   sql.NullString{},
		TargetMegaMasterKeyEncrypted: sql.NullString{String: "enc-master", Valid: true},
		TargetCaseSensitive:          true,
		SelectedPaths:                StringArray{"docs"},
		MailFolderMapping:            StringMap{"/INBOX": "/Old"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("connection = %+v, want %+v", *got, *want)
	}
}

// requireFencedByEpoch asserts that the first recorded statement structurally
// fences the leased row by id and claim_epoch without escape hatches, and that
// any follow-up statements in the same write match the explicitly allowed
// fragments.
func requireFencedByEpoch(t *testing.T, rec *recordingDriver, lease Lease, followUps ...string) {
	t.Helper()
	wantCount := 1 + len(followUps)
	if len(rec.statements) != wantCount {
		t.Fatalf("recorded %d statements, want %d: %+v", len(rec.statements), wantCount, rec.statements)
	}
	if err := checkFencedStatement(rec.statements[0], lease); err != nil {
		t.Errorf("statement 0: %v", err)
	}
	for i, want := range followUps {
		normalized := strings.Join(strings.Fields(rec.statements[1+i].query), " ")
		if !strings.Contains(normalized, want) {
			t.Errorf("follow-up statement %d = %q, want substring %q", i+1, normalized, want)
		}
	}
}

func checkFencedStatement(stmt recordedStatement, lease Lease) error {
	var idParam, epochParam int
	epochArgCount := 0
	for i, arg := range stmt.args {
		if arg == driver.Value(lease.ID) && idParam == 0 {
			idParam = i + 1
		}
		if arg == driver.Value(lease.Epoch) {
			epochArgCount++
			if epochParam == 0 {
				epochParam = i + 1
			}
		}
	}
	if idParam == 0 || epochParam == 0 {
		return fmt.Errorf("args = %v, want lease id %q and epoch %d", stmt.args, lease.ID, lease.Epoch)
	}
	if epochArgCount != 1 {
		return fmt.Errorf("args = %v, want lease epoch %d exactly once (got %d)", stmt.args, lease.Epoch, epochArgCount)
	}

	normalized := strings.Join(strings.Fields(stmt.query), " ")
	whereIdx := strings.Index(strings.ToUpper(normalized), " WHERE ")
	if whereIdx < 0 {
		return fmt.Errorf("query has no WHERE clause: %q", stmt.query)
	}
	whereClause := normalized[whereIdx+len(" WHERE "):]

	wantID := fmt.Sprintf("id = $%d", idParam)
	wantEpoch := fmt.Sprintf("claim_epoch = $%d", epochParam)
	var hasID, hasEpoch bool
	for _, conjunct := range splitTopLevelAND(whereClause) {
		switch {
		case strings.EqualFold(conjunct, wantID):
			hasID = true
		case strings.EqualFold(conjunct, wantEpoch):
			hasEpoch = true
		case strings.Contains(strings.ToLower(conjunct), "claim_epoch"):
			return fmt.Errorf("unexpected claim_epoch predicate %q in %q", conjunct, stmt.query)
		}
	}
	if !hasID {
		return fmt.Errorf("WHERE clause missing top-level %q: %q", wantID, stmt.query)
	}
	if !hasEpoch {
		return fmt.Errorf("WHERE clause missing top-level %q: %q", wantEpoch, stmt.query)
	}

	epochToken := fmt.Sprintf("$%d", epochParam)
	if n := countParamToken(normalized, epochToken); n != 1 {
		return fmt.Errorf("epoch parameter %s used %d times (want 1, only in %q): %q", epochToken, n, wantEpoch, stmt.query)
	}
	return nil
}

func splitTopLevelAND(where string) []string {
	var parts []string
	depth := 0
	inQuote := false
	start := 0
	upper := strings.ToUpper(where)
	for i := 0; i < len(where); i++ {
		switch where[i] {
		case '\'':
			if inQuote && i+1 < len(where) && where[i+1] == '\'' {
				i++
				continue
			}
			inQuote = !inQuote
		case '(':
			if !inQuote {
				depth++
			}
		case ')':
			if !inQuote && depth > 0 {
				depth--
			}
		default:
			if !inQuote && depth == 0 && strings.HasPrefix(upper[i:], " AND ") {
				parts = append(parts, strings.TrimSpace(where[start:i]))
				start = i + len(" AND ")
				i += len(" AND ") - 1
			}
		}
	}
	parts = append(parts, strings.TrimSpace(where[start:]))
	return parts
}

func countParamToken(query, token string) int {
	count := 0
	for i := 0; i <= len(query)-len(token); {
		idx := strings.Index(query[i:], token)
		if idx < 0 {
			break
		}
		pos := i + idx
		after := pos + len(token)
		if after == len(query) || query[after] < '0' || query[after] > '9' {
			count++
		}
		i = after
	}
	return count
}

func backupFencedWrites(lease Lease) map[string]func(BackupStore) error {
	return map[string]func(BackupStore) error{
		"release": func(s BackupStore) error {
			return s.ReleaseBackupVerifyTargetClaimContext(context.Background(), lease)
		},
		"complete": func(s BackupStore) error {
			_, err := s.CompleteBackupVerifyTargetContext(context.Background(), lease, true, 10, 10)
			return err
		},
		"mark read": func(s BackupStore) error {
			return s.MarkBackupVerifyTargetReadContext(context.Background(), lease, 10)
		},
		"mark damaged": func(s BackupStore) error {
			return s.MarkBackupVerifyTargetDamagedContext(context.Background(), lease)
		},
	}
}

func TestBackupStoreFencesVerifyTargetWritesByLease(t *testing.T) {
	lease := Lease{ID: "target-1", Epoch: 5}
	for name, write := range backupFencedWrites(lease) {
		t.Run(name, func(t *testing.T) {
			database, rec := openRecordingDB(t)
			if err := write(NewBackupStore(database)); err != nil {
				t.Fatalf("write error: %v", err)
			}
			requireFencedByEpoch(t, rec, lease)
		})
	}
}

func TestBackupVerifyTargetExposesItsClaimAsALease(t *testing.T) {
	target := BackupVerifyTarget{ID: "target-1", ClaimEpoch: 3}
	if got, want := target.Lease(), (Lease{ID: "target-1", Epoch: 3}); got != want {
		t.Errorf("Lease() = %+v, want %+v", got, want)
	}
}

func restoreFencedWrites(lease Lease) map[string]func(RestoreStore) error {
	ctx := context.Background()
	return map[string]func(RestoreStore) error{
		"heartbeat": func(s RestoreStore) error {
			_, err := s.HeartbeatRestoreItemContext(ctx, lease, "run-1", "worker-1")
			return err
		},
		"cancel": func(s RestoreStore) error {
			return s.CancelRestoreItemContext(ctx, lease, "run-1")
		},
		"set item target path": func(s RestoreStore) error {
			return s.SetRestoreItemTargetPathContext(ctx, lease, "run-1", "/target")
		},
		"complete item": func(s RestoreStore) error {
			_, err := s.CompleteRestoreItemContext(ctx, lease, "run-1", 10, "SHA256")
			return err
		},
		"warn": func(s RestoreStore) error {
			return s.WarnRestoreItemContext(ctx, lease, "run-1", "RESTORE_METADATA_INVALID")
		},
		"retry": func(s RestoreStore) error {
			_, err := s.RetryRestoreItemContext(ctx, lease, "run-1", "RESTORE_TRANSFER_FAILED")
			return err
		},
		"fail": func(s RestoreStore) error {
			return s.FailRestoreItemContext(ctx, lease, "run-1", "RESTORE_TRANSFER_FAILED")
		},
		"skip": func(s RestoreStore) error {
			return s.SkipRestoreItemContext(ctx, lease, "run-1", "RESTORE_TARGET_EXISTS")
		},
		"set directory target path": func(s RestoreStore) error {
			return s.SetRestoreDirectoryTargetPathContext(ctx, lease, "run-1", "dir", "/target/dir")
		},
		"complete directory": func(s RestoreStore) error {
			return s.CompleteRestoreDirectoryContext(ctx, lease, "run-1")
		},
	}
}

type fencedWriteExpectation struct {
	allowTx   bool
	followUps []string
}

func TestRestoreStoreFencesItemWritesByLease(t *testing.T) {
	lease := Lease{ID: "item-1", Epoch: 6}
	expectations := map[string]fencedWriteExpectation{
		"complete item": {
			allowTx:   true,
			followUps: []string{"UPDATE restore_runs SET processed_files = processed_files + 1"},
		},
		"set directory target path": {
			allowTx: true,
			followUps: []string{
				"DELETE FROM restore_path_reservations r USING restore_items child",
				"UPDATE restore_path_reservations r SET canonical_path = dir.canonical_path ||",
				"UPDATE restore_items i SET target_path = moved.path, resolved_target_path = moved.path",
			},
		},
	}
	for name, write := range restoreFencedWrites(lease) {
		t.Run(name, func(t *testing.T) {
			database, rec := openRecordingDB(t)
			exp := expectations[name]
			rec.allowTx = exp.allowTx
			if err := write(NewRestoreStore(database)); err != nil {
				t.Fatalf("write error: %v", err)
			}
			requireFencedByEpoch(t, rec, lease, exp.followUps...)
		})
	}
}

func TestCheckFencedStatementRejectsEscapeHatches(t *testing.T) {
	lease := Lease{ID: "item-1", Epoch: 6}
	validArgs := []driver.Value{lease.ID, lease.Epoch}

	valid := recordedStatement{
		query: "UPDATE restore_items SET status = 'FAILED' WHERE id = $1 AND status = 'RUNNING' AND claim_epoch = $2",
		args:  validArgs,
	}
	if err := checkFencedStatement(valid, lease); err != nil {
		t.Fatalf("expected valid fenced statement to pass, got: %v", err)
	}

	escapeHatches := map[string]recordedStatement{
		"zero epoch OR before": {
			query: "UPDATE restore_items SET status = 'FAILED' WHERE id = $1 AND ($2 = 0 OR claim_epoch = $2)",
			args:  validArgs,
		},
		"zero epoch OR after": {
			query: "UPDATE restore_items SET status = 'FAILED' WHERE id = $1 AND (claim_epoch = $2 OR $2 <= 0)",
			args:  validArgs,
		},
		"unparenthesized OR": {
			query: "UPDATE restore_items SET status = 'FAILED' WHERE id = $1 AND claim_epoch = $2 OR true",
			args:  validArgs,
		},
		"epoch reused in SET": {
			query: "UPDATE restore_items SET claim_epoch = $2 WHERE id = $1 AND claim_epoch = $2",
			args:  validArgs,
		},
		"missing claim_epoch": {
			query: "UPDATE restore_items SET status = 'FAILED' WHERE id = $1 AND status = 'RUNNING'",
			args:  []driver.Value{lease.ID},
		},
	}
	for name, stmt := range escapeHatches {
		t.Run(name, func(t *testing.T) {
			if err := checkFencedStatement(stmt, lease); err == nil {
				t.Errorf("expected %s to be rejected: %q", name, stmt.query)
			}
		})
	}
}

func TestRecordingDriverRejectsUnexpectedTransactions(t *testing.T) {
	database, _ := openRecordingDB(t)
	if _, err := database.BeginTx(context.Background(), nil); !errors.Is(err, driver.ErrSkip) {
		t.Errorf("BeginTx() err = %v, want driver.ErrSkip when allowTx is false", err)
	}
}

func TestRestoreItemExposesItsClaimAsALease(t *testing.T) {
	item := RestoreItem{ID: "item-1", ClaimEpoch: 8}
	if got, want := item.Lease(), (Lease{ID: "item-1", Epoch: 8}); got != want {
		t.Errorf("Lease() = %+v, want %+v", got, want)
	}
}

func taskFencedWrites(lease Lease) map[string]func(*sql.DB) error {
	ctx := context.Background()
	task := &Task{
		ID:             lease.ID,
		MigrationID:    "mig-1",
		SyncJobID:      "sync-1",
		ClaimEpoch:     lease.Epoch,
		PassGeneration: 1,
		Status:         "COMPLETED",
	}
	return map[string]func(*sql.DB) error{
		"task/update claimed status": func(d *sql.DB) error {
			return NewTaskStore(d).UpdateClaimedTaskStatus(ctx, task)
		},
		"task/transition claimed": func(d *sql.DB) error {
			return NewTaskStore(d).TransitionClaimedTask(ctx, lease, "PENDING")
		},
		"task/update resolved target path": func(d *sql.DB) error {
			return NewTaskStore(d).UpdateClaimedTaskResolvedTargetPath(ctx, lease, "/target")
		},
		"task/reserve target path": func(d *sql.DB) error {
			_, err := NewTaskStore(d).ReserveClaimedTaskTargetPath(ctx, lease, "/target")
			return err
		},
		"task/update metadata": func(d *sql.DB) error {
			return NewTaskStore(d).UpdateClaimedTaskMetadata(ctx, lease, []byte(`{}`))
		},
		"task/heartbeat": func(d *sql.DB) error {
			_, err := NewTaskStore(d).HeartbeatTaskClaim(ctx, lease)
			return err
		},
		"task/sync heartbeat": func(d *sql.DB) error {
			_, err := NewTaskStore(d).HeartbeatSyncTaskClaim(ctx, lease, 1)
			return err
		},
		"migration/update task and progress": func(d *sql.DB) error {
			return NewMigrationStore(d).UpdateMigrationTaskAndProgress(ctx, task, 1, 10, 0, 0, 0)
		},
		"migration/fail for auth": func(d *sql.DB) error {
			_, err := NewMigrationStore(d).FailMigrationForAuthentication(ctx, task, "auth failed")
			return err
		},
		"sync/update task and progress": func(d *sql.DB) error {
			return NewSyncStore(d).UpdateSyncTaskStatusAndIncrementProgress(ctx, task, 1, 1, 0, 0, 10)
		},
		"sync/update claimed status": func(d *sql.DB) error {
			return NewSyncStore(d).UpdateClaimedSyncTaskStatus(ctx, task)
		},
	}
}

func TestFencedWritesRejectAZeroLeaseWithoutTouchingTheDatabase(t *testing.T) {
	for _, lease := range []Lease{{}, {ID: "item-1"}} {
		for name, write := range backupFencedWrites(lease) {
			t.Run("backup/"+name, func(t *testing.T) {
				database, rec := openRecordingDB(t)
				if err := write(NewBackupStore(database)); !errors.Is(err, ErrInvalidLease) {
					t.Errorf("error = %v, want ErrInvalidLease", err)
				}
				if len(rec.statements) != 0 {
					t.Errorf("recorded statements for a zero lease: %+v", rec.statements)
				}
			})
		}
		for name, write := range restoreFencedWrites(lease) {
			t.Run("restore/"+name, func(t *testing.T) {
				database, rec := openRecordingDB(t)
				if err := write(NewRestoreStore(database)); !errors.Is(err, ErrInvalidLease) {
					t.Errorf("error = %v, want ErrInvalidLease", err)
				}
				if len(rec.statements) != 0 {
					t.Errorf("recorded statements for a zero lease: %+v", rec.statements)
				}
			})
		}
		for name, write := range taskFencedWrites(lease) {
			t.Run(name, func(t *testing.T) {
				database, rec := openRecordingDB(t)
				if err := write(database); !errors.Is(err, ErrInvalidLease) {
					t.Errorf("error = %v, want ErrInvalidLease", err)
				}
				if len(rec.statements) != 0 {
					t.Errorf("recorded statements for a zero lease: %+v", rec.statements)
				}
			})
		}
	}
}

func TestProfileStoreDelegatesToProfilePersistence(t *testing.T) {
	t.Run("ownership check is scoped to the profile and the user", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		rec.queryColumns = []string{"exists"}
		rec.queryRow = []driver.Value{true}
		var store ProfileStore = NewProfileStore(database)

		owned, err := store.VerifyProfileOwnership(context.Background(), "profile-1", "user-1")
		if err != nil {
			t.Fatalf("VerifyProfileOwnership() error: %v", err)
		}
		if !owned {
			t.Error("VerifyProfileOwnership() = false, want true")
		}
		requireSingleStatement(t, rec, "FROM connection_profiles WHERE id = $1 AND user_id = $2", "profile-1", "user-1")
	})

	t.Run("delete is keyed by profile id", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewProfileStore(database).DeleteConnectionProfile(context.Background(), "profile-1"); err != nil {
			t.Fatalf("DeleteConnectionProfile() error: %v", err)
		}
		requireSingleStatement(t, rec, "DELETE FROM connection_profiles WHERE id = $1", "profile-1")
	})

	t.Run("update with no fields issues no statement", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewProfileStore(database).UpdateConnectionProfile(context.Background(), "profile-1", UpdateConnectionProfileInput{}); err != nil {
			t.Fatalf("UpdateConnectionProfile() error: %v", err)
		}
		if len(rec.statements) != 0 {
			t.Fatalf("recorded %d statements, want 0", len(rec.statements))
		}
	})

	t.Run("update binds the profile id first", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		name := "renamed"
		if err := NewProfileStore(database).UpdateConnectionProfile(context.Background(), "profile-1", UpdateConnectionProfileInput{Name: &name}); err != nil {
			t.Fatalf("UpdateConnectionProfile() error: %v", err)
		}
		requireSingleStatement(t, rec, "UPDATE connection_profiles SET name = $2 WHERE id = $1", "profile-1", "renamed")
	})

	t.Run("token sink is guarded by the previously read refresh token", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		err := NewProfileStore(database).TokenSink("profile-1").Persist(context.Background(), EncryptedOAuthTokens{Access: "a", Refresh: "r"}, "old-refresh")
		if err != nil {
			t.Fatalf("Persist() error: %v", err)
		}
		if len(rec.statements) != 1 || !strings.Contains(rec.statements[0].query, "UPDATE connection_profiles") || !strings.Contains(rec.statements[0].query, "refresh_token_encrypted = $5") {
			t.Fatalf("statements = %+v", rec.statements)
		}
	})
}

func TestMigrationStoreDelegatesToMigrationPersistence(t *testing.T) {
	t.Run("threads update is keyed by migration id", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		var store MigrationStore = NewMigrationStore(database)

		if err := store.UpdateMigrationThreads("mig-1", 8); err != nil {
			t.Fatalf("UpdateMigrationThreads() error: %v", err)
		}
		requireSingleStatement(t, rec, "SET threads = $1", int64(8), "mig-1")
	})

	t.Run("bandwidth update is keyed by migration id", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewMigrationStore(database).UpdateMigrationBandwidthLimit("mig-1", 25); err != nil {
			t.Fatalf("UpdateMigrationBandwidthLimit() error: %v", err)
		}
		requireSingleStatement(t, rec, "SET bandwidth_limit_mbps = $1", int64(25), "mig-1")
	})

	t.Run("cancelling pending tasks only touches PENDING rows of that migration", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewMigrationStore(database).CancelPendingTasks("mig-1"); err != nil {
			t.Fatalf("CancelPendingTasks() error: %v", err)
		}
		requireSingleStatement(t, rec, "WHERE migration_id = $1 AND status = 'PENDING'", "mig-1")
	})

	t.Run("owned lookup binds both the migration and the owner", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		_, _ = NewMigrationStore(database).GetOwnedMigrationContext(context.Background(), "mig-1", "user-1")
		if len(rec.statements) != 1 {
			t.Fatalf("recorded %d statements, want 1", len(rec.statements))
		}
		got := rec.statements[0]
		if len(got.args) != 2 || got.args[0] != driver.Value("mig-1") || got.args[1] != driver.Value("user-1") {
			t.Fatalf("args = %v, want [mig-1 user-1]", got.args)
		}
	})

	t.Run("file manager transfers are selected by the caller's marker", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		rec.queryColumns = []string{"id", "picker_session_id", "status", "source", "target", "total", "processed", "failed", "skipped"}
		rec.queryRow = []driver.Value{"mig-1", "file-manager-transfer:copy", "RUNNING", "src", "dst", int64(4), int64(2), int64(1), int64(0)}

		transfers, err := NewMigrationStore(database).ListFileManagerTransfers(context.Background(), "user-1", "profile-1", "file-manager-transfer:")
		if err != nil {
			t.Fatalf("ListFileManagerTransfers() error: %v", err)
		}
		requireSingleStatement(t, rec, "m.picker_session_id LIKE $3", "user-1", "profile-1", "file-manager-transfer:")
		want := FileManagerTransfer{ID: "mig-1", Marker: "file-manager-transfer:copy", Status: "RUNNING", SourceProfileName: "src", TargetProfileName: "dst", TotalFiles: 4, ProcessedFiles: 2, FailedFiles: 1}
		if len(transfers) != 1 || transfers[0] != want {
			t.Fatalf("transfers = %+v, want [%+v]", transfers, want)
		}
	})
}

func TestMigrationStoreWorkerCallsKeepTheirFences(t *testing.T) {
	t.Run("indexing lease renewal is fenced by status and generation", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		renewed, err := NewMigrationStore(database).RenewMigrationIndexingLease(context.Background(), "mig-1", 3, 90*time.Second)
		if err != nil {
			t.Fatalf("RenewMigrationIndexingLease() error: %v", err)
		}
		if !renewed {
			t.Error("RenewMigrationIndexingLease() = false, want true when one row matches")
		}
		requireSingleStatement(t, rec, "status = 'INDEXING' AND discovery_generation = $2", "mig-1", int64(3), int64(90))
	})

	t.Run("live byte counters are keyed by migration id", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewMigrationStore(database).AddLiveBytes(context.Background(), "mig-1", 512); err != nil {
			t.Fatalf("AddLiveBytes() error: %v", err)
		}
		requireSingleStatement(t, rec, "SET live_bytes = live_bytes + $1", int64(512), "mig-1")
	})

	t.Run("owner lookup reads the migration owner", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		owner, err := NewMigrationStore(database).GetMigrationOwnerID("mig-1")
		if err != nil {
			t.Fatalf("GetMigrationOwnerID() error: %v", err)
		}
		if owner != "row-id" {
			t.Errorf("owner = %q, want the scanned user_id", owner)
		}
		requireSingleStatement(t, rec, "SELECT user_id FROM migrations WHERE id = $1", "mig-1")
	})
}

func TestTaskStoreKeepsItsClaimFences(t *testing.T) {
	t.Run("an early transition is fenced by status and claim epoch", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		var store TaskStore = NewTaskStore(database)

		if err := store.TransitionClaimedTask(context.Background(), Lease{ID: "task-1", Epoch: 5}, "PENDING"); err != nil {
			t.Fatalf("TransitionClaimedTask() error: %v", err)
		}
		requireSingleStatement(t, rec, "WHERE id = $2 AND status = 'RUNNING' AND claim_epoch = $3", "PENDING", "task-1", int64(5))
	})

	t.Run("a claim heartbeat is fenced by status and claim epoch", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		owned, err := NewTaskStore(database).HeartbeatTaskClaim(context.Background(), Lease{ID: "task-1", Epoch: 5})
		if err != nil {
			t.Fatalf("HeartbeatTaskClaim() error: %v", err)
		}
		if !owned {
			t.Error("HeartbeatTaskClaim() = false, want true when the claim row matches")
		}
		requireSingleStatement(t, rec, "WHERE id = $1 AND status = 'RUNNING' AND claim_epoch = $2", "task-1", int64(5))
	})

	t.Run("a sync heartbeat also binds the pass generation", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if _, err := NewTaskStore(database).HeartbeatSyncTaskClaim(context.Background(), Lease{ID: "task-1", Epoch: 5}, 9); err != nil {
			t.Fatalf("HeartbeatSyncTaskClaim() error: %v", err)
		}
		requireSingleStatement(t, rec, "t.pass_generation = $3", "task-1", int64(5), int64(9))
	})

	t.Run("a zero lease is rejected without touching the database", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		store := NewTaskStore(database)

		if err := store.TransitionClaimedTask(context.Background(), Lease{}, "PENDING"); err == nil {
			t.Error("TransitionClaimedTask() accepted a zero lease")
		}
		if _, err := store.HeartbeatTaskClaim(context.Background(), Lease{}); err == nil {
			t.Error("HeartbeatTaskClaim() accepted a zero lease")
		}
		if len(rec.statements) != 0 {
			t.Fatalf("recorded %d statements, want 0", len(rec.statements))
		}
	})

	t.Run("checksum verification marks only the given task", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewTaskStore(database).MarkTaskChecksumVerified(context.Background(), "task-1", "abc"); err != nil {
			t.Fatalf("MarkTaskChecksumVerified() error: %v", err)
		}
		requireSingleStatement(t, rec, "SET checksum_verified = TRUE", "task-1", "abc")
	})
}

func TestSyncStoreWorkerCallsKeepTheirGenerationFences(t *testing.T) {
	t.Run("a status change is scoped to the run generation", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		var store SyncStore = NewSyncStore(database)

		msg := "auth failed"
		if err := store.UpdateSyncJobStatusForGeneration(t.Context(), "sync-1", 3, "FAILED", &msg); err != nil {
			t.Fatalf("UpdateSyncJobStatusForGeneration() error: %v", err)
		}
		requireSingleStatement(t, rec, "WHERE id = $3 AND run_generation = $4", "FAILED", sql.NullString{String: msg, Valid: true}.String, "sync-1", int64(3))
	})

	t.Run("live bytes only count while the generation is running", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewSyncStore(database).AddSyncJobLiveBytesForGeneration(context.Background(), "sync-1", 3, 256); err != nil {
			t.Fatalf("AddSyncJobLiveBytesForGeneration() error: %v", err)
		}
		requireSingleStatement(t, rec, "run_generation = $3 AND status = 'RUNNING'", int64(256), "sync-1", int64(3))
	})

	t.Run("a non-positive byte delta never reaches the database", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewSyncStore(database).AddSyncJobLiveBytesForGeneration(context.Background(), "sync-1", 3, 0); err != nil {
			t.Fatalf("AddSyncJobLiveBytesForGeneration() error: %v", err)
		}
		if len(rec.statements) != 0 {
			t.Fatalf("recorded %d statements, want 0", len(rec.statements))
		}
	})

	t.Run("verification lease renewal is fenced by both generations", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		renewed, err := NewSyncStore(database).RenewSyncJobVerificationLease(context.Background(), "sync-1", 3, 8)
		if err != nil {
			t.Fatalf("RenewSyncJobVerificationLease() error: %v", err)
		}
		if !renewed {
			t.Error("RenewSyncJobVerificationLease() = false, want true when one row matches")
		}
		requireSingleStatement(t, rec, "AND verification_generation = $3 AND verification_lease_until > NOW()", "sync-1", int64(3), int64(8))
	})

	t.Run("verification lease release is fenced by the verification generation", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewSyncStore(database).ReleaseSyncJobVerificationLease(context.Background(), "sync-1", 8); err != nil {
			t.Fatalf("ReleaseSyncJobVerificationLease() error: %v", err)
		}
		requireSingleStatement(t, rec, "status = 'VERIFYING' AND verification_generation = $2", "sync-1", int64(8))
	})
}

func TestSyncStoreAPICallsStayOwnerAndStateScoped(t *testing.T) {
	t.Run("ownership check binds the job and the owner", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		rec.queryColumns = []string{"exists"}
		rec.queryRow = []driver.Value{true}

		owned, err := NewSyncStore(database).VerifySyncJobOwnershipContext(context.Background(), "sync-1", "user-1")
		if err != nil {
			t.Fatalf("VerifySyncJobOwnershipContext() error: %v", err)
		}
		if !owned {
			t.Error("VerifySyncJobOwnershipContext() = false, want true")
		}
		requireSingleStatement(t, rec, "FROM sync_jobs WHERE id = $1 AND user_id = $2", "sync-1", "user-1")
	})

	t.Run("owned lookup binds both the job and the owner", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		_, _ = NewSyncStore(database).GetOwnedSyncJobContext(context.Background(), "sync-1", "user-1")
		requireSingleStatement(t, rec, "user_id = $2", "sync-1", "user-1")
	})

	t.Run("failing a job only touches one that is still in flight", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		failed, err := NewSyncStore(database).FailSyncJobIfActive(context.Background(), "sync-1", "refresh failed")
		if err != nil {
			t.Fatalf("FailSyncJobIfActive() error: %v", err)
		}
		if !failed {
			t.Error("FailSyncJobIfActive() = false, want true when a row changed")
		}
		requireSingleStatement(t, rec, "WHERE id = $2 AND status IN ('INDEXING', 'RUNNING', 'VERIFYING')", "refresh failed", "sync-1")
	})

	t.Run("threads update is keyed by job id", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewSyncStore(database).UpdateSyncJobThreads("sync-1", 6); err != nil {
			t.Fatalf("UpdateSyncJobThreads() error: %v", err)
		}
		requireSingleStatement(t, rec, "SET threads = $1", int64(6), "sync-1")
	})
}

func TestScheduleStoreKeepsItsGuards(t *testing.T) {
	t.Run("ownership check binds the schedule and the owner", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		rec.queryColumns = []string{"exists"}
		rec.queryRow = []driver.Value{true}
		var store ScheduleStore = NewScheduleStore(database)

		owned, err := store.VerifyScheduleOwnershipContext(context.Background(), "sched-1", "user-1")
		if err != nil {
			t.Fatalf("VerifyScheduleOwnershipContext() error: %v", err)
		}
		if !owned {
			t.Error("VerifyScheduleOwnershipContext() = false, want true")
		}
		requireSingleStatement(t, rec, "FROM schedules WHERE id = $1 AND user_id = $2", "sched-1", "user-1")
	})

	t.Run("advancing next_run_at is a compare-and-swap on the value that was read", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		due := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
		next := due.Add(30 * time.Minute)

		advanced, err := NewScheduleStore(database).UpdateNextRunAtIfUnchangedContext(context.Background(), "sched-1", due, next)
		if err != nil {
			t.Fatalf("UpdateNextRunAtIfUnchangedContext() error: %v", err)
		}
		if !advanced {
			t.Error("UpdateNextRunAtIfUnchangedContext() = false, want true when a row matched")
		}
		requireSingleStatement(t, rec, "WHERE id = $2 AND next_run_at IS NOT DISTINCT FROM $3", next, "sched-1", due)
	})

	t.Run("deactivation is keyed by schedule id", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewScheduleStore(database).DeactivateScheduleContext(context.Background(), "sched-1"); err != nil {
			t.Fatalf("DeactivateScheduleContext() error: %v", err)
		}
		requireSingleStatement(t, rec, "SET is_active = FALSE", "sched-1")
	})

	t.Run("task schedules are deleted by task type and id", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewScheduleStore(database).DeleteSchedulesForTask("migration", "mig-1"); err != nil {
			t.Fatalf("DeleteSchedulesForTask() error: %v", err)
		}
		requireSingleStatement(t, rec, "DELETE FROM schedules WHERE task_type = $1 AND task_id = $2", "migration", "mig-1")
	})
}

func TestUserStoreKeepsItsCredentialGuards(t *testing.T) {
	t.Run("a failed login is counted and locks in one statement", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		rec.queryColumns = []string{"locked"}
		rec.queryRow = []driver.Value{true}
		var store UserStore = NewUserStore(database)

		locked, err := store.IncrementLoginFailed("user-1", 5, 15*time.Minute)
		if err != nil {
			t.Fatalf("IncrementLoginFailed() error: %v", err)
		}
		if !locked {
			t.Error("IncrementLoginFailed() = false, want the lock flag the statement returned")
		}
		if len(rec.statements) != 1 || !strings.Contains(rec.statements[0].query, "WHEN login_failed_attempts + 1 >= $2 THEN 0") {
			t.Fatalf("statements = %+v", rec.statements)
		}
		if got := rec.statements[0].args; len(got) != 3 || got[0] != driver.Value("user-1") || got[1] != driver.Value(int64(5)) {
			t.Fatalf("args = %v, want user, max attempts and a lock time", got)
		}
	})

	t.Run("a successful login clears the counter and the lock", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewUserStore(database).ResetLoginFailed("user-1"); err != nil {
			t.Fatalf("ResetLoginFailed() error: %v", err)
		}
		requireSingleStatement(t, rec, "SET login_failed_attempts = 0,", "user-1")
	})

	t.Run("a TOTP secret can only be replaced before 2FA is enabled", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		stored, err := NewUserStore(database).SetUserTOTPSecretContext(context.Background(), "user-1", "enc-secret")
		if err != nil {
			t.Fatalf("SetUserTOTPSecretContext() error: %v", err)
		}
		if !stored {
			t.Error("SetUserTOTPSecretContext() = false, want true when one row changed")
		}
		requireSingleStatement(t, rec, "AND totp_enabled = FALSE", "enc-secret", "user-1")
	})

	t.Run("a backup code is consumed only while it is still stored", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		consumed, err := NewUserStore(database).ConsumeTOTPBackupCode(context.Background(), "user-1", "hash-1")
		if err != nil {
			t.Fatalf("ConsumeTOTPBackupCode() error: %v", err)
		}
		if !consumed {
			t.Error("ConsumeTOTPBackupCode() = false, want true when one row changed")
		}
		requireSingleStatement(t, rec, "AND totp_enabled = TRUE\n\t\t  AND totp_backup_codes ? $2", "user-1", "hash-1")
	})

	t.Run("changing a password clears the forced-change flag and ends all sessions", func(t *testing.T) {
		database, d := openScriptedDB(t, scriptedRule{match: "UPDATE users", columns: []string{"token_version"}, rows: [][]driver.Value{{int64(4)}}})
		version, err := NewUserStore(database).UpdateUserPassword("user-1", "new-hash", 3)
		if err != nil || version != 4 {
			t.Fatalf("UpdateUserPassword() = (%d, %v), want version 4", version, err)
		}
		if len(d.log) != 4 || d.log[0] != "BEGIN" || !strings.Contains(d.log[1], "must_change_password = FALSE") ||
			d.log[2] != "DELETE FROM refresh_tokens WHERE user_id = $1" || d.log[3] != "COMMIT" {
			t.Fatalf("log = %v, want the update and the revocation in one transaction", d.log)
		}
		if args := d.args[d.log[1]]; len(args) != 3 || args[2] != driver.Value(int64(3)) {
			t.Fatalf("update args = %v, want the caller's token version last", args)
		}
	})

	t.Run("a password change with an outdated token version changes nothing", func(t *testing.T) {
		database, d := openScriptedDB(t, scriptedRule{match: "UPDATE users", columns: []string{"token_version"}})
		if _, err := NewUserStore(database).UpdateUserPassword("user-1", "new-hash", 3); !errors.Is(err, ErrCredentialsChanged) {
			t.Fatalf("UpdateUserPassword() error = %v, want ErrCredentialsChanged", err)
		}
		if got := d.log[len(d.log)-1]; len(d.log) != 3 || got != "ROLLBACK" {
			t.Fatalf("log = %v, want a rollback after the update", d.log)
		}
	})
}

func TestAuthTokenStoreScopesAndSequencesItsWrites(t *testing.T) {
	t.Run("revoking a session binds the session and its owner", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		var store AuthTokenStore = NewAuthTokenStore(database)

		removed, err := store.DeleteRefreshSessionForUser(context.Background(), "session-1", "user-1")
		if err != nil {
			t.Fatalf("DeleteRefreshSessionForUser() error: %v", err)
		}
		if !removed {
			t.Error("DeleteRefreshSessionForUser() = false, want true when a row was removed")
		}
		requireSingleStatement(t, rec, "DELETE FROM refresh_tokens WHERE id = $1 AND user_id = $2", "session-1", "user-1")
	})

	t.Run("sessions are listed for one user and skip expired tokens", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		rec.queryColumns = []string{"id", "user_agent", "created_at", "expires_at"}
		rec.queryRow = []driver.Value{"session-1", "Firefox", time.Now(), time.Now().Add(time.Hour)}
		sessions, err := NewAuthTokenStore(database).ListRefreshSessions(context.Background(), "user-1")
		if err != nil || len(sessions) != 1 || sessions[0].ID != "session-1" {
			t.Fatalf("ListRefreshSessions() = (%+v, %v), want one session", sessions, err)
		}
		requireSingleStatement(t, rec, "WHERE user_id = $1 AND expires_at > NOW()", "user-1")
	})

	t.Run("claiming a password reset token consumes it, sets the password and revokes sessions atomically", func(t *testing.T) {
		database, d := openScriptedDB(t, scriptedRule{
			match:   "UPDATE password_reset_tokens SET used = TRUE",
			columns: []string{"user_id"},
			rows:    [][]driver.Value{{"user-1"}},
		})

		userID, err := NewAuthTokenStore(database).ClaimPasswordResetToken(context.Background(), "token-hash", "new-password-hash")
		if err != nil || userID != "user-1" {
			t.Fatalf("ClaimPasswordResetToken() = (%q, %v), want user-1", userID, err)
		}
		var steps []string
		for _, entry := range d.log {
			switch {
			case entry == "BEGIN" || entry == "COMMIT" || entry == "ROLLBACK":
				steps = append(steps, entry)
			case strings.HasPrefix(entry, "UPDATE password_reset_tokens"):
				steps = append(steps, "consume token")
			case strings.HasPrefix(entry, "UPDATE users SET password_hash"):
				steps = append(steps, "set password")
			case strings.HasPrefix(entry, "DELETE FROM refresh_tokens WHERE user_id"):
				steps = append(steps, "revoke sessions")
			}
		}
		want := "BEGIN,consume token,set password,revoke sessions,COMMIT"
		if strings.Join(steps, ",") != want {
			t.Fatalf("steps = %v, want %s", steps, want)
		}
	})

	t.Run("an unknown reset token changes nothing and rolls back", func(t *testing.T) {
		database, d := openScriptedDB(t, scriptedRule{match: "UPDATE password_reset_tokens SET used = TRUE", columns: []string{"user_id"}})

		_, err := NewAuthTokenStore(database).ClaimPasswordResetToken(context.Background(), "bad", "hash")
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("ClaimPasswordResetToken() error = %v, want sql.ErrNoRows", err)
		}
		if got := d.log[len(d.log)-1]; got != "ROLLBACK" {
			t.Fatalf("last step = %q, want ROLLBACK", got)
		}
	})
}

func TestSettingsStoreDelegatesToSettingsPersistence(t *testing.T) {
	database, rec := openRecordingDB(t)
	var store SettingsStore = NewSettingsStore(database)

	if err := store.SetSetting("registrations_enabled", "true"); err != nil {
		t.Fatalf("SetSetting() error: %v", err)
	}
	if len(rec.statements) != 1 || !strings.Contains(rec.statements[0].query, "INSERT INTO settings") || !strings.Contains(rec.statements[0].query, "ON CONFLICT (key) DO UPDATE") {
		t.Fatalf("statements = %+v", rec.statements)
	}
	if got := rec.statements[0].args; len(got) != 2 || got[0] != driver.Value("registrations_enabled") || got[1] != driver.Value("true") {
		t.Fatalf("args = %v, want key then value", got)
	}
}

func TestMigrationStoreStaleIndexingRecoveryKeepsItsGuards(t *testing.T) {
	t.Run("scheduled recovery only touches expired INDEXING migrations that have a schedule", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		rec.queryColumns = []string{"id", "user_id"}
		rec.queryRow = []driver.Value{"mig-1", "user-1"}

		recovered, err := NewMigrationStore(database).RecoverStaleScheduledIndexingMigrations(context.Background(), "lost")
		if err != nil {
			t.Fatalf("RecoverStaleScheduledIndexingMigrations() error: %v", err)
		}
		requireSingleStatement(t, rec, "m.status = 'INDEXING'", "lost")
		for _, fragment := range []string{"indexing_lease_until <= NOW()", "EXISTS", "s.task_type = 'migration'", "RETURNING m.id, m.user_id"} {
			if !strings.Contains(rec.statements[0].query, fragment) {
				t.Errorf("query is missing guard %q: %s", fragment, rec.statements[0].query)
			}
		}
		want := []StaleIndexingMigration{{ID: "mig-1", UserID: sql.NullString{String: "user-1", Valid: true}}}
		if len(recovered) != 1 || recovered[0] != want[0] {
			t.Fatalf("recovered = %+v, want %+v", recovered, want)
		}
	})

	t.Run("schedule reactivation is keyed by the migration's task id", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		if err := NewMigrationStore(database).ReactivateMigrationSchedules(context.Background(), "mig-1"); err != nil {
			t.Fatalf("ReactivateMigrationSchedules() error: %v", err)
		}
		requireSingleStatement(t, rec, "task_type = 'migration' AND task_id = $1", "mig-1")
		if !strings.Contains(rec.statements[0].query, "is_active = TRUE") {
			t.Errorf("query must reactivate the schedule: %s", rec.statements[0].query)
		}
	})

	t.Run("the unscheduled scan excludes migrations with a schedule and live leases", func(t *testing.T) {
		database, rec := openRecordingDB(t)
		rec.queryColumns = []string{"id", "user_id"}
		rec.queryRow = []driver.Value{"mig-2", nil}

		stale, err := NewMigrationStore(database).ListStaleUnscheduledIndexingMigrations(context.Background())
		if err != nil {
			t.Fatalf("ListStaleUnscheduledIndexingMigrations() error: %v", err)
		}
		requireSingleStatement(t, rec, "NOT EXISTS (SELECT 1 FROM schedules s")
		if !strings.Contains(rec.statements[0].query, "indexing_lease_until <= NOW()") {
			t.Errorf("query must skip live leases: %s", rec.statements[0].query)
		}
		if len(stale) != 1 || stale[0].ID != "mig-2" || stale[0].UserID.Valid {
			t.Fatalf("stale = %+v, want one row with a NULL owner", stale)
		}
	})
}

func TestStaleIndexingScanReportsAnUnreadableRowButKeepsTheRest(t *testing.T) {
	database, rec := openRecordingDB(t)
	rec.queryColumns = []string{"id", "user_id"}
	rec.queryRow = []driver.Value{nil, "user-1"} // a NULL id cannot scan into a string

	got, err := NewMigrationStore(database).RecoverStaleScheduledIndexingMigrations(context.Background(), "lost")
	if err == nil {
		t.Fatal("expected the scan failure to be reported")
	}
	if len(got) != 0 {
		t.Fatalf("got = %+v, want the unreadable row skipped", got)
	}
}
