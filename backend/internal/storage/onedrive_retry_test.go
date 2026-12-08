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
	"sync/atomic"
	"testing"
	"time"
)

func TestOneDriveProviderRetriesThrottledGraphResponse(t *testing.T) {
	t.Run("429 with Retry-After succeeds once throttling clears", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) <= 2 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = io.WriteString(w, `{"value":[{"id":"f1","name":"report.txt","size":12,"eTag":"e1"}]}`)
		}))
		defer server.Close()

		var p StorageProvider = newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
		items, err := p.GetDirectoryListing(context.Background(), "files", "/")
		if err != nil {
			t.Fatalf("GetDirectoryListing() error = %v", err)
		}
		if len(items) != 1 || items[0].Name != "report.txt" {
			t.Fatalf("items = %#v, want 1 item report.txt", items)
		}
		if got := attempts.Load(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}
	})

	t.Run("503 without Retry-After succeeds after backoff", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `{"value":[{"id":"f2","name":"notes.txt","size":4}]}`)
		}))
		defer server.Close()

		var p StorageProvider = newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
		items, err := p.GetDirectoryListing(context.Background(), "files", "/")
		if err != nil {
			t.Fatalf("GetDirectoryListing() error = %v", err)
		}
		if len(items) != 1 || items[0].Name != "notes.txt" {
			t.Fatalf("items = %#v, want 1 item notes.txt", items)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})
}

func TestOneDriveProviderCapsEnormousRetryAfterWait(t *testing.T) {
	t.Run("honours Retry-After within cap and caps cumulative total wait", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch attempts.Add(1) {
			case 1:
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(http.StatusTooManyRequests)
			case 2:
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(http.StatusTooManyRequests)
			default:
				_, _ = io.WriteString(w, `{"value":[{"id":"f1","name":"ok.txt","size":2}]}`)
			}
		}))
		defer server.Close()

		var slept []time.Duration
		od := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
		od.retryConfig.maxTotalWait = 5 * time.Second
		od.retryConfig.sleep = func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		}

		var p StorageProvider = od
		items, err := p.GetDirectoryListing(context.Background(), "files", "/")
		if err != nil {
			t.Fatalf("GetDirectoryListing() error = %v", err)
		}
		if len(items) != 1 || items[0].Name != "ok.txt" {
			t.Fatalf("items = %#v, want [ok.txt]", items)
		}
		want := []time.Duration{3 * time.Second, 2 * time.Second}
		if len(slept) != len(want) || slept[0] != want[0] || slept[1] != want[1] {
			t.Fatalf("slept = %v, want %v", slept, want)
		}
	})

	t.Run("enormous Retry-After header is capped and succeeds on retry", func(t *testing.T) {
		for _, headerVal := range []string{"86400", "999999999999999999999"} {
			t.Run(headerVal, func(t *testing.T) {
				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if attempts.Add(1) == 1 {
						w.Header().Set("Retry-After", headerVal)
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					_, _ = io.WriteString(w, `{"value":[{"id":"f1","name":"capped.txt","size":6}]}`)
				}))
				defer server.Close()

				od := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
				od.retryConfig.maxTotalWait = 40 * time.Millisecond

				start := time.Now()
				var p StorageProvider = od
				items, err := p.GetDirectoryListing(context.Background(), "files", "/")
				elapsed := time.Since(start)
				if err != nil {
					t.Fatalf("GetDirectoryListing() error = %v", err)
				}
				if len(items) != 1 || items[0].Name != "capped.txt" {
					t.Fatalf("items = %#v, want [capped.txt]", items)
				}
				if elapsed > 500*time.Millisecond {
					t.Fatalf("elapsed = %v, want capped near 40ms", elapsed)
				}
				if got := attempts.Load(); got != 2 {
					t.Fatalf("attempts = %d, want 2", got)
				}
			})
		}
	})

	t.Run("stops retrying once total wait cap is exhausted", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Retry-After", "86400")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer server.Close()

		od := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
		od.retryConfig.maxTotalWait = 30 * time.Millisecond

		start := time.Now()
		var p StorageProvider = od
		_, err := p.GetDirectoryListing(context.Background(), "files", "/")
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected error when throttling persists beyond total wait cap")
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("elapsed = %v, want prompt return after 30ms cap", elapsed)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2 (1 initial + 1 retry consuming cap)", got)
		}
	})
}

