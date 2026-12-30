package processor

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"backend/internal/db"
	"backend/internal/storage"
	"backend/internal/transfer"
)

func TestOneDriveTransferHashFallback(t *testing.T) {
	type storedGraphFile struct {
		data         []byte
		reportedSize int64
		quickXorHash string
	}

	var mu sync.Mutex
	stored := make(map[string]storedGraphFile)
	// Simulate Graph omitting quickXorHash for co-authored Office docs,
	// truncating reported size for a corrupted upload, and returning
	// quickXorHash for ordinary files.
	omitHashPaths := map[string]bool{
		"/coauthored.docx": true,
		"/truncated.docx":  true,
	}
	truncateSizePaths := map[string]bool{
		"/truncated.docx": true,
	}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/me/drive":
			_, _ = io.WriteString(w, `{"id":"biz-drive-1","driveType":"business"}`)
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/v1.0/me/drive/root:/") && strings.HasSuffix(r.URL.Path, ":/content"):
			rel := strings.TrimPrefix(r.URL.Path, "/v1.0/me/drive/root:")
			rel = strings.TrimSuffix(rel, ":/content")
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			size := int64(len(body))
			if truncateSizePaths[rel] && size > 0 {
				size--
			}
			hash := ""
			if !omitHashPaths[rel] {
				h := storage.NewQuickXorHasher()
				_, _ = h.Write(body)
				hash = base64.StdEncoding.EncodeToString(h.Sum(nil))
			}
			mu.Lock()
			stored[rel] = storedGraphFile{data: body, reportedSize: size, quickXorHash: hash}
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "id-" + rel, "size": size})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1.0/me/drive/root:/") && strings.HasSuffix(r.URL.Path, ":"):
			rel := strings.TrimPrefix(r.URL.Path, "/v1.0/me/drive/root:")
			rel = strings.TrimSuffix(rel, ":")
			mu.Lock()
			item, ok := stored[rel]
			mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			fileFacet := map[string]any{}
			if item.quickXorHash != "" {
				fileFacet["hashes"] = map[string]string{"quickXorHash": item.quickXorHash}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "id-" + rel,
				"name": strings.TrimPrefix(rel, "/"),
				"size": item.reportedSize,
				"file": fileFacet,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	var target storage.StorageProvider
	target, err := storage.NewOneDriveTestProvider("biz-token", server.URL+"/v1.0/me/drive", server.Client())
	if err != nil {
		t.Fatalf("NewOneDriveTestProvider() error = %v", err)
	}
	defer target.Close()

	ctx := context.Background()
	if ok, err := target.Connect(ctx); err != nil || !ok {
		t.Fatalf("Connect() = (%v, %v), want (true, nil)", ok, err)
	}

	t.Run("hashless file transfers and defers to verifier size fallback", func(t *testing.T) {
		payload := []byte("coauthored-office-document-content")
		src := &memoryTransferProvider{download: payload}
		res, err := transfer.Run(transfer.Request{
			Context:        ctx,
			Source:         src,
			Target:         target,
			SourceProvider: "nextcloud",
			TargetProvider: "onedrive",
			ResourceType:   "files",
			SourcePath:     "/coauthored.docx",
			TargetPath:     "/coauthored.docx",
			FileSize:       int64(len(payload)),
		})
		if err != nil {
			t.Fatalf("transfer.Run() error = %v", err)
		}

		task := &db.Task{
			ID:           "t-nohash",
			ResourceType: "files",
			FilePath:     "/coauthored.docx",
			FileSize:     int64(len(payload)),
			WorkerHash:   sql.NullString{String: res.WorkerHash(), Valid: true},
		}
		if tryInlineHashVerify(ctx, task, target, "files", "/coauthored.docx", res.UploadReceipt.TargetResourceID) {
			t.Fatal("tryInlineHashVerify() = true for hashless Graph file, want false so verifier performs size-only fallback")
		}
		if task.ChecksumVerified {
			t.Fatal("task.ChecksumVerified = true before verifier fallback pass")
		}
	})

	t.Run("hashless file with size mismatch fails transfer verification", func(t *testing.T) {
		payload := []byte("truncated-office-document-content")
		src := &memoryTransferProvider{download: payload}
		_, err := transfer.Run(transfer.Request{
			Context:        ctx,
			Source:         src,
			Target:         target,
			SourceProvider: "nextcloud",
			TargetProvider: "onedrive",
			ResourceType:   "files",
			SourcePath:     "/truncated.docx",
			TargetPath:     "/truncated.docx",
			FileSize:       int64(len(payload)),
		})
		if err == nil || !strings.Contains(err.Error(), "target size mismatch") {
			t.Fatalf("transfer.Run() error = %v, want target size mismatch", err)
		}
	})

	t.Run("file with Graph quickXorHash keeps full cryptographic verification", func(t *testing.T) {
		payload := []byte("ordinary-file-with-quickxor-hash")
		src := &memoryTransferProvider{download: payload}
		res, err := transfer.Run(transfer.Request{
			Context:        ctx,
			Source:         src,
			Target:         target,
			SourceProvider: "nextcloud",
			TargetProvider: "onedrive",
			ResourceType:   "files",
			SourcePath:     "/normal.txt",
			TargetPath:     "/normal.txt",
			FileSize:       int64(len(payload)),
		})
		if err != nil {
			t.Fatalf("transfer.Run() error = %v", err)
		}

		task := &db.Task{
			ID:           "t-hashed",
			ResourceType: "files",
			FilePath:     "/normal.txt",
			FileSize:     int64(len(payload)),
			WorkerHash:   sql.NullString{String: res.WorkerHash(), Valid: true},
		}
		if !tryInlineHashVerify(ctx, task, target, "files", "/normal.txt", res.UploadReceipt.TargetResourceID) {
			t.Fatal("tryInlineHashVerify() = false for file with matching Graph quickXorHash, want true")
		}
		if !task.ChecksumVerified || !strings.HasPrefix(task.TargetHash.String, "QUICKXOR:") {
			t.Fatalf("task verification state = (verified=%v, targetHash=%q), want verified with QUICKXOR hash", task.ChecksumVerified, task.TargetHash.String)
		}
	})
}
