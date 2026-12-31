package db

import (
	"context"
	"database/sql"
	"errors"
	"math/rand"
	"strings"
	"testing"
)

// newReservationRun creates a run with items that are claimed for the first time.
func newReservationRun(t *testing.T, targetPaths map[string]string) (*sql.DB, func(query string, args ...any)) {
	t.Helper()
	database := newTestDatabaseWithUser(t)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := database.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	exec(`INSERT INTO fixture.restore_jobs (id) VALUES ($1)`, testID("restore"))
	exec(`INSERT INTO fixture.restore_runs (id, restore_job_id, generation, status) VALUES ($1, $2, 1, 'RUNNING')`, testID("run"), testID("restore"))
	for item, targetPath := range targetPaths {
		exec(`INSERT INTO fixture.restore_items (id, restore_run_id, snapshot_relative_path, is_dir, target_path, status, claim_epoch) VALUES ($1, $2, $3, FALSE, $4, 'RUNNING', 1)`, testID(item), testID("run"), item, targetPath)
	}
	return database, exec
}

func TestRestoreItemOwnsOneTargetPathReservation(t *testing.T) {
	database, _ := newReservationRun(t, map[string]string{"first": "/first", "second": "/second"})
	store := NewRestoreStore(database)
	reserve := func(item, targetPath string, want bool) {
		t.Helper()
		got, err := store.ReserveRestoreTargetPathContext(context.Background(), Lease{ID: testID(item), Epoch: 1}, testID("run"), targetPath, targetPath)
		if err != nil || got != want {
			t.Errorf("%s reserves %q = (%v, %v), want (%v, nil)", item, targetPath, got, err, want)
		}
	}

	reserve("first", "/A.txt", true)
	reserve("first", "/A.txt", true) // retry
	reserve("second", "/A.txt", false)
	reserve("second", "/a.txt", true)

	// A refused path leaves the old reservation in place.
	reserve("second", "/A.txt", false)
	reserve("first", "/a.txt", false)

	// A new path releases the old one.
	reserve("second", "/a (1).txt", true)
	reserve("first", "/a.txt", true)
	reserve("second", "/A.txt", true)
}

