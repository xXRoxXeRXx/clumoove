package jobrules

import (
	"testing"
	"time"
)

func TestNewMigrationRejectsMailFoldersWithTraversal(t *testing.T) {
	imap := Endpoint{Provider: "imap"}
	for folder, want := range map[string]error{"/": nil, "/INBOX/Work": nil, "/../x": ErrFolderPathInvalid, `/a\..\x`: ErrFolderPathInvalid} {
		_, _, err := NewMigration(Migration{Source: imap, Target: imap, Mails: []string{"/INBOX", folder}}, time.Now())
		if want == nil && err != nil || want != nil && err != want {
			t.Errorf("%q: error = %v, want %v", folder, err, want)
		}
	}
}
