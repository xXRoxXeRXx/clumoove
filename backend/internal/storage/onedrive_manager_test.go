package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newOneDriveManagerTestProvider(t *testing.T, handler http.Handler) *OneDriveProvider {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return newOneDriveProvider("test-token", server.URL+"/v1.0/me/drive", server.Client())
}

func TestOneDriveManagerList(t *testing.T) {
	provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Fatalf("auth = %q, want Bearer test-token", r.Header.Get("Authorization"))
		}
		if strings.HasSuffix(r.URL.Path, "/root") {
			_, _ = io.WriteString(w, `{"id":"root-id"}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/children") {
			if r.URL.Query().Get("$top") != "2" {
				t.Fatalf("top = %q, want 2", r.URL.Query().Get("$top"))
			}
			_, _ = io.WriteString(w, `{
				"value": [
					{
						"id": "vault-1",
						"name": "Personal Vault",
						"size": 0,
						"specialFolder": {
							"name": "vault"
						}
					},
					{
						"id": "file-1",
						"name": "photo.jpg",
						"size": 1024,
						"eTag": "etag-1",
						"lastModifiedDateTime": "2026-08-16T12:00:00Z",
						"file": {
							"mimeType": "image/jpeg"
						}
					},
					{
						"id": "dir-1",
						"name": "Documents",
						"size": 4096,
						"eTag": "etag-2",
						"lastModifiedDateTime": "2026-08-16T12:05:00Z",
						"folder": {}
					}
				],
				"@odata.nextLink": "https://graph.microsoft.com/v1.0/me/drive/root/children?$top=2&$skiptoken=next-token"
			}`)
			return
		}
		http.NotFound(w, r)
	}))

	page, err := provider.ListManager(context.Background(), ManagerLocator{Path: "/"}, ManagerListOptions{Limit: 2})
	if err != nil {
		t.Fatalf("ListManager() error = %v", err)
	}

	// Personal Vault should be filtered out
	if len(page.Items) != 2 {
		t.Fatalf("len(page.Items) = %d, want 2 (vault skipped)", len(page.Items))
	}

	// First item: photo.jpg
	item0 := page.Items[0]
	if item0.Name != "photo.jpg" || item0.MIMEType != "image/jpeg" || item0.Locator.NativeID != "file-1" || item0.Size != 1024 || item0.IsDir {
		t.Fatalf("unexpected item 0: %#v", item0)
	}

	// Second item: Documents
	item1 := page.Items[1]
	if item1.Name != "Documents" || !item1.IsDir || item1.Locator.NativeID != "dir-1" || item1.Size != 4096 {
		t.Fatalf("unexpected item 1: %#v", item1)
	}

	// Next cursor check
	if page.NextCursor != "https://graph.microsoft.com/v1.0/me/drive/root/children?$top=2&$skiptoken=next-token" {
		t.Fatalf("NextCursor = %q", page.NextCursor)
	}
}

func TestOneDriveManagerConnect(t *testing.T) {
	provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/drive") {
			_, _ = io.WriteString(w, `{"id":"drive-id","driveType":"business"}`)
			return
		}
		http.NotFound(w, r)
	}))

	ok, err := provider.ConnectManager(context.Background())
	if err != nil || !ok {
		t.Fatalf("ConnectManager() = (%v, %v), want (true, nil)", ok, err)
	}
	if got := provider.AccountType(); got != OneDriveAccountBusiness {
		t.Fatalf("AccountType() = %q, want %q", got, OneDriveAccountBusiness)
	}
}

func TestOneDriveManagerDownload(t *testing.T) {
	provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/root:/hello.txt:") {
			_, _ = io.WriteString(w, `{"id":"hello-id","name":"hello.txt","size":12,"lastModifiedDateTime":"2026-08-16T10:00:00Z","file":{}}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/content") {
			_, _ = w.Write([]byte("hello onedrive"))
			return
		}
		http.NotFound(w, r)
	}))

	download, err := provider.DownloadManager(context.Background(), ManagerLocator{Path: "/hello.txt"})
	if err != nil {
		t.Fatalf("DownloadManager() error = %v", err)
	}
	defer download.Stream.Close()

	if download.Item.Name != "hello.txt" || download.Item.Size != 12 {
		t.Fatalf("download item = %#v", download.Item)
	}
	body, _ := io.ReadAll(download.Stream)
	if string(body) != "hello onedrive" {
		t.Fatalf("download body = %q, want 'hello onedrive'", string(body))
	}
}

