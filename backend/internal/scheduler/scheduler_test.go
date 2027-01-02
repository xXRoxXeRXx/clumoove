package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"backend/internal/db"
)

func TestShouldDeactivateScheduleForTriggerError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "missing linked job",
			err:  fmt.Errorf("fetch sync job: %w", sql.ErrNoRows),
			want: true,
		},
		{
			name: "non runnable linked job",
			err:  fmt.Errorf("paused: %w", errScheduleTargetNotRunnable),
			want: true,
		},
		{
			name: "transient database failure",
			err:  errors.New("database connection reset"),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldDeactivateScheduleForTriggerError(tt.err); got != tt.want {
				t.Errorf("shouldDeactivateScheduleForTriggerError(%v) = %t, want %t", tt.err, got, tt.want)
			}
		})
	}
}

func TestValidateCronExpression(t *testing.T) {
	valid := []string{
		"*/30 * * * *", // every 30 minutes
		"0 * * * *",    // hourly
		"0 2 * * *",    // daily at 02:00
		"*/15 * * * *", // every 15 minutes
		"0 0 * * 0",    // weekly on Sunday midnight
		"0 0 1 * *",    // monthly on the 1st
	}

	for _, expr := range valid {
		if err := ValidateCronExpression(expr); err != nil {
			t.Errorf("expected %q to be valid, got error: %v", expr, err)
		}
	}

	invalid := []string{
		"",
		"not-a-cron",
		"*/30 * *",       // too few fields
		"*/30 * * * * *", // too many fields (6-field with seconds)
		"99 * * * *",     // minute out of range
		"* * * *",        // too few fields
		"@daily",         // descriptors are deliberately unsupported
	}
	for _, expr := range invalid {
		if err := ValidateCronExpression(expr); err == nil {
			t.Errorf("expected %q to be invalid, but it passed validation", expr)
		}
	}
}

func TestNextRunEvery30Minutes(t *testing.T) {
	expr := "*/30 * * * *"
	now := time.Date(2026, 7, 11, 10, 5, 0, 0, time.UTC)
	next, err := NextRunFrom(expr, now)
	if err != nil {
		t.Fatalf("NextRunFrom returned error: %v", err)
	}

	// From 10:05, the next :00/:30 boundary is 10:30 → 25 minutes later.
	want := time.Date(2026, 7, 11, 10, 30, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Errorf("NextRunFrom(%q, 10:05) = %s, want %s", expr, next.Format(time.RFC3339), want.Format(time.RFC3339))
	}

	diff := next.Sub(now)
	if diff != 25*time.Minute {
		t.Errorf("expected next run 25 minutes later, got %s", diff)
	}
}

