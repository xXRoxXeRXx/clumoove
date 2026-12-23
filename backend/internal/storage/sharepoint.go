package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode"
)

const (
	defaultMicrosoftGraphBase = "https://graph.microsoft.com/v1.0"
	sharePointURLPrefix       = "oauth://sharepoint/"
	maxSharePointIDLength     = 256
	maxSharePointSearchRunes  = 200
)

// ErrInvalidSharePointLibraryURL indicates that a SharePoint connection URL or
// library identifier does not match the strict oauth://sharepoint/<library-id>
// contract.
var ErrInvalidSharePointLibraryURL = errors.New("invalid sharepoint library connection URL")

// ErrInvalidSharePointSiteID indicates that a SharePoint site identifier is not
// a valid Graph-issued site identifier.
var ErrInvalidSharePointSiteID = errors.New("invalid sharepoint site identifier")

// SharePointSite describes a SharePoint site returned by Microsoft Graph search.
type SharePointSite struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Name        string `json:"name"`
	WebURL      string `json:"web_url"`
}

// SharePointLibrary describes a document library (Graph drive) on a SharePoint site.
type SharePointLibrary struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	WebURL        string `json:"web_url"`
	DriveType     string `json:"drive_type"`
	ConnectionURL string `json:"connection_url"`
}

// ValidateSharePointLibraryID validates a Graph-issued SharePoint document
// library (drive) identifier. Slashes, host syntax, traversal segments,
// whitespace, and oversized strings are rejected.
func ValidateSharePointLibraryID(id string) error {
	if id == "" || len(id) > maxSharePointIDLength {
		return ErrInvalidSharePointLibraryURL
	}
	if id == "." || id == ".." || strings.Contains(id, "..") {
		return ErrInvalidSharePointLibraryURL
	}
	hasAlphaNum := false
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
			hasAlphaNum = true
		case c == '-' || c == '_' || c == '!' || c == '.':
		default:
			return ErrInvalidSharePointLibraryURL
		}
	}
	if !hasAlphaNum {
		return ErrInvalidSharePointLibraryURL
	}
	return nil
}

// ValidateSharePointSiteID validates a Graph-issued SharePoint site identifier
// (such as "contoso.sharepoint.com,<site-guid>,<web-guid>" or "root").
func ValidateSharePointSiteID(id string) error {
	if id == "" || len(id) > maxSharePointIDLength {
		return ErrInvalidSharePointSiteID
	}
	if id == "." || id == ".." || strings.Contains(id, "..") {
		return ErrInvalidSharePointSiteID
	}
	hasAlphaNum := false
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
			hasAlphaNum = true
		case c == ',' || c == '.' || c == '-' || c == '_':
		default:
			return ErrInvalidSharePointSiteID
		}
	}
	if !hasAlphaNum {
		return ErrInvalidSharePointSiteID
	}
	return nil
}

// ParseSharePointLibraryURL validates rawURL against oauth://sharepoint/<library-id>
// and returns the extracted library identifier.
func ParseSharePointLibraryURL(rawURL string) (string, error) {
	if !strings.HasPrefix(rawURL, sharePointURLPrefix) {
		return "", ErrInvalidSharePointLibraryURL
	}
	libraryID := strings.TrimPrefix(rawURL, sharePointURLPrefix)
	if err := ValidateSharePointLibraryID(libraryID); err != nil {
		return "", err
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", ErrInvalidSharePointLibraryURL
	}
	if parsed.Scheme != "oauth" || parsed.Host != "sharepoint" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" ||
		parsed.Path != "/"+libraryID || (parsed.RawPath != "" && parsed.RawPath != "/"+libraryID) {
		return "", ErrInvalidSharePointLibraryURL
	}
	return libraryID, nil
}

// ValidateSharePointConnectionURL validates a SharePoint connection profile URL.
func ValidateSharePointConnectionURL(rawURL string) error {
	_, err := ParseSharePointLibraryURL(rawURL)
	return err
}

// SharePointProvider accesses a single SharePoint document library through
// Microsoft Graph (/v1.0/drives/{library-id}), reusing OneDriveProvider's
// centralized retry, hash fallback, skip rules, and file-manager operations.
type SharePointProvider struct {
	*OneDriveProvider
	libraryID string
}

var (
	_ StorageProvider         = (*SharePointProvider)(nil)
	_ RangeDownloader         = (*SharePointProvider)(nil)
	_ MetadataApplier         = (*SharePointProvider)(nil)
	_ ManagerConnector        = (*SharePointProvider)(nil)
	_ ManagerLister           = (*SharePointProvider)(nil)
	_ ManagerDownloader       = (*SharePointProvider)(nil)
	_ ManagerUploader         = (*SharePointProvider)(nil)
	_ ManagerCopier           = (*SharePointProvider)(nil)
	_ ManagerDirectoryCreator = (*SharePointProvider)(nil)
	_ ManagerPathResolver     = (*SharePointProvider)(nil)
	_ ManagerThumbnailer      = (*SharePointProvider)(nil)
)