func TestOneDriveManagerCreateDirectory(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/root:/newfolder:") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/children") {
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"id":"new-dir-id","name":"newfolder","folder":{}}`)
				return
			}
			http.NotFound(w, r)
		}))

		err := provider.CreateManagerDirectory(context.Background(), ManagerLocator{Path: "/"}, "newfolder")
		if err != nil {
			t.Fatalf("CreateManagerDirectory() error = %v", err)
		}
	})

	t.Run("conflict", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/root:/existing:") {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"id":"existing-id","name":"existing","folder":{}}`)
				return
			}
			http.NotFound(w, r)
		}))

		err := provider.CreateManagerDirectory(context.Background(), ManagerLocator{Path: "/"}, "existing")
		if !errors.Is(err, ErrManagerConflict) {
			t.Fatalf("CreateManagerDirectory() error = %v, want ErrManagerConflict", err)
		}
	})
}

func TestOneDriveManagerUploadConflictStrategies(t *testing.T) {
	t.Run("skip", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/root:/existing.txt:") {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"id":"existing-id","name":"existing.txt","size":5,"file":{}}`)
				return
			}
			http.NotFound(w, r)
		}))

		res, err := newTestFileManager(t, "onedrive", provider).UploadManager(context.Background(), ManagerLocator{Path: "/"}, "existing.txt", strings.NewReader("hello"), 5, ManagerUploadOptions{ConflictStrategy: "SKIP"})
		if err != nil {
			t.Fatalf("UploadManager() error = %v", err)
		}
		if res.Status != "skipped" || res.FinalName != "existing.txt" {
			t.Fatalf("res = %#v, want skipped", res)
		}
	})

	t.Run("overwrite", func(t *testing.T) {
		backupCreated := false
		backupDeleted := false
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/root:/target.txt:") {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"id":"target-id","name":"target.txt","size":5,"file":{}}`)
				return
			}
			if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "target.txt.tmp.") {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"id":"tmp-id","name":"target.txt.tmp","size":11}`)
				return
			}
			if r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "target.txt:") {
				// Renaming target to bakPath
				backupCreated = true
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"id":"target-id","name":"target.txt.bak","size":5}`)
				return
			}
			if r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "target.txt.tmp.") {
				// Promoting tmp to targetPath
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"id":"tmp-id","name":"target.txt","size":11}`)
				return
			}
			if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "target.txt.bak.") {
				// Deleting backup
				backupDeleted = true
				w.WriteHeader(http.StatusNoContent)
				return
			}
			http.NotFound(w, r)
		}))

		res, err := newTestFileManager(t, "onedrive", provider).UploadManager(context.Background(), ManagerLocator{Path: "/"}, "target.txt", strings.NewReader("new-content"), 11, ManagerUploadOptions{ConflictStrategy: "OVERWRITE"})
		if err != nil {
			t.Fatalf("UploadManager() error = %v", err)
		}
		if res.Status != "uploaded" || res.FinalName != "target.txt" {
			t.Fatalf("res = %#v, want uploaded", res)
		}
		if !backupCreated || !backupDeleted {
			t.Fatalf("backupCreated=%v, backupDeleted=%v, want both true", backupCreated, backupDeleted)
		}
	})

	t.Run("rename", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/root:/report.pdf:") {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `{"id":"report-id","name":"report.pdf","size":5,"file":{}}`)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/root:/report (1).pdf:") || strings.HasSuffix(r.URL.EscapedPath(), "/root:/report%20%281%29.pdf:") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Method == http.MethodPut && (strings.Contains(r.URL.Path, "report (1).pdf") || strings.Contains(r.URL.EscapedPath(), "report%20%281%29.pdf")) {
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, `{"id":"report-1-id","name":"report (1).pdf","size":6}`)
				return
			}
			http.NotFound(w, r)
		}))

		res, err := newTestFileManager(t, "onedrive", provider).UploadManager(context.Background(), ManagerLocator{Path: "/"}, "report.pdf", strings.NewReader("report"), 6, ManagerUploadOptions{ConflictStrategy: "RENAME"})
		if err != nil {
			t.Fatalf("UploadManager() error = %v", err)
		}
		if res.Status != "renamed" || res.FinalName != "report (1).pdf" {
			t.Fatalf("res = %#v, want renamed to 'report (1).pdf'", res)
		}
	})
}

func TestOneDriveManagerResolvePath(t *testing.T) {
	provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/root:/Photos:") {
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"id":"photos-id","name":"Photos","folder":{}}`)
			return
		}
		http.NotFound(w, r)
	}))

	// Existing path
	locator, breadcrumbs, fallback, err := provider.ResolveManagerPath(context.Background(), "/Photos")
	if err != nil {
		t.Fatalf("ResolveManagerPath(/Photos) error = %v", err)
	}
	if fallback || locator.Path != "/Photos" || len(breadcrumbs) != 2 || breadcrumbs[1].Name != "Photos" {
		t.Fatalf("unexpected resolve result: locator = %#v, breadcrumbs = %#v, fallback = %v", locator, breadcrumbs, fallback)
	}

	// Missing subpath fallback
	locator2, breadcrumbs2, fallback2, err := provider.ResolveManagerPath(context.Background(), "/Photos/2026/Vacation")
	if err != nil {
		t.Fatalf("ResolveManagerPath(/Photos/2026/Vacation) error = %v", err)
	}
	if !fallback2 || locator2.Path != "/Photos" || len(breadcrumbs2) != 2 {
		t.Fatalf("unexpected fallback resolve result: locator = %#v, breadcrumbs = %#v, fallback = %v", locator2, breadcrumbs2, fallback2)
	}
}

