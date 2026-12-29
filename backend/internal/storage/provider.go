package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

var ErrDuplicateUID = errors.New("sabredav: duplicate UID index violation")

// ErrAuth is returned by any provider when the server rejects credentials (HTTP 401).
// Use errors.Is to detect it rather than substring-matching error strings.
var ErrAuth = errors.New("authentication failed: invalid credentials")

// ErrHashNotSupported is returned when a provider does not support file checksum calculations.
var ErrHashNotSupported = errors.New("checksum hash not supported")

// ErrChecksumNotAvailable is returned when a checksum is not available for a specific file or resource.
var ErrChecksumNotAvailable = errors.New("checksum not available")

// ErrNativeDuplicate indicates that a target accepted an upload as an existing
// asset. It is deliberately distinct from a transport failure so the processor
// can record the normal SKIP outcome without retrying or deleting anything.
var ErrNativeDuplicate = errors.New("native duplicate detected")

// ErrUnsupportedResourceType is returned when a provider does not support the requested resource type.
var ErrUnsupportedResourceType = errors.New("resource type not supported by provider")

// ErrPathEscapesRoot is returned when a requested path escapes the storage root.
var ErrPathEscapesRoot = errors.New("path escapes storage root")

// validateStoragePath rejects traversal before providers normalize a remote
// path. Silently collapsing ".." can make an invalid selection point at a
// different resource than the caller requested.
func validateStoragePath(value string) error {
	for _, segment := range strings.Split(strings.ReplaceAll(value, "\\", "/"), "/") {
		if segment == ".." {
			return ErrPathEscapesRoot
		}
	}
	return nil
}

// isConnectionFailure identifies errors that make a stateful provider session
// unsafe to reuse. Protocol and permission errors leave a healthy session
// intact, avoiding needless reconnect/login cycles while indexing.
func isConnectionFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

// ErrPermanentTransfer identifies a provider response which cannot succeed on
// retry (for example an unexportable Google document). Callers can fail the
// task immediately without relying on provider error text.
var ErrPermanentTransfer = errors.New("permanent transfer error")

// ErrPermission indicates an authorization or permission rejection (HTTP 403 Forbidden).
// It wraps ErrPermanentTransfer so callers treat it as permanent instead of retrying credentials.
var ErrPermission = fmt.Errorf("permission denied: %w", ErrPermanentTransfer)

// ErrNotFound is returned when a requested resource does not exist.
var ErrNotFound = errors.New("resource not found")

// ErrUnsupportedOnPlatform is returned when an operation is unsupported on the host operating system platform.
var ErrUnsupportedOnPlatform = errors.New("operation unsupported on this platform")

// ErrNotConnected indicates an operation was attempted before Connect.
var ErrNotConnected = errors.New("storage provider is not connected")

// ErrAmbiguousPath indicates multiple provider entries match one path segment.
var ErrAmbiguousPath = errors.New("ambiguous storage path")

// ErrMegaMFARequired identifies MEGA accounts that require an interactive
// second factor, which is intentionally unsupported by this provider.
var ErrMegaMFARequired = errors.New("mega multi-factor authentication is not supported")

type FileMetadata struct {
	ModifiedTime time.Time         `json:"modified_time,omitempty"`
	Description  string            `json:"description,omitempty"`
	Tags         []string          `json:"tags,omitempty"`
	Starred      bool              `json:"starred,omitempty"`
	CustomProps  map[string]string `json:"custom_props,omitempty"`
}

type CloudResource struct {
	Path         string       `json:"path"`
	Name         string       `json:"name"`
	Size         int64        `json:"size"`
	IsDir        bool         `json:"is_dir"`
	Hash         string       `json:"hash"`
	ETag         string       `json:"etag,omitempty"`
	LastModified time.Time    `json:"last_modified"`
	Metadata     FileMetadata `json:"metadata"`
}

// ResourceSizeResolver is an optional capability for providers whose listing
// metadata cannot report a transferable byte size. Indexers use it before
// creating a task so the processor retains its exact-stream-size invariant.
type ResourceSizeResolver interface {
	ResolveResourceSize(ctx context.Context, resourceType, resourcePath string) (int64, error)
}

