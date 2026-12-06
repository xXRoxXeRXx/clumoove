package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// ManagerCapabilities are intentionally independent from StorageProvider. A
// transfer primitive existing on a provider is not evidence that its interactive
// file-manager equivalent is safe or semantically supported.
type ManagerCapabilities struct {
	Browse                   bool `json:"browse"`
	NativePagination         bool `json:"native_pagination"`
	Download                 bool `json:"download"`
	Archive                  bool `json:"archive"`
	Upload                   bool `json:"upload"`
	Mkdir                    bool `json:"mkdir"`
	Rename                   bool `json:"rename"`
	Move                     bool `json:"move"`
	Copy                     bool `json:"copy"`
	DeleteFile               bool `json:"delete_file"`
	DeleteEmptyDirectory     bool `json:"delete_empty_directory"`
	DeleteRecursiveDirectory bool `json:"delete_recursive_directory"`
	ConflictSkip             bool `json:"conflict_skip"`
	ConflictOverwrite        bool `json:"conflict_overwrite"`
	ConflictOverwriteAtomic  bool `json:"conflict_overwrite_atomic"`
	ConflictRename           bool `json:"conflict_rename"`
	NativeCopy               bool `json:"native_copy"`
	RangeDownload            bool `json:"range_download"`
	Thumbnails               bool `json:"thumbnails"`
}

type ManagerLocator struct {
	Path     string `json:"path,omitempty"`
	NativeID string `json:"native_id,omitempty"`
	Library  string `json:"library,omitempty"`
}

type ManagerItem struct {
	Locator  ManagerLocator
	Name     string
	IsDir    bool
	Size     int64
	Modified time.Time
	MIMEType string
}

type ManagerListOptions struct {
	Cursor string
	Limit  int
}

type ManagerPage struct {
	Items          []ManagerItem
	NextCursor     string
	PaginationMode string
}

// ManagerDownload carries both a verified item description and its content
// stream. The manager handler must not reconstruct an item from a display path
// after the user has selected it.
type ManagerDownload struct {
	Item   ManagerItem
	Stream io.ReadCloser
}

type ManagerBreadcrumb struct {
	Name    string
	Locator ManagerLocator
}

// The optional contracts below deliberately remain separate from the
// migration-oriented StorageProvider interface. Providers opt in only after the
// corresponding manager operation has dedicated behavior and tests.
type ManagerLister interface {
	ListManager(ctx context.Context, locator ManagerLocator, options ManagerListOptions) (ManagerPage, error)
}

type ManagerDownloader interface {
	DownloadManager(ctx context.Context, locator ManagerLocator) (ManagerDownload, error)
}

// ManagerConnector performs the smallest connection check needed by the file
// manager. OAuth providers that expose files independently from calendars or
// contacts must not reject a files-only manager request for missing unrelated
// scopes.
type ManagerConnector interface {
	ConnectManager(ctx context.Context) (bool, error)
}

// ManagerPathResolver resolves a server-provided path to stable manager
// locators. It is intentionally separate from listing: path-based resolution
// is unsafe for providers that permit ambiguous sibling names unless the
// provider can reject that ambiguity itself.
type ManagerPathResolver interface {
	ResolveManagerPath(ctx context.Context, value string) (locator ManagerLocator, breadcrumbs []ManagerBreadcrumb, fallback bool, err error)
}

type ManagerUploadOptions struct {
	ConflictStrategy string
}

type ManagerUploadResult struct {
	// Status is one of uploaded, skipped, or renamed.
	Status    string
	FinalName string
}

// ManagerMutationOptions controls an explicit user-selected name collision
// resolution. An empty strategy means collisions are reported to the caller.
type ManagerMutationOptions struct {
	ConflictStrategy ManagerConflictStrategy
}

type ManagerConflictStrategy string

const (
	ManagerConflictSkip      ManagerConflictStrategy = "SKIP"
	ManagerConflictOverwrite ManagerConflictStrategy = "OVERWRITE"
	ManagerConflictRename    ManagerConflictStrategy = "RENAME"
)

// ManagerMutationResult describes the observable result without disclosing a
// provider path or native ID.
type ManagerMutationResult struct {
	// Status is one of renamed, moved, copied, skipped, or renamed_on_conflict.
	Status    string
	FinalName string
	Native    bool
}

// ManagerRenamer, ManagerMover, and ManagerCopier are manager-only contracts.
// They intentionally do not imply that a migration StorageProvider primitive is
// safe to expose to an interactive client.
type ManagerRenamer interface {
	RenameManagerItem(ctx context.Context, locator, parent ManagerLocator, name string, options ManagerMutationOptions) (ManagerMutationResult, error)
}

type ManagerMover interface {
	MoveManagerItem(ctx context.Context, locator, destination ManagerLocator, name string, options ManagerMutationOptions) (ManagerMutationResult, error)
}

type ManagerCopier interface {
	CopyManagerItem(ctx context.Context, locator, destination ManagerLocator, name string, options ManagerMutationOptions) (ManagerMutationResult, error)
}

// ManagerUploader is deliberately separate from StorageProvider's migration
// upload methods. A provider implements it only after its interactive upload
// semantics, conflict handling, and locator safety have been tested.
type ManagerUploader interface {
	UploadManager(ctx context.Context, parent ManagerLocator, name string, stream io.Reader, size int64, options ManagerUploadOptions) (ManagerUploadResult, error)
}

