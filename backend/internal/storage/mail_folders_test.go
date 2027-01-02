package storage

import (
	"context"
	"testing"

	"backend/internal/imaptest"
)

func TestDetectMailFolderRole(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		specialUse string
		want       string
	}{
		// RFC 6154 takes precedence over folder name
		{name: "rfc6154 sent overrides custom name", path: "/MyOutbox", specialUse: "sent", want: MailRoleSent},
		{name: "rfc6154 archive overrides sent name", path: "/Sent", specialUse: "archive", want: MailRoleArchive},
		{name: "rfc6154 drafts", path: "/WorkInProgress", specialUse: "drafts", want: MailRoleDrafts},
		{name: "rfc6154 junk", path: "/CustomSpam", specialUse: "junk", want: MailRoleJunk},
		{name: "rfc6154 trash", path: "/CustomBin", specialUse: "trash", want: MailRoleTrash},

		// INBOX
		{name: "inbox uppercase", path: "/INBOX", want: MailRoleInbox},
		{name: "inbox lowercase", path: "/inbox", want: MailRoleInbox},

		// English names
		{name: "english sent", path: "/Sent", want: MailRoleSent},
		{name: "english sent items", path: "/Sent Items", want: MailRoleSent},
		{name: "english sent mail nested", path: "/[Gmail]/Sent Mail", want: MailRoleSent},
		{name: "english drafts", path: "/Drafts", want: MailRoleDrafts},
		{name: "english archive", path: "/Archive", want: MailRoleArchive},
		{name: "english spam", path: "/Spam", want: MailRoleJunk},
		{name: "english junk email", path: "/Junk E-mail", want: MailRoleJunk},
		{name: "english trash", path: "/Trash", want: MailRoleTrash},
		{name: "english deleted items", path: "/Deleted Items", want: MailRoleTrash},

		// German names
		{name: "german gesendet", path: "/Gesendet", want: MailRoleSent},
		{name: "german gesendete objekte", path: "/Gesendete Objekte", want: MailRoleSent},
		{name: "german gesendete elemente", path: "/INBOX/Gesendete Elemente", want: MailRoleSent},
		{name: "german entwuerfe umlaut", path: "/Entwürfe", want: MailRoleDrafts},
		{name: "german entwuerfe ascii", path: "/Entwuerfe", want: MailRoleDrafts},
		{name: "german archiv", path: "/Archiv", want: MailRoleArchive},
		{name: "german unerwuenscht", path: "/Unerwünscht", want: MailRoleJunk},
		{name: "german junk-e-mail", path: "/Junk-E-Mail", want: MailRoleJunk},
		{name: "german papierkorb", path: "/Papierkorb", want: MailRoleTrash},
		{name: "german geloeschte elemente", path: "/Gelöschte Elemente", want: MailRoleTrash},
		{name: "german geloeschte objekte", path: "/Gelöschte Objekte", want: MailRoleTrash},

		// Regular custom folders
		{name: "custom folder", path: "/Projects", want: ""},
		{name: "nested custom folder", path: "/Projects/2025", want: ""},
		{name: "sent below a custom folder", path: "/Clients/Acme/Sent", want: ""},
		{name: "bin below a custom folder", path: "/Projects/Bin", want: ""},
		{name: "trash below inbox", path: "/INBOX/Trash", want: MailRoleTrash},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DetectMailFolderRole(tc.path, tc.specialUse)
			if got != tc.want {
				t.Fatalf("DetectMailFolderRole(%q, %q) = %q, want %q", tc.path, tc.specialUse, got, tc.want)
			}
		})
	}
}