func TestOneDriveManagerThumbnail(t *testing.T) {
	t.Run("success with NativeID", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.Contains(r.URL.Path, "/items/item-123/thumbnails/0/c256x256/content") {
				t.Fatalf("path = %s, want .../items/item-123/thumbnails/0/c256x256/content", r.URL.Path)
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("fake-onedrive-jpeg-preview"))
		}))

		stream, contentType, err := provider.ThumbnailManager(context.Background(), ManagerLocator{NativeID: "item-123"}, 256, 256)
		if err != nil {
			t.Fatalf("ThumbnailManager() error = %v", err)
		}
		defer stream.Close()

		if contentType != "image/jpeg" {
			t.Fatalf("contentType = %q, want image/jpeg", contentType)
		}
		data, _ := io.ReadAll(stream)
		if !bytes.Equal(data, []byte("fake-onedrive-jpeg-preview")) {
			t.Fatalf("thumbnail content = %q", string(data))
		}
	})

	t.Run("success with Path", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/root:/sunset.png:") {
				_, _ = io.WriteString(w, `{"id":"sunset-id","name":"sunset.png"}`)
				return
			}
			if strings.Contains(r.URL.Path, "/thumbnails/0/c128x128/content") {
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write([]byte("fake-onedrive-png-preview"))
				return
			}
			http.NotFound(w, r)
		}))

		stream, contentType, err := provider.ThumbnailManager(context.Background(), ManagerLocator{Path: "/sunset.png"}, 128, 128)
		if err != nil {
			t.Fatalf("ThumbnailManager() error = %v", err)
		}
		defer stream.Close()

		if contentType != "image/png" {
			t.Fatalf("contentType = %q, want image/png", contentType)
		}
	})

	t.Run("success with shared shortcut path", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/root:/SharedFolder:") {
				_, _ = io.WriteString(w, `{"id":"shortcut-1","remoteItem":{"id":"remote-item-id","parentReference":{"driveId":"remote-drive-1"}}}`)
				return
			}
			if strings.Contains(r.URL.Path, "/drives/remote-drive-1/items/remote-item-id:/photo.jpg:/thumbnails/0/c256x256/content") {
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write([]byte("fake-remote-thumbnail"))
				return
			}
			http.NotFound(w, r)
		}))

		stream, contentType, err := provider.ThumbnailManager(context.Background(), ManagerLocator{Path: "/SharedFolder/photo.jpg"}, 256, 256)
		if err != nil {
			t.Fatalf("ThumbnailManager() error = %v", err)
		}
		defer stream.Close()

		if contentType != "image/jpeg" {
			t.Fatalf("contentType = %q, want image/jpeg", contentType)
		}
	})

	t.Run("unsupported media", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnsupportedMediaType)
		}))

		_, _, err := provider.ThumbnailManager(context.Background(), ManagerLocator{NativeID: "item-999"}, 256, 256)
		if !errors.Is(err, ErrUnsupportedMedia) {
			t.Fatalf("ThumbnailManager() error = %v, want ErrUnsupportedMedia", err)
		}
	})

	t.Run("not found", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))

		_, _, err := provider.ThumbnailManager(context.Background(), ManagerLocator{NativeID: "item-404"}, 256, 256)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("ThumbnailManager() error = %v, want ErrNotFound", err)
		}
	})

	t.Run("unauthorized", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))

		_, _, err := provider.ThumbnailManager(context.Background(), ManagerLocator{NativeID: "item-123"}, 256, 256)
		if !errors.Is(err, ErrAuth) {
			t.Fatalf("ThumbnailManager() error = %v, want ErrAuth", err)
		}
	})
}

