package transfer

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"backend/internal/storage"
	"backend/internal/throttle"
)

type fakeProvider struct {
	atomicRename bool
}

func (f *fakeProvider) DeleteFile(context.Context, string, string) error { return nil }
func (f *fakeProvider) SupportsAtomicRename() bool                       { return f.atomicRename }

type memoryTransferProvider struct {
	fakeProvider
	download   []byte
	files      map[string][]byte
	uploads    []string
	renames    []string
	storeShort bool
	verifyMode storage.VerificationMode
}

func (p *memoryTransferProvider) CreateParentDirectories(context.Context, string, string) error {
	return nil
}

func (p *memoryTransferProvider) VerificationMode() storage.VerificationMode {
	if p.verifyMode == "" {
		return storage.VerificationSizeOnly
	}
	return p.verifyMode
}

func (p *memoryTransferProvider) GetFileHash(context.Context, string, string) (string, error) {
	return "", storage.ErrChecksumNotAvailable
}

func (p *memoryTransferProvider) StreamDownload(_ context.Context, _, _ string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(p.download)), nil
}

func (p *memoryTransferProvider) StreamUpload(_ context.Context, _, filePath string, stream io.Reader, _ int64) error {
	data, err := io.ReadAll(stream)
	if err != nil {
		return err
	}
	if p.storeShort && len(data) > 0 {
		data = data[:len(data)-1]
	}
	p.uploads = append(p.uploads, filePath)
	p.files[filePath] = data
	return nil
}

func (p *memoryTransferProvider) StreamUploadChunked(ctx context.Context, kind, filePath string, stream io.Reader, size int64, _ chan<- int64) error {
	return p.StreamUpload(ctx, kind, filePath, stream, size)
}

func (p *memoryTransferProvider) FileExists(_ context.Context, _, filePath string) (bool, int64, error) {
	data, ok := p.files[filePath]
	return ok, int64(len(data)), nil
}

func (p *memoryTransferProvider) DeleteFile(_ context.Context, _, filePath string) error {
	delete(p.files, filePath)
	return nil
}

func (p *memoryTransferProvider) RenameFile(_ context.Context, _, oldPath, newPath string) error {
	data, ok := p.files[oldPath]
	if !ok {
		return fmt.Errorf("rename source %q missing", oldPath)
	}
	p.renames = append(p.renames, oldPath+"->"+newPath)
	delete(p.files, oldPath)
	p.files[newPath] = data
	return nil
}