// NewSharePointProvider constructs a SharePointProvider pinned to
// https://graph.microsoft.com/v1.0/drives/<library-id>.
func NewSharePointProvider(rawURL, token string) (*SharePointProvider, error) {
	if token == "" {
		return nil, fmt.Errorf("sharepoint provider requires an oauth token: %w", ErrAuth)
	}
	libraryID, err := ParseSharePointLibraryURL(rawURL)
	if err != nil {
		return nil, err
	}
	client := newFixedEndpointClient(providerHTTPOptions{
		BaseTransport: compactProviderTransport(),
		WrapTransport: newUserAgentTransport,
	})
	apiBase := defaultMicrosoftGraphBase + "/drives/" + url.PathEscape(libraryID)
	return newSharePointProvider(token, apiBase, libraryID, client), nil
}

func newSharePointProvider(token, apiBase, libraryID string, client *http.Client) *SharePointProvider {
	drive := newOneDriveProvider(token, apiBase, client)
	drive.documentLibrary = true
	return &SharePointProvider{OneDriveProvider: drive, libraryID: libraryID}
}

// NewSharePointTestProvider constructs a SharePointProvider targeting a local
// loopback httptest Graph endpoint for tests. Non-local endpoints are rejected.
func NewSharePointTestProvider(rawURL, token, graphBase string, client *http.Client) (*SharePointProvider, error) {
	if token == "" {
		return nil, fmt.Errorf("sharepoint provider requires an oauth token: %w", ErrAuth)
	}
	libraryID, err := ParseSharePointLibraryURL(rawURL)
	if err != nil {
		return nil, err
	}
	if !isOneDriveLocalTestingURL(graphBase) {
		return nil, fmt.Errorf("sharepoint test provider requires a local loopback endpoint")
	}
	if client == nil {
		client = &http.Client{}
	}
	apiBase := strings.TrimRight(graphBase, "/") + "/drives/" + url.PathEscape(libraryID)
	return newSharePointProvider(token, apiBase, libraryID, client), nil
}

// LibraryID returns the validated Graph drive identifier for this connection.
func (p *SharePointProvider) LibraryID() string {
	if p == nil {
		return ""
	}
	return p.libraryID
}

func (p *SharePointProvider) VerificationMode() VerificationMode {
	if p == nil || p.OneDriveProvider == nil {
		return defaultProviderCatalogue.verificationMode("sharepoint")
	}
	return p.catalogueTraits.verificationMode("sharepoint")
}

func (p *SharePointProvider) SupportsAtomicRename() bool {
	if p == nil || p.OneDriveProvider == nil {
		return defaultProviderCatalogue.supportsAtomicRename("sharepoint")
	}
	return p.catalogueTraits.supportsAtomicRename("sharepoint")
}

func sharePointFilesOnly(resourceType string) error {
	if resourceType != "" && resourceType != "files" {
		return ErrUnsupportedResourceType
	}
	return nil
}

func (p *SharePointProvider) GetDirectoryListing(ctx context.Context, resourceType, dirPath string) ([]CloudResource, error) {
	if err := sharePointFilesOnly(resourceType); err != nil {
		return nil, err
	}
	return p.OneDriveProvider.GetDirectoryListing(ctx, resourceType, dirPath)
}

func (p *SharePointProvider) InspectResource(ctx context.Context, resourceType, filePath string) (CloudResource, error) {
	if err := sharePointFilesOnly(resourceType); err != nil {
		return CloudResource{}, err
	}
	return p.OneDriveProvider.InspectResource(ctx, resourceType, filePath)
}

func (p *SharePointProvider) StreamDownload(ctx context.Context, resourceType, filePath string) (io.ReadCloser, error) {
	if err := sharePointFilesOnly(resourceType); err != nil {
		return nil, err
	}
	return p.OneDriveProvider.StreamDownload(ctx, resourceType, filePath)
}

// SharePointDiscoveryClient queries Microsoft Graph for SharePoint sites and
// their document libraries using only Graph-issued identifiers.
type SharePointDiscoveryClient struct {
	graphBase   string
	httpClient  *http.Client
	retryConfig graphRetryConfig
}

// NewSharePointDiscoveryClient returns a discovery client pinned to Microsoft Graph.
func NewSharePointDiscoveryClient() *SharePointDiscoveryClient {
	return &SharePointDiscoveryClient{
		graphBase: defaultMicrosoftGraphBase,
		httpClient: newFixedEndpointClient(providerHTTPOptions{
			BaseTransport: compactProviderTransport(),
			WrapTransport: newUserAgentTransport,
		}),
		retryConfig: defaultGraphRetryConfig(),
	}
}