// RangeDownloader is an optional capability for immutable objects such as
// backup packs. Implementations must reject invalid ranges and return exactly
// length bytes. HTTP implementations must require a matching 206 response and
// Content-Range rather than silently accepting a 200 response from offset zero.
// It deliberately remains separate from StorageProvider so existing providers
// continue to use the bounded full-pack fallback.
type RangeDownloader interface {
	StreamDownloadRange(ctx context.Context, resourceType, filePath string, offset, length int64) (io.ReadCloser, error)
}

// ConversionWarningProvider is an optional interface implemented by download
// streams that convert provider-native records (such as Outlook calendar events
// or contacts) into standard interchange formats and drop unmappable properties.
type ConversionWarningProvider interface {
	ConversionWarnings() []string
}

// IsPersonalVault reports whether a resource is OneDrive's special Personal
// Vault. Its contents require an interactive unlock and cannot be transferred
// by the background Microsoft Graph OAuth flow.
func (r CloudResource) IsPersonalVault() bool {
	return r.Metadata.CustomProps != nil && strings.EqualFold(r.Metadata.CustomProps["onedrive_special_folder"], "vault")
}

const (
	// DefaultChunkedUploadThreshold is the 50 MiB file size cutoff shared by
	// migration, restore, and file-manager chunked transfer paths.
	DefaultChunkedUploadThreshold int64 = 50 * 1024 * 1024

	boxNonTransferablePropKey = "box_non_transferable_kind"
	boxNonTransferableNote    = "box_note"
	boxNonTransferableCanvas  = "box_canvas"
	boxNonTransferableWebLink = "web_link"

	graphNonTransferablePropKey        = "graph_non_transferable_kind"
	graphNonTransferableFormsFolder    = "forms_folder"
	graphNonTransferableVersionControl = "version_control_folder"
	graphNonTransferableOfficeLock     = "office_lock_file"
	graphNonTransferableOneNote        = "onenote_notebook"

	outlookDroppedPropertiesPropKey = "outlook_dropped_properties"
)

