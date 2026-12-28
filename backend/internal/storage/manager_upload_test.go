package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing"
)

func newTestFileManager(t *testing.T, providerType string, provider ManagerProvider) FileManager {
	t.Helper()
	fm, err := NewFileManager(providerType, provider)
	if err != nil {
		t.Fatalf("NewFileManager(%s) error = %v", providerType, err)
	}
	return fm
}

func writeDAVFileProps(w http.ResponseWriter, href string) {
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8" ?>
<d:multistatus xmlns:d="DAV:"><d:response><d:href>%s</d:href><d:propstat>
<d:prop><d:resourcetype/><d:getcontentlength>2</d:getcontentlength></d:prop>
<d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`, href)
}

// sharedUploadProviders lists the providers that must use the shared upload
// flow, and whether they replace an existing target in one step.
var sharedUploadProviders = map[string]struct {
	provider ManagerProvider
	oneStep  bool
}{
	"nextcloud":    {&NextcloudProvider{}, true},
	"opencloud":    {&OpenCloudProvider{}, true},
	"magentacloud": {&MagentacloudProvider{}, true},
	"hidrive":      {&HiDriveProvider{}, true},
	"onedrive":     {&OneDriveProvider{}, false},
	"sharepoint":   {&SharePointProvider{}, false},
}

func overwriteNote(ctx context.Context, fm FileManager, size int64) (ManagerUploadResult, error) {
	return fm.UploadManager(ctx, ManagerLocator{Path: "/"}, "note.txt", strings.NewReader("v2"), size, ManagerUploadOptions{ConflictStrategy: "OVERWRITE"})
}

func TestSharedUploadOverwrite(t *testing.T) {
	errFailed := errors.New("provider failed")

	for providerType, want := range sharedUploadProviders {
		t.Run(providerType, func(t *testing.T) {
			if _, ok := want.provider.(ManagerUploader); ok {
				t.Fatalf("%s has its own UploadManager, want the shared flow", providerType)
			}

			newStub := func() *adapterTestProvider {
				stub := newAdapterTestProvider()
				stub.files["/note.txt"] = []byte("v1")
				// Cleanup and rollback must not run on a cancelled context.
				stub.deleteFileFn = func(ctx context.Context, _, filePath string) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					delete(stub.files, filePath)
					return nil
				}
				return stub
			}
			move := func(stub *adapterTestProvider, oldPath, newPath string) error {
				data, ok := stub.files[oldPath]
				if !ok {
					return ErrNotFound
				}
				if _, exists := stub.files[newPath]; exists && !want.oneStep {
					return ErrManagerConflict
				}
				stub.files[newPath] = data
				delete(stub.files, oldPath)
				return nil
			}
			assertOnlyNote := func(t *testing.T, stub *adapterTestProvider, content string) {
				t.Helper()
				if len(stub.files) != 1 || string(stub.files["/note.txt"]) != content {
					t.Fatalf("files = %q, want only /note.txt with %q", stub.files, content)
				}
			}

			t.Run("success", func(t *testing.T) {
				stub := newStub()
				stub.renameFn = func(_ context.Context, _, oldPath, newPath string) error { return move(stub, oldPath, newPath) }
				res, err := overwriteNote(context.Background(), newTestFileManager(t, providerType, stub), 2)
				if err != nil || res.Status != "uploaded" || res.FinalName != "note.txt" {
					t.Fatalf("UploadManager() = (%+v, %v)", res, err)
				}
				assertOnlyNote(t, stub, "v2")
				wantRenames := 2
				if want.oneStep {
					wantRenames = 1
				}
				if len(stub.renameCalls) != wantRenames {
					t.Fatalf("renames = %v, want %d", stub.renameCalls, wantRenames)
				}
			})

			t.Run("chunked above the default threshold", func(t *testing.T) {
				for size, wantChunked := range map[int64]int{DefaultChunkedUploadThreshold: 0, DefaultChunkedUploadThreshold + 1: 1} {
					stub := newStub()
					stub.renameFn = func(_ context.Context, _, oldPath, newPath string) error { return move(stub, oldPath, newPath) }
					if _, err := overwriteNote(context.Background(), newTestFileManager(t, providerType, stub), size); err != nil {
						t.Fatalf("UploadManager(size=%d) error = %v", size, err)
					}
					if len(stub.chunkedCalls) != wantChunked {
						t.Fatalf("size %d: chunked uploads = %d, want %d", size, len(stub.chunkedCalls), wantChunked)
					}
				}
			})

			t.Run("failed upload", func(t *testing.T) {
				stub := newStub()
				stub.uploadFn = func(_ context.Context, _, filePath string, _ io.Reader, _ int64) error {
					stub.files[filePath] = []byte("partial")
					return errFailed
				}
				if _, err := overwriteNote(context.Background(), newTestFileManager(t, providerType, stub), 2); !errors.Is(err, errFailed) {
					t.Fatalf("error = %v, want %v", err, errFailed)
				}
				assertOnlyNote(t, stub, "v1")
			})

			// The request can be cancelled while uploading, or just after the
			// upload completed. The original must not be touched either way.
			for name, uploadErr := range map[string]error{"cancelled upload": context.Canceled, "cancelled after upload": nil} {
				t.Run(name, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					stub := newStub()
					stub.uploadFn = func(_ context.Context, _, filePath string, _ io.Reader, _ int64) error {
						stub.files[filePath] = []byte("v2")
						cancel()
						return uploadErr
					}
					if _, err := overwriteNote(ctx, newTestFileManager(t, providerType, stub), 2); !errors.Is(err, context.Canceled) {
						t.Fatalf("error = %v, want context.Canceled", err)
					}
					if len(stub.renameCalls) != 0 {
						t.Fatalf("renames = %v, want none", stub.renameCalls)
					}
					assertOnlyNote(t, stub, "v1")
				})
			}

			t.Run("failed promotion of a cancelled request", func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				stub := newStub()
				stub.renameFn = func(rCtx context.Context, _, oldPath, newPath string) error {
					if strings.Contains(oldPath, ".tmp.") {
						cancel()
						return errFailed
					}
					if err := rCtx.Err(); err != nil {
						return err
					}
					return move(stub, oldPath, newPath)
				}
				if _, err := overwriteNote(ctx, newTestFileManager(t, providerType, stub), 2); !errors.Is(err, errFailed) {
					t.Fatalf("error = %v, want %v", err, errFailed)
				}
				assertOnlyNote(t, stub, "v1")
			})

			t.Run("cancellation does not interrupt the swap", func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				stub := newStub()
				stub.renameFn = func(rCtx context.Context, _, oldPath, newPath string) error {
					cancel()
					if err := rCtx.Err(); err != nil {
						return err
					}
					return move(stub, oldPath, newPath)
				}
				if _, err := overwriteNote(ctx, newTestFileManager(t, providerType, stub), 2); err != nil {
					t.Fatalf("error = %v, want the started swap to finish", err)
				}
				assertOnlyNote(t, stub, "v2")
			})

			if want.oneStep {
				t.Run("failed rename removed the original", func(t *testing.T) {
					stub := newStub()
					stub.renameFn = func(_ context.Context, _, _, newPath string) error {
						delete(stub.files, newPath)
						return errFailed
					}
					if _, err := overwriteNote(context.Background(), newTestFileManager(t, providerType, stub), 2); !errors.Is(err, errFailed) {
						t.Fatalf("error = %v, want %v", err, errFailed)
					}
					if len(stub.deleteFileCalls) != 0 || len(stub.files) != 1 {
						t.Fatalf("deletes = %v, files = %q, want the staged upload kept", stub.deleteFileCalls, stub.files)
					}
				})

				// The rename got no response. The server may have done nothing,
				// removed only the original so far, or finished.
				for state, wantFiles := range map[string]int{"untouched": 2, "original removed": 1, "finished": 1} {
					t.Run("lost rename response/"+state, func(t *testing.T) {
						stub := newStub()
						stub.renameFn = func(_ context.Context, _, oldPath, newPath string) error {
							switch state {
							case "original removed":
								delete(stub.files, newPath)
							case "finished":
								_ = move(stub, oldPath, newPath)
							}
							return &url.Error{Op: "MOVE", URL: "https://example.test", Err: io.ErrUnexpectedEOF}
						}
						_, err := overwriteNote(context.Background(), newTestFileManager(t, providerType, stub), 2)
						if (err == nil) != (state == "finished") {
							t.Fatalf("error = %v", err)
						}
						if len(stub.deleteFileCalls) != 0 || len(stub.files) != wantFiles {
							t.Fatalf("deletes = %v, files = %q, want the staged upload kept", stub.deleteFileCalls, stub.files)
						}
					})
				}
				return
			}

			t.Run("failed backup", func(t *testing.T) {
				for _, applied := range []bool{false, true} {
					stub := newStub()
					stub.renameFn = func(_ context.Context, _, oldPath, newPath string) error {
						if !strings.Contains(newPath, ".bak.") {
							return move(stub, oldPath, newPath)
						}
						if applied { // the server renamed, but the response was lost
							_ = move(stub, oldPath, newPath)
						}
						return errFailed
					}
					if _, err := overwriteNote(context.Background(), newTestFileManager(t, providerType, stub), 2); !errors.Is(err, errFailed) {
						t.Fatalf("applied=%v: error = %v, want %v", applied, err, errFailed)
					}
					assertOnlyNote(t, stub, "v1")
				}
			})
		})
	}
}

// TestSharedUploadUsesServerNameRules covers servers that treat names
// case-insensitively: a listing comparison would miss the existing file.
func TestSharedUploadUsesServerNameRules(t *testing.T) {
	stub := newAdapterTestProvider()
	stub.listingErr = errors.New("uploads must not list the directory")
	stub.inspectFn = func(_ context.Context, _, filePath string) (CloudResource, error) {
		if strings.EqualFold(filePath, "/Note.txt") {
			return CloudResource{Path: "/Note.txt", Name: "Note.txt"}, nil
		}
		return CloudResource{}, ErrNotFound
	}
	res, err := newTestFileManager(t, "onedrive", stub).UploadManager(context.Background(), ManagerLocator{Path: "/"}, "note.txt", strings.NewReader("v2"), 2, ManagerUploadOptions{ConflictStrategy: "SKIP"})
	if err != nil || res.Status != "skipped" || len(stub.uploadCalls) != 0 {
		t.Fatalf("UploadManager(SKIP) = (%+v, %v), uploads = %v", res, err, stub.uploadCalls)
	}

	errInspect := errors.New("inspect failed")
	stub.inspectFn = func(context.Context, string, string) (CloudResource, error) { return CloudResource{}, errInspect }
	if _, err := overwriteNote(context.Background(), newTestFileManager(t, "onedrive", stub), 2); !errors.Is(err, errInspect) || len(stub.uploadCalls) != 0 {
		t.Fatalf("error = %v, uploads = %v, want inspect error and no upload", err, stub.uploadCalls)
	}
}

// TestSharedUploadKeepsBackslashInFolderName covers servers where a backslash is
// an ordinary character: "a\b" must not become the folder "b" inside "a".
func TestSharedUploadKeepsBackslashInFolderName(t *testing.T) {
	for _, providerType := range []string{"nextcloud", "opencloud", "magentacloud", "hidrive"} {
		for _, strategy := range []string{"SKIP", "OVERWRITE", "RENAME"} {
			stub := newAdapterTestProvider()
			stub.files["/a/b/x.txt"] = []byte("unrelated")
			res, err := newTestFileManager(t, providerType, stub).UploadManager(context.Background(), ManagerLocator{Path: `/a\b`}, "x.txt", strings.NewReader("new"), 3, ManagerUploadOptions{ConflictStrategy: strategy})
			if err != nil || res.Status != "uploaded" {
				t.Fatalf("%s %s: UploadManager() = (%+v, %v)", providerType, strategy, res, err)
			}
			if string(stub.files[`/a\b/x.txt`]) != "new" || string(stub.files["/a/b/x.txt"]) != "unrelated" {
				t.Fatalf("%s %s: files = %q", providerType, strategy, stub.files)
			}
		}
	}
}

// TestDAVOverwriteRequests checks the real requests of the WebDAV-based providers.
func TestDAVOverwriteRequests(t *testing.T) {
	constructors := map[string]func(base string, client *http.Client) ManagerProvider{
		"nextcloud": func(base string, client *http.Client) ManagerProvider {
			p, err := NewNextcloudProvider("https://nextcloud.example.test", "u", "p")
			if err != nil {
				t.Fatal(err)
			}
			p.BaseURL, p.HTTPClient = base+"/remote.php/dav", client
			return p
		},
		"opencloud": func(base string, client *http.Client) ManagerProvider {
			return &OpenCloudProvider{davProvider: &davProvider{providerName: "opencloud", BaseURL: base + "/dav/spaces/s", HTTPClient: client, pb: openCloudPaths{}, supportedResourceTypes: map[string]bool{"files": true}}}
		},
		"magentacloud": func(base string, client *http.Client) ManagerProvider {
			return &MagentacloudProvider{davProvider: &davProvider{providerName: "magentacloud", BaseURL: base + "/remote.php/webdav", HTTPClient: client, pb: magentaPaths{}, supportedResourceTypes: map[string]bool{"files": true}}}
		},
	}
	for providerType, construct := range constructors {
		for _, scenario := range []string{"success", "failed upload", "cancelled upload", "failed move", "gateway timeout"} {
			t.Run(providerType+"/"+scenario, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var mu sync.Mutex
				var staged string
				var moves, deletes []string
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					_, _ = io.Copy(io.Discard, r.Body)
					switch r.Method {
					case "PROPFIND":
						if path.Base(r.URL.Path) != "note.txt" && r.URL.Path != staged {
							w.WriteHeader(http.StatusNotFound)
							return
						}
						writeDAVFileProps(w, r.URL.Path)
					case http.MethodPut:
						staged = r.URL.Path
						switch scenario {
						case "failed upload":
							w.WriteHeader(http.StatusForbidden)
							return
						case "cancelled upload":
							cancel()
							<-r.Context().Done()
							return
						}
						w.WriteHeader(http.StatusCreated)
					case "MOVE":
						destination, _ := url.Parse(r.Header.Get("Destination"))
						moves = append(moves, path.Base(r.URL.Path)+" -> "+path.Base(destination.Path)+" "+r.Header.Get("Overwrite"))
						switch scenario {
						case "failed move":
							w.WriteHeader(http.StatusForbidden)
							return
						case "gateway timeout":
							w.WriteHeader(http.StatusGatewayTimeout)
							return
						}
						w.WriteHeader(http.StatusNoContent)
					case http.MethodDelete:
						deletes = append(deletes, r.URL.Path)
						w.WriteHeader(http.StatusNoContent)
					default:
						w.WriteHeader(http.StatusCreated)
					}
				}))
				defer server.Close()

				_, err := overwriteNote(ctx, newTestFileManager(t, providerType, construct(server.URL, server.Client())), 2)
				mu.Lock()
				defer mu.Unlock()
				if (err == nil) != (scenario == "success") {
					t.Fatalf("error = %v", err)
				}
				if !strings.Contains(staged, "/note.txt.tmp.") {
					t.Fatalf("staged upload = %q, want a .tmp sibling", staged)
				}
				if scenario == "success" || scenario == "failed move" || scenario == "gateway timeout" {
					if want := path.Base(staged) + " -> note.txt T"; len(moves) != 1 || moves[0] != want {
						t.Fatalf("moves = %v, want only %q", moves, want)
					}
				} else if len(moves) != 0 {
					t.Fatalf("moves = %v, want none", moves)
				}
				if scenario == "success" || scenario == "gateway timeout" {
					if len(deletes) != 0 {
						t.Fatalf("deletes = %v, want none", deletes)
					}
				} else if len(deletes) != 1 || deletes[0] != staged {
					t.Fatalf("deletes = %v, want only %q", deletes, staged)
				}
			})
		}
	}
}
