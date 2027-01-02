package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/storage"
)

// unreliableMailSource loses its connection to the mail server as told.
type unreliableMailSource struct {
	*storage.IMAPProvider
	// lost is how many downloads of a message still fail.
	lost     map[uint32]int
	streamed map[uint32]int
	// listing and children fail the listing of all folders or of the folders
	// below /INBOX.
	listing, children error
}

func (s *unreliableMailSource) StreamMailMessage(ctx context.Context, mailbox string, uidValidity, uid uint32) (io.ReadCloser, error) {
	if s.lost[uid] > 0 {
		s.lost[uid]--
		return nil, fmt.Errorf("fetch: %w", storage.ErrServerUnreachable)
	}
	s.streamed[uid]++
	return s.IMAPProvider.StreamMailMessage(ctx, mailbox, uidValidity, uid)
}

func (s *unreliableMailSource) ListMailFolders(ctx context.Context) ([]storage.MailFolder, error) {
	if s.listing != nil {
		return nil, s.listing
	}
	return s.IMAPProvider.ListMailFolders(ctx)
}

func (s *unreliableMailSource) GetDirectoryListing(ctx context.Context, resourceType, path string) ([]storage.CloudResource, error) {
	if s.children != nil && path == "/INBOX" {
		return nil, s.children
	}
	return s.IMAPProvider.GetDirectoryListing(ctx, resourceType, path)
}

// unreliableMailBackup prepares a run over a mailbox with two messages.
func unreliableMailBackup(t *testing.T, source *unreliableMailSource) (*Coordinator, *db.BackupJob, *db.BackupRun, *inMemoryMailBackupStore) {
	t.Helper()
	previous := mailReconnectDelays
	mailReconnectDelays = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { mailReconnectDelays = previous })

	server := imaptest.New(t, imaptest.Options{
		Users: map[string]string{"user@example.test": "secret"},
		Mailboxes: []imaptest.Mailbox{{Name: "INBOX", UIDValidity: 1, Messages: []imaptest.Message{
			{UID: 1, Body: []byte("Message-ID: <a@x.test>\r\nSubject: A\r\n\r\nA\r\n")},
			{UID: 2, Body: []byte("Message-ID: <b@x.test>\r\nSubject: B\r\n\r\nB\r\n")},
		}}},
	})
	source.streamed = map[uint32]int{}
	job := formatTestJob(1)
	job.SourceProvider, job.TargetProvider, job.ResourceType, job.SelectedPaths = "imap", "nextcloud", "mails", db.StringArray{"/INBOX"}
	run := &db.BackupRun{ID: "run-1", Generation: 1, Trigger: "manual", State: "QUEUED"}
	store := newInMemoryMailBackupStore(job, run)
	target := &minimalBackupTarget{files: map[string][]byte{}}
	coord := mustNewTestCoordinator(t, Config{
		Store: store,
		ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
			source.IMAPProvider = newTestIMAPSource(t, server, "user@example.test", "secret")
			return source, target, nil
		},
	})
	return coord, job, run, store
}

func pollBackup(t *testing.T, coord *Coordinator) {
	t.Helper()
	if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
		t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
	}
}

func TestMailBackupSurvivesALostConnection(t *testing.T) {
	coord, _, run, _ := unreliableMailBackup(t, &unreliableMailSource{lost: map[uint32]int{1: 2, 2: 1}})
	pollBackup(t, coord)
	if run.State != "COMPLETED" || run.ProcessedFiles != 2 {
		t.Fatalf("run = (%s, %q) with %d files, want COMPLETED with 2", run.State, run.ErrorCode.String, run.ProcessedFiles)
	}
}

func TestMailBackupWaitsForAnUnreachableServerAndKeepsItsProgress(t *testing.T) {
	source := &unreliableMailSource{lost: map[uint32]int{2: 100}}
	coord, job, run, store := unreliableMailBackup(t, source)
	before := time.Now()
	pollBackup(t, coord)
	if run.State != "WAITING_RATE_LIMIT" || !run.ResumeAfter.Valid || run.ResumeAfter.Time.Before(before.Add(mailServerRetryDelay-time.Minute)) {
		t.Fatalf("run = %s until %v, want WAITING_RATE_LIMIT for about %v", run.State, run.ResumeAfter, mailServerRetryDelay)
	}
	if visible := store.listVisibleSnapshots(); len(visible) != 0 {
		t.Fatalf("%d visible snapshots while waiting, want none", len(visible))
	}

	source.lost[2] = 0
	due := sql.NullTime{Time: time.Now().Add(-time.Minute), Valid: true}
	run.ResumeAfter, job.ResumeAfter = due, due
	pollBackup(t, coord)
	if run.State != "COMPLETED" || source.streamed[1] != 1 || source.streamed[2] != 1 {
		t.Fatalf("resumed run = %s, downloads = %v, want COMPLETED and one download per message", run.State, source.streamed)
	}
}

// Without any progress the run must not wait again and again.
func TestMailBackupFailsIfTheServerIsNeverReachable(t *testing.T) {
	coord, _, run, _ := unreliableMailBackup(t, &unreliableMailSource{lost: map[uint32]int{1: 100, 2: 100}})
	pollBackup(t, coord)
	if run.State != "FAILED" {
		t.Fatalf("run = %s, want FAILED", run.State)
	}
}

func TestMailBackupIsNotCompleteWithoutItsFolderList(t *testing.T) {
	refused := errors.New("LIST refused")
	for name, source := range map[string]*unreliableMailSource{
		"all folders": {listing: refused},
		"subfolders":  {children: refused},
	} {
		t.Run(name, func(t *testing.T) {
			coord, _, run, store := unreliableMailBackup(t, source)
			pollBackup(t, coord)
			if run.State != "FAILED" || len(store.listVisibleSnapshots()) != 0 {
				t.Fatalf("run = %s with %d visible snapshots, want FAILED without one", run.State, len(store.listVisibleSnapshots()))
			}
		})
	}
}