// DroppedProperties returns the unmappable provider-specific property names
// that were dropped when converting this resource (for example Outlook contact
// or calendar fields with no standard vCard/iCalendar representation).
func (r CloudResource) DroppedProperties() []string {
	if r.Metadata.CustomProps == nil {
		return nil
	}
	raw := strings.TrimSpace(r.Metadata.CustomProps[outlookDroppedPropertiesPropKey])
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// DroppedPropertiesNote returns a user-visible job-log message summarizing any
// unmappable properties dropped during conversion, or ("", false) if none.
func (r CloudResource) DroppedPropertiesNote() (string, bool) {
	dropped := r.DroppedProperties()
	if len(dropped) == 0 {
		return "", false
	}
	return fmt.Sprintf("Dropped unmappable Outlook properties: %s", strings.Join(dropped, ", ")), true
}

// GraphSkipReason reports whether a Microsoft Graph resource (OneDrive for
// Business or SharePoint) is system or non-transferable content (reserved Forms
// root folder, version-control folders, Office lock files, or OneNote notebook
// packages) that must be skipped, returning a user-visible skip reason when true.
func (r CloudResource) GraphSkipReason() (string, bool) {
	if r.Metadata.CustomProps == nil {
		return "", false
	}
	return graphSkipReasonForKind(r.Metadata.CustomProps[graphNonTransferablePropKey])
}

// BoxSkipReason reports whether a Box resource is a non-file or proprietary
// format item (Box Note, Box Canvas, or web link) that cannot be transferred
// as a file, returning a user-visible skip reason when true.
func (r CloudResource) BoxSkipReason() (string, bool) {
	if r.Metadata.CustomProps == nil {
		return "", false
	}
	switch r.Metadata.CustomProps[boxNonTransferablePropKey] {
	case boxNonTransferableNote:
		return "Box Notes (.boxnote) cannot be migrated through the API", true
	case boxNonTransferableCanvas:
		return "Box Canvas files (.boxcanvas) cannot be migrated through the API", true
	case boxNonTransferableWebLink:
		return "Box web links cannot be migrated through the API", true
	default:
		return "", false
	}
}

// NonTransferableReason reports whether a resource cannot be transferred by
// background API jobs (OneDrive Personal Vault, Microsoft Graph system content,
// or proprietary Box items) and returns a user-visible skip reason when true.
func (r CloudResource) NonTransferableReason() (string, bool) {
	if r.IsPersonalVault() {
		return "OneDrive Personal Vault cannot be migrated through the API", true
	}
	if reason, skip := r.GraphSkipReason(); skip {
		return reason, true
	}
	return r.BoxSkipReason()
}

type FileInfo struct {
	Path    string    `json:"path"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
	Hash    string    `json:"hash"`
	IsDir   bool      `json:"is_dir"`
}

type MetadataApplier interface {
	ApplyMetadata(ctx context.Context, resourceType, filePath string, meta FileMetadata) error
}

// NativeDuplicateDetector marks providers that own duplicate detection. Their
// object model cannot safely implement FileExists by a filename lookup.
type NativeDuplicateDetector interface {
	UsesNativeDuplicateDetection() bool
}

// VerificationMode describes the independent post-transfer verification a
// provider can perform for a file target.
type VerificationMode string

const (
	VerificationCryptographicHash VerificationMode = "cryptographic_hash"
	VerificationSizeOnly          VerificationMode = "size_only"
	// VerificationNone is reserved for future targets that cannot provide an
	// independent post-transfer verification signal.
	VerificationNone VerificationMode = "none"
)

// UploadReceipt carries target identity created by a provider upload. The
// caller owns the receipt and persists it before completing the task.
type UploadReceipt struct {
	TargetResourceID string
}

// UploadOptions supplies explicit transfer-specific inputs for an upload.
type UploadOptions struct {
	Metadata  FileMetadata
	Checksum  string
	Overwrite bool
}

// UploadResult carries provider-created outputs from a single upload.
type UploadResult struct {
	Receipt UploadReceipt
	// ConversionWarnings lists parts of a calendar or contact record that the
	// target could not store.
	ConversionWarnings []string
}

// RecordUploader is an optional capability for targets that convert calendar or
// contact records and can report which parts they had to drop.
type RecordUploader interface {
	UploadRecord(ctx context.Context, resourceType, path string, stream io.Reader) ([]string, error)
}

// TransferUploader is an optional capability for providers that accept typed
// upload options or return a provider-created UploadReceipt.
type TransferUploader interface {
	StreamUploadWithOptions(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64, opts UploadOptions) (UploadResult, error)
	StreamUploadChunkedWithOptions(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64, progressChan chan<- int64, opts UploadOptions) (UploadResult, error)
}

// ChunkedUploadResumer is an optional capability for providers whose chunked
// upload continues a partial upload that the server kept for the same path. The
// caller must know that the partial data comes from the same content.
type ChunkedUploadResumer interface {
	ResumesChunkedUploads() bool
}

// TargetResourceVerifier is an optional capability for providers whose uploaded
// objects are verified by provider-assigned target resource ID rather than path.
type TargetResourceVerifier interface {
	FileExistsByResourceID(ctx context.Context, resourceType, resourceID string) (bool, int64, error)
	GetFileHashByResourceID(ctx context.Context, resourceType, resourceID string) (string, error)
}

// MegaSession holds the short-lived MEGA login material. Callers must persist
// it only after encrypting both fields and must clear MasterKey when finished.
type MegaSession struct {
	ID        string
	MasterKey []byte
}

// SetImmichTargetAssetID preserves indexed source metadata while recording the
// only stable identity that can address a newly uploaded Immich target asset.
func SetImmichTargetAssetID(meta *FileMetadata, assetID string) {
	if meta.CustomProps == nil {
		meta.CustomProps = make(map[string]string)
	}
	meta.CustomProps["immich_target_asset_id"] = assetID
}

// PathManagerProvider supplies operations used for path-based mutations.
type PathManagerProvider interface {
	GetDirectoryListing(ctx context.Context, resourceType, dirPath string) ([]CloudResource, error)
	InspectResource(ctx context.Context, resourceType, path string) (CloudResource, error)
	StreamDownload(ctx context.Context, resourceType, filePath string) (io.ReadCloser, error)
	StreamUpload(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64) error
	CreateDirectory(ctx context.Context, resourceType, dirPath string) error
	RenameFile(ctx context.Context, resourceType, oldPath, newPath string) error
}

// ManagerProvider contains the legacy operations used by the file manager.
// Native manager capabilities are discovered separately by the adapter.
type ManagerProvider interface {
	PathManagerProvider
	Connect(ctx context.Context) (bool, error)
	// StreamUploadChunked reports best-effort progress through progressChan
	// (which may be nil) but must not close it; the caller owns the channel
	// lifecycle. A full channel must never stall the transfer.
	StreamUploadChunked(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64, progressChan chan<- int64) error
	DeleteFile(ctx context.Context, resourceType, filePath string) error
}

// ProviderLifecycle owns resources held by a constructed provider.
type ProviderLifecycle interface {
	Close() error
}

// transferCapabilities are the additional operations required for transfers.
type transferCapabilities interface {
	FileExists(ctx context.Context, resourceType, filePath string) (bool, int64, error)
	GetFileHash(ctx context.Context, resourceType, filePath string) (string, error)
	CreateParentDirectories(ctx context.Context, resourceType, filePath string) error
	// SupportsAtomicRename reports whether the provider honours the
	// processor's "upload to <path>.tmp then atomically rename" overwrite
	// pattern. Providers that cannot rename (e.g. Google Photos, which has no
	// rename/delete operation and writes the media item to its final album+name
	// during upload) must return false. The processor then skips the delete+rename
	// step and relies on the provider having already written to the final name.
	SupportsAtomicRename() bool
	// VerificationMode reports how post-transfer integrity can be checked for
	// this target. ETags alone are not cryptographic hashes and use size_only.
	VerificationMode() VerificationMode
}

// StorageProvider composes the operations required of registered providers.
// Workflows should depend on their own focused interfaces instead.
type StorageProvider interface {
	ManagerProvider
	ProviderLifecycle
	transferCapabilities
}

// ProgressReader wraps an io.Reader and emits best-effort byte counts to
// ProgressChan. A slow or absent consumer drops an update rather than
// back-pressuring the transfer stream.
type ProgressReader struct {
	Reader       io.Reader
	ProgressChan chan<- int64
}

func (pr *ProgressReader) Read(p []byte) (int, error) {
	n, err := pr.Reader.Read(p)
	if n > 0 && pr.ProgressChan != nil {
		select {
		case pr.ProgressChan <- int64(n):
		default:
		}
	}
	return n, err
}

// IsSystemOrAppGeneratedCollection reports whether a calendar or contact collection name
// corresponds to a Nextcloud/WebDAV system-generated or app-generated read-only collection
// (such as Deck board calendars, Contact Birthdays, system addressbooks, inbox/outbox, etc.).
func IsSystemOrAppGeneratedCollection(name string) bool {
	nameLower := strings.ToLower(strings.TrimSpace(name))
	if nameLower == "" {
		return false
	}
	return strings.HasPrefix(nameLower, "app-generated--") ||
		strings.HasPrefix(nameLower, "z-server-generated--") ||
		strings.HasPrefix(nameLower, "z-app-generated--") ||
		nameLower == "contact_birthdays" ||
		nameLower == "contact-birthdays" ||
		nameLower == "contact_birthdays.ics" ||
		nameLower == "birthdays" ||
		nameLower == "inbox" ||
		nameLower == "outbox" ||
		nameLower == "notifications" ||
		nameLower == "notification-inbox" ||
		nameLower == "trashbin" ||
		nameLower == "trash"
}

// IsSystemOrAppGeneratedPath checks if any component in the given path belongs to
// a system-generated or app-generated collection.
func IsSystemOrAppGeneratedPath(p string) bool {
	clean := strings.Trim(p, "/")
	if clean == "" {
		return false
	}
	parts := strings.Split(clean, "/")
	for _, part := range parts {
		if IsSystemOrAppGeneratedCollection(part) {
			return true
		}
	}
	return false
}