func TestOneDriveManagerCopy(t *testing.T) {
	t.Run("async success with monitor polling", func(t *testing.T) {
		pollCount := 0
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/root"):
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "root-id"})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/children"):
				_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{}})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "source.txt"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "source-id", "name": "source.txt", "size": 128,
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/copy"):
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["name"] != "dest.txt" {
					t.Errorf("body[name] = %v, want dest.txt", body["name"])
				}
				parentRef, _ := body["parentReference"].(map[string]any)
				if parentRef["id"] != "root-id" {
					t.Errorf("parentReference[id] = %v, want root-id", parentRef["id"])
				}
				w.Header().Set("Location", "http://"+r.Host+"/monitor/copy-123")
				w.WriteHeader(http.StatusAccepted)
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/monitor/copy-123"):
				pollCount++
				if pollCount == 1 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"operation": "itemCopy", "status": "inProgress", "percentageComplete": 50.0,
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"operation": "itemCopy", "status": "completed", "percentageComplete": 100.0,
				})
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
		}))

		res, err := provider.CopyManagerItem(context.Background(), ManagerLocator{Path: "/source.txt"}, ManagerLocator{Path: "/"}, "dest.txt", ManagerMutationOptions{})
		if err != nil {
			t.Fatalf("CopyManagerItem() error = %v", err)
		}
		if res.Status != "copied" || res.FinalName != "dest.txt" || !res.Native {
			t.Errorf("unexpected result: %+v", res)
		}
		if pollCount < 2 {
			t.Errorf("pollCount = %d, want >= 2", pollCount)
		}
	})

	t.Run("immediate completion", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/root"):
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "root-id"})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/children"):
				_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{}})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "source.txt"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "source-id", "name": "source.txt", "size": 128,
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/copy"):
				w.WriteHeader(http.StatusOK)
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
		}))

		res, err := provider.CopyManagerItem(context.Background(), ManagerLocator{Path: "/source.txt"}, ManagerLocator{Path: "/"}, "dest.txt", ManagerMutationOptions{})
		if err != nil {
			t.Fatalf("CopyManagerItem() error = %v", err)
		}
		if res.Status != "copied" || res.FinalName != "dest.txt" || !res.Native {
			t.Errorf("unexpected result: %+v", res)
		}
	})

	t.Run("conflict in monitor", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/root"):
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "root-id"})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/children"):
				_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{}})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "source.txt"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "source-id", "name": "source.txt", "size": 128,
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/copy"):
				w.Header().Set("Location", "http://"+r.Host+"/monitor/conflict-123")
				w.WriteHeader(http.StatusAccepted)
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/monitor/conflict-123"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"operation": "itemCopy", "status": "failed",
					"error": map[string]any{
						"code": "nameAlreadyExists", "message": "File exists",
					},
				})
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
		}))

		_, err := provider.CopyManagerItem(context.Background(), ManagerLocator{Path: "/source.txt"}, ManagerLocator{Path: "/"}, "dest.txt", ManagerMutationOptions{})
		if !errors.Is(err, ErrManagerConflict) {
			t.Fatalf("error = %v, want ErrManagerConflict", err)
		}
	})

	t.Run("invalid monitor url host rejected", func(t *testing.T) {
		provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/root"):
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "root-id"})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/children"):
				_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{}})
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "source.txt"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "source-id", "name": "source.txt", "size": 128,
				})
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/copy"):
				w.Header().Set("Location", "https://malicious-host.example.com/monitor/123")
				w.WriteHeader(http.StatusAccepted)
			default:
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
		}))

		_, err := provider.CopyManagerItem(context.Background(), ManagerLocator{Path: "/source.txt"}, ManagerLocator{Path: "/"}, "dest.txt", ManagerMutationOptions{})
		if err == nil {
			t.Fatal("expected error on malicious monitor host, got nil")
		}
	})
}

