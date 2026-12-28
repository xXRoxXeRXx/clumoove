package storage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultOneDriveAPIBase          = "https://graph.microsoft.com/v1.0/me/drive"
	oneDriveSimpleUploadLimit int64 = 4 * 1024 * 1024
	oneDriveUploadChunkSize         = 10 * 1024 * 1024 // Graph requires multiples of 320 KiB.
	sharedShortcutCacheTTL          = 5 * time.Minute
	sharedShortcutErrorTTL          = 15 * time.Second
)

// OneDriveAccountType identifies whether a connected Microsoft Graph drive
// belongs to a personal Microsoft account or a work/school (business) account.
type OneDriveAccountType string

const (
	OneDriveAccountUnknown  OneDriveAccountType = ""
	OneDriveAccountPersonal OneDriveAccountType = "personal"
	OneDriveAccountBusiness OneDriveAccountType = "business"
)

// OneDriveProvider accesses personal OneDrive and OneDrive for Business through
// Microsoft Graph.
type OneDriveProvider struct {
	catalogueTraits
	accessToken string
	apiBase     string
	httpClient  *http.Client
	accountType atomic.Value // stores OneDriveAccountType
	retryConfig graphRetryConfig
	// documentLibrary is true when apiBase addresses a SharePoint document
	// library, whose reserved system folders must be skipped.
	documentLibrary bool
	// shortcutCache maps a top-level folder name to its remote-drive item URL.
	// An empty string is cached for ordinary folders, preventing one Graph
	// shortcut probe per indexed/downloaded file.
	shortcutCache sync.Map
	// confirmedDirectories caches directories created or inspected by this
	// short-lived provider. It avoids a Graph GET for every parent component of
	// every upload without retaining paths beyond the task lifetime.
	confirmedDirectories sync.Map
	// ownerEmails caches the signed-in user's lowercased email addresses
	// (mail and userPrincipalName) for own-mailbox Outlook calendar filtering.
	ownerEmailsMu sync.Mutex
	ownerEmails   map[string]struct{}
}

// sharedShortcutResolutionCache shares only the resolved remote Graph item URL
// between short-lived provider instances. Processor workers intentionally create
// a provider per task so decrypted credentials are not retained, but doing that
// must not make every parallel file transfer re-inspect the same shortcut.
// Cache keys contain a SHA-256 digest of the token, never the token itself.
var sharedShortcutResolutionCache = struct {
	sync.Mutex
	entries map[string]*oneDriveShortcutCacheEntry
}{entries: make(map[string]*oneDriveShortcutCacheEntry)}

type oneDriveShortcutCacheEntry struct {
	remotePrefix string
	err          error
	expiresAt    time.Time
	ready        chan struct{}
}

var _ StorageProvider = (*OneDriveProvider)(nil)

func NewOneDriveProvider(token string) (*OneDriveProvider, error) {
	if token == "" {
		return nil, fmt.Errorf("onedrive provider requires an oauth token: %w", ErrAuth)
	}
	client := newFixedEndpointClient(providerHTTPOptions{
		BaseTransport: compactProviderTransport(),
		WrapTransport: newUserAgentTransport,
	})
	return newOneDriveProvider(token, defaultOneDriveAPIBase, client), nil
}

// NewOneDriveTestProvider constructs a OneDriveProvider targeting a local
// loopback httptest Graph endpoint for cross-package integration tests.
// Non-local endpoints are rejected so production endpoints stay pinned.
func NewOneDriveTestProvider(token, apiBase string, client *http.Client) (*OneDriveProvider, error) {
	if token == "" {
		return nil, fmt.Errorf("onedrive provider requires an oauth token: %w", ErrAuth)
	}
	if !isOneDriveLocalTestingURL(apiBase) {
		return nil, fmt.Errorf("onedrive test provider requires a local loopback endpoint")
	}
	if client == nil {
		client = &http.Client{}
	}
	return newOneDriveProvider(token, apiBase, client), nil
}

func isOneDriveLocalTestingURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := u.Hostname()
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

// newOneDriveProvider is intentionally package-private so HTTP behavior can be
// tested against a local Graph fixture without making the endpoint configurable.
func newOneDriveProvider(token, apiBase string, client *http.Client) *OneDriveProvider {
	return &OneDriveProvider{
		accessToken: token,
		apiBase:     strings.TrimRight(apiBase, "/"),
		httpClient:  client,
		retryConfig: defaultGraphRetryConfig(),
	}
}