// NewSharePointTestDiscoveryClient constructs a SharePointDiscoveryClient
// targeting a local loopback httptest Graph endpoint for tests.
func NewSharePointTestDiscoveryClient(graphBase string, client *http.Client) (*SharePointDiscoveryClient, error) {
	if !isOneDriveLocalTestingURL(graphBase) {
		return nil, fmt.Errorf("sharepoint test discovery client requires a local loopback endpoint")
	}
	if client == nil {
		client = &http.Client{}
	}
	return &SharePointDiscoveryClient{
		graphBase:   strings.TrimRight(graphBase, "/"),
		httpClient:  client,
		retryConfig: defaultGraphRetryConfig(),
	}, nil
}

// SearchSites searches accessible SharePoint sites through Microsoft Graph.
// An empty query lists accessible sites via search=*.
func (c *SharePointDiscoveryClient) SearchSites(ctx context.Context, accessToken, query string) ([]SharePointSite, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, fmt.Errorf("sharepoint site search requires an oauth token: %w", ErrAuth)
	}
	cleaned, err := sanitizeSharePointSearchQuery(query)
	if err != nil {
		return nil, err
	}
	if cleaned == "" {
		cleaned = "*"
	}

	reqURL := c.graphBase + "/sites?search=" + url.QueryEscape(cleaned) + "&$select=id,displayName,name,webUrl"
	resp, err := doGraphRequest(ctx, c.httpClient, accessToken, c.retryConfig, graphRequestOptions{
		method:    http.MethodGet,
		url:       reqURL,
		authorize: true,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, sharePointGraphError("search sites", resp.StatusCode)
	}

	var payload struct {
		Value []struct {
			ID          string `json:"id"`
			DisplayName string `json:"displayName"`
			Name        string `json:"name"`
			WebURL      string `json:"webUrl"`
		} `json:"value"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode sharepoint sites: %w", err)
	}

	sites := make([]SharePointSite, 0, len(payload.Value))
	for _, s := range payload.Value {
		if err := ValidateSharePointSiteID(s.ID); err != nil {
			continue
		}
		display := strings.TrimSpace(s.DisplayName)
		if display == "" {
			display = strings.TrimSpace(s.Name)
		}
		sites = append(sites, SharePointSite{
			ID:          s.ID,
			DisplayName: display,
			Name:        s.Name,
			WebURL:      s.WebURL,
		})
	}
	return sites, nil
}

// ListSiteLibraries lists the document libraries (Graph drives) for a validated
// Graph-issued SharePoint site identifier.
func (c *SharePointDiscoveryClient) ListSiteLibraries(ctx context.Context, accessToken, siteID string) ([]SharePointLibrary, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, fmt.Errorf("sharepoint library listing requires an oauth token: %w", ErrAuth)
	}
	if err := ValidateSharePointSiteID(siteID); err != nil {
		return nil, err
	}

	reqURL := c.graphBase + "/sites/" + url.PathEscape(siteID) + "/drives?$select=id,name,webUrl,driveType"
	resp, err := doGraphRequest(ctx, c.httpClient, accessToken, c.retryConfig, graphRequestOptions{
		method:    http.MethodGet,
		url:       reqURL,
		authorize: true,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, sharePointGraphError("list site libraries", resp.StatusCode)
	}

	var payload struct {
		Value []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			WebURL    string `json:"webUrl"`
			DriveType string `json:"driveType"`
		} `json:"value"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode sharepoint libraries: %w", err)
	}

	libraries := make([]SharePointLibrary, 0, len(payload.Value))
	for _, d := range payload.Value {
		if d.DriveType != "" && !strings.EqualFold(d.DriveType, "documentLibrary") {
			continue
		}
		if err := ValidateSharePointLibraryID(d.ID); err != nil {
			continue
		}
		libraries = append(libraries, SharePointLibrary{
			ID:            d.ID,
			Name:          d.Name,
			WebURL:        d.WebURL,
			DriveType:     d.DriveType,
			ConnectionURL: sharePointURLPrefix + d.ID,
		})
	}
	return libraries, nil
}

func sanitizeSharePointSearchQuery(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	count := 0
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			return "", errors.New("invalid sharepoint search query")
		}
		count++
		if count > maxSharePointSearchRunes {
			return "", errors.New("sharepoint search query too long")
		}
	}
	return trimmed, nil
}

func sharePointGraphError(operation string, status int) error {
	switch status {
	case http.StatusUnauthorized:
		return fmt.Errorf("sharepoint %s: %w", operation, ErrAuth)
	case http.StatusForbidden:
		return fmt.Errorf("sharepoint %s: %w", operation, ErrPermission)
	case http.StatusNotFound:
		return fmt.Errorf("sharepoint %s: %w", operation, ErrNotFound)
	default:
		return fmt.Errorf("sharepoint %s failed with status %d", operation, status)
	}
}