func TestSharePointManagerListSkipsSystemContent(t *testing.T) {
	provider := newOneDriveManagerTestProvider(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.0/me/drive/root/children":
			if !strings.Contains(r.URL.Query().Get("$select"), "package") {
				t.Errorf("ListManager missing package in $select=%q", r.URL.Query().Get("$select"))
			}
			_, _ = io.WriteString(w, `{
				"value": [
					{"id": "forms-1", "name": "Forms", "folder": {}},
					{"id": "vti-1", "name": "_vti_cnf", "folder": {}},
					{"id": "lock-1", "name": "~$Budget.xlsx", "size": 165, "file": {}},
					{"id": "onenote-1", "name": "Team Notebook", "folder": {}, "package": {"type": "oneNote"}},
					{"id": "vault-1", "name": "Personal Vault", "folder": {}, "specialFolder": {"name": "vault"}},
					{"id": "ok-1", "name": "Forms.docx", "size": 512, "file": {}},
					{"id": "ok-2", "name": "Notes.one", "size": 200, "file": {}},
					{"id": "ok-3", "name": "Docs", "folder": {}}
				]
			}`)
		case "/v1.0/me/drive/root:/Docs:":
			_, _ = io.WriteString(w, `{"id": "ok-3", "name": "Docs", "folder": {}}`)
		case "/v1.0/me/drive/root:/Docs:/children":
			_, _ = io.WriteString(w, `{
				"value": [
					{"id": "nested-forms", "name": "Forms", "folder": {}},
					{"id": "nested-vti", "name": "_vti_pvt", "folder": {}}
				]
			}`)
		default:
			http.NotFound(w, r)
		}
	}))

	provider.documentLibrary = true

	rootPage, err := provider.ListManager(context.Background(), ManagerLocator{Path: "/"}, ManagerListOptions{Limit: 50})
	if err != nil {
		t.Fatalf("ListManager(/) error = %v", err)
	}
	if len(rootPage.Items) != 3 {
		t.Fatalf("len(rootPage.Items) = %d (%#v), want 3 ordinary items", len(rootPage.Items), rootPage.Items)
	}

	docsPage, err := provider.ListManager(context.Background(), ManagerLocator{Path: "/Docs"}, ManagerListOptions{Limit: 50})
	if err != nil {
		t.Fatalf("ListManager(/Docs) error = %v", err)
	}
	if len(docsPage.Items) != 1 || docsPage.Items[0].Name != "Forms" {
		t.Fatalf("docsPage.Items = %#v, want only nested ordinary Forms folder", docsPage.Items)
	}
}


