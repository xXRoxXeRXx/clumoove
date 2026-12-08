package storage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSharePointProviderWhitelistAndFactory(t *testing.T) {
	if !IsValidProvider("sharepoint") {
		t.Fatal("IsValidProvider(\"sharepoint\") = false, want true")
	}
	if len(ValidProviders) != 19 {
		t.Fatalf("len(ValidProviders) = %d, want 19", len(ValidProviders))
	}
	if !ProviderSupportsResourceType("sharepoint", "files") {
		t.Fatal("sharepoint must support files")
	}
	if ProviderSupportsResourceType("sharepoint", "calendars") || ProviderSupportsResourceType("sharepoint", "contacts") {
		t.Fatal("sharepoint must not support calendars or contacts")
	}

	const validURL = "oauth://sharepoint/b!abcDEF123_-9876543210"
	p, err := NewProvider(context.Background(), "sharepoint", validURL, "", "test-token")
	if err != nil {
		t.Fatalf("NewProvider(sharepoint) error = %v", err)
	}
	defer p.Close()

	if p.VerificationMode() != VerificationCryptographicHash {
		t.Fatalf("VerificationMode() = %q, want %q", p.VerificationMode(), VerificationCryptographicHash)
	}
	if !p.SupportsAtomicRename() {
		t.Fatal("SupportsAtomicRename() = false, want true")
	}
	if ManagerCapabilitiesFor("sharepoint") != ManagerCapabilitiesFor("onedrive") {
		t.Fatalf("sharepoint manager capabilities = %+v, want %+v", ManagerCapabilitiesFor("sharepoint"), ManagerCapabilitiesFor("onedrive"))
	}
	if NativeHashFor("sharepoint").Algorithm != "QUICKXOR" {
		t.Fatalf("NativeHashFor(sharepoint).Algorithm = %q, want QUICKXOR", NativeHashFor("sharepoint").Algorithm)
	}
}

func TestSharePointLibraryURLValidation(t *testing.T) {
	valid := []string{
		"oauth://sharepoint/b!abcDEF123_-9876543210",
		"oauth://sharepoint/drive-123.abc",
		"oauth://sharepoint/b!" + strings.Repeat("a", 254),
	}
	for _, raw := range valid {
		if err := ValidateProviderURL("sharepoint", raw); err != nil {
			t.Errorf("ValidateProviderURL(%q) = %v, want nil", raw, err)
		}
		id, err := ParseSharePointLibraryURL(raw)
		if err != nil {
			t.Errorf("ParseSharePointLibraryURL(%q) = %v, want nil", raw, err)
		}
		if id == "" {
			t.Errorf("ParseSharePointLibraryURL(%q) returned empty id", raw)
		}
	}

	invalid := []string{
		"",
		"oauth://sharepoint",
		"oauth://sharepoint/",
		"oauth://onedrive/b!abc",
		"https://contoso.sharepoint.com/sites/marketing",
		"https://graph.microsoft.com/v1.0/drives/b!abc",
		"oauth://sharepoint/b!abc/extra",
		"oauth://sharepoint/b!abc%2Fextra",
		"oauth://sharepoint/b!abc\\extra",
		"oauth://sharepoint/..",
		"oauth://sharepoint/.",
		"oauth://sharepoint/b!abc..def",
		"oauth://sharepoint:443/b!abc",
		"oauth://user@sharepoint/b!abc",
		"oauth://sharepoint/b!abc?foo=bar",
		"oauth://sharepoint/b!abc#frag",
		"oauth://sharepoint/has space",
		"oauth://sharepoint/" + strings.Repeat("a", 257),
	}
	for _, raw := range invalid {
		if err := ValidateProviderURL("sharepoint", raw); err == nil {
			t.Errorf("ValidateProviderURL(%q) = nil, want error", raw)
		}
		if _, err := ParseSharePointLibraryURL(raw); err == nil {
			t.Errorf("ParseSharePointLibraryURL(%q) = nil, want error", raw)
		}
		if _, err := NewProvider(context.Background(), "sharepoint", raw, "", "test-token"); err == nil {
			t.Errorf("NewProvider(sharepoint, %q) = nil, want error", raw)
		}
	}
}