func TestRunStreamsHashesAndVerifiesPromotedPath(t *testing.T) {
	data := []byte("transfer core mock vector")
	source := &memoryTransferProvider{download: data}
	target := &memoryTransferProvider{files: make(map[string][]byte)}
	finalized := false
	result, err := Run(Request{
		Context:          context.Background(),
		Source:           source,
		Target:           target,
		SourceProvider:   "nextcloud",
		TargetProvider:   "google",
		ResourceType:     "files",
		SourcePath:       "/source",
		TargetPath:       "/target.tmp",
		VerificationPath: "/target",
		FileSize:         int64(len(data)),
		Finalize: func(context.Context) error {
			finalized = true
			target.files["/target"] = target.files["/target.tmp"]
			delete(target.files, "/target.tmp")
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !finalized || !bytes.Equal(target.files["/target"], data) {
		t.Fatal("transfer did not upload and finalize the expected bytes")
	}
	wantSource := sha1.Sum(data)
	if got := hex.EncodeToString(result.SourceHasher.Sum(nil)); got != hex.EncodeToString(wantSource[:]) {
		t.Fatalf("source hash = %s", got)
	}
	wantTarget := md5.Sum(data)
	if got := hex.EncodeToString(result.TargetHasher.Sum(nil)); got != hex.EncodeToString(wantTarget[:]) {
		t.Fatalf("target hash = %s", got)
	}
}

func TestRunRejectsTruncatedDownload(t *testing.T) {
	source := &memoryTransferProvider{download: []byte("short")}
	target := &memoryTransferProvider{files: make(map[string][]byte)}
	_, err := Run(Request{
		Context:      context.Background(),
		Source:       source,
		Target:       target,
		ResourceType: "files",
		SourcePath:   "/source",
		TargetPath:   "/target",
		FileSize:     6,
	})
	if err == nil {
		t.Fatal("Run() accepted a truncated source stream")
	}
}

func TestTransferHashersUseMD5ForKoofr(t *testing.T) {
	algorithm, expected, sourceHasher := sourceHasherFor("koofr", "MD5:ABCDEF")
	if algorithm != "MD5" || expected != "abcdef" {
		t.Fatalf("sourceHasherFor(koofr) = (%q, %q), want MD5 and normalized hash", algorithm, expected)
	}
	if got := fmt.Sprintf("%T", sourceHasher); !strings.Contains(got, "md5") {
		t.Fatalf("source hasher type = %s, want MD5", got)
	}

	targetAlgorithm, targetHasher := targetHasherFor("koofr")
	if targetAlgorithm != "MD5" || !strings.Contains(fmt.Sprintf("%T", targetHasher), "md5") {
		t.Fatalf("targetHasherFor(koofr) = (%q, %T), want MD5", targetAlgorithm, targetHasher)
	}
}

func TestTransferHashersHandleKoofrMixedAlgorithms(t *testing.T) {
	sourceAlgorithm, _, sourceHasher := sourceHasherFor("koofr", "MD5:abcdef")
	targetAlgorithm, targetHasher := targetHasherFor("nextcloud")
	if sourceAlgorithm != "MD5" || targetAlgorithm != "SHA1" {
		t.Fatalf("koofr -> nextcloud algorithms = %s -> %s", sourceAlgorithm, targetAlgorithm)
	}
	if !strings.Contains(fmt.Sprintf("%T", sourceHasher), "md5") || !strings.Contains(fmt.Sprintf("%T", targetHasher), "sha1") {
		t.Fatalf("koofr -> nextcloud hashers = %T -> %T", sourceHasher, targetHasher)
	}

	sourceAlgorithm, _, sourceHasher = sourceHasherFor("nextcloud", "")
	targetAlgorithm, targetHasher = targetHasherFor("koofr")
	if sourceAlgorithm != "SHA1" || targetAlgorithm != "MD5" {
		t.Fatalf("nextcloud -> koofr algorithms = %s -> %s", sourceAlgorithm, targetAlgorithm)
	}
	if !strings.Contains(fmt.Sprintf("%T", sourceHasher), "sha1") || !strings.Contains(fmt.Sprintf("%T", targetHasher), "md5") {
		t.Fatalf("nextcloud -> koofr hashers = %T -> %T", sourceHasher, targetHasher)
	}
}

// TestTransferSourceHasherRules pins the source-side hash selection, including
// the WebDAV listing-hash exclusion and HiDrive's chash, which cannot be
// recomputed by streaming and therefore never becomes an expected hash.
func TestTransferSourceHasherRules(t *testing.T) {
	cases := []struct {
		name         string
		provider     string
		listedHash   string
		wantAlgo     string
		wantExpected string
		wantHasher   string
	}{
		{"no listed hash streams SHA1", "nextcloud", "", "SHA1", "", "sha1"},
		{"listed SHA256 is honoured", "nextcloud", "SHA256:AB", "SHA256", "ab", "sha256"},
		{"listed MD5 is honoured", "nextcloud", "MD5:AB", "MD5", "ab", "md5"},
		{"listed Dropbox hash is honoured", "nextcloud", "DROPBOX:ab", "DROPBOX", "ab", "DropboxHasher"},
		{"listed HiDrive chash is not recomputable", "nextcloud", "HIDRIVE:ab", "SHA1", "", "sha1"},
		{"hidrive source never streams chash", "hidrive", "HIDRIVE:ab", "SHA1", "", "sha1"},
		{"webdav listed hash is excluded", "webdav", "SHA1:AB", "SHA1", "", "sha1"},
		{"s3 source follows its listing", "s3", "SHA256:AB", "SHA256", "ab", "sha256"},
		{"s3 source without listing streams SHA1", "s3", "", "SHA1", "", "sha1"},
		{"dropbox is always Dropbox", "dropbox", "", "DROPBOX", "", "DropboxHasher"},
		{"dropbox keeps a listed value", "dropbox", "SHA1:ab", "DROPBOX", "ab", "DropboxHasher"},
		{"google is always MD5", "google", "", "MD5", "", "md5"},
		{"koofr is always MD5", "koofr", "MD5:ABCDEF", "MD5", "abcdef", "md5"},
		{"onedrive is always QuickXor", "onedrive", "QUICKXOR:Ab", "QUICKXOR", "", "QuickXorHasher"},
		{"unknown provider streams SHA1", "not-a-provider", "", "SHA1", "", "sha1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			algo, expected, hasher := sourceHasherFor(tc.provider, tc.listedHash)
			if algo != tc.wantAlgo || expected != tc.wantExpected {
				t.Fatalf("sourceHasherFor(%q, %q) = (%q, %q), want (%q, %q)", tc.provider, tc.listedHash, algo, expected, tc.wantAlgo, tc.wantExpected)
			}
			if got := fmt.Sprintf("%T", hasher); !strings.Contains(got, tc.wantHasher) {
				t.Fatalf("hasher type = %s, want %q", got, tc.wantHasher)
			}
		})
	}
}

// TestTransferTargetHasherRules pins the target-side algorithms recorded for
// existing transfers, independent of the catalogue declarations.
func TestTransferTargetHasherRules(t *testing.T) {
	cases := map[string]struct{ algo, hasher string }{
		"dropbox":   {"DROPBOX", "DropboxHasher"},
		"s3":        {"SHA256", "sha256"},
		"google":    {"MD5", "md5"},
		"koofr":     {"MD5", "md5"},
		"hidrive":   {"HIDRIVE", "HiDriveHasher"},
		"onedrive":  {"QUICKXOR", "QuickXorHasher"},
		"nextcloud": {"SHA1", "sha1"},
		"webdav":    {"SHA1", "sha1"},
		"box":       {"SHA1", "sha1"},
		"":          {"SHA1", "sha1"},
	}
	for provider, want := range cases {
		algo, hasher := targetHasherFor(provider)
		if algo != want.algo || !strings.Contains(fmt.Sprintf("%T", hasher), want.hasher) {
			t.Errorf("targetHasherFor(%q) = (%q, %T), want (%q, %s)", provider, algo, hasher, want.algo, want.hasher)
		}
	}
}

var _ Source = (*memoryTransferProvider)(nil)
var _ Target = (*memoryTransferProvider)(nil)
var _ Source = (storage.StorageProvider)(nil)
var _ Target = (storage.StorageProvider)(nil)

type streamOnlyTransferSource struct {
	data []byte
}

func (s *streamOnlyTransferSource) StreamDownload(_ context.Context, _, _ string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.data)), nil
}

