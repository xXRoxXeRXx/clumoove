package storage

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"backend/internal/imaptest"
)

func newMailManagerTestProvider(t *testing.T) (*IMAPProvider, *imaptest.Server) {
	t.Helper()
	srv := imaptest.New(t, imaptest.Options{
		TLSMode: imaptest.ModeImplicitTLS,
		Users:   map[string]string{"alice": "secret"},
		Mailboxes: []imaptest.Mailbox{
			{Name: "INBOX", Delimiter: '/', Messages: []imaptest.Message{
				{UID: 1, InternalDate: time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC), Body: []byte("From: a@example.com\r\nSubject: First/one\r\nDate: Wed, 01 Jan 2025 10:00:00 +0000\r\nMessage-ID: <1@x>\r\n\r\nhello one\r\n")},
				{UID: 2, InternalDate: time.Date(2025, 1, 2, 10, 0, 0, 0, time.UTC), Body: []byte("From: b@example.com\r\nSubject: Second\r\nDate: Thu, 02 Jan 2025 10:00:00 +0000\r\nMessage-ID: <2@x>\r\n\r\nhello two\r\n")},
				{UID: 3, InternalDate: time.Date(2025, 1, 3, 10, 0, 0, 0, time.UTC), Body: []byte("From: c@example.com\r\n\r\nno subject\r\n")},
			}},
			{Name: "INBOX/Projects", Delimiter: '/'},
			{Name: "Archive", Delimiter: '/'},
		},
	})
	prov := newTestIMAPProvider(t, "imaps://"+srv.Host()+":"+srv.Port(), "alice", "secret", srv)
	t.Cleanup(func() { _ = prov.Close() })
	return prov, srv
}

func TestIMAPManagerListsFoldersAndMessagesReadOnly(t *testing.T) {
	prov, srv := newMailManagerTestProvider(t)
	ctx := context.Background()

	root, err := prov.ListManager(ctx, ManagerLocator{Path: "/"}, ManagerListOptions{Limit: 50})
	if err != nil {
		t.Fatalf("list root: %v", err)
	}
	var names []string
	for _, item := range root.Items {
		if !item.IsDir || item.Locator.NativeID == "" {
			t.Fatalf("root entry %+v must be a folder with native ID", item)
		}
		names = append(names, item.Name)
	}
	if strings.Join(names, ",") != "Archive,INBOX" {
		t.Fatalf("root folders = %v", names)
	}

	inbox, err := prov.ListManager(ctx, ManagerLocator{Path: "/INBOX", NativeID: "dir:/INBOX"}, ManagerListOptions{Limit: 50})
	if err != nil {
		t.Fatalf("list inbox: %v", err)
	}
	if len(inbox.Items) != 4 || inbox.NextCursor != "" {
		t.Fatalf("inbox items = %d cursor %q, want 4 and no cursor", len(inbox.Items), inbox.NextCursor)
	}
	if !inbox.Items[0].IsDir || inbox.Items[0].Name != "Projects" {
		t.Fatalf("first inbox entry = %+v, want Projects folder", inbox.Items[0])
	}
	var gotNames []string
	for _, item := range inbox.Items[1:] {
		if item.IsDir || item.MIMEType != "message/rfc822" || strings.ContainsAny(item.Name, "/\\") {
			t.Fatalf("bad message entry %+v", item)
		}
		gotNames = append(gotNames, item.Name)
	}
	if strings.Join(gotNames, "|") != "3.eml|Second.eml|First one.eml" {
		t.Fatalf("message names = %v", gotNames)
	}
	if srv.HasMutatingCommands() {
		t.Fatalf("browsing issued mutating commands: %v", srv.MutatingCommands())
	}
}