func TestOneDriveProviderCancelsDuringThrottleWait(t *testing.T) {
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	var p StorageProvider = newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(25 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	_, err := p.GetDirectoryListing(ctx, "files", "/")
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("GetDirectoryListing() error = %v, want context.Canceled", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("elapsed = %v, want prompt cancellation", elapsed)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("attempts = %d, want 1 (no further requests after cancel)", got)
	}
}

func newFastRetryOneDriveProvider(token, apiBase string, client *http.Client) *OneDriveProvider {
	p := newOneDriveProvider(token, apiBase, client)
	p.retryConfig.baseBackoff = 5 * time.Millisecond
	p.retryConfig.maxBackoff = 20 * time.Millisecond
	p.retryConfig.maxTotalWait = 200 * time.Millisecond
	return p
}

func TestOneDriveProviderRetriesAllOperations(t *testing.T) {
	t.Run("list with throttled pagination", func(t *testing.T) {
		var page1Attempts, page2Attempts atomic.Int32
		var server *httptest.Server
		server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1.0/me/drive/root/children":
				if page1Attempts.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				_, _ = io.WriteString(w, `{"value":[{"id":"1","name":"a.txt","size":1}],"@odata.nextLink":"`+server.URL+`/next"}`)
			case "/next":
				if page2Attempts.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = io.WriteString(w, `{"value":[{"id":"2","name":"b.txt","size":2}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		var p StorageProvider = newFastRetryOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
		items, err := p.GetDirectoryListing(context.Background(), "files", "/")
		if err != nil {
			t.Fatalf("GetDirectoryListing() error = %v", err)
		}
		if len(items) != 2 || items[0].Name != "a.txt" || items[1].Name != "b.txt" {
			t.Fatalf("items = %#v, want [a.txt, b.txt]", items)
		}
		if page1Attempts.Load() != 2 || page2Attempts.Load() != 2 {
			t.Fatalf("attempts = (%d, %d), want (2, 2)", page1Attempts.Load(), page2Attempts.Load())
		}
	})

	t.Run("download", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "root:/dl.txt:") {
				_, _ = io.WriteString(w, `{"id":"dl-id"}`)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/content") {
				if attempts.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				_, _ = io.WriteString(w, "downloaded-body")
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()

		var p StorageProvider = newFastRetryOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
		rc, err := p.StreamDownload(context.Background(), "files", "/dl.txt")
		if err != nil {
			t.Fatalf("StreamDownload() error = %v", err)
		}
		defer rc.Close()
		got, err := io.ReadAll(rc)
		if err != nil || string(got) != "downloaded-body" {
			t.Fatalf("downloaded = %q, %v; want downloaded-body", got, err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("download attempts = %d, want 2", attempts.Load())
		}
	})

	t.Run("ranged download", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "root:/range.bin:") {
				_, _ = io.WriteString(w, `{"id":"range-id"}`)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/content") {
				if r.Header.Get("Range") != "bytes=2-5" {
					t.Errorf("Range = %q, want bytes=2-5", r.Header.Get("Range"))
				}
				if attempts.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				w.Header().Set("Content-Range", "bytes 2-5/10")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = io.WriteString(w, "2345")
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()

		var rd RangeDownloader = newFastRetryOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
		rc, err := rd.StreamDownloadRange(context.Background(), "files", "/range.bin", 2, 4)
		if err != nil {
			t.Fatalf("StreamDownloadRange() error = %v", err)
		}
		defer rc.Close()
		got, err := io.ReadAll(rc)
		if err != nil || string(got) != "2345" {
			t.Fatalf("range body = %q, %v; want 2345", got, err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("range download attempts = %d, want 2", attempts.Load())
		}
	})

	t.Run("simple upload replays body", func(t *testing.T) {
		var attempts atomic.Int32
		var bodies []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "up.txt:/content") {
				b, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(b))
				if attempts.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				w.WriteHeader(http.StatusCreated)
				return
			}
			http.NotFound(w, r)
		}))
		defer server.Close()

		var p StorageProvider = newFastRetryOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
		// Wrap in io.NopCloser so the caller stream itself is non-replayable.
		stream := io.NopCloser(strings.NewReader("upload-payload"))
		if err := p.StreamUpload(context.Background(), "files", "/up.txt", stream, int64(len("upload-payload"))); err != nil {
			t.Fatalf("StreamUpload() error = %v", err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("upload attempts = %d, want 2", attempts.Load())
		}
		if len(bodies) != 2 || bodies[0] != "upload-payload" || bodies[1] != "upload-payload" {
			t.Fatalf("replayed upload bodies = %v, want two copies of upload-payload", bodies)
		}
	})

	t.Run("chunked upload retries session creation and chunk put", func(t *testing.T) {
		var sessionAttempts, chunkAttempts atomic.Int32
		var server *httptest.Server
		server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/createUploadSession"):
				if sessionAttempts.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				_, _ = io.WriteString(w, `{"uploadUrl":"`+server.URL+`/upload-session"}`)
			case r.Method == http.MethodPut && r.URL.Path == "/upload-session":
				_, _ = io.Copy(io.Discard, r.Body)
				if chunkAttempts.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusCreated)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		od := newFastRetryOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
		size := oneDriveSimpleUploadLimit + 1
		payload := bytes.Repeat([]byte("a"), int(size))
		if err := od.StreamUploadChunked(context.Background(), "files", "/large.bin", bytes.NewReader(payload), size, nil); err != nil {
			t.Fatalf("StreamUploadChunked() error = %v", err)
		}
		if sessionAttempts.Load() != 2 || chunkAttempts.Load() != 2 {
			t.Fatalf("attempts = (session=%d, chunk=%d), want (2, 2)", sessionAttempts.Load(), chunkAttempts.Load())
		}
	})

	t.Run("rename replays payload", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPatch {
				http.NotFound(w, r)
				return
			}
			var payload map[string]any
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode rename body: %v", err)
			}
			if payload["name"] != "new.txt" {
				t.Errorf("rename name = %v, want new.txt", payload["name"])
			}
			if attempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		var p StorageProvider = newFastRetryOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
		if err := p.RenameFile(context.Background(), "files", "/old.txt", "/new.txt"); err != nil {
			t.Fatalf("RenameFile() error = %v", err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("rename attempts = %d, want 2", attempts.Load())
		}
	})

	t.Run("delete", func(t *testing.T) {
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete {
				http.NotFound(w, r)
				return
			}
			if attempts.Add(1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		defer server.Close()

		var p StorageProvider = newFastRetryOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
		if err := p.DeleteFile(context.Background(), "files", "/trash.txt"); err != nil {
			t.Fatalf("DeleteFile() error = %v", err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("delete attempts = %d, want 2", attempts.Load())
		}
	})

	t.Run("shortcut resolution", func(t *testing.T) {
		var shortcutAttempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.EscapedPath() {
			case "/v1.0/me/drive/root:/ThrottledShortcut:":
				if shortcutAttempts.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				_, _ = io.WriteString(w, `{"id":"sc-id","remoteItem":{"id":"rem-id","parentReference":{"driveId":"rem-drive"}}}`)
			case "/v1.0/drives/rem-drive/items/rem-id:/doc.txt:/content":
				_, _ = io.WriteString(w, "from-shortcut")
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		var p StorageProvider = newFastRetryOneDriveProvider("shortcut-retry-token", server.URL+"/v1.0/me/drive", server.Client())
		rc, err := p.StreamDownload(context.Background(), "files", "/ThrottledShortcut/doc.txt")
		if err != nil {
			t.Fatalf("StreamDownload() error = %v", err)
		}
		defer rc.Close()
		got, err := io.ReadAll(rc)
		if err != nil || string(got) != "from-shortcut" {
			t.Fatalf("shortcut download = %q, %v; want from-shortcut", got, err)
		}
		if shortcutAttempts.Load() != 2 {
			t.Fatalf("shortcut attempts = %d, want 2", shortcutAttempts.Load())
		}
	})

	t.Run("manager copy monitor caps enormous Retry-After", func(t *testing.T) {
		var pollCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/root"):
				_, _ = io.WriteString(w, `{"id":"root-id"}`)
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/children"):
				_, _ = io.WriteString(w, `{"value":[]}`)
			case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "src.txt"):
				_, _ = io.WriteString(w, `{"id":"src-id","name":"src.txt","size":10}`)
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/copy"):
				w.Header().Set("Location", "http://"+r.Host+"/monitor/cap-test")
				w.WriteHeader(http.StatusAccepted)
			case r.Method == http.MethodGet && r.URL.Path == "/monitor/cap-test":
				if pollCount.Add(1) == 1 {
					w.Header().Set("Retry-After", "86400")
					_, _ = io.WriteString(w, `{"operation":"itemCopy","status":"inProgress","percentageComplete":50}`)
					return
				}
				_, _ = io.WriteString(w, `{"operation":"itemCopy","status":"completed","percentageComplete":100}`)
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		od := newOneDriveProvider("token", server.URL+"/v1.0/me/drive", server.Client())
		od.retryConfig.maxTotalWait = 30 * time.Millisecond

		start := time.Now()
		res, err := od.CopyManagerItem(context.Background(), ManagerLocator{Path: "/src.txt"}, ManagerLocator{Path: "/"}, "dst.txt", ManagerMutationOptions{})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("CopyManagerItem() error = %v", err)
		}
		if res.Status != "copied" {
			t.Fatalf("status = %q, want copied", res.Status)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("elapsed = %v, want monitor Retry-After capped at 30ms", elapsed)
		}
		if pollCount.Load() != 2 {
			t.Fatalf("pollCount = %d, want 2", pollCount.Load())
		}
	})
}