var (
	ErrManagerConflict           = errors.New("file manager conflict")
	ErrManagerUnsupported        = errors.New("file manager operation not supported")
	ErrManagerDirectoryNotEmpty  = errors.New("file manager directory is not empty")
	ErrUploadSizeMismatch        = errors.New("upload size mismatch")
	ErrUnsupportedMedia          = errors.New("unsupported media type")
	ErrManagerDirectoryTooLarge  = errors.New("directory too large")
	ErrManagerInvalidDestination = errors.New("invalid file manager destination")
	ErrManagerDirectoryCycle     = errors.New("file manager directory cycle")
	ErrManagerNoop               = errors.New("file manager operation is a no-op")
	ErrManagerPartial            = errors.New("file manager operation partially completed")
	ErrManagerDirectoryChanged   = errors.New("file manager directory changed")
)

// FileManager exposes one storage-owned file-manager contract across providers.
type FileManager interface {
	Capabilities() ManagerCapabilities
	IsRootLocator(locator ManagerLocator) bool
	InspectManagerItem(ctx context.Context, locator ManagerLocator) (ManagerItem, error)
	ManagerConnector
	ManagerLister
	ManagerPathResolver
	ManagerDownloader
	ManagerUploader
	ManagerDirectoryCreator
	ManagerDeleter
	ManagerRenamer
	ManagerMover
	ManagerCopier
	ManagerThumbnailer
}

// ManagerLocatorKey returns a stable key identifying a ManagerLocator.
func ManagerLocatorKey(loc ManagerLocator) string {
	return managerLocatorKey(loc)
}

// SortManagerItems sorts ManagerItems consistently with directories first,
// then case-insensitive name, then locator key.
func SortManagerItems(items []ManagerItem) {
	sortManagerItems(items)
}

// managerLocatorKey returns a stable sort key for a ManagerLocator, consistent
// with the handler-side managedLocatorIdentity used by sortManagedEntries.
func managerLocatorKey(loc ManagerLocator) string {
	if loc.NativeID != "" {
		return "id:" + loc.NativeID
	}
	return "path:" + loc.Library + ":" + loc.Path
}

// sortManagerItems sorts a slice of ManagerItem consistently: directories
// first, then alphabetical by lower-cased trimmed name, then by locator key.
// Uses sort.Slice (O(n log n)) rather than a bubble sort.
func sortManagerItems(items []ManagerItem) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].IsDir != items[j].IsDir {
			return items[i].IsDir
		}
		left := strings.ToLower(strings.TrimSpace(items[i].Name))
		right := strings.ToLower(strings.TrimSpace(items[j].Name))
		if left != right {
			return left < right
		}
		return managerLocatorKey(items[i].Locator) < managerLocatorKey(items[j].Locator)
	})
}

// ExactSizeReader forwards a stream without buffering while enforcing its
// declared length. Early EOF fails Read immediately with an error matching both
// ErrUploadSizeMismatch and io.ErrUnexpectedEOF so streaming consumers cannot
// accept a truncated source as complete. Call Verify after the consumer returns
// to detect a short body or trailing bytes when the consumer stopped at the
// declared boundary without probing for EOF.
type ExactSizeReader struct {
	reader   io.Reader
	expected int64
	read     int64
	checked  bool
	trailing error
}

func NewExactSizeReader(reader io.Reader, size int64) *ExactSizeReader {
	return &ExactSizeReader{reader: reader, expected: size}
}

func (r *ExactSizeReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.expected < 0 {
		return 0, fmt.Errorf("%w: negative expected size %d", ErrUploadSizeMismatch, r.expected)
	}
	if r.read >= r.expected {
		if err := r.checkTrailing(); err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	remaining := r.expected - r.read
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := r.reader.Read(p)
	if n > 0 {
		r.read += int64(n)
	}
	if r.read < r.expected && errors.Is(err, io.EOF) {
		return n, fmt.Errorf("%w: %w", ErrUploadSizeMismatch, io.ErrUnexpectedEOF)
	}
	return n, err
}

// Verify confirms that exactly the declared number of bytes were consumed and
// that the underlying source ends there. It is idempotent after the first check.
func (r *ExactSizeReader) Verify() error {
	if r.expected < 0 || r.read != r.expected {
		return fmt.Errorf("%w: read %d bytes, expected %d", ErrUploadSizeMismatch, r.read, r.expected)
	}
	return r.checkTrailing()
}

func (r *ExactSizeReader) checkTrailing() error {
	if r.checked {
		return r.trailing
	}
	r.checked = true
	var extra [1]byte
	n, err := r.reader.Read(extra[:])
	if n > 0 {
		r.trailing = fmt.Errorf("%w: read more than expected %d bytes", ErrUploadSizeMismatch, r.expected)
		return r.trailing
	}
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		r.trailing = fmt.Errorf("failed to confirm stream length: %w", err)
		return r.trailing
	}
	r.trailing = fmt.Errorf("failed to confirm stream length: reader returned no data")
	return r.trailing
}

type ManagerDirectoryCreator interface {
	CreateManagerDirectory(ctx context.Context, parent ManagerLocator, name string) error
}

type ManagerDeleter interface {
	DeleteManagerItem(ctx context.Context, locator ManagerLocator, recursive bool) error
}

// ManagerThumbnailer generates or fetches a visual thumbnail for a file.
type ManagerThumbnailer interface {
	ThumbnailManager(ctx context.Context, locator ManagerLocator, width, height int) (io.ReadCloser, string, error)
}
