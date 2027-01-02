package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"testing"

	"backend/internal/db"
	"backend/internal/imaptest"
	"backend/internal/storage"
)

// vanishingMailSource answers the download of one message with err.
type vanishingMailSource struct {
	*storage.IMAPProvider
	uid uint32
	err error
}

func (s vanishingMailSource) StreamMailMessage(ctx context.Context, mailbox string, uidValidity, uid uint32) (io.ReadCloser, error) {
	if uid == s.uid {
		return nil, s.err
	}
	return s.IMAPProvider.StreamMailMessage(ctx, mailbox, uidValidity, uid)
}

func TestMailBackupWithMessagesDeletedDuringTheRun(t *testing.T) {
	for _, tt := range []struct {
		name      string
		err       error
		wantState string
		wantFiles int
	}{
		{"deleted message", fmt.Errorf("fetch: %w", storage.ErrNotFound), "COMPLETED", 1},
		{"renumbered folder", fmt.Errorf("select: %w", storage.ErrIMAPUIDValidityChanged), "FAILED", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			labels := []string{`\Inbox`, "Work"}
			message := imaptest.Message{UID: 1, GmailMsgID: 11, Labels: labels, Body: []byte("Message-ID: <a@x.test>\r\nSubject: A\r\n\r\nA\r\n")}
			server := imaptest.New(t, imaptest.Options{
				TLSMode: imaptest.ModeImplicitTLS, ServerNames: []string{"imap.gmail.com"},
				Users: map[string]string{"alice@gmail.com": "secret"}, GmailExtensions: true,
				Mailboxes: []imaptest.Mailbox{
					{Name: "INBOX", Delimiter: '/', UIDValidity: 1, Messages: []imaptest.Message{
						message,
						{UID: 2, GmailMsgID: 12, Labels: []string{`\Inbox`}, Body: []byte("Message-ID: <b@x.test>\r\nSubject: B\r\n\r\nB\r\n")},
					}},
					{Name: "Work", Delimiter: '/', UIDValidity: 2, Messages: []imaptest.Message{message}},
				},
			})
			job := formatTestJob(1)
			job.SourceProvider, job.TargetProvider, job.ResourceType, job.SelectedPaths = "gmail", "nextcloud", "mails", nil
			run := &db.BackupRun{ID: "run-1", Generation: 1, Trigger: "MANUAL", State: "SCANNING"}
			store := newInMemoryMailBackupStore(job, run)
			coord := mustNewTestCoordinator(t, Config{
				Store: store,
				ProviderFactory: func(context.Context, *db.BackupJob) (SourceProvider, TargetProvider, error) {
					source := vanishingMailSource{newTestGmailSource(t, server, "alice@gmail.com", "secret"), 2, tt.err}
					return source, &minimalBackupTarget{files: map[string][]byte{}}, nil
				},
			})
			if _, err := coord.PollOnce(context.Background()); err != nil {
				t.Fatalf("PollOnce: %v", err)
			}
			if run.State != tt.wantState {
				t.Fatalf("run = (%s, %q), want %s", run.State, run.ErrorCode.String, tt.wantState)
			}
			if tt.wantState != "COMPLETED" {
				return
			}
			if run.TotalFiles != tt.wantFiles || run.ProcessedFiles != tt.wantFiles {
				t.Fatalf("files = %d of %d, want %d", run.ProcessedFiles, run.TotalFiles, tt.wantFiles)
			}
			for _, items := range store.items {
				for _, item := range items {
					if item.IsDir {
						continue
					}
					var meta db.MailSnapshotMetadata
					if err := json.Unmarshal(item.Metadata, &meta); err != nil {
						t.Fatal(err)
					}
					if want := map[string]string{"INBOX": `\Inbox`, "Work": "Work"}; !maps.Equal(meta.FolderLabels, want) {
						t.Fatalf("folder labels = %v, want %v", meta.FolderLabels, want)
					}
				}
			}
		})
	}
}