func TestSharePointProviderOperationsAndSkipAndRetry(t *testing.T) {
	const driveID = "b!siteDrive123"
	var listAttempts atomic.Int32
	var uploadedBody string

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sp-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/drives/"+driveID:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":        driveID,
				"driveType": "documentLibrary",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/drives/"+driveID+"/root/children":
			if listAttempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				http.Error(w, "throttled", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":   "f1",
						"name": "report.docx",
						"size": 11,
						"file": map[string]any{"hashes": map[string]any{}},
					},
					{
						"id":     "forms",
						"name":   "Forms",
						"folder": map[string]any{},
					},
					{
						"id":     "vti",
						"name":   "_vti_cnf",
						"folder": map[string]any{},
					},
					{
						"id":   "lock",
						"name": "~$report.docx",
						"size": 162,
						"file": map[string]any{},
					},
					{
						"id":      "nb",
						"name":    "Team Notebook",
						"folder":  map[string]any{},
						"package": map[string]any{"type": "oneNote"},
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/drives/"+driveID+"/root:/report.docx:":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "f1",
				"name": "report.docx",
				"size": 11,
				"file": map[string]any{"hashes": map[string]any{}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/drives/"+driveID+"/root:/report.docx:/content":
			_, _ = w.Write([]byte("hello world"))
		case r.Method == http.MethodPut && r.URL.Path == "/v1.0/drives/"+driveID+"/root:/upload.txt:/content":
			b, _ := io.ReadAll(r.Body)
			uploadedBody = string(b)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "name": "upload.txt", "size": len(b)})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1.0/drives/"+driveID+"/root:/upload.txt:":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	sp, err := NewSharePointTestProvider("oauth://sharepoint/"+driveID, "sp-token", server.URL+"/v1.0", server.Client())
	if err != nil {
		t.Fatalf("NewSharePointTestProvider() error = %v", err)
	}
	defer sp.Close()

	ok, err := sp.Connect(context.Background())
	if err != nil || !ok {
		t.Fatalf("Connect() = (%v, %v), want (true, nil)", ok, err)
	}
	if sp.AccountType() != OneDriveAccountBusiness {
		t.Fatalf("AccountType() = %q, want %q", sp.AccountType(), OneDriveAccountBusiness)
	}

	items, err := sp.GetDirectoryListing(context.Background(), "files", "/")
	if err != nil {
		t.Fatalf("GetDirectoryListing() error = %v", err)
	}
	if listAttempts.Load() != 2 {
		t.Fatalf("expected 2 attempts (429 retry), got %d", listAttempts.Load())
	}
	if len(items) != 5 {
		t.Fatalf("len(items) = %d, want 5", len(items))
	}
	byName := make(map[string]CloudResource, len(items))
	for _, it := range items {
		byName[it.Name] = it
	}
	for _, skipped := range []string{"Forms", "_vti_cnf", "~$report.docx", "Team Notebook"} {
		reason, skip := byName[skipped].NonTransferableReason()
		if !skip || reason == "" {
			t.Errorf("%q NonTransferableReason() = (%q, %v), want skipped with reason", skipped, reason, skip)
		}
	}
	if _, skip := byName["report.docx"].NonTransferableReason(); skip {
		t.Error("report.docx should be transferable")
	}

	// Missing hash returns ErrChecksumNotAvailable for size-only fallback.
	if _, err := sp.GetFileHash(context.Background(), "files", "/report.docx"); !errors.Is(err, ErrChecksumNotAvailable) {
		t.Fatalf("GetFileHash(report.docx) = %v, want ErrChecksumNotAvailable", err)
	}

	// Download
	rc, err := sp.StreamDownload(context.Background(), "files", "/report.docx")
	if err != nil {
		t.Fatalf("StreamDownload() error = %v", err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "hello world" {
		t.Fatalf("downloaded = %q, want %q", string(got), "hello world")
	}

	// Upload + Delete
	if err := sp.StreamUpload(context.Background(), "files", "/upload.txt", strings.NewReader("payload"), 7); err != nil {
		t.Fatalf("StreamUpload() error = %v", err)
	}
	if uploadedBody != "payload" {
		t.Fatalf("uploadedBody = %q, want %q", uploadedBody, "payload")
	}
	if err := sp.DeleteFile(context.Background(), "files", "/upload.txt"); err != nil {
		t.Fatalf("DeleteFile() error = %v", err)
	}
}

func TestSharePointSiteSearchAndLibraryListing(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sp-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/sites":
			if got := r.URL.Query().Get("search"); got != "marketing" {
				t.Errorf("search query = %q, want %q", got, "marketing")
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":          "contoso.sharepoint.com,11111111-1111-1111-1111-111111111111,22222222-2222-2222-2222-222222222222",
						"displayName": "Marketing",
						"name":        "marketing",
						"webUrl":      "https://contoso.sharepoint.com/sites/marketing",
					},
					{
						"id":          "invalid/site/id",
						"displayName": "Ignored Invalid",
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/sites/contoso.sharepoint.com,11111111-1111-1111-1111-111111111111,22222222-2222-2222-2222-222222222222/drives":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":        "b!docLib123",
						"name":      "Documents",
						"webUrl":    "https://contoso.sharepoint.com/sites/marketing/Shared%20Documents",
						"driveType": "documentLibrary",
					},
					{
						"id":        "b!personalDrive",
						"name":      "Personal",
						"webUrl":    "https://contoso.sharepoint.com/personal",
						"driveType": "personal",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	discovery, err := NewSharePointTestDiscoveryClient(server.URL+"/v1.0", server.Client())
	if err != nil {
		t.Fatalf("NewSharePointTestDiscoveryClient() error = %v", err)
	}

	sites, err := discovery.SearchSites(context.Background(), "sp-token", "marketing")
	if err != nil {
		t.Fatalf("SearchSites() error = %v", err)
	}
	if len(sites) != 1 || sites[0].DisplayName != "Marketing" {
		t.Fatalf("sites = %+v, want 1 site Marketing", sites)
	}

	libs, err := discovery.ListSiteLibraries(context.Background(), "sp-token", sites[0].ID)
	if err != nil {
		t.Fatalf("ListSiteLibraries() error = %v", err)
	}
	if len(libs) != 1 || libs[0].ID != "b!docLib123" || libs[0].Name != "Documents" {
		t.Fatalf("libraries = %+v, want 1 documentLibrary b!docLib123", libs)
	}

	// Invalid site IDs must be rejected before network egress.
	for _, badSiteID := range []string{"", "https://evil.example/sites/x", "a/b", "a\\b", "../root", "site?foo=1", strings.Repeat("a", 257)} {
		if _, err := discovery.ListSiteLibraries(context.Background(), "sp-token", badSiteID); err == nil {
			t.Errorf("ListSiteLibraries(%q) = nil, want error", badSiteID)
		}
	}
}

func TestSharePointProviderRejectsNonFilesResourceTypes(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.NotFound(w, r)
	}))
	defer server.Close()

	sp, err := NewSharePointTestProvider("oauth://sharepoint/b!siteDrive123", "sp-token", server.URL+"/v1.0", server.Client())
	if err != nil {
		t.Fatalf("NewSharePointTestProvider() error = %v", err)
	}
	defer sp.Close()

	for _, resourceType := range []string{"calendars", "contacts"} {
		if _, err := sp.GetDirectoryListing(context.Background(), resourceType, "/"); !errors.Is(err, ErrUnsupportedResourceType) {
			t.Errorf("GetDirectoryListing(%q) = %v, want ErrUnsupportedResourceType", resourceType, err)
		}
		if _, err := sp.InspectResource(context.Background(), resourceType, "/item"); !errors.Is(err, ErrUnsupportedResourceType) {
			t.Errorf("InspectResource(%q) = %v, want ErrUnsupportedResourceType", resourceType, err)
		}
		if _, err := sp.StreamDownload(context.Background(), resourceType, "/item.ics"); !errors.Is(err, ErrUnsupportedResourceType) {
			t.Errorf("StreamDownload(%q) = %v, want ErrUnsupportedResourceType", resourceType, err)
		}
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("expected 0 HTTP requests for unsupported SharePoint resource types, got %d", got)
	}
}