func (p *OneDriveProvider) Close() error {
	if p.httpClient != nil {
		p.httpClient.CloseIdleConnections()
	}
	return nil
}

func oneDrivePath(filePath string) (string, error) {
	filePath = strings.ReplaceAll(filePath, "\\", "/")
	parts := strings.Split(strings.Trim(filePath, "/"), "/")
	clean := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return "", ErrPathEscapesRoot
		}
		clean = append(clean, part)
	}
	return "/" + strings.Join(clean, "/"), nil
}

func oneDriveEscapedPath(filePath string) (string, error) {
	clean, err := oneDrivePath(filePath)
	if err != nil {
		return "", err
	}
	if clean == "/" {
		return "", nil
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	for i, part := range parts {
		parts[i] = oneDriveEscapeSegment(part)
	}
	return strings.Join(parts, "/"), nil
}

func oneDriveEscapeSegment(segment string) string {
	escaped := url.PathEscape(segment)
	// Graph uses colon-delimited path addressing; net/url deliberately leaves
	// ':' and brackets unescaped in path segments, but they are data here.
	escaped = strings.ReplaceAll(escaped, ":", "%3A")
	escaped = strings.ReplaceAll(escaped, "[", "%5B")
	return strings.ReplaceAll(escaped, "]", "%5D")
}

func (p *OneDriveProvider) itemURL(filePath string) (string, error) {
	escaped, err := oneDriveEscapedPath(filePath)
	if err != nil {
		return "", err
	}
	if escaped == "" {
		return p.apiBase + "/root", nil
	}
	return p.apiBase + "/root:/" + escaped + ":", nil
}

// resourceURL resolves a path that starts with a shared OneDrive shortcut to
// the owning drive and item. Graph exposes the shortcut in the user's drive,
// but its descendants must be addressed through the remote drive; resolving
// them again via /me/drive/root:/... causes the later transfer to return 404.
func (p *OneDriveProvider) resourceURL(ctx context.Context, filePath string) (string, error) {
	clean, err := oneDrivePath(filePath)
	if err != nil || clean == "/" {
		return p.itemURL(clean)
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	rootFolder := parts[0]
	remotePrefix := ""
	if cached, ok := p.shortcutCache.Load(rootFolder); ok {
		remotePrefix = cached.(string)
	} else {
		var resolveErr error
		remotePrefix, resolveErr = p.resolveSharedShortcut(ctx, rootFolder)
		if resolveErr != nil {
			return "", resolveErr
		}
		p.shortcutCache.Store(rootFolder, remotePrefix)
	}
	if remotePrefix == "" {
		return p.itemURL(clean)
	}
	if len(parts) == 1 {
		return remotePrefix, nil
	}
	for i, part := range parts[1:] {
		parts[i+1] = oneDriveEscapeSegment(part)
	}
	return remotePrefix + ":/" + strings.Join(parts[1:], "/") + ":", nil
}

func (p *OneDriveProvider) sharedShortcutCacheKey(rootFolder string) string {
	tokenDigest := sha256.Sum256([]byte(p.accessToken))
	return p.apiBase + "\x00" + fmt.Sprintf("%x", tokenDigest) + "\x00" + rootFolder
}

func (p *OneDriveProvider) resolveSharedShortcut(ctx context.Context, rootFolder string) (string, error) {
	key := p.sharedShortcutCacheKey(rootFolder)
	for {
		sharedShortcutResolutionCache.Lock()
		entry, found := sharedShortcutResolutionCache.entries[key]
		if found && time.Now().Before(entry.expiresAt) {
			ready := entry.ready
			sharedShortcutResolutionCache.Unlock()
			if ready != nil {
				select {
				case <-ready:
					continue
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			return entry.remotePrefix, entry.err
		}
		if found {
			delete(sharedShortcutResolutionCache.entries, key)
		}
		for staleKey, staleEntry := range sharedShortcutResolutionCache.entries {
			if time.Now().After(staleEntry.expiresAt) {
				delete(sharedShortcutResolutionCache.entries, staleKey)
			}
		}
		entry = &oneDriveShortcutCacheEntry{ready: make(chan struct{}), expiresAt: time.Now().Add(sharedShortcutCacheTTL)}
		sharedShortcutResolutionCache.entries[key] = entry
		sharedShortcutResolutionCache.Unlock()

		remotePrefix, err := p.inspectSharedShortcut(ctx, rootFolder)
		sharedShortcutResolutionCache.Lock()
		entry.remotePrefix = remotePrefix
		// A 404 means this top-level name is not a shortcut. Cache that fact for
		// later tasks, while returning the original missing-item result to this
		// first caller so its normal create/missing path remains unchanged.
		entry.err = err
		if errors.Is(err, ErrNotFound) {
			entry.err = nil
		}
		entry.expiresAt = time.Now().Add(sharedShortcutCacheTTL)
		if entry.err != nil {
			entry.expiresAt = time.Now().Add(sharedShortcutErrorTTL)
		}
		close(entry.ready)
		entry.ready = nil
		sharedShortcutResolutionCache.Unlock()
		return remotePrefix, err
	}
}

func (p *OneDriveProvider) inspectSharedShortcut(ctx context.Context, rootFolder string) (string, error) {
	rootURL, err := p.itemURL("/" + rootFolder)
	if err != nil {
		return "", err
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodGet,
		url:       rootURL + "?$select=id,remoteItem",
		authorize: true,
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var root oneDriveItem
		if decodeErr := json.NewDecoder(resp.Body).Decode(&root); decodeErr != nil {
			return "", fmt.Errorf("decode onedrive shared root: %w", decodeErr)
		}
		if root.RemoteItem == nil || root.RemoteItem.ID == "" || root.RemoteItem.ParentReference.DriveID == "" {
			return "", nil
		}
		graphBase := p.graphAPIRoot()
		return graphBase + "/drives/" + url.PathEscape(root.RemoteItem.ParentReference.DriveID) + "/items/" + url.PathEscape(root.RemoteItem.ID), nil
	}
	return "", oneDriveError("inspect shared root", resp.StatusCode)
}

func (p *OneDriveProvider) graphAPIRoot() string {
	if idx := strings.LastIndex(p.apiBase, "/drives/"); idx >= 0 {
		return p.apiBase[:idx]
	}
	return strings.TrimSuffix(p.apiBase, "/me/drive")
}

// graphMeRoot returns the Microsoft Graph /v1.0/me root derived from the
// provider's pinned apiBase, scoping all Outlook requests strictly to the
// signed-in user's own mailbox.
func (p *OneDriveProvider) graphMeRoot() string {
	return strings.TrimRight(p.graphAPIRoot(), "/") + "/me"
}

type graphEmailAddress struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type graphPhysicalAddress struct {
	Street          string `json:"street"`
	City            string `json:"city"`
	State           string `json:"state"`
	CountryOrRegion string `json:"countryOrRegion"`
	PostalCode      string `json:"postalCode"`
}

func (a *graphPhysicalAddress) isEmpty() bool {
	if a == nil {
		return true
	}
	return strings.TrimSpace(a.Street) == "" &&
		strings.TrimSpace(a.City) == "" &&
		strings.TrimSpace(a.State) == "" &&
		strings.TrimSpace(a.PostalCode) == "" &&
		strings.TrimSpace(a.CountryOrRegion) == ""
}

func (p *OneDriveProvider) doGraphRequest(ctx context.Context, opts graphRequestOptions) (*http.Response, error) {
	return doGraphRequest(ctx, p.httpClient, p.accessToken, p.retryConfig, opts)
}

func (p *OneDriveProvider) downloadCheckRedirect(req *http.Request, via []*http.Request) error {
	// A custom CheckRedirect replaces net/http's default limit of 10 hops.
	if len(via) >= 10 {
		return errors.New("onedrive download stopped after 10 redirects")
	}
	if !isLocalTestingEndpoint(p.apiBase) {
		if !strings.EqualFold(req.URL.Scheme, "https") {
			return errors.New("onedrive redirect rejected: HTTPS is required")
		}
		if err := ValidateEgressHostContext(req.Context(), req.URL.Hostname()); err != nil {
			return fmt.Errorf("onedrive redirect host rejected: %w", err)
		}
	}
	req.Header.Del("Authorization")
	return nil
}

func oneDriveError(operation string, status int) error {
	if status == http.StatusUnauthorized {
		return fmt.Errorf("onedrive %s: %w", operation, ErrAuth)
	}
	if status == http.StatusForbidden {
		return fmt.Errorf("onedrive %s: %w", operation, ErrPermission)
	}
	if status == http.StatusNotFound {
		return fmt.Errorf("onedrive %s: %w", operation, ErrNotFound)
	}
	return fmt.Errorf("onedrive %s failed with status %d", operation, status)
}

func (p *OneDriveProvider) validPaginationURL(rawURL string) (string, error) {
	next, err := url.Parse(rawURL)
	if err != nil {
		return "", errors.New("invalid onedrive pagination URL")
	}
	base, err := url.Parse(p.apiBase)
	if err != nil || next.Scheme != "https" || next.Host != base.Host {
		return "", errors.New("invalid onedrive pagination URL")
	}
	// Production instances are fixed to Graph. The configurable base only exists
	// for package-local TLS fixtures and must still retain its exact host.
	if !isLocalTestingEndpoint(p.apiBase) && next.Host != "graph.microsoft.com" {
		return "", errors.New("invalid onedrive pagination URL")
	}
	return next.String(), nil
}

func oneDriveFilesOnly(resourceType string) error {
	if resourceType != "files" {
		return ErrUnsupportedResourceType
	}
	return nil
}

type oneDriveItem struct {
	ID                   string    `json:"id"`
	Name                 string    `json:"name"`
	Size                 int64     `json:"size"`
	ETag                 string    `json:"eTag"`
	LastModifiedDateTime string    `json:"lastModifiedDateTime"`
	Folder               *struct{} `json:"folder"`
	RemoteItem           *struct {
		ID              string `json:"id"`
		ParentReference struct {
			DriveID string `json:"driveId"`
		} `json:"parentReference"`
	} `json:"remoteItem"`
	SpecialFolder *struct {
		Name string `json:"name"`
	} `json:"specialFolder"`
	Package *struct {
		Type string `json:"type"`
	} `json:"package"`
	File *struct {
		Hashes struct {
			QuickXorHash string `json:"quickXorHash"`
		} `json:"hashes"`
	} `json:"file"`
}

func oneDriveResource(item oneDriveItem, parentPath string, documentLibrary bool) CloudResource {
	resourcePath := path.Join(parentPath, item.Name)
	if !strings.HasPrefix(resourcePath, "/") {
		resourcePath = "/" + resourcePath
	}
	modified, _ := time.Parse(time.RFC3339, item.LastModifiedDateTime)
	var customProps map[string]string
	if item.SpecialFolder != nil && item.SpecialFolder.Name != "" {
		customProps = map[string]string{"onedrive_special_folder": item.SpecialFolder.Name}
	}
	if kind := graphSkipKind(item, parentPath, documentLibrary); kind != "" {
		if customProps == nil {
			customProps = make(map[string]string, 1)
		}
		customProps[graphNonTransferablePropKey] = kind
	}
	metadata := FileMetadata{CustomProps: customProps}
	hash := ""
	if item.File != nil {
		if qx := strings.TrimSpace(item.File.Hashes.QuickXorHash); qx != "" {
			hash = "QUICKXOR:" + qx
		}
	}
	isDir := item.Folder != nil && !isOneNotePackage(item)
	return CloudResource{Path: resourcePath, Name: item.Name, Size: item.Size, IsDir: isDir, Hash: hash, ETag: item.ETag, LastModified: modified, Metadata: metadata}
}

// AccountType returns the Microsoft account type detected at runtime during Connect.
func (p *OneDriveProvider) AccountType() OneDriveAccountType {
	if v := p.accountType.Load(); v != nil {
		if t, ok := v.(OneDriveAccountType); ok {
			return t
		}
	}
	return OneDriveAccountUnknown
}

func classifyOneDriveDriveType(driveType string) OneDriveAccountType {
	switch strings.ToLower(strings.TrimSpace(driveType)) {
	case "personal":
		return OneDriveAccountPersonal
	case "business", "documentlibrary":
		return OneDriveAccountBusiness
	default:
		return OneDriveAccountUnknown
	}
}

func (p *OneDriveProvider) Connect(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodGet,
		url:       p.apiBase + "?$select=id,driveType",
		authorize: true,
	})
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var drive struct {
			ID        string `json:"id"`
			DriveType string `json:"driveType"`
		}
		if decodeErr := json.NewDecoder(resp.Body).Decode(&drive); decodeErr == nil {
			if detected := classifyOneDriveDriveType(drive.DriveType); detected != OneDriveAccountUnknown {
				p.accountType.Store(detected)
			}
		}
		return true, nil
	}
	return false, oneDriveError("connect", resp.StatusCode)
}

func (p *OneDriveProvider) GetDirectoryListing(ctx context.Context, resourceType, dirPath string) ([]CloudResource, error) {
	if resourceType == "calendars" {
		return p.getOutlookCalendarListing(ctx, dirPath)
	}
	if resourceType == "contacts" {
		return p.listOutlookContacts(ctx, dirPath)
	}
	if err := oneDriveFilesOnly(resourceType); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	clean, err := oneDrivePath(dirPath)
	if err != nil {
		return nil, err
	}
	itemURL, err := p.resourceURL(ctx, clean)
	if err != nil {
		return nil, err
	}
	nextURL := itemURL + "/children?$select=id,name,size,eTag,lastModifiedDateTime,folder,specialFolder,package,file"
	var result []CloudResource
	for nextURL != "" {
		resp, err := p.doGraphRequest(ctx, graphRequestOptions{
			method:    http.MethodGet,
			url:       nextURL,
			authorize: true,
		})
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return nil, oneDriveError("list directory", resp.StatusCode)
		}
		var page struct {
			Value    []oneDriveItem `json:"value"`
			NextLink string         `json:"@odata.nextLink"`
		}
		decodeErr := json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("decode onedrive directory listing: %w", decodeErr)
		}
		for _, item := range page.Value {
			result = append(result, oneDriveResource(item, clean, p.documentLibrary))
		}
		if page.NextLink == "" {
			nextURL = ""
			continue
		}
		nextURL, err = p.validPaginationURL(page.NextLink)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (p *OneDriveProvider) InspectResource(ctx context.Context, resourceType, filePath string) (CloudResource, error) {
	if resourceType == "calendars" {
		return p.inspectOutlookCalendarResource(ctx, filePath)
	}
	if resourceType == "contacts" {
		return p.inspectOutlookContact(ctx, filePath)
	}
	if err := oneDriveFilesOnly(resourceType); err != nil {
		return CloudResource{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	clean, err := oneDrivePath(filePath)
	if err != nil {
		return CloudResource{}, err
	}
	itemURL, err := p.resourceURL(ctx, clean)
	if err != nil {
		return CloudResource{}, err
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodGet,
		url:       itemURL + "?$select=id,name,size,eTag,lastModifiedDateTime,folder,specialFolder,package,file",
		authorize: true,
	})
	if err != nil {
		return CloudResource{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CloudResource{}, oneDriveError("inspect", resp.StatusCode)
	}
	var item oneDriveItem
	if err := json.NewDecoder(resp.Body).Decode(&item); err != nil {
		return CloudResource{}, fmt.Errorf("decode onedrive item: %w", err)
	}
	if clean == "/" {
		return CloudResource{Path: "/", IsDir: true, ETag: item.ETag}, nil
	}
	return oneDriveResource(item, path.Dir(clean), p.documentLibrary), nil
}

func (p *OneDriveProvider) StreamDownload(ctx context.Context, resourceType, filePath string) (io.ReadCloser, error) {
	if resourceType == "calendars" {
		return p.downloadOutlookCalendarEvent(ctx, filePath)
	}
	if resourceType == "contacts" {
		return p.downloadOutlookContact(ctx, filePath)
	}
	if err := oneDriveFilesOnly(resourceType); err != nil {
		return nil, err
	}
	clean, err := oneDrivePath(filePath)
	if err != nil {
		return nil, err
	}
	if reason, skip := graphPathSkipReason(clean, p.documentLibrary); skip {
		return nil, fmt.Errorf("onedrive download: %w: %s", ErrPermanentTransfer, reason)
	}
	itemURL, err := p.resourceURL(ctx, clean)
	if err != nil {
		return nil, err
	}
	// Graph redirects to a pre-authorized host. Validate the egress host and do not forward the bearer token.
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:        http.MethodGet,
		url:           itemURL + "/content",
		authorize:     true,
		checkRedirect: p.downloadCheckRedirect,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, oneDriveError("download", resp.StatusCode)
	}
	return resp.Body, nil
}

// StreamDownloadRange implements RangeDownloader for OneDriveProvider.
func (p *OneDriveProvider) StreamDownloadRange(ctx context.Context, resourceType, filePath string, offset, length int64) (io.ReadCloser, error) {
	if err := oneDriveFilesOnly(resourceType); err != nil {
		return nil, err
	}
	clean, err := oneDrivePath(filePath)
	if err != nil {
		return nil, err
	}
	if reason, skip := graphPathSkipReason(clean, p.documentLibrary); skip {
		return nil, fmt.Errorf("onedrive download range: %w: %s", ErrPermanentTransfer, reason)
	}
	rangeHeader, err := FormatByteRangeHeader(offset, length)
	if err != nil {
		return nil, err
	}
	itemURL, err := p.resourceURL(ctx, clean)
	if err != nil {
		return nil, err
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:        http.MethodGet,
		url:           itemURL + "/content",
		headers:       map[string]string{"Range": rangeHeader},
		authorize:     true,
		checkRedirect: p.downloadCheckRedirect,
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		return nil, ErrAuth
	}
	return ValidateHTTPRangeResponse(resp, offset, length)
}

func (p *OneDriveProvider) StreamUpload(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64) error {
	return p.StreamUploadChunked(ctx, resourceType, filePath, stream, size, nil)
}

func (p *OneDriveProvider) StreamUploadChunked(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64, progressChan chan<- int64) error {
	if err := oneDriveFilesOnly(resourceType); err != nil {
		return err
	}
	if err := p.CreateParentDirectories(ctx, resourceType, filePath); err != nil {
		return fmt.Errorf("create onedrive parent directories: %w", err)
	}
	if size <= oneDriveSimpleUploadLimit {
		return p.simpleUpload(ctx, filePath, stream, size, progressChan)
	}
	return p.sessionUpload(ctx, filePath, stream, size, progressChan)
}

func (p *OneDriveProvider) simpleUpload(ctx context.Context, filePath string, stream io.Reader, size int64, progressChan chan<- int64) error {
	itemURL, err := p.itemURL(filePath)
	if err != nil {
		return err
	}
	payload, err := io.ReadAll(io.LimitReader(stream, oneDriveSimpleUploadLimit+1))
	if err != nil {
		return fmt.Errorf("read onedrive upload payload: %w", err)
	}
	if int64(len(payload)) > oneDriveSimpleUploadLimit {
		return fmt.Errorf("onedrive simple upload payload exceeds %d bytes", oneDriveSimpleUploadLimit)
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodPut,
		url:       itemURL + "/content",
		body:      payload,
		headers:   map[string]string{"Content-Type": "application/octet-stream"},
		authorize: true,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return oneDriveError("upload", resp.StatusCode)
	}
	if progressChan != nil && len(payload) > 0 {
		progressChan <- int64(len(payload))
	}
	return nil
}

func (p *OneDriveProvider) sessionUpload(ctx context.Context, filePath string, stream io.Reader, size int64, progressChan chan<- int64) error {
	itemURL, err := p.itemURL(filePath)
	if err != nil {
		return err
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodPost,
		url:       itemURL + "/createUploadSession",
		body:      []byte(`{"item":{"@microsoft.graph.conflictBehavior":"replace"}}`),
		headers:   map[string]string{"Content-Type": "application/json"},
		authorize: true,
	})
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return oneDriveError("create upload session", resp.StatusCode)
	}
	var session struct {
		UploadURL string `json:"uploadUrl"`
	}
	decodeErr := json.NewDecoder(resp.Body).Decode(&session)
	resp.Body.Close()
	if decodeErr != nil {
		return fmt.Errorf("decode onedrive upload session: %w", decodeErr)
	}
	if session.UploadURL == "" {
		return errors.New("onedrive upload session did not return an upload URL")
	}
	if err := p.validateUploadURL(ctx, session.UploadURL); err != nil {
		return err
	}

	buf := make([]byte, oneDriveUploadChunkSize)
	var offset int64
	for offset < size {
		remaining := size - offset
		chunkLen := len(buf)
		if remaining < int64(chunkLen) {
			chunkLen = int(remaining)
		}
		n, readErr := io.ReadFull(stream, buf[:chunkLen])
		if readErr != nil && readErr != io.ErrUnexpectedEOF && readErr != io.EOF {
			return fmt.Errorf("read onedrive upload chunk: %w", readErr)
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
		if err := p.uploadChunk(ctx, session.UploadURL, buf[:n], offset, size); err != nil {
			return err
		}
		offset += int64(n)
		if progressChan != nil {
			progressChan <- int64(n)
		}
		if readErr != nil {
			break
		}
	}
	if offset != size {
		return io.ErrUnexpectedEOF
	}
	return nil
}

// validateUploadURL checks the storage host Graph selected for an upload
// session. Errors never contain the URL, which is itself a credential.
func (p *OneDriveProvider) validateUploadURL(ctx context.Context, rawURL string) error {
	if isLocalTestingEndpoint(p.apiBase) {
		return nil
	}
	parsed, err := parseEgressURL(rawURL)
	if err != nil {
		return errors.New("invalid onedrive upload URL")
	}
	if parsed.Scheme != "https" {
		return errors.New("onedrive upload URL rejected: HTTPS is required")
	}
	if err := ValidateEgressHostContext(ctx, parsed.Hostname()); err != nil {
		return fmt.Errorf("onedrive upload host rejected: %w", err)
	}
	return nil
}

func (p *OneDriveProvider) uploadChunk(ctx context.Context, uploadURL string, chunk []byte, offset, total int64) error {
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method: http.MethodPut,
		url:    uploadURL,
		body:   chunk,
		headers: map[string]string{
			"Content-Type":  "application/octet-stream",
			"Content-Range": fmt.Sprintf("bytes %d-%d/%d", offset, offset+int64(len(chunk))-1, total),
		},
		authorize:     false,
		checkRedirect: p.downloadCheckRedirect,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusAccepted {
		return nil
	}
	return oneDriveError("upload chunk", resp.StatusCode)
}

func (p *OneDriveProvider) FileExists(ctx context.Context, resourceType, filePath string) (bool, int64, error) {
	if err := oneDriveFilesOnly(resourceType); err != nil {
		return false, 0, err
	}
	resource, err := p.InspectResource(ctx, resourceType, filePath)
	if err == nil {
		return true, resource.Size, nil
	}
	if errors.Is(err, ErrNotFound) {
		return false, 0, nil
	}
	return false, 0, err
}

func (p *OneDriveProvider) DeleteFile(ctx context.Context, resourceType, filePath string) error {
	if err := oneDriveFilesOnly(resourceType); err != nil {
		return err
	}
	itemURL, err := p.itemURL(filePath)
	if err != nil {
		return err
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodDelete,
		url:       itemURL,
		authorize: true,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return oneDriveError("delete", resp.StatusCode)
}

func (p *OneDriveProvider) GetFileHash(ctx context.Context, resourceType, filePath string) (string, error) {
	if err := oneDriveFilesOnly(resourceType); err != nil {
		return "", err
	}
	res, err := p.InspectResource(ctx, resourceType, filePath)
	if err != nil {
		return "", err
	}
	if res.Hash == "" {
		return "", ErrChecksumNotAvailable
	}
	return res.Hash, nil
}

func (p *OneDriveProvider) CreateParentDirectories(ctx context.Context, resourceType, filePath string) error {
	if err := oneDriveFilesOnly(resourceType); err != nil {
		return err
	}
	return p.CreateDirectory(ctx, resourceType, path.Dir(filePath))
}

func (p *OneDriveProvider) CreateDirectory(ctx context.Context, resourceType, dirPath string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := oneDriveFilesOnly(resourceType); err != nil {
		return err
	}
	clean, err := oneDrivePath(dirPath)
	if err != nil || clean == "/" {
		return err
	}
	current := ""
	for _, component := range strings.Split(strings.TrimPrefix(clean, "/"), "/") {
		current += "/" + component
		if _, ok := p.confirmedDirectories.Load(current); ok {
			continue
		}
		resource, inspectErr := p.InspectResource(ctx, resourceType, current)
		if inspectErr == nil {
			if !resource.IsDir {
				return fmt.Errorf("onedrive path component %q is a file", current)
			}
			p.confirmedDirectories.Store(current, struct{}{})
			continue
		}
		if !errors.Is(inspectErr, ErrNotFound) {
			return inspectErr
		}
		parentURL, err := p.itemURL(path.Dir(current))
		if err != nil {
			return err
		}
		body, err := json.Marshal(map[string]any{"name": component, "folder": map[string]any{}, "@microsoft.graph.conflictBehavior": "fail"})
		if err != nil {
			return err
		}
		resp, err := p.doGraphRequest(ctx, graphRequestOptions{
			method:    http.MethodPost,
			url:       parentURL + "/children",
			body:      body,
			headers:   map[string]string{"Content-Type": "application/json"},
			authorize: true,
		})
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusConflict {
			resp.Body.Close()
			existing, err := p.InspectResource(ctx, resourceType, current)
			if err != nil {
				return err
			}
			if !existing.IsDir {
				return fmt.Errorf("onedrive path component %q is a file", current)
			}
			p.confirmedDirectories.Store(current, struct{}{})
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return oneDriveError("create directory", resp.StatusCode)
		}
		resp.Body.Close()
		p.confirmedDirectories.Store(current, struct{}{})
	}
	return nil
}

func (p *OneDriveProvider) RenameFile(ctx context.Context, resourceType, oldPath, newPath string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := oneDriveFilesOnly(resourceType); err != nil {
		return err
	}
	oldURL, err := p.itemURL(oldPath)
	if err != nil {
		return err
	}
	cleanNew, err := oneDrivePath(newPath)
	if err != nil {
		return err
	}
	cleanOld, err := oneDrivePath(oldPath)
	if err != nil {
		return err
	}
	payload := map[string]any{"name": path.Base(cleanNew)}
	if oldParent, newParent := path.Dir(cleanOld), path.Dir(cleanNew); oldParent != newParent {
		if err := p.CreateDirectory(ctx, resourceType, newParent); err != nil {
			return err
		}
		parentID, err := p.itemID(ctx, newParent)
		if err != nil {
			return err
		}
		payload["parentReference"] = map[string]string{"id": parentID}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodPatch,
		url:       oldURL,
		body:      body,
		headers:   map[string]string{"Content-Type": "application/json"},
		authorize: true,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return oneDriveError("rename", resp.StatusCode)
	}
	return nil
}

func (p *OneDriveProvider) ApplyMetadata(ctx context.Context, resourceType, filePath string, meta FileMetadata) error {
	if err := oneDriveFilesOnly(resourceType); err != nil {
		return err
	}
	if meta.ModifiedTime.IsZero() {
		return nil
	}
	itemURL, err := p.itemURL(filePath)
	if err != nil {
		return err
	}
	// Note: createdDateTime is intentionally omitted; we only preserve the
	// source's last-modified time. Graph will default createdDateTime to the
	// upload time.
	payload := map[string]any{
		"fileSystemInfo": map[string]string{
			"lastModifiedDateTime": meta.ModifiedTime.UTC().Format(time.RFC3339),
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodPatch,
		url:       itemURL,
		body:      body,
		headers:   map[string]string{"Content-Type": "application/json"},
		authorize: true,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return oneDriveError("apply metadata", resp.StatusCode)
	}
	return nil
}

func (p *OneDriveProvider) itemID(ctx context.Context, filePath string) (string, error) {
	itemURL, err := p.itemURL(filePath)
	if err != nil {
		return "", err
	}
	resp, err := p.doGraphRequest(ctx, graphRequestOptions{
		method:    http.MethodGet,
		url:       itemURL + "?$select=id",
		authorize: true,
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", oneDriveError("inspect parent", resp.StatusCode)
	}
	var item struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&item); err != nil {
		return "", fmt.Errorf("decode onedrive parent: %w", err)
	}
	if item.ID == "" {
		return "", errors.New("onedrive parent item did not return an ID")
	}
	return item.ID, nil
}

func (p *OneDriveProvider) VerificationMode() VerificationMode {
	if p == nil {
		return defaultProviderCatalogue.verificationMode("onedrive")
	}
	return p.catalogueTraits.verificationMode("onedrive")
}

func (p *OneDriveProvider) SupportsAtomicRename() bool {
	if p == nil {
		return defaultProviderCatalogue.supportsAtomicRename("onedrive")
	}
	return p.catalogueTraits.supportsAtomicRename("onedrive")
}

func isLocalTestingEndpoint(endpoint string) bool {
	return strings.HasPrefix(endpoint, "http://127.0.0.1") ||
		strings.HasPrefix(endpoint, "http://localhost") ||
		strings.HasPrefix(endpoint, "https://127.0.0.1") ||
		strings.HasPrefix(endpoint, "https://localhost")
}