func TestIMAPManagerPaginatesNewestFirstAcrossFolders(t *testing.T) {
	prov, _ := newMailManagerTestProvider(t)
	ctx := context.Background()
	locator := ManagerLocator{Path: "/INBOX", NativeID: "dir:/INBOX"}

	first, err := prov.ListManager(ctx, locator, ManagerListOptions{Limit: 2})
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if len(first.Items) != 2 || first.NextCursor != "2" {
		t.Fatalf("page 1 = %d items cursor %q", len(first.Items), first.NextCursor)
	}
	second, err := prov.ListManager(ctx, locator, ManagerListOptions{Limit: 2, Cursor: first.NextCursor})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(second.Items) != 2 || second.NextCursor != "" {
		t.Fatalf("page 2 = %d items cursor %q", len(second.Items), second.NextCursor)
	}
	seen := map[string]bool{}
	for _, item := range append(first.Items, second.Items...) {
		if seen[item.Locator.NativeID] {
			t.Fatalf("duplicate entry %q across pages", item.Locator.NativeID)
		}
		seen[item.Locator.NativeID] = true
	}
	// Newest message (UID 3) belongs on page 1, right after the sub-folder.
	if !strings.HasPrefix(first.Items[1].Locator.NativeID, "msg:") || !strings.HasSuffix(first.Items[1].Locator.NativeID, ":3:/INBOX") {
		t.Fatalf("page 1 message = %q, want UID 3", first.Items[1].Locator.NativeID)
	}
	if _, err := prov.ListManager(ctx, locator, ManagerListOptions{Cursor: "bad"}); err == nil {
		t.Fatal("invalid cursor must fail")
	}
}

func TestIMAPManagerDownloadsMessageAsEML(t *testing.T) {
	prov, _ := newMailManagerTestProvider(t)
	ctx := context.Background()
	page, err := prov.ListManager(ctx, ManagerLocator{Path: "/INBOX", NativeID: "dir:/INBOX"}, ManagerListOptions{Limit: 50})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var target ManagerItem
	for _, item := range page.Items {
		if item.Name == "Second.eml" {
			target = item
		}
	}
	if target.Locator.NativeID == "" {
		t.Fatalf("Second.eml not listed: %+v", page.Items)
	}
	download, err := prov.DownloadManager(ctx, target.Locator)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	defer download.Stream.Close()
	body, err := io.ReadAll(download.Stream)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(body), "hello two") || download.Item.Name != path1(target.Locator.Path) {
		t.Fatalf("unexpected download name %q body %q", download.Item.Name, body)
	}
	if _, err := prov.DownloadManager(ctx, ManagerLocator{NativeID: "msg:x:y:/INBOX"}); err == nil {
		t.Fatal("malformed native ID must fail")
	}
	if _, err := prov.DownloadManager(ctx, ManagerLocator{NativeID: "dir:/INBOX"}); err == nil {
		t.Fatal("folder native ID must not download")
	}
}

func path1(p string) string { return p[strings.LastIndex(p, "/")+1:] }

func TestMailProvidersAreBrowsableInFileManager(t *testing.T) {
	for _, provider := range []string{"imap", "gmail", "outlook"} {
		caps := ManagerCapabilitiesFor(provider)
		if !caps.Browse || !caps.NativePagination || !caps.Download {
			t.Errorf("%s capabilities = %+v, want browse, pagination and download", provider, caps)
		}
		if caps.Upload || caps.Mkdir || caps.Rename || caps.Move || caps.Copy || caps.DeleteFile || caps.Archive {
			t.Errorf("%s must stay read-only: %+v", provider, caps)
		}
	}
	prov, _ := newMailManagerTestProvider(t)
	manager, err := NewFileManager("imap", prov)
	if err != nil {
		t.Fatalf("NewFileManager: %v", err)
	}
	page, err := manager.ListManager(context.Background(), ManagerLocator{Path: "/"}, ManagerListOptions{Limit: 10})
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("adapter list = %+v, %v", page, err)
	}
	locator, crumbs, _, err := manager.ResolveManagerPath(context.Background(), "/INBOX/Projects")
	if err != nil || len(crumbs) != 2 || locator.NativeID != "dir:/INBOX/Projects" {
		t.Fatalf("resolve = %+v %+v %v", locator, crumbs, err)
	}
	inbox, err := manager.ListManager(context.Background(), crumbs[0].Locator, ManagerListOptions{Limit: 10})
	if err != nil || len(inbox.Items) != 4 {
		t.Fatalf("adapter inbox = %+v, %v", inbox, err)
	}
}