func TestLostClaimKeepsTheReservationOfTheSuccessor(t *testing.T) {
	database, exec := newReservationRun(t, map[string]string{"item": "/a.txt", "other": "/a (1).txt"})
	ctx := context.Background()
	store := NewRestoreStore(database)
	exec(`UPDATE restore_items SET claim_epoch = 2 WHERE id = $1`, testID("item"))
	if ok, err := store.ReserveRestoreTargetPathContext(ctx, Lease{ID: testID("item"), Epoch: 2}, testID("run"), "/a (1).txt", "/a (1).txt"); err != nil || !ok {
		t.Fatalf("successor reserves = (%v, %v)", ok, err)
	}
	if ok, err := store.ReserveRestoreTargetPathContext(ctx, Lease{ID: testID("item"), Epoch: 1}, testID("run"), "/a.txt", "/a.txt"); ok || !errors.Is(err, ErrRestoreItemClaimLost) {
		t.Errorf("old worker reserves = (%v, %v), want ErrRestoreItemClaimLost", ok, err)
	}
	if ok, err := store.ReserveRestoreTargetPathContext(ctx, Lease{ID: testID("other"), Epoch: 1}, testID("run"), "/a (1).txt", "/a (1).txt"); err != nil || ok {
		t.Errorf("other item reserves the path of the successor = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestReservationsOfOlderVersionsStillCount(t *testing.T) {
	database, exec := newReservationRun(t, map[string]string{"done": "/Report_1.txt", "retried": "/Notes.txt", "next": "/Report?1.txt"})
	store := NewRestoreStore(database)
	exec(`UPDATE restore_items SET status = 'COMPLETED' WHERE id = $1`, testID("done"))
	exec(`INSERT INTO restore_path_reservations (restore_run_id, canonical_path, restore_item_id) VALUES ($1, 'report_1.txt', $2), ($1, 'notes.txt', $3)`, testID("run"), testID("done"), testID("retried"))
	reserve := func(item, targetPath string, want bool) {
		t.Helper()
		got, err := store.ReserveRestoreTargetPathContext(context.Background(), Lease{ID: testID(item), Epoch: 1}, testID("run"), targetPath, targetPath)
		if err != nil || got != want {
			t.Errorf("%s reserves %q = (%v, %v), want (%v, nil)", item, targetPath, got, err, want)
		}
	}
	reserve("next", "/Report_1.txt", false)
	reserve("next", "/REPORT_1.txt", true) // another file on this target
	reserve("retried", "/Notes.txt", true)
}

// Folders and files get their names while the run is planned. When a folder moves
// later on, its contents move along with these names, before they are claimed.
func TestDirectoryRenameMovesPlannedNamesAndReservations(t *testing.T) {
	database, exec := newReservationRun(t, map[string]string{"dir": "/Ünt", "dir/A": "/Ünt/A", "dir/a": "/Ünt/a (1)", "dirt": "/Ünt!"})
	ctx := context.Background()
	store := NewRestoreStore(database)
	exec(`UPDATE restore_items SET is_dir = TRUE WHERE id = $1`, testID("dir"))
	exec(`INSERT INTO restore_path_reservations (restore_run_id, canonical_path, restore_item_id) VALUES
		($1, 'ünt', $2), ($1, 'ünt/a', $3), ($1, 'ünt/a (1)', $4), ($1, 'ünt!', $5)`, testID("run"), testID("dir"), testID("dir/A"), testID("dir/a"), testID("dirt"))

	lease := Lease{ID: testID("dir"), Epoch: 1}
	if ok, err := store.ReserveRestoreTargetPathContext(ctx, lease, testID("run"), "/Ünt (1)", "/ünt (1)"); err != nil || !ok {
		t.Fatalf("reserve = (%v, %v)", ok, err)
	}
	if err := store.SetRestoreDirectoryTargetPathContext(ctx, lease, testID("run"), "dir", "/Ünt (1)"); err != nil {
		t.Fatal(err)
	}
	for item, want := range map[string]string{
		"dir": "/Ünt (1) ünt (1)", "dir/A": "/Ünt (1)/A ünt (1)/a", "dir/a": "/Ünt (1)/a (1) ünt (1)/a (1)", "dirt": "/Ünt! ünt!",
	} {
		var got string
		if err := database.QueryRow(`SELECT i.resolved_target_path || ' ' || r.canonical_path FROM (SELECT id, COALESCE(resolved_target_path, target_path) AS resolved_target_path FROM restore_items) i
			JOIN restore_path_reservations r ON r.restore_item_id = i.id WHERE i.id = $1`, testID(item)).Scan(&got); err != nil || got != want {
			t.Errorf("%s = (%q, %v), want %q", item, got, err, want)
		}
	}
}

// The contents of a folder can move twice. A reservation that could not follow the
// first time must not break the second move.
func TestNestedDirectoryRenameAfterTakenReservations(t *testing.T) {
	database, exec := newReservationRun(t, map[string]string{
		"docs": "/docs", "docs/sub": "/docs/sub", "docs/sub/a-report.txt": "/docs/sub/a-report.txt", "docs/sub/b-report.txt": "/docs/sub/b-report.txt", "docs/sub/c.txt": "/docs/sub/c.txt",
		"docs (1)/sub": "/docs (1)/sub", "docs (1)/sub/a-report.txt": "/docs (1)/sub/a-report.txt", "docs (1)/sub/b-report.txt": "/docs (1)/sub/b-report.txt",
	})
	ctx := context.Background()
	store := NewRestoreStore(database)
	exec(`UPDATE restore_items SET is_dir = TRUE WHERE snapshot_relative_path IN ('docs', 'docs/sub', 'docs (1)/sub')`)
	exec(`INSERT INTO restore_path_reservations (restore_run_id, canonical_path, restore_item_id) SELECT restore_run_id, substring(target_path FROM 2), id FROM restore_items`)
	reserve := func(item, targetPath string) {
		t.Helper()
		if ok, err := store.ReserveRestoreTargetPathContext(ctx, Lease{ID: testID(item), Epoch: 1}, testID("run"), targetPath, targetPath); err != nil || !ok {
			t.Fatalf("%s reserves %q = (%v, %v)", item, targetPath, ok, err)
		}
	}
	for _, move := range [][2]string{{"docs", "/docs (1)"}, {"docs/sub", "/docs (1)/sub (1)"}} {
		reserve(move[0], move[1])
		if err := store.SetRestoreDirectoryTargetPathContext(ctx, Lease{ID: testID(move[0]), Epoch: 1}, testID("run"), move[0], move[1]); err != nil {
			t.Fatalf("move %s: %v", move[0], err)
		}
	}
	for _, name := range []string{"a-report.txt", "b-report.txt", "c.txt"} {
		reserve("docs/sub/"+name, "/docs (1)/sub (1)/"+name)
	}
	var wrong int
	if err := database.QueryRow(`SELECT count(*) FROM restore_items i LEFT JOIN restore_path_reservations r ON r.restore_item_id = i.id WHERE '/' || r.canonical_path IS DISTINCT FROM i.target_path`).Scan(&wrong); err != nil || wrong != 0 {
		t.Errorf("%d items without the reservation of their path (%v)", wrong, err)
	}
}

// A path that is too long for the index of the reservations concerns only its own
// item, neither the planning of the run nor the move of a folder.
func TestVeryLongPathsDoNotFailOtherItems(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	name := func(length int) string { // Hardly compressible, as compression would hide the limit.
		var b strings.Builder
		for range length {
			b.WriteByte(byte('!' + random.Intn(94)))
		}
		return strings.ReplaceAll(b.String(), "/", "_")
	}
	long, nearLimit := "/dir/"+name(4000), "/dir/"+name(maxPlannedKeyBytes-len("dir/"))
	database, exec := newReservationRun(t, map[string]string{"dir": "/dir", "dir/long": "/x", "dir/near": "/x", "dir/short": "/x"})
	ctx := context.Background()
	exec(`UPDATE restore_items SET is_dir = snapshot_relative_path = 'dir', status = 'PENDING'`)
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := reserveRestoreTargetsTx(ctx, tx, testID("run"), []RestoreTargetPath{
		{"dir", "/dir", "/dir"}, {"dir/long", long, long}, {"dir/near", nearLimit, nearLimit}, {"dir/short", "/dir/short", "/dir/short"},
	}); err != nil {
		t.Fatalf("plan: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check := func(want map[string]string, reserved string) {
		t.Helper()
		for item, targetPath := range want {
			var got string
			if err := database.QueryRow(`SELECT target_path FROM restore_items WHERE id = $1`, testID(item)).Scan(&got); err != nil || got != targetPath {
				t.Errorf("%s goes to %.40q (%v), want %.40q", item, got, err, targetPath)
			}
		}
		var got string
		if err := database.QueryRow(`SELECT string_agg(i.snapshot_relative_path, ' ' ORDER BY i.snapshot_relative_path) FROM restore_path_reservations r JOIN restore_items i ON i.id = r.restore_item_id`).Scan(&got); err != nil || got != reserved {
			t.Errorf("reservations of %q (%v), want %q", got, err, reserved)
		}
	}
	check(map[string]string{"dir/long": long, "dir/near": nearLimit, "dir/short": "/dir/short"}, "dir dir/near dir/short")

	exec(`UPDATE restore_items SET status = 'RUNNING' WHERE id = $1`, testID("dir"))
	store, lease := NewRestoreStore(database), Lease{ID: testID("dir"), Epoch: 1}
	moved := "/dir" + strings.Repeat(" (1)", 30)
	if ok, err := store.ReserveRestoreTargetPathContext(ctx, lease, testID("run"), moved, moved); err != nil || !ok {
		t.Fatalf("reserve = (%v, %v)", ok, err)
	}
	if err := store.SetRestoreDirectoryTargetPathContext(ctx, lease, testID("run"), "dir", moved); err != nil {
		t.Fatalf("move: %v", err)
	}
	check(map[string]string{
		"dir/long": moved + strings.TrimPrefix(long, "/dir"), "dir/near": moved + strings.TrimPrefix(nearLimit, "/dir"), "dir/short": moved + "/short",
	}, "dir dir/short")
}
