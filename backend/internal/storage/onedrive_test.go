package storage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOneDrivePath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
		err  error
	}{
		{name: "root", path: "/", want: "/"},
		{name: "normalized", path: "//projects/./report.txt", want: "/projects/report.txt"},
		{name: "traversal", path: "/projects/../secret", err: ErrPathEscapesRoot},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := oneDrivePath(tt.path)
			if !errors.Is(err, tt.err) || got != tt.want {
				t.Fatalf("oneDrivePath(%q) = %q, %v; want %q, %v", tt.path, got, err, tt.want, tt.err)
			}
		})
	}
}

func TestOneDriveEscapedPathEscapesGraphDelimiters(t *testing.T) {
	got, err := oneDriveEscapedPath("/folder:[]/report.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got != "folder%3A%5B%5D/report.txt" {
		t.Fatalf("oneDriveEscapedPath = %q", got)
	}
}

func TestOneDriveProviderListingPaginationAndEncoding(t *testing.T) {
	var requests []string
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.EscapedPath())
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Error("Graph request did not carry bearer token")
		}
		if r.URL.EscapedPath() == "/v1.0/me/drive/root:/folder%20one:" {
			_, _ = io.WriteString(w, `{"id":"folder-id"}`)
			return
		}
		if r.URL.EscapedPath() == "/v1.0/me/drive/root:/folder%20one:/children" {
			_, _ = io.WriteString(w, `{"value":[{"name":"first.txt","size":5,"eTag":"etag-1","lastModifiedDateTime":"2026-01-02T03:04:05Z"}],"@odata.nextLink":"`+server.URL+`/next"}`)
			return
		}
		if r.URL.Path == "/next" {
			_, _ = io.WriteString(w, `{"value":[{"name":"second","folder":{},"eTag":"etag-2"}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	resources, err := p.GetDirectoryListing(context.Background(), "files", "/folder one")
	if err != nil {
		t.Fatal(err)
	}
	if len(resources) != 2 || resources[0].Path != "/folder one/first.txt" || resources[0].ETag != "etag-1" || !resources[1].IsDir {
		t.Fatalf("unexpected resources: %#v", resources)
	}
	if len(requests) != 3 || requests[0] != "/v1.0/me/drive/root:/folder%20one:" || requests[1] != "/v1.0/me/drive/root:/folder%20one:/children" {
		t.Fatalf("unexpected Graph request paths: %v", requests)
	}
}

func TestOneDriveProviderUsesRemoteDriveForSharedShortcut(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.URL.EscapedPath())
		switch r.URL.EscapedPath() {
		case "/v1.0/me/drive/root:/Shared%20folder:":
			_, _ = io.WriteString(w, `{"id":"shortcut-id","remoteItem":{"id":"remote-item-id","parentReference":{"driveId":"remote-drive-id"}}}`)
		case "/v1.0/drives/remote-drive-id/items/remote-item-id:/notes.txt:/content", "/v1.0/drives/remote-drive-id/items/remote-item-id:/agenda.txt:/content":
			_, _ = io.WriteString(w, "shared content")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	stream, err := p.StreamDownload(context.Background(), "files", "/Shared folder/notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	content, err := io.ReadAll(stream)
	if err != nil || string(content) != "shared content" {
		t.Fatalf("download = %q, %v", content, err)
	}
	secondStream, err := p.StreamDownload(context.Background(), "files", "/Shared folder/agenda.txt")
	if err != nil {
		t.Fatal(err)
	}
	secondStream.Close()
	if len(requests) != 3 || requests[0] != "/v1.0/me/drive/root:/Shared%20folder:" {
		t.Fatalf("requests = %v, want one shortcut lookup and two remote downloads", requests)
	}
}

func TestOneDriveDownloadRedirectStripsAuthorization(t *testing.T) {
	issued := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("issued download request carried Authorization header %q", got)
		}
		_, _ = io.WriteString(w, "pre-authorized content")
	}))
	defer issued.Close()

	graph := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer graph-token" {
			t.Errorf("Graph request Authorization = %q, want bearer token", got)
		}
		if strings.HasSuffix(r.URL.Path, "root:/report.txt:") {
			_, _ = io.WriteString(w, `{"id":"report-id"}`)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/content") {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, issued.URL+"/download", http.StatusFound)
	}))
	defer graph.Close()

	p := newOneDriveProvider("graph-token", graph.URL+"/v1.0/me/drive", graph.Client())
	stream, err := p.StreamDownload(context.Background(), "files", "/report.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	content, err := io.ReadAll(stream)
	if err != nil || string(content) != "pre-authorized content" {
		t.Fatalf("download = %q, %v", content, err)
	}
}

func TestOneDriveProviderSharesShortcutResolutionAcrossInstances(t *testing.T) {
	var mu sync.Mutex
	rootLookups := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.EscapedPath() == "/v1.0/me/drive/root:/Shared%20folder:":
			rootLookups++
			if rootLookups == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = io.WriteString(w, `{"id":"shortcut-id","remoteItem":{"id":"remote-item-id","parentReference":{"driveId":"remote-drive-id"}}}`)
		case strings.HasPrefix(r.URL.EscapedPath(), "/v1.0/drives/remote-drive-id/items/remote-item-id:/file-"):
			_, _ = io.WriteString(w, "shared content")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	const transfers = 8
	errs := make(chan error, transfers)
	for i := 0; i < transfers; i++ {
		go func(i int) {
			p := newOneDriveProvider("shared-token", server.URL+"/v1.0/me/drive", server.Client())
			stream, err := p.StreamDownload(context.Background(), "files", "/Shared folder/file-"+string(rune('a'+i))+".txt")
			if err == nil {
				_, err = io.ReadAll(stream)
				stream.Close()
			}
			errs <- err
		}(i)
	}
	for i := 0; i < transfers; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if rootLookups != 2 {
		t.Fatalf("shared shortcut lookups = %d, want 2 (one throttled retry)", rootLookups)
	}
}

func TestOneDriveProviderMarksPersonalVault(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() == "/v1.0/me/drive/root/children" {
			_, _ = io.WriteString(w, `{"value":[{"id":"vault-id","name":"Persönlicher Tresor","folder":{},"specialFolder":{"name":"vault"}}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	items, err := p.GetDirectoryListing(context.Background(), "files", "/")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || !items[0].IsPersonalVault() {
		t.Fatalf("items = %#v, want marked Personal Vault", items)
	}
}

func TestOneDriveProviderRejectsExternalPaginationLink(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"value":[],"@odata.nextLink":"https://example.test/next"}`)
	}))
	defer server.Close()
	p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	if _, err := p.GetDirectoryListing(context.Background(), "files", "/"); err == nil {
		t.Fatal("expected external pagination URL to be rejected")
	}
}

func TestOneDriveProviderAuthAndMissingResource(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "missing") {
			http.NotFound(w, r)
			return
		}
		if strings.Contains(r.URL.Path, "expired") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer server.Close()
	p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	if _, err := p.InspectResource(context.Background(), "files", "/denied"); errors.Is(err, ErrAuth) {
		t.Fatal("inspect 403 error must not be classified as ErrAuth")
	}
	if _, err := p.InspectResource(context.Background(), "files", "/expired"); !errors.Is(err, ErrAuth) {
		t.Fatalf("inspect 401 error = %v, want ErrAuth", err)
	}
	exists, _, err := p.FileExists(context.Background(), "files", "/missing")
	if err != nil || exists {
		t.Fatalf("FileExists missing = %v, %v, want false, nil", exists, err)
	}
	if _, err := p.InspectResource(context.Background(), "files", "/missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("inspect missing error = %v, want ErrNotFound", err)
	}
	if _, err := p.GetFileHash(context.Background(), "files", "/missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetFileHash error = %v, want ErrNotFound", err)
	}
}

func TestOneDriveProviderReturnsQuickXorHash(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		selectFields := r.URL.Query().Get("$select")
		if selectFields == "id,remoteItem" {
			_, _ = io.WriteString(w, `{"id":"item"}`)
			return
		}
		if selectFields != "id,name,size,eTag,lastModifiedDateTime,folder,specialFolder,package,file" {
			t.Fatalf("unexpected select: %q", r.URL.Query().Get("$select"))
		}
		_, _ = io.WriteString(w, `{"id":"item","name":"file.txt","size":3,"file":{"hashes":{"quickXorHash":"AQID"}}}`)
	}))
	defer server.Close()

	p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	hash, err := p.GetFileHash(context.Background(), "files", "/file.txt")
	if err != nil || hash != "QUICKXOR:AQID" {
		t.Fatalf("GetFileHash = %q, %v", hash, err)
	}
}

func TestQuickXorHasherStreamingAndEmptyValue(t *testing.T) {
	empty := NewQuickXorHasher()
	if got := base64.StdEncoding.EncodeToString(empty.Sum(nil)); got != "AAAAAAAAAAAAAAAAAAAAAAAAAAA=" {
		t.Fatalf("empty QuickXor hash = %q", got)
	}

	whole := NewQuickXorHasher()
	_, _ = whole.Write([]byte("OneDrive QuickXorHash streaming test"))
	chunked := NewQuickXorHasher()
	_, _ = chunked.Write([]byte("OneDrive "))
	_, _ = chunked.Write([]byte("QuickXorHash "))
	_, _ = chunked.Write([]byte("streaming test"))
	if got, want := base64.StdEncoding.EncodeToString(chunked.Sum(nil)), base64.StdEncoding.EncodeToString(whole.Sum(nil)); got != want {
		t.Fatalf("streamed QuickXor hash = %q, want %q", got, want)
	}
}

func TestQuickXorHasherMatchesMicrosoftKnownVector(t *testing.T) {
	h := NewQuickXorHasher()
	_, _ = h.Write([]byte{0x4a})
	if got, want := base64.StdEncoding.EncodeToString(h.Sum(nil)), "SgAAAAAAAAAAAAAAAQAAAAAAAAA="; got != want {
		t.Fatalf("QuickXor hash = %q, want %q", got, want)
	}
}

func TestOneDriveProviderNestedUploadCreatesParents(t *testing.T) {
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "nested"):
			http.NotFound(w, r)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/children"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "file.txt:/content"):
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	if err := p.StreamUpload(context.Background(), "files", "/nested/child/file.txt", bytes.NewBufferString("body"), 4); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 5 || !strings.HasPrefix(requests[0], "GET ") || !strings.HasPrefix(requests[1], "POST ") || !strings.HasPrefix(requests[4], "PUT ") {
		t.Fatalf("expected parent creation followed by upload, got %v", requests)
	}
}

func TestOneDriveProviderCachesConfirmedDirectories(t *testing.T) {
	inspects := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "existing") {
			inspects++
			_, _ = io.WriteString(w, `{"id":"folder-id","folder":{}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	if err := p.CreateDirectory(context.Background(), "files", "/existing"); err != nil {
		t.Fatal(err)
	}
	if err := p.CreateDirectory(context.Background(), "files", "/existing"); err != nil {
		t.Fatal(err)
	}
	// The first call probes once for a shared shortcut and once for the item;
	// the second call must use the confirmed-directory cache.
	if inspects != 2 {
		t.Fatalf("directory inspections = %d, want 2", inspects)
	}
}

func TestOneDriveProviderSameDirectoryRenameOmitsParentReference(t *testing.T) {
	tests := []struct {
		name string
		old  string
		new  string
	}{
		{name: "root", old: "/temporary.tmp", new: "/final.txt"},
		{name: "nested", old: "/photos/temporary.tmp", new: "/photos/final.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch {
					http.NotFound(w, r)
					return
				}
				var payload map[string]any
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Fatal(err)
				}
				if payload["name"] != "final.txt" {
					t.Fatalf("rename payload name = %#v", payload["name"])
				}
				if _, exists := payload["parentReference"]; exists {
					t.Fatalf("same-directory rename must omit parentReference: %#v", payload)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
			if err := p.RenameFile(context.Background(), "files", tt.old, tt.new); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOneDriveProviderCrossDirectoryRenameUsesParentID(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if strings.Contains(r.URL.Path, "new-parent") {
				_, _ = io.WriteString(w, `{"id":"parent-id","folder":{}}`)
				return
			}
			http.NotFound(w, r)
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
		case http.MethodPatch:
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Fatal(err)
			}
			parent, ok := payload["parentReference"].(map[string]any)
			if !ok || parent["id"] != "parent-id" {
				t.Fatalf("cross-directory rename payload = %#v, want parent ID", payload)
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	if err := p.RenameFile(context.Background(), "files", "/old/file.tmp", "/new-parent/file.txt"); err != nil {
		t.Fatal(err)
	}
}

func TestOneDriveProviderSimpleUploadProgress(t *testing.T) {
	var contentRange string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contentRange = r.Header.Get("Content-Range")
		if r.Method != http.MethodPut || !strings.Contains(r.URL.Path, "file.txt:/content") {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	progress := make(chan int64, 1)
	// Root uploads do not require a directory lookup.
	if err := p.StreamUploadChunked(context.Background(), "files", "/file.txt", bytes.NewBufferString("hello"), 5, progress); err != nil {
		t.Fatal(err)
	}
	if got := <-progress; got != 5 {
		t.Fatalf("progress = %d, want 5", got)
	}
	if contentRange != "" {
		t.Fatalf("simple upload Content-Range = %q, want empty", contentRange)
	}
}

func TestOneDriveProviderSessionUpload(t *testing.T) {
	var ranges []string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/createUploadSession"):
			_, _ = io.WriteString(w, `{"uploadUrl":"`+server.URL+`/upload-session"}`)
		case r.URL.Path == "/upload-session":
			ranges = append(ranges, r.Header.Get("Content-Range"))
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	size := oneDriveSimpleUploadLimit + 1
	payload := bytes.Repeat([]byte("x"), int(size))
	progress := make(chan int64, 2)
	if err := p.StreamUploadChunked(context.Background(), "files", "/large.bin", bytes.NewReader(payload), size, progress); err != nil {
		t.Fatal(err)
	}
	if len(ranges) != 1 || ranges[0] != "bytes 0-4194304/4194305" {
		t.Fatalf("unexpected upload ranges: %v", ranges)
	}
	if got := <-progress; got != size {
		t.Fatalf("progress = %d, want %d", got, size)
	}
}

func TestOneDriveApplyMetadata(t *testing.T) {
	expectedTime := time.Date(2023, 5, 10, 14, 20, 0, 0, time.UTC)
	var gotMethod, gotPath, gotBody string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	p := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	meta := FileMetadata{ModifiedTime: expectedTime}

	err := p.ApplyMetadata(context.Background(), "files", "/test.txt", meta)
	if err != nil {
		t.Fatalf("ApplyMetadata() error = %v", err)
	}

	if gotMethod != http.MethodPatch {
		t.Errorf("Method = %q, want %q", gotMethod, http.MethodPatch)
	}
	if !strings.Contains(gotPath, "test.txt") {
		t.Errorf("PATCH path = %q, expected to contain target item path", gotPath)
	}
	wantFormatted := expectedTime.Format(time.RFC3339)
	if !strings.Contains(gotBody, wantFormatted) {
		t.Errorf("Body = %q, want to contain %q", gotBody, wantFormatted)
	}
}

func TestOneDriveProviderDetectsBusinessAccountAndMigrates(t *testing.T) {
	var mu sync.Mutex
	uploaded := make(map[string]string)

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer biz-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive":
			_, _ = io.WriteString(w, `{"id":"b!biz-drive-1","driveType":"business"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive/root/children":
			_, _ = io.WriteString(w, `{"value":[{"id":"dir-reports","name":"Reports","folder":{},"eTag":"etag-dir"},{"id":"shortcut-1","name":"Team Shared","folder":{},"eTag":"etag-sc"}]}`)
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/v1.0/me/drive/root:/Reports:":
			_, _ = io.WriteString(w, `{"id":"dir-reports"}`)
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/v1.0/me/drive/root:/Reports/q1.txt:/content":
			_, _ = io.WriteString(w, "quarterly-business-data")
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/v1.0/me/drive/root:/Team%20Shared:":
			_, _ = io.WriteString(w, `{"id":"shortcut-1","remoteItem":{"id":"remote-team-id","parentReference":{"driveId":"b!remote-team-drive"}}}`)
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/v1.0/drives/b%21remote-team-drive/items/remote-team-id:/notes.txt:/content",
			r.Method == http.MethodGet && r.URL.EscapedPath() == "/v1.0/drives/b!remote-team-drive/items/remote-team-id:/notes.txt:/content":
			_, _ = io.WriteString(w, "business-shared-notes")
		case r.Method == http.MethodGet && r.URL.EscapedPath() == "/v1.0/me/drive/root:/Archive:":
			_, _ = io.WriteString(w, `{"id":"dir-archive","folder":{}}`)
		case r.Method == http.MethodPut && r.URL.EscapedPath() == "/v1.0/me/drive/root:/Archive/q1.txt:/content":
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploaded["/Archive/q1.txt"] = string(body)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"id":"uploaded-q1","name":"q1.txt","size":23}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	p := newOneDriveProvider("biz-token", server.URL+"/v1.0/me/drive", server.Client())
	ok, err := p.Connect(context.Background())
	if err != nil || !ok {
		t.Fatalf("Connect() = (%v, %v), want (true, nil)", ok, err)
	}
	if got := p.AccountType(); got != OneDriveAccountBusiness {
		t.Fatalf("AccountType() = %q, want %q", got, OneDriveAccountBusiness)
	}

	entries, err := p.GetDirectoryListing(context.Background(), "files", "/")
	if err != nil {
		t.Fatalf("GetDirectoryListing(/) error = %v", err)
	}
	if len(entries) != 2 || entries[0].Name != "Reports" || entries[1].Name != "Team Shared" {
		t.Fatalf("unexpected root listing: %#v", entries)
	}

	// Download from business drive and upload to destination path (migration round-trip).
	src, err := p.StreamDownload(context.Background(), "files", "/Reports/q1.txt")
	if err != nil {
		t.Fatalf("StreamDownload(/Reports/q1.txt) error = %v", err)
	}
	data, err := io.ReadAll(src)
	src.Close()
	if err != nil || string(data) != "quarterly-business-data" {
		t.Fatalf("downloaded = %q, %v", data, err)
	}

	if err := p.StreamUpload(context.Background(), "files", "/Archive/q1.txt", bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatalf("StreamUpload(/Archive/q1.txt) error = %v", err)
	}
	mu.Lock()
	gotUploaded := uploaded["/Archive/q1.txt"]
	mu.Unlock()
	if gotUploaded != "quarterly-business-data" {
		t.Fatalf("uploaded content = %q, want %q", gotUploaded, "quarterly-business-data")
	}

	// Shared-folder shortcut in business OneDrive.
	shared, err := p.StreamDownload(context.Background(), "files", "/Team Shared/notes.txt")
	if err != nil {
		t.Fatalf("StreamDownload(/Team Shared/notes.txt) error = %v", err)
	}
	sharedData, err := io.ReadAll(shared)
	shared.Close()
	if err != nil || string(sharedData) != "business-shared-notes" {
		t.Fatalf("shared download = %q, %v", sharedData, err)
	}
}

func TestOneDriveProviderPreservesPersonalAccountBehavior(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive":
			_, _ = io.WriteString(w, `{"id":"personal-drive-1","driveType":"personal"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive/root/children":
			_, _ = io.WriteString(w, `{"value":[{"id":"vault-1","name":"Personal Vault","folder":{},"specialFolder":{"name":"vault"}},{"id":"doc-1","name":"readme.txt","size":5,"file":{"hashes":{"quickXorHash":"abc123=="}}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	p := newOneDriveProvider("personal-token", server.URL+"/v1.0/me/drive", server.Client())
	ok, err := p.Connect(context.Background())
	if err != nil || !ok {
		t.Fatalf("Connect() = (%v, %v), want (true, nil)", ok, err)
	}
	if got := p.AccountType(); got != OneDriveAccountPersonal {
		t.Fatalf("AccountType() = %q, want %q", got, OneDriveAccountPersonal)
	}

	entries, err := p.GetDirectoryListing(context.Background(), "files", "/")
	if err != nil {
		t.Fatalf("GetDirectoryListing(/) error = %v", err)
	}
	if len(entries) != 2 || !entries[0].IsPersonalVault() || entries[1].Hash != "QUICKXOR:abc123==" {
		t.Fatalf("unexpected personal listing: %#v", entries)
	}
}

func TestOneDriveProviderMissingHashReturnsChecksumNotAvailableAndKeepsSizeAndHashForOthers(t *testing.T) {
	hasher := NewQuickXorHasher()
	hashedPayload := []byte("verified-business-file")
	_, _ = hasher.Write(hashedPayload)
	wantQuickXor := base64.StdEncoding.EncodeToString(hasher.Sum(nil))

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive":
			_, _ = io.WriteString(w, `{"id":"biz-drive-1","driveType":"business"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive/root/children":
			_, _ = io.WriteString(w, `{"value":[
				{"id":"f-no-hashes","name":"coauthored.docx","size":128,"file":{}},
				{"id":"f-empty-hash","name":"emptyhash.xlsx","size":64,"file":{"hashes":{"quickXorHash":""}}},
				{"id":"f-ws-hash","name":"wshash.pptx","size":32,"file":{"hashes":{"quickXorHash":"   "}}},
				{"id":"f-hashed","name":"normal.txt","size":22,"file":{"hashes":{"quickXorHash":"`+wantQuickXor+`"}}}
			]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive/root:/coauthored.docx:":
			_, _ = io.WriteString(w, `{"id":"f-no-hashes","name":"coauthored.docx","size":128,"file":{}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive/root:/emptyhash.xlsx:":
			_, _ = io.WriteString(w, `{"id":"f-empty-hash","name":"emptyhash.xlsx","size":64,"file":{"hashes":{"quickXorHash":""}}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive/root:/wshash.pptx:":
			_, _ = io.WriteString(w, `{"id":"f-ws-hash","name":"wshash.pptx","size":32,"file":{"hashes":{"quickXorHash":"   "}}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive/root:/normal.txt:":
			_, _ = io.WriteString(w, `{"id":"f-hashed","name":"normal.txt","size":22,"file":{"hashes":{"quickXorHash":"`+wantQuickXor+`"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	var p StorageProvider
	p, err := NewOneDriveTestProvider("biz-token", server.URL+"/v1.0/me/drive", server.Client())
	if err != nil {
		t.Fatalf("NewOneDriveTestProvider() error = %v", err)
	}
	defer p.Close()

	if ok, err := p.Connect(context.Background()); err != nil || !ok {
		t.Fatalf("Connect() = (%v, %v), want (true, nil)", ok, err)
	}
	if mode := p.VerificationMode(); mode != VerificationCryptographicHash {
		t.Fatalf("VerificationMode() = %q, want %q", mode, VerificationCryptographicHash)
	}

	entries, err := p.GetDirectoryListing(context.Background(), "files", "/")
	if err != nil {
		t.Fatalf("GetDirectoryListing(/) error = %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("len(entries) = %d, want 4", len(entries))
	}
	if entries[0].Hash != "" || entries[0].Size != 128 {
		t.Fatalf("entries[0] = %#v, want empty hash and size 128", entries[0])
	}
	if entries[1].Hash != "" || entries[1].Size != 64 {
		t.Fatalf("entries[1] = %#v, want empty hash and size 64", entries[1])
	}
	if entries[2].Hash != "" || entries[2].Size != 32 {
		t.Fatalf("entries[2] = %#v, want empty hash and size 32", entries[2])
	}
	if entries[3].Hash != "QUICKXOR:"+wantQuickXor || entries[3].Size != 22 {
		t.Fatalf("entries[3] = %#v, want QUICKXOR:%s and size 22", entries[3], wantQuickXor)
	}

	for _, tc := range []struct {
		path string
		size int64
	}{
		{path: "/coauthored.docx", size: 128},
		{path: "/emptyhash.xlsx", size: 64},
		{path: "/wshash.pptx", size: 32},
	} {
		if _, err := p.GetFileHash(context.Background(), "files", tc.path); !errors.Is(err, ErrChecksumNotAvailable) {
			t.Fatalf("GetFileHash(%q) error = %v, want ErrChecksumNotAvailable", tc.path, err)
		}
		exists, size, err := p.FileExists(context.Background(), "files", tc.path)
		if err != nil || !exists || size != tc.size {
			t.Fatalf("FileExists(%q) = (%v, %d, %v), want (true, %d, nil)", tc.path, exists, size, err, tc.size)
		}
	}

	gotHash, err := p.GetFileHash(context.Background(), "files", "/normal.txt")
	if err != nil || gotHash != "QUICKXOR:"+wantQuickXor {
		t.Fatalf("GetFileHash(/normal.txt) = (%q, %v), want (%q, nil)", gotHash, err, "QUICKXOR:"+wantQuickXor)
	}
}

func TestNewOneDriveTestProviderValidatesTokenAndLoopback(t *testing.T) {
	if _, err := NewOneDriveTestProvider("", "http://127.0.0.1:8080/v1.0/me/drive", nil); !errors.Is(err, ErrAuth) {
		t.Fatalf("NewOneDriveTestProvider(empty token) = %v, want ErrAuth", err)
	}
	for _, bad := range []string{"https://graph.microsoft.com/v1.0/me/drive", "https://example.com/drive", "not-a-url"} {
		if _, err := NewOneDriveTestProvider("token", bad, nil); err == nil {
			t.Fatalf("NewOneDriveTestProvider(%q) succeeded, want rejection", bad)
		}
	}
}