func TestBuildDefaultMailFolderMapping(t *testing.T) {
	source := []MailFolder{
		{Path: "/INBOX", Name: "INBOX", Role: MailRoleInbox},
		{Path: "/Gesendete Objekte", Name: "Gesendete Objekte", SpecialUse: "sent", Role: MailRoleSent},
		{Path: "/Entwürfe", Name: "Entwürfe", Role: MailRoleDrafts},
		{Path: "/Archiv", Name: "Archiv", Role: MailRoleArchive},
		{Path: "/Werbung", Name: "Werbung", SpecialUse: "junk", Role: MailRoleJunk},
		{Path: "/Papierkorb", Name: "Papierkorb", Role: MailRoleTrash},
		{Path: "/Projects", Name: "Projects"},
		{Path: "/Projects/2025", Name: "2025"},
		{Path: "/Container", Name: "Container", NoSelect: true},
	}
	target := []MailFolder{
		{Path: "/INBOX", Name: "INBOX", Role: MailRoleInbox},
		{Path: "/Sent Items", Name: "Sent Items", SpecialUse: "sent", Role: MailRoleSent},
		{Path: "/Drafts", Name: "Drafts", Role: MailRoleDrafts},
		{Path: "/Archive", Name: "Archive", SpecialUse: "archive", Role: MailRoleArchive},
		{Path: "/Junk", Name: "Junk", SpecialUse: "junk", Role: MailRoleJunk},
		{Path: "/Trash", Name: "Trash", Role: MailRoleTrash},
	}

	mapping, defaultSelected := BuildDefaultMailFolderMapping(source, target)

	wantMapping := map[string]string{
		"/INBOX":             "/INBOX",
		"/Gesendete Objekte": "/Sent Items",
		"/Entwürfe":          "/Drafts",
		"/Archiv":            "/Archive",
		"/Werbung":           "/Junk",
		"/Papierkorb":        "/Trash",
		"/Projects":          "/Projects",
		"/Projects/2025":     "/Projects/2025",
	}
	if len(mapping) != len(wantMapping) {
		t.Fatalf("mapping length = %d (%v), want %d (%v)", len(mapping), mapping, len(wantMapping), wantMapping)
	}
	for k, want := range wantMapping {
		if got := mapping[k]; got != want {
			t.Errorf("mapping[%q] = %q, want %q", k, got, want)
		}
	}

	selectedSet := make(map[string]bool, len(defaultSelected))
	for _, p := range defaultSelected {
		selectedSet[p] = true
	}
	if selectedSet["/Werbung"] {
		t.Errorf("expected spam folder /Werbung to be deselected by default")
	}
	if selectedSet["/Papierkorb"] {
		t.Errorf("expected trash folder /Papierkorb to be deselected by default")
	}
	if selectedSet["/Container"] {
		t.Errorf("expected noselect folder /Container to be excluded from default selection")
	}
	for _, mustBeSelected := range []string{"/INBOX", "/Gesendete Objekte", "/Entwürfe", "/Archiv", "/Projects", "/Projects/2025"} {
		if !selectedSet[mustBeSelected] {
			t.Errorf("expected %q to be selected by default", mustBeSelected)
		}
	}
}

func TestResolveMailTargetFolder(t *testing.T) {
	mapping := map[string]string{
		"/Gesendete Objekte": "/Sent",
		"/Projects":          "/Work/Projects",
	}

	tests := []struct {
		src  string
		want string
	}{
		{src: "/Gesendete Objekte", want: "/Sent"},
		{src: "/Gesendete Objekte/2025", want: "/Sent/2025"},
		{src: "/Projects/Invoices/Q1", want: "/Work/Projects/Invoices/Q1"},
		{src: "/Unmapped/Sub", want: "/Unmapped/Sub"},
		{src: "INBOX", want: "/INBOX"},
	}

	for _, tc := range tests {
		if got := ResolveMailTargetFolder(tc.src, mapping); got != tc.want {
			t.Errorf("ResolveMailTargetFolder(%q) = %q, want %q", tc.src, got, tc.want)
		}
	}
}

func TestIMAPProviderListMailFoldersWithDotDelimiterAndSpecialUse(t *testing.T) {
	srv := imaptest.New(t, imaptest.Options{
		TLSMode:          imaptest.ModeImplicitTLS,
		Users:            map[string]string{"alice": "secret"},
		DefaultDelimiter: '.',
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '.'},
			{Name: "INBOX.Gesendet", Delimiter: '.', Attrs: []string{`\Sent`}},
			{Name: "INBOX.Papierkorb", Delimiter: '.'},
			{Name: "Projects.2025", Delimiter: '.'},
		},
	})

	prov := newTestIMAPProvider(t, "imaps://"+srv.Host()+":"+srv.Port(), "alice", "secret", srv)
	defer prov.Close()

	folders, err := prov.ListMailFolders(context.Background())
	if err != nil {
		t.Fatalf("ListMailFolders failed: %v", err)
	}

	byPath := make(map[string]MailFolder, len(folders))
	for _, f := range folders {
		byPath[f.Path] = f
	}

	if f, ok := byPath["/INBOX/Gesendet"]; !ok {
		t.Fatalf("missing /INBOX/Gesendet in %+v", folders)
	} else if f.Role != MailRoleSent || f.SpecialUse != "sent" {
		t.Errorf("Gesendet role=%q specialUse=%q, want sent/sent", f.Role, f.SpecialUse)
	}

	if f, ok := byPath["/INBOX/Papierkorb"]; !ok {
		t.Fatalf("missing /INBOX/Papierkorb in %+v", folders)
	} else if f.Role != MailRoleTrash {
		t.Errorf("Papierkorb role=%q, want trash", f.Role)
	}

	if f, ok := byPath["/Projects/2025"]; !ok {
		t.Fatalf("missing /Projects/2025 in %+v", folders)
	} else if f.Role != "" {
		t.Errorf("Projects/2025 role=%q, want empty", f.Role)
	}
}
