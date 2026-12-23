package storage

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSharePointSkipRules(t *testing.T) {
	t.Run("root listing and inspect flag every skipped category and keep ordinary lookalikes", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer graph-token" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			selectParam := r.URL.Query().Get("$select")
			if selectParam != "id,remoteItem" && (strings.HasSuffix(r.URL.Path, "/children") || strings.Contains(r.URL.Path, "/root:/")) {
				if !strings.Contains(selectParam, "package") {
					t.Errorf("request %s missing package in $select=%q", r.URL.String(), selectParam)
				}
			}

			switch r.URL.Path {
			case "/v1.0/drives/library-1/root/children":
				_, _ = io.WriteString(w, `{
					"value": [
						{"id": "forms-dir", "name": "Forms", "folder": {}},
						{"id": "vti-cnf", "name": "_vti_cnf", "folder": {}},
						{"id": "vti-pvt", "name": "_vti_pvt", "folder": {}},
						{"id": "lock-1", "name": "~$Budget.xlsx", "size": 165, "file": {}},
						{"id": "onenote-1", "name": "Team Notebook", "size": 0, "folder": {}, "package": {"type": "oneNote"}},
						{"id": "vault-1", "name": "Personal Vault", "folder": {}, "specialFolder": {"name": "vault"}},
						{"id": "forms-file", "name": "Forms.docx", "size": 512, "file": {}},
						{"id": "forms-archive", "name": "Forms Archive", "folder": {}},
						{"id": "vti-no-prefix", "name": "vti_cnf", "folder": {}},
						{"id": "vti-mid", "name": "my_vti_cnf", "folder": {}},
						{"id": "vti-short", "name": "_vti", "folder": {}},
						{"id": "vti-file", "name": "_vti_notes.txt", "size": 24, "file": {}},
						{"id": "tilde-only", "name": "~Budget.xlsx", "size": 100, "file": {}},
						{"id": "dollar-only", "name": "$Budget.xlsx", "size": 100, "file": {}},
						{"id": "mid-lock", "name": "draft~$final.docx", "size": 100, "file": {}},
						{"id": "lock-folder", "name": "~$Folder", "folder": {}},
						{"id": "onenote-folder", "name": "OneNote", "folder": {}},
						{"id": "onenote-file", "name": "Notes.one", "size": 200, "file": {}},
						{"id": "docs-dir", "name": "Docs", "folder": {}}
					]
				}`)
			case "/v1.0/drives/library-1/root:/Docs:":
				_, _ = io.WriteString(w, `{"id": "docs-dir", "name": "Docs", "folder": {}}`)
			case "/v1.0/drives/library-1/root:/Docs:/children":
				_, _ = io.WriteString(w, `{
					"value": [
						{"id": "nested-forms", "name": "Forms", "folder": {}},
						{"id": "nested-vti", "name": "_VTI_TXT", "folder": {}},
						{"id": "nested-lock", "name": "~$Report.docx", "size": 162, "file": {}},
						{"id": "nested-onenote", "name": "Project Notes", "package": {"type": "oneNote"}},
						{"id": "normal-doc", "name": "Report.docx", "size": 1024, "file": {}}
					]
				}`)
			case "/v1.0/drives/library-1/root:/Forms:":
				_, _ = io.WriteString(w, `{"id": "forms-dir", "name": "Forms", "folder": {}}`)
			case "/v1.0/drives/library-1/root:/Docs/Forms:":
				_, _ = io.WriteString(w, `{"id": "nested-forms", "name": "Forms", "folder": {}}`)
			case "/v1.0/drives/library-1/root:/_vti_cnf:":
				_, _ = io.WriteString(w, `{"id": "vti-cnf", "name": "_vti_cnf", "folder": {}}`)
			case "/v1.0/drives/library-1/root:/~$Budget.xlsx:":
				_, _ = io.WriteString(w, `{"id": "lock-1", "name": "~$Budget.xlsx", "size": 165, "file": {}}`)
			case "/v1.0/drives/library-1/root:/Team Notebook:":
				_, _ = io.WriteString(w, `{"id": "onenote-1", "name": "Team Notebook", "size": 0, "folder": {}, "package": {"type": "oneNote"}}`)
			case "/v1.0/drives/library-1/root:/Personal Vault:":
				_, _ = io.WriteString(w, `{"id": "vault-1", "name": "Personal Vault", "folder": {}, "specialFolder": {"name": "vault"}}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		var provider StorageProvider
		provider, err := NewSharePointTestProvider("oauth://sharepoint/library-1", "graph-token", server.URL+"/v1.0", server.Client())
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()

		rootEntries, err := provider.GetDirectoryListing(ctx, "files", "/")
		if err != nil {
			t.Fatalf("GetDirectoryListing(/) error = %v", err)
		}
		rootByName := make(map[string]CloudResource, len(rootEntries))
		for _, res := range rootEntries {
			rootByName[res.Name] = res
		}

		// One case per skipped category at root.
		skippedAtRoot := []struct {
			name        string
			wantSubstr  string
			wantIsDir   bool
			wantIsVault bool
		}{
			{name: "Forms", wantSubstr: "Forms", wantIsDir: true},
			{name: "_vti_cnf", wantSubstr: "_vti_", wantIsDir: true},
			{name: "_vti_pvt", wantSubstr: "_vti_", wantIsDir: true},
			{name: "~$Budget.xlsx", wantSubstr: "lock", wantIsDir: false},
			{name: "Team Notebook", wantSubstr: "OneNote", wantIsDir: false},
			{name: "Personal Vault", wantSubstr: "Personal Vault", wantIsDir: true, wantIsVault: true},
		}
		for _, tc := range skippedAtRoot {
			res, ok := rootByName[tc.name]
			if !ok {
				t.Fatalf("missing %q from root listing", tc.name)
			}
			reason, skip := res.NonTransferableReason()
			if !skip || reason == "" {
				t.Fatalf("listing %q: NonTransferableReason() = (%q, %v), want non-empty reason and true", tc.name, reason, skip)
			}
			if !strings.Contains(reason, tc.wantSubstr) {
				t.Fatalf("listing %q: reason = %q, want substring %q", tc.name, reason, tc.wantSubstr)
			}
			if res.IsDir != tc.wantIsDir {
				t.Fatalf("listing %q: IsDir = %v, want %v", tc.name, res.IsDir, tc.wantIsDir)
			}
			if res.IsPersonalVault() != tc.wantIsVault {
				t.Fatalf("listing %q: IsPersonalVault() = %v, want %v", tc.name, res.IsPersonalVault(), tc.wantIsVault)
			}
		}

		// Ordinary files and folders with similar-looking names must NOT be skipped.
		ordinaryAtRoot := []string{
			"Forms.docx",
			"Forms Archive",
			"vti_cnf",
			"my_vti_cnf",
			"_vti",
			"_vti_notes.txt",
			"~Budget.xlsx",
			"$Budget.xlsx",
			"draft~$final.docx",
			"~$Folder",
			"OneNote",
			"Notes.one",
			"Docs",
		}
		for _, name := range ordinaryAtRoot {
			res, ok := rootByName[name]
			if !ok {
				t.Fatalf("missing ordinary item %q from root listing", name)
			}
			if reason, skip := res.NonTransferableReason(); skip || reason != "" {
				t.Fatalf("ordinary item %q: NonTransferableReason() = (%q, %v), want (\"\", false)", name, reason, skip)
			}
		}

		// Nested directory: Forms is ordinary here, while _VTI_TXT, ~$Report.docx, and OneNote package are still skipped.
		docsEntries, err := provider.GetDirectoryListing(ctx, "files", "/Docs")
		if err != nil {
			t.Fatalf("GetDirectoryListing(/Docs) error = %v", err)
		}
		docsByName := make(map[string]CloudResource, len(docsEntries))
		for _, res := range docsEntries {
			docsByName[res.Name] = res
		}
		for _, ordinary := range []string{"Forms", "Report.docx"} {
			res, ok := docsByName[ordinary]
			if !ok {
				t.Fatalf("missing %q from /Docs listing", ordinary)
			}
			if reason, skip := res.NonTransferableReason(); skip || reason != "" {
				t.Fatalf("/Docs/%s: NonTransferableReason() = (%q, %v), want (\"\", false)", ordinary, reason, skip)
			}
		}
		for _, skipped := range []string{"_VTI_TXT", "~$Report.docx", "Project Notes"} {
			res, ok := docsByName[skipped]
			if !ok {
				t.Fatalf("missing %q from /Docs listing", skipped)
			}
			if reason, skip := res.NonTransferableReason(); !skip || reason == "" {
				t.Fatalf("/Docs/%s: NonTransferableReason() = (%q, %v), want non-empty reason and true", skipped, reason, skip)
			}
		}

		// InspectResource must match GetDirectoryListing for each category.
		for _, inspectPath := range []string{"/Forms", "/_vti_cnf", "/~$Budget.xlsx", "/Team Notebook", "/Personal Vault"} {
			res, err := provider.InspectResource(ctx, "files", inspectPath)
			if err != nil {
				t.Fatalf("InspectResource(%s) error = %v", inspectPath, err)
			}
			if reason, skip := res.NonTransferableReason(); !skip || reason == "" {
				t.Fatalf("InspectResource(%s): NonTransferableReason() = (%q, %v), want non-empty reason and true", inspectPath, reason, skip)
			}
		}
		nestedForms, err := provider.InspectResource(ctx, "files", "/Docs/Forms")
		if err != nil {
			t.Fatalf("InspectResource(/Docs/Forms) error = %v", err)
		}
		if reason, skip := nestedForms.NonTransferableReason(); skip || reason != "" {
			t.Fatalf("InspectResource(/Docs/Forms): NonTransferableReason() = (%q, %v), want (\"\", false)", reason, skip)
		}

		// Direct StreamDownload of path-identifiable skipped items must fail permanently without transferring.
		for _, blockedPath := range []string{"/Forms/template.dotx", "/_vti_cnf/meta.txt", "/Docs/_vti_pvt/service.cnf", "/~$Budget.xlsx", "/Docs/~$Report.docx"} {
			if _, err := provider.StreamDownload(ctx, "files", blockedPath); !errors.Is(err, ErrPermanentTransfer) {
				t.Fatalf("StreamDownload(%s) = %v, want ErrPermanentTransfer", blockedPath, err)
			}
		}
	})
}

func TestOneDriveKeepsFoldersReservedOnlyInSharePoint(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/drive/root/children":
			_, _ = io.WriteString(w, `{"value": [
				{"id": "1", "name": "Forms", "folder": {}},
				{"id": "2", "name": "_vti_notes", "folder": {}},
				{"id": "3", "name": "~$Budget.xlsx", "size": 165, "file": {}},
				{"id": "4", "name": "Notebook", "folder": {}, "package": {"type": "oneNote"}}
			]}`)
		case "/v1.0/me/drive/root:/Forms:", "/v1.0/me/drive/root:/_vti_notes:":
			_, _ = io.WriteString(w, `{"id": "x", "folder": {}}`)
		case "/v1.0/me/drive/root:/Forms/tax-2024.pdf:/content", "/v1.0/me/drive/root:/_vti_notes/a.txt:/content":
			_, _ = io.WriteString(w, "user data")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	provider := newOneDriveProvider("graph-token", server.URL+"/v1.0/me/drive", server.Client())
	ctx := context.Background()
	wantSkipped := map[string]bool{"Forms": false, "_vti_notes": false, "~$Budget.xlsx": true, "Notebook": true}

	entries, err := provider.GetDirectoryListing(ctx, "files", "/")
	if err != nil || len(entries) != len(wantSkipped) {
		t.Fatalf("GetDirectoryListing() = %d entries, %v", len(entries), err)
	}
	for _, entry := range entries {
		if reason, skipped := entry.NonTransferableReason(); skipped != wantSkipped[entry.Name] {
			t.Errorf("%s: skipped = %v (%q), want %v", entry.Name, skipped, reason, wantSkipped[entry.Name])
		}
	}

	page, err := provider.ListManager(ctx, ManagerLocator{Path: "/"}, ManagerListOptions{})
	if err != nil || len(page.Items) != 2 || page.Items[0].Name != "Forms" || page.Items[1].Name != "_vti_notes" {
		t.Fatalf("ListManager() = %+v, %v, want both user folders", page.Items, err)
	}

	for _, filePath := range []string{"/Forms/tax-2024.pdf", "/_vti_notes/a.txt"} {
		stream, err := provider.StreamDownload(ctx, "files", filePath)
		if err != nil {
			t.Fatalf("StreamDownload(%s) = %v", filePath, err)
		}
		stream.Close()
	}
}