type uploadOnlyTransferTarget struct {
	files map[string][]byte
}

func (t *uploadOnlyTransferTarget) StreamUpload(_ context.Context, _, filePath string, stream io.Reader, _ int64) error {
	data, err := io.ReadAll(stream)
	if err == nil {
		t.files[filePath] = data
	}
	return err
}

func (t *uploadOnlyTransferTarget) StreamUploadChunked(ctx context.Context, kind, filePath string, stream io.Reader, size int64, _ chan<- int64) error {
	return t.StreamUpload(ctx, kind, filePath, stream, size)
}

func (t *uploadOnlyTransferTarget) FileExists(_ context.Context, _, filePath string) (bool, int64, error) {
	data, ok := t.files[filePath]
	return ok, int64(len(data)), nil
}

func TestRunAcceptsMinimalSourceAndTarget(t *testing.T) {
	data := []byte("narrow transfer core contract")
	source := &streamOnlyTransferSource{data: data}
	target := &uploadOnlyTransferTarget{files: make(map[string][]byte)}

	_, err := Run(Request{
		Context:      context.Background(),
		Source:       source,
		Target:       target,
		ResourceType: "files",
		SourcePath:   "/source",
		TargetPath:   "/target",
		FileSize:     int64(len(data)),
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !bytes.Equal(target.files["/target"], data) {
		t.Fatalf("uploaded bytes = %q, want %q", target.files["/target"], data)
	}
}

type typedUploadTarget struct {
	gotOpts        storage.UploadOptions
	gotResourceID  string
	pathFileExists bool
	receiptID      string
	uploadedSize   int64
}

func (t *typedUploadTarget) StreamUpload(context.Context, string, string, io.Reader, int64) error {
	return fmt.Errorf("unexpected untyped StreamUpload call")
}

func (t *typedUploadTarget) StreamUploadChunked(context.Context, string, string, io.Reader, int64, chan<- int64) error {
	return fmt.Errorf("unexpected untyped StreamUploadChunked call")
}

func (t *typedUploadTarget) FileExists(context.Context, string, string) (bool, int64, error) {
	t.pathFileExists = true
	return false, 0, nil
}

func (t *typedUploadTarget) StreamUploadWithOptions(_ context.Context, _, _ string, stream io.Reader, _ int64, opts storage.UploadOptions) (storage.UploadResult, error) {
	t.gotOpts = opts
	n, err := io.Copy(io.Discard, stream)
	t.uploadedSize = n
	return storage.UploadResult{Receipt: storage.UploadReceipt{TargetResourceID: t.receiptID}}, err
}

func (t *typedUploadTarget) StreamUploadChunkedWithOptions(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64, _ chan<- int64, opts storage.UploadOptions) (storage.UploadResult, error) {
	return t.StreamUploadWithOptions(ctx, resourceType, filePath, stream, size, opts)
}

func (t *typedUploadTarget) FileExistsByResourceID(_ context.Context, _, resourceID string) (bool, int64, error) {
	t.gotResourceID = resourceID
	return true, t.uploadedSize, nil
}

func (t *typedUploadTarget) GetFileHashByResourceID(context.Context, string, string) (string, error) {
	return "", storage.ErrChecksumNotAvailable
}

func TestRunForwardsTypedUploadOptionsAndVerifiesByReceiptID(t *testing.T) {
	data := []byte("typed transfer payload")
	modified := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
	source := &streamOnlyTransferSource{data: data}
	target := &typedUploadTarget{receiptID: "immich-asset-42"}

	result, err := Run(Request{
		Context:        context.Background(),
		Source:         source,
		Target:         target,
		SourceProvider: "nextcloud",
		TargetProvider: "immich",
		ResourceType:   "files",
		SourcePath:     "/photo.jpg",
		TargetPath:     "/photo.jpg",
		FileSize:       int64(len(data)),
		SourceHash:     "SHA1:deadbeef",
		UploadOptions: storage.UploadOptions{
			Metadata: storage.FileMetadata{
				ModifiedTime: modified,
				CustomProps:  map[string]string{"immich_filename": "photo.jpg"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if !target.gotOpts.Metadata.ModifiedTime.Equal(modified) || target.gotOpts.Metadata.CustomProps["immich_filename"] != "photo.jpg" {
		t.Fatalf("forwarded metadata = %#v", target.gotOpts.Metadata)
	}
	if target.gotOpts.Checksum != "SHA1:deadbeef" {
		t.Fatalf("forwarded checksum = %q, want SHA1:deadbeef", target.gotOpts.Checksum)
	}
	if target.pathFileExists {
		t.Fatal("expected verification by TargetResourceVerifier rather than path FileExists")
	}
	if target.gotResourceID != "immich-asset-42" {
		t.Fatalf("verified resource ID = %q, want immich-asset-42", target.gotResourceID)
	}
	if result.UploadReceipt.TargetResourceID != "immich-asset-42" {
		t.Fatalf("result.UploadReceipt.TargetResourceID = %q, want immich-asset-42", result.UploadReceipt.TargetResourceID)
	}
}

func TestTransferResultWorkerHashPrefersTargetStream(t *testing.T) {
	data := []byte("worker hash")
	for _, c := range []struct {
		name, src, tgt string
		want           string
	}{
		{"same algorithm uses the source stream", "nextcloud", "nextcloud", fmt.Sprintf("SHA1:%x", sha1.Sum(data))},
		{"different algorithm uses the target stream", "nextcloud", "google", fmt.Sprintf("MD5:%x", md5.Sum(data))},
	} {
		t.Run(c.name, func(t *testing.T) {
			result, err := Run(Request{
				Context:        context.Background(),
				Source:         &streamOnlyTransferSource{data: data},
				Target:         &uploadOnlyTransferTarget{files: map[string][]byte{}},
				SourceProvider: c.src,
				TargetProvider: c.tgt,
				ResourceType:   "files",
				SourcePath:     "/source",
				TargetPath:     "/target",
				FileSize:       int64(len(data)),
			})
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if got := result.WorkerHash(); got != c.want {
				t.Fatalf("WorkerHash() = %q, want %q", got, c.want)
			}
		})
	}
}
func TestRunAbortsStagingOnlyBeforeFinalize(t *testing.T) {
	data := []byte("abort hook")
	cases := []struct {
		name      string
		size      int64
		finalize  func(context.Context) error
		wantAbort bool
	}{
		{"truncated source aborts", int64(len(data)) + 1, nil, true},
		{"finalize failure does not abort", int64(len(data)), func(context.Context) error { return errors.New("promote failed") }, false},
		{"success does not abort", int64(len(data)), func(context.Context) error { return nil }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			target := &memoryTransferProvider{files: map[string][]byte{}}
			aborted := false
			_, _ = Run(Request{
				Context:      context.Background(),
				Source:       &streamOnlyTransferSource{data: data},
				Target:       target,
				ResourceType: "files",
				SourcePath:   "/source",
				TargetPath:   "/target",
				FileSize:     c.size,
				Finalize:     c.finalize,
				AbortUpload:  func(context.Context) { aborted = true },
			})
			if aborted != c.wantAbort {
				t.Fatalf("abort called = %v, want %v", aborted, c.wantAbort)
			}
		})
	}
}

func TestRunAcceptsRecordsEditedAfterIndexing(t *testing.T) {
	for _, resourceType := range []string{"calendars", "contacts"} {
		for _, indexedSize := range []int64{0, 5, 500} {
			data := []byte("record edited after indexing")
			target := &memoryTransferProvider{files: make(map[string][]byte)}
			_, err := Run(Request{
				Context:      context.Background(),
				Source:       &memoryTransferProvider{download: data},
				Target:       target,
				ResourceType: resourceType,
				SourcePath:   "/source",
				TargetPath:   "/target",
				FileSize:     indexedSize,
			})
			if err != nil || !bytes.Equal(target.files["/target"], data) {
				t.Errorf("%s indexed with %d bytes: err = %v, stored %q", resourceType, indexedSize, err, target.files["/target"])
			}
		}
	}
}

func TestRunToleratesOfficeRewritesOnlyOnSharePoint(t *testing.T) {
	for _, tc := range []struct {
		provider, path string
		data           string
		wantErr        bool
	}{
		{"sharepoint", "/Budget.XLSX", "office", false},
		{"sharepoint", "/Budget.xlsx", "x", true}, // storeShort leaves an empty file
		{"sharepoint", "/notes.txt", "plain", true},
		{"onedrive", "/Budget.xlsx", "office", true},
	} {
		_, err := Run(Request{
			Context:        context.Background(),
			Source:         &memoryTransferProvider{download: []byte(tc.data)},
			Target:         &memoryTransferProvider{files: make(map[string][]byte), storeShort: true},
			TargetProvider: tc.provider,
			ResourceType:   "files",
			SourcePath:     tc.path,
			TargetPath:     tc.path,
			FileSize:       int64(len(tc.data)),
		})
		if (err != nil) != tc.wantErr {
			t.Errorf("%s %s (%q): err = %v, want error %v", tc.provider, tc.path, tc.data, err, tc.wantErr)
		}
	}
}

type recordTarget struct{ memoryTransferProvider }

func (p *recordTarget) UploadRecord(_ context.Context, _, _ string, stream io.Reader) ([]string, error) {
	_, err := io.Copy(io.Discard, stream)
	return []string{"dropped by target"}, err
}

func TestRunReportsRecordPartsDroppedByTarget(t *testing.T) {
	result, err := Run(Request{
		Context:      context.Background(),
		Source:       &memoryTransferProvider{download: []byte("event")},
		Target:       &recordTarget{},
		ResourceType: "calendars",
		SourcePath:   "/source",
		TargetPath:   "/target",
	})
	if err != nil || len(result.ConversionWarnings) != 1 || result.ConversionWarnings[0] != "dropped by target" {
		t.Fatalf("warnings = %q, err = %v", result.ConversionWarnings, err)
	}
}

func TestTransferTimeout(t *testing.T) {
	const mb = int64(1024 * 1024)
	cases := []struct {
		name     string
		fileSize int64
		want     time.Duration
	}{
		{"zero", 0, timeoutBase},
		{"negative", -1, timeoutBase},
		{"tiny", 1024, timeoutBase},
		{"just below 50MiB", 50*mb - 1, timeoutBase},
		{"exactly 50MiB", 50 * mb, timeoutBase + 1*time.Minute},
		{"150MiB", 150 * mb, timeoutBase + 3*time.Minute},
		{"huge uncapped", 11 * 1024 * mb, timeoutBase + 1024*time.Minute},
		{"capped at max", int64(1) << 62, timeoutMax},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := timeout(c.fileSize)
			if c.fileSize > 0 && c.fileSize < (1<<62) {
				// For in-range sizes verify the computed value directly.
				want := timeoutBase + time.Duration(c.fileSize/storage.DefaultChunkedUploadThreshold)*timeoutPerChunk
				if want > timeoutMax {
					want = timeoutMax
				}
				if got != want {
					t.Fatalf("timeout(%d) = %v, want %v", c.fileSize, got, want)
				}
				return
			}
			if got != c.want {
				t.Fatalf("timeout(%d) = %v, want %v", c.fileSize, got, c.want)
			}
		})
	}
}

func TestTransferTimeoutDeterministic(t *testing.T) {
	// Download and upload phases must share one deadline for a given size.
	for _, sz := range []int64{0, 50 * 1024 * 1024, 500 * 1024 * 1024, (int64(1) << 40)} {
		if a, b := timeout(sz), timeout(sz); a != b {
			t.Fatalf("timeout not deterministic for size %d: %v != %v", sz, a, b)
		}
	}
}

func TestFormatHashUsesQuickXorBase64(t *testing.T) {
	h := storage.NewQuickXorHasher()
	_, _ = h.Write([]byte("quickxor"))
	if got, want := formatHash("QUICKXOR", h), base64.StdEncoding.EncodeToString(h.Sum(nil)); got != want {
		t.Fatalf("formatHash() = %q, want %q", got, want)
	}
}

// legacyUploadTarget implements only the untyped upload methods, so it is
// neither a storage.TransferUploader nor a storage.MetadataApplier.
type legacyUploadTarget struct {
	calls []string
}

func (t *legacyUploadTarget) StreamUpload(context.Context, string, string, io.Reader, int64) error {
	t.calls = append(t.calls, "plain")
	return nil
}

func (t *legacyUploadTarget) StreamUploadChunked(context.Context, string, string, io.Reader, int64, chan<- int64) error {
	t.calls = append(t.calls, "chunked")
	return nil
}

// typedChunkRecorder is a storage.TransferUploader that records which typed
// variant ran.
type typedChunkRecorder struct {
	legacyUploadTarget
	opts storage.UploadOptions
}

func (t *typedChunkRecorder) StreamUploadWithOptions(_ context.Context, _, _ string, _ io.Reader, _ int64, opts storage.UploadOptions) (storage.UploadResult, error) {
	t.calls = append(t.calls, "typed-plain")
	t.opts = opts
	return storage.UploadResult{Receipt: storage.UploadReceipt{TargetResourceID: "id"}}, nil
}

func (t *typedChunkRecorder) StreamUploadChunkedWithOptions(_ context.Context, _, _ string, _ io.Reader, _ int64, _ chan<- int64, opts storage.UploadOptions) (storage.UploadResult, error) {
	t.calls = append(t.calls, "typed-chunked")
	t.opts = opts
	return storage.UploadResult{Receipt: storage.UploadReceipt{TargetResourceID: "id"}}, nil
}

func TestUploadFallsBackToUntypedUploadsBySize(t *testing.T) {
	cases := []struct {
		name string
		size int64
		want string
	}{
		{"at the threshold uses the plain upload", storage.DefaultChunkedUploadThreshold, "plain"},
		{"above the threshold uses the chunked upload", storage.DefaultChunkedUploadThreshold + 1, "chunked"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			target := &legacyUploadTarget{}
			result, err := upload(context.Background(), target, "files", "/a.bin", strings.NewReader(""), c.size, nil, storage.UploadOptions{Overwrite: true}, false)
			if err != nil {
				t.Fatalf("upload() error = %v", err)
			}
			if len(target.calls) != 1 || target.calls[0] != c.want {
				t.Fatalf("calls = %v, want [%s]", target.calls, c.want)
			}
			if result.Receipt.TargetResourceID != "" {
				t.Fatalf("untyped upload returned receipt %q, want none", result.Receipt.TargetResourceID)
			}
		})
	}
}

func TestUploadPrefersTypedUploadsBySize(t *testing.T) {
	cases := []struct {
		name string
		size int64
		want string
	}{
		{"at the threshold", storage.DefaultChunkedUploadThreshold, "typed-plain"},
		{"above the threshold", storage.DefaultChunkedUploadThreshold + 1, "typed-chunked"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			target := &typedChunkRecorder{}
			result, err := upload(context.Background(), target, "files", "/a.bin", strings.NewReader(""), c.size, nil, storage.UploadOptions{Overwrite: true}, false)
			if err != nil {
				t.Fatalf("upload() error = %v", err)
			}
			if len(target.calls) != 1 || target.calls[0] != c.want {
				t.Fatalf("calls = %v, want [%s] and no untyped upload", target.calls, c.want)
			}
			if !target.opts.Overwrite || result.Receipt.TargetResourceID != "id" {
				t.Fatalf("typed upload got opts %+v, receipt %q", target.opts, result.Receipt.TargetResourceID)
			}
		})
	}
}

type resumingTarget struct{ legacyUploadTarget }

func (*resumingTarget) ResumesChunkedUploads() bool { return true }

func TestUploadNeverResumesPartialDataWhenAsked(t *testing.T) {
	for neverResume, want := range map[bool]string{true: "plain", false: "chunked"} {
		target := &resumingTarget{}
		if _, err := upload(context.Background(), target, "files", "/a", strings.NewReader("x"), storage.DefaultChunkedUploadThreshold+1, nil, storage.UploadOptions{}, neverResume); err != nil {
			t.Fatal(err)
		}
		if len(target.calls) != 1 || target.calls[0] != want {
			t.Errorf("neverResume=%v: calls = %v, want [%s]", neverResume, target.calls, want)
		}
	}
	if !storage.ResumesChunkedUploads(&storage.SeafileProvider{}) {
		t.Error("Seafile must report that it resumes chunked uploads")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestUploadToDropboxAboveTheSingleRequestLimitUsesASession(t *testing.T) {
	var calls []string
	provider := &storage.DropboxProvider{HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls = append(calls, req.URL.Path)
		if req.Body != nil {
			_, _ = io.Copy(io.Discard, req.Body)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"session_id":"s1"}`)), Request: req}, nil
	})}}

	// The declared size picks the endpoint, so the content can stay small.
	if _, err := upload(context.Background(), provider, "files", "/a.bin", strings.NewReader("content"), 151<<20, nil, storage.UploadOptions{}, true); err != nil {
		t.Fatalf("upload() error = %v", err)
	}
	joined := strings.Join(calls, " ")
	if !strings.Contains(joined, "/2/files/upload_session/start") || !strings.Contains(joined, "/2/files/upload_session/finish") {
		t.Errorf("requests = %v, want an upload session", calls)
	}
	for _, call := range calls {
		if call == "/2/files/upload" {
			t.Errorf("requests = %v, want no single-request upload", calls)
		}
	}
}

func TestTransferDeadlineAllowsForSlowSources(t *testing.T) {
	const size = 1 << 30
	plain := timeout(size)
	if got := transferDeadline(Request{FileSize: size, Throttler: throttle.NewMigrationThrottler(0)}); got != plain {
		t.Errorf("without a limit = %v, want %v", got, plain)
	}
	// 1 GiB takes 8192 seconds at 1 Mbps.
	if got, want := transferDeadline(Request{FileSize: size, Throttler: throttle.NewMigrationThrottler(1)}), plain+8192*time.Second; got != want {
		t.Errorf("at 1 Mbps = %v, want %v", got, want)
	}
	if got, want := transferDeadline(Request{FileSize: 1, SourceBytes: size}), plain; got != want {
		t.Errorf("small file from a large source = %v, want %v", got, want)
	}
	// Reading and uploading alternate, so both need their time.
	if got, want := transferDeadline(Request{FileSize: size, SourceBytes: size, Throttler: throttle.NewMigrationThrottler(1)}), timeout(2*size)+2*8192*time.Second; got != want {
		t.Errorf("source and upload at 1 Mbps = %v, want %v", got, want)
	}
}