func TestNextRunHourly(t *testing.T) {
	expr := "0 * * * *"
	now := time.Date(2026, 7, 11, 10, 45, 0, 0, time.UTC)
	next, err := NextRunFrom(expr, now)
	if err != nil {
		t.Fatalf("NextRunFrom returned error: %v", err)
	}

	want := time.Date(2026, 7, 11, 11, 0, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Errorf("NextRunFrom(%q, 10:45) = %s, want %s", expr, next.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

func TestNextRunDailyAt2AM(t *testing.T) {
	expr := "0 2 * * *"
	// Just after 02:00 → next run is tomorrow 02:00
	now := time.Date(2026, 7, 11, 3, 0, 0, 0, time.UTC)
	next, err := NextRunFrom(expr, now)
	if err != nil {
		t.Fatalf("NextRunFrom returned error: %v", err)
	}

	want := time.Date(2026, 7, 12, 2, 0, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Errorf("NextRunFrom(%q, 03:00) = %s, want %s", expr, next.Format(time.RFC3339), want.Format(time.RFC3339))
	}

	// Just before 02:00 → next run is today 02:00
	now = time.Date(2026, 7, 11, 1, 0, 0, 0, time.UTC)
	next, err = NextRunFrom(expr, now)
	if err != nil {
		t.Fatalf("NextRunFrom returned error: %v", err)
	}
	want = time.Date(2026, 7, 11, 2, 0, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Errorf("NextRunFrom(%q, 01:00) = %s, want %s", expr, next.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

func TestNextRunIsStrictlyInTheFuture(t *testing.T) {
	expr := "*/30 * * * *"
	now := time.Date(2026, 7, 11, 10, 0, 0, 0, time.UTC) // exactly on a boundary
	next, err := NextRunFrom(expr, now)
	if err != nil {
		t.Fatalf("NextRunFrom returned error: %v", err)
	}
	// cron.Next returns the *next* occurrence strictly after `now`, so 10:30 not 10:00.
	want := time.Date(2026, 7, 11, 10, 30, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Errorf("NextRunFrom on boundary = %s, want %s (must be strictly future)", next.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

func TestNextRunInLocationPersistsUTC(t *testing.T) {
	from := time.Date(2026, 7, 11, 23, 30, 0, 0, time.UTC)
	next, err := NextRunInLocation("0 2 * * *", "Europe/Berlin", from)
	if err != nil {
		t.Fatalf("NextRunInLocation returned error: %v", err)
	}

	// 23:30 UTC is 01:30 CEST, so the next 02:00 local run is 00:00 UTC.
	want := time.Date(2026, 7, 12, 0, 0, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Errorf("NextRunInLocation() = %s, want %s", next.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	if next.Location() != time.UTC {
		t.Errorf("NextRunInLocation returned %s, want UTC", next.Location())
	}
}

func TestNextRunInLocationRejectsInvalidTimezone(t *testing.T) {
	if _, err := NextRunInLocation("0 2 * * *", "not/a-timezone", time.Now()); err == nil {
		t.Fatal("NextRunInLocation accepted an invalid timezone")
	}
}

func TestNextSyncRunAtSupportsNinetyMinutes(t *testing.T) {
	from := time.Date(2026, 7, 11, 10, 5, 0, 0, time.UTC)
	next, err := nextSyncRunAt(90, from)
	if err != nil {
		t.Fatalf("nextSyncRunAt returned error: %v", err)
	}
	want := time.Date(2026, 7, 11, 11, 35, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Errorf("nextSyncRunAt(90, %s) = %s, want %s", from.Format(time.RFC3339), next.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

func TestNextSyncRunAtRejectsInvalidInterval(t *testing.T) {
	if _, err := nextSyncRunAt(0, time.Now()); err == nil {
		t.Fatal("nextSyncRunAt accepted a zero-minute interval")
	}
}

func TestIsJobActiveStatus(t *testing.T) {
	active := []string{"RUNNING", "INDEXING", "VERIFYING", "PAUSED_CONNECTION_LOSS", "WAITING_RATE_LIMIT"}
	for _, s := range active {
		if !isJobActiveStatus(s) {
			t.Errorf("status %q should be considered active (overlap protection)", s)
		}
	}

	inactive := []string{
		"PENDING", "SCHEDULED", "COMPLETED", "FAILED",
		"", "UNKNOWN",
	}
	for _, s := range inactive {
		if isJobActiveStatus(s) {
			t.Errorf("status %q should NOT be considered active", s)
		}
	}
}

type stubBackupScheduleStore struct {
	db.BackupStore
	info db.BackupScheduleInfo
}

func (s stubBackupScheduleStore) GetBackupScheduleInfoContext(_ context.Context, _ string) (db.BackupScheduleInfo, error) {
	return s.info, nil
}

func TestBackupIsJobActiveWhileWaitingRateLimit(t *testing.T) {
	for _, status := range []string{"QUEUED", "SCANNING", "RUNNING", "VERIFYING", "WAITING_RATE_LIMIT"} {
		sched := &Scheduler{backups: stubBackupScheduleStore{info: db.BackupScheduleInfo{Status: status}}}
		active, err := sched.isJobActive(context.Background(), "backup", "job-1")
		if err != nil {
			t.Fatalf("isJobActive(%q) error = %v", status, err)
		}
		if !active {
			t.Errorf("isJobActive(backup, %q) = false, want true so scheduled runs are skipped", status)
		}
	}
}
