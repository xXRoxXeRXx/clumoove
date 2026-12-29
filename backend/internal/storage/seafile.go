package storage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

// SeafileProvider implements StorageProvider for Seafile Web API v2.1.
type SeafileProvider struct {
	catalogueTraits
	BaseURL    string
	Username   string
	Password   string
	Token      string
	HTTPClient *http.Client

	mu        sync.RWMutex
	repoCache map[string]string // maps repo name -> repo ID
}

// RetryAfterError indicates that a provider asked the caller to defer a retry.
// It intentionally contains only the server-provided delay, never credentials
// or response content.
type RetryAfterError struct {
	After time.Duration
}

func (e *RetryAfterError) Error() string {
	return fmt.Sprintf("provider rate limited request; retry after %s", e.After)
}

var seafileAccountTokens = struct {
	sync.Mutex
	tokens        map[string]string
	retryAfter    map[string]time.Time
	inFlightAuths map[string]chan struct{}
}{
	tokens:        make(map[string]string),
	retryAfter:    make(map[string]time.Time),
	inFlightAuths: make(map[string]chan struct{}),
}

type seafileRepo struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Mtime int64  `json:"mtime"`
}

type seafileDirItem struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	Mtime int64  `json:"mtime"`
}

const seafileResumableChunkSize int64 = 64 * 1024 * 1024

// newSeafileIssuedLinkHTTPClient is a seam for transport-level tests. It must
// retain newHTTPSIssuedLinkClient in production.
var newSeafileIssuedLinkHTTPClient = newHTTPSIssuedLinkClient

// newHTTPSIssuedLinkClient refuses plaintext links: a misconfigured Seafile
// server can issue http:// transfer URLs even when its API is served over TLS.
func newHTTPSIssuedLinkClient(rawURL string) (*http.Client, error) {
	link, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid seafile issued link")
	}
	if !strings.EqualFold(link.Scheme, "https") {
		return nil, fmt.Errorf("seafile server issued a non-HTTPS transfer link; set FILE_SERVER_ROOT to an https:// URL on the Seafile server")
	}
	return NewEgressStreamingHTTPClient(rawURL)
}

func wrapSeafileTransport(client *http.Client) {
	if client != nil {
		client.Transport = newUserAgentTransport(newRetryTransport(client.Transport, retryOptions{}))
	}
}

// NewSeafileProvider creates a new Seafile storage provider instance.
func NewSeafileProvider(urlStr, username, password string) (*SeafileProvider, error) {
	urlStr = strings.TrimRight(urlStr, "/")
	u, err := url.Parse(urlStr)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return nil, fmt.Errorf("seafile provider requires an absolute HTTPS URL")
	}

	if err := validateEgressURL(urlStr); err != nil {
		return nil, fmt.Errorf("invalid seafile server URL: %w", err)
	}

	client, err := NewEgressStreamingHTTPClient(urlStr)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP client for seafile: %w", err)
	}
	wrapSeafileTransport(client)

	return &SeafileProvider{
		BaseURL:    urlStr,
		Username:   username,
		Password:   password,
		HTTPClient: client,
		repoCache:  make(map[string]string),
	}, nil
}

func (p *SeafileProvider) Close() error {
	if p.HTTPClient != nil {
		p.HTTPClient.CloseIdleConnections()
	}
	return nil
}

// issuedLinkClient creates a separate, host-pinned client for a server-issued
// upload or download URL. Seafile deployments may put these links on a CDN or
// object-storage host, so reusing the base-server client would reject a valid
// alternate host. The new client retains the same per-connection SSRF checks.
func (p *SeafileProvider) issuedLinkClient(rawURL string) (*http.Client, bool, error) {
	link, err := url.Parse(rawURL)
	if err != nil || link.Hostname() == "" {
		return nil, false, fmt.Errorf("invalid seafile issued link")
	}
	base, err := url.Parse(p.BaseURL)
	if err != nil {
		return nil, false, fmt.Errorf("invalid seafile base URL: %w", err)
	}
	client, err := newSeafileIssuedLinkHTTPClient(rawURL)
	if err != nil {
		return nil, false, err
	}
	wrapSeafileTransport(client)
	return client, !sameHTTPEndpoint(base, link), nil
}

func sameHTTPEndpoint(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		httpPort(a) == httpPort(b)
}

func httpPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	if strings.EqualFold(u.Scheme, "http") {
		return "80"
	}
	return ""
}

func (p *SeafileProvider) invalidateToken() {
	p.mu.Lock()
	token := p.Token
	p.Token = ""
	p.mu.Unlock()

	if p.Username == "" || token == "" {
		return
	}
	key := p.accountTokenCacheKey()
	seafileAccountTokens.Lock()
	if seafileAccountTokens.tokens[key] == token {
		delete(seafileAccountTokens.tokens, key)
	}
	seafileAccountTokens.Unlock()
}

func (p *SeafileProvider) getToken(ctx context.Context) (string, error) {
	p.mu.RLock()
	if p.Token != "" {
		token := p.Token
		p.mu.RUnlock()
		return token, nil
	}
	p.mu.RUnlock()

	// If username is empty and password is provided, treat password as API token.
	if p.Username == "" && p.Password != "" {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.Token != "" {
			return p.Token, nil
		}
		p.Token = p.Password
		return p.Token, nil
	}
	key := p.accountTokenCacheKey()
	for {
		seafileAccountTokens.Lock()
		if token := seafileAccountTokens.tokens[key]; token != "" {
			seafileAccountTokens.Unlock()
			p.mu.Lock()
			p.Token = token
			p.mu.Unlock()
			return token, nil
		}
		if retryAt := seafileAccountTokens.retryAfter[key]; retryAt.After(time.Now()) {
			after := time.Until(retryAt)
			seafileAccountTokens.Unlock()
			return "", &RetryAfterError{After: after}
		}
		if wait := seafileAccountTokens.inFlightAuths[key]; wait != nil {
			seafileAccountTokens.Unlock()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-wait:
				continue
			}
		}
		wait := make(chan struct{})
		seafileAccountTokens.inFlightAuths[key] = wait
		seafileAccountTokens.Unlock()

		token, retryAfter, err := p.fetchAccountToken(ctx)

		seafileAccountTokens.Lock()
		if err == nil {
			seafileAccountTokens.tokens[key] = token
			delete(seafileAccountTokens.retryAfter, key)
		} else if retryAfter != nil {
			seafileAccountTokens.retryAfter[key] = time.Now().Add(retryAfter.After)
		}
		delete(seafileAccountTokens.inFlightAuths, key)
		close(wait)
		seafileAccountTokens.Unlock()

		if err != nil {
			return "", err
		}
		p.mu.Lock()
		p.Token = token
		p.mu.Unlock()
		return token, nil
	}
}

func (p *SeafileProvider) accountTokenCacheKey() string {
	key := sha256.Sum256([]byte(p.BaseURL + "\x00" + p.Username + "\x00" + p.Password))
	return string(key[:])
}

func (p *SeafileProvider) fetchAccountToken(ctx context.Context) (string, *RetryAfterError, error) {

	tokenURL := fmt.Sprintf("%s/api2/auth-token/", p.BaseURL)
	form := url.Values{}
	form.Set("username", p.Username)
	form.Set("password", p.Password)

	req, err := http.NewRequestWithContext(ctx, "POST", tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", nil, fmt.Errorf("failed to create auth request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("%w: seafile auth request failed", ErrAuth)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusBadRequest {
		return "", nil, fmt.Errorf("%w: invalid seafile credentials", ErrAuth)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		return "", retryAfter, retryAfter
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", nil, fmt.Errorf("seafile auth failed with status %d", resp.StatusCode)
	}

	var authResp struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&authResp); err != nil || authResp.Token == "" {
		return "", nil, fmt.Errorf("%w: failed to parse auth token response", ErrAuth)
	}

	return authResp.Token, nil, nil
}

func parseRetryAfter(value string, now time.Time) *RetryAfterError {
	after := time.Second
	if d, ok := parseRetryAfterHeader(value, now); ok && d > 0 {
		after = d
	}
	return &RetryAfterError{After: after}
}

func (p *SeafileProvider) newAuthRequest(ctx context.Context, method, reqURL string, body io.Reader) (*http.Request, error) {
	token, err := p.getToken(ctx)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, method, reqURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Token "+token)
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func (p *SeafileProvider) listRepos(ctx context.Context) ([]seafileRepo, error) {
	reqURL := fmt.Sprintf("%s/api2/repos/", p.BaseURL)
	req, err := p.newAuthRequest(ctx, "GET", reqURL, nil)
	if err != nil {
		return nil, err
	}

	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to list seafile repos: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		p.invalidateToken()
		return nil, ErrAuth
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("seafile list repos returned status %d", resp.StatusCode)
	}

	var repos []seafileRepo
	if err := json.NewDecoder(resp.Body).Decode(&repos); err != nil {
		return nil, fmt.Errorf("failed to decode seafile repos: %w", err)
	}

	p.mu.Lock()
	for _, repo := range repos {
		p.repoCache[repo.Name] = repo.ID
		p.repoCache[repo.ID] = repo.ID
	}
	p.mu.Unlock()

	return repos, nil
}

func (p *SeafileProvider) getDefaultRepo(ctx context.Context) (repoID string, repoName string, err error) {
	repos, err := p.listRepos(ctx)
	if err != nil {
		return "", "", err
	}

	for _, r := range repos {
		if r.Name == "My Library" || r.Name == "Meine Bibliothek" {
			return r.ID, r.Name, nil
		}
	}

	if len(repos) > 0 {
		return repos[0].ID, repos[0].Name, nil
	}

	reqURL := fmt.Sprintf("%s/api2/repos/", p.BaseURL)
	form := url.Values{}
	form.Set("name", "My Library")

	req, err := p.newAuthRequest(ctx, "POST", reqURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("failed to create default seafile library: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		p.invalidateToken()
		return "", "", ErrAuth
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", "", fmt.Errorf("seafile create default repo failed status %d", resp.StatusCode)
	}

	var created struct {
		RepoID string `json:"repo_id"`
		ID     string `json:"id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	repoID = created.RepoID
	if repoID == "" {
		repoID = created.ID
	}
	if repoID != "" {
		p.mu.Lock()
		p.repoCache["My Library"] = repoID
		p.repoCache[repoID] = repoID
		p.mu.Unlock()
		return repoID, "My Library", nil
	}

	return "", "", fmt.Errorf("failed to obtain ID for created default library")
}

func (p *SeafileProvider) resolveRepoAndPath(ctx context.Context, pth string) (repoID string, repoPath string, fullPath string, err error) {
	clean := strings.Trim(pth, "/")
	if clean == "" {
		return "", "", "/", nil
	}

	parts := strings.Split(clean, "/")
	targetRepo := parts[0]

	p.mu.RLock()
	cachedID, found := p.repoCache[targetRepo]
	p.mu.RUnlock()

	if found {
		relPath := "/" + strings.Join(parts[1:], "/")
		return cachedID, relPath, "/" + clean, nil
	}

	repos, err := p.listRepos(ctx)
	if err != nil {
		return "", "", "", err
	}

	for _, r := range repos {
		if r.Name == targetRepo || r.ID == targetRepo {
			relPath := "/" + strings.Join(parts[1:], "/")
			var fPath string
			if r.ID == targetRepo && r.Name != "" {
				parts[0] = r.Name
				fPath = "/" + strings.Join(parts, "/")
			} else {
				fPath = "/" + clean
			}
			return r.ID, relPath, fPath, nil
		}
	}

	defID, defName, err := p.getDefaultRepo(ctx)
	if err != nil {
		return "", "", "", err
	}

	repoPath = "/" + clean
	fullPath = "/" + defName + "/" + clean
	return defID, repoPath, fullPath, nil
}

func (p *SeafileProvider) Connect(ctx context.Context) (bool, error) {
	if _, err := p.getToken(ctx); err != nil {
		return false, err
	}
	if _, err := p.listRepos(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func (p *SeafileProvider) GetDirectoryListing(ctx context.Context, resourceType, dirPath string) ([]CloudResource, error) {
	if resourceType != "files" {
		return nil, ErrUnsupportedResourceType
	}

	repoID, repoPath, fullPath, err := p.resolveRepoAndPath(ctx, dirPath)
	if err != nil {
		return nil, err
	}

	if repoID == "" {
		repos, err := p.listRepos(ctx)
		if err != nil {
			return nil, err
		}
		var resources []CloudResource
		for _, repo := range repos {
			resources = append(resources, CloudResource{
				Path:         "/" + repo.Name,
				Name:         repo.Name,
				IsDir:        true,
				LastModified: time.Unix(repo.Mtime, 0),
			})
		}
		return resources, nil
	}

	reqURL := fmt.Sprintf("%s/api2/repos/%s/dir/?p=%s", p.BaseURL, repoID, url.QueryEscape(repoPath))
	req, err := p.newAuthRequest(ctx, "GET", reqURL, nil)
	if err != nil {
		return nil, err
	}

	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to list seafile directory: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		p.invalidateToken()
		return nil, ErrAuth
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("seafile list dir returned status %d", resp.StatusCode)
	}

	var items []seafileDirItem
	if err := json.NewDecoder(resp.Body).Decode(&items); err != nil {
		return nil, fmt.Errorf("failed to decode seafile directory listing: %w", err)
	}

	cleanDir := strings.TrimRight(fullPath, "/")
	var resources []CloudResource
	for _, item := range items {
		itemPath := cleanDir + "/" + item.Name
		if !strings.HasPrefix(itemPath, "/") {
			itemPath = "/" + itemPath
		}

		cr := CloudResource{
			Path:         itemPath,
			Name:         item.Name,
			Size:         item.Size,
			IsDir:        item.Type == "dir",
			LastModified: time.Unix(item.Mtime, 0),
		}
		resources = append(resources, cr)
	}

	return resources, nil
}

func (p *SeafileProvider) InspectResource(ctx context.Context, resourceType, pth string) (CloudResource, error) {
	if resourceType != "files" {
		return CloudResource{}, ErrUnsupportedResourceType
	}

	clean := strings.Trim(pth, "/")
	if clean == "" {
		return CloudResource{Path: "/", Name: "", IsDir: true}, nil
	}

	repoID, repoPath, fullPath, err := p.resolveRepoAndPath(ctx, pth)
	if err != nil {
		return CloudResource{}, err
	}

	if repoPath == "/" {
		repos, err := p.listRepos(ctx)
		if err != nil {
			return CloudResource{}, err
		}
		for _, repo := range repos {
			if repo.ID == repoID {
				return CloudResource{
					Path:         "/" + repo.Name,
					Name:         repo.Name,
					IsDir:        true,
					LastModified: time.Unix(repo.Mtime, 0),
				}, nil
			}
		}
		return CloudResource{}, ErrNotFound
	}

	parentPath := path.Dir(fullPath)
	items, err := p.GetDirectoryListing(ctx, resourceType, parentPath)
	if err != nil {
		return CloudResource{}, err
	}

	baseName := path.Base(fullPath)
	for _, item := range items {
		if item.Name == baseName {
			return item, nil
		}
	}

	return CloudResource{}, ErrNotFound
}

func (p *SeafileProvider) StreamDownload(ctx context.Context, resourceType, filePath string) (io.ReadCloser, error) {
	if resourceType != "files" {
		return nil, ErrUnsupportedResourceType
	}

	repoID, repoPath, _, err := p.resolveRepoAndPath(ctx, filePath)
	if err != nil {
		return nil, err
	}

	reqURL := fmt.Sprintf("%s/api2/repos/%s/file/?p=%s&reuse=1", p.BaseURL, repoID, url.QueryEscape(repoPath))
	req, err := p.newAuthRequest(ctx, "GET", reqURL, nil)
	if err != nil {
		return nil, err
	}

	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to get seafile download link: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		p.invalidateToken()
		return nil, ErrAuth
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("seafile download link request status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read download link response: %w", err)
	}

	downloadURL := strings.Trim(string(bodyBytes), `"`)
	linkClient, _, err := p.issuedLinkClient(downloadURL)
	if err != nil {
		return nil, fmt.Errorf("seafile download URL failed egress check: %w", err)
	}
	defer linkClient.CloseIdleConnections()

	downloadReq, err := http.NewRequestWithContext(ctx, "GET", downloadURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create download stream request: %w", err)
	}

	dlResp, err := linkClient.Do(downloadReq)
	if err != nil {
		return nil, fmt.Errorf("failed to execute seafile download stream: %w", err)
	}

	if dlResp.StatusCode != http.StatusOK {
		dlResp.Body.Close()
		return nil, fmt.Errorf("seafile download stream status %d", dlResp.StatusCode)
	}

	return dlResp.Body, nil
}

// StreamDownloadRange implements RangeDownloader for SeafileProvider.
func (p *SeafileProvider) StreamDownloadRange(ctx context.Context, resourceType, filePath string, offset, length int64) (io.ReadCloser, error) {
	if resourceType != "files" {
		return nil, ErrUnsupportedResourceType
	}
	rangeHeader, err := FormatByteRangeHeader(offset, length)
	if err != nil {
		return nil, err
	}
	repoID, repoPath, _, err := p.resolveRepoAndPath(ctx, filePath)
	if err != nil {
		return nil, err
	}

	reqURL := fmt.Sprintf("%s/api2/repos/%s/file/?p=%s&reuse=1", p.BaseURL, repoID, url.QueryEscape(repoPath))
	req, err := p.newAuthRequest(ctx, "GET", reqURL, nil)
	if err != nil {
		return nil, err
	}

	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to get seafile download link: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		p.invalidateToken()
		return nil, ErrAuth
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("seafile download link request status %d", resp.StatusCode)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read download link response: %w", err)
	}

	downloadURL := strings.Trim(string(bodyBytes), `"`)
	linkClient, _, err := p.issuedLinkClient(downloadURL)
	if err != nil {
		return nil, fmt.Errorf("seafile download URL failed egress check: %w", err)
	}

	downloadReq, err := http.NewRequestWithContext(ctx, "GET", downloadURL, nil)
	if err != nil {
		linkClient.CloseIdleConnections()
		return nil, fmt.Errorf("failed to create download stream request: %w", err)
	}
	downloadReq.Header.Set("Range", rangeHeader)

	dlResp, err := linkClient.Do(downloadReq)
	if err != nil {
		linkClient.CloseIdleConnections()
		return nil, fmt.Errorf("failed to execute seafile download stream: %w", err)
	}

	return ValidateHTTPRangeResponse(dlResp, offset, length)
}

func (p *SeafileProvider) StreamUpload(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64) error {
	if resourceType != "files" {
		return ErrUnsupportedResourceType
	}

	repoID, repoPath, _, err := p.resolveRepoAndPath(ctx, filePath)
	if err != nil {
		return err
	}

	parentDir := path.Dir(repoPath)
	if parentDir == "." || parentDir == "" {
		parentDir = "/"
	}
	fileName := path.Base(repoPath)

	reqURL := fmt.Sprintf("%s/api2/repos/%s/upload-link/?p=%s", p.BaseURL, repoID, url.QueryEscape(parentDir))
	req, err := p.newAuthRequest(ctx, "GET", reqURL, nil)
	if err != nil {
		return err
	}

	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to get seafile upload link: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		p.invalidateToken()
		return ErrAuth
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("seafile get upload link status %d", resp.StatusCode)
	}

	linkBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read upload link: %w", err)
	}
	uploadURL := strings.Trim(string(linkBytes), `"`)
	linkClient, crossOrigin, err := p.issuedLinkClient(uploadURL)
	if err != nil {
		return fmt.Errorf("seafile upload URL failed egress check: %w", err)
	}
	defer linkClient.CloseIdleConnections()

	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)

	go func() {
		var writeErr error
		defer func() {
			_ = writer.Close()
			pw.CloseWithError(writeErr)
		}()

		if err := writer.WriteField("parent_dir", parentDir); err != nil {
			writeErr = err
			return
		}
		if err := writer.WriteField("replace", "1"); err != nil {
			writeErr = err
			return
		}

		part, err := writer.CreateFormFile("file", fileName)
		if err != nil {
			writeErr = err
			return
		}

		if _, err := io.Copy(part, stream); err != nil {
			writeErr = err
			return
		}
	}()

	uploadReq, err := http.NewRequestWithContext(ctx, "POST", uploadURL, pr)
	if err != nil {
		_ = pr.Close()
		return fmt.Errorf("failed to create upload request: %w", err)
	}
	uploadReq.Header.Set("Content-Type", writer.FormDataContentType())

	if !crossOrigin {
		token, _ := p.getToken(ctx)
		if token != "" {
			uploadReq.Header.Set("Authorization", "Token "+token)
		}
	}

	upResp, err := linkClient.Do(uploadReq)
	if err != nil {
		_ = pr.Close()
		return fmt.Errorf("failed to execute seafile upload: %w", err)
	}
	defer upResp.Body.Close()

	if upResp.StatusCode == http.StatusUnauthorized || upResp.StatusCode == http.StatusForbidden {
		p.invalidateToken()
		return ErrAuth
	}

	if upResp.StatusCode != http.StatusOK && upResp.StatusCode != http.StatusCreated {
		return fmt.Errorf("seafile upload failed with status %d", upResp.StatusCode)
	}

	return nil
}

var _ ChunkedUploadResumer = (*SeafileProvider)(nil)

// ResumesChunkedUploads is true because the server keeps partial uploads by path.
func (p *SeafileProvider) ResumesChunkedUploads() bool { return true }

func (p *SeafileProvider) StreamUploadChunked(ctx context.Context, resourceType, filePath string, stream io.Reader, size int64, progressChan chan<- int64) error {
	if resourceType != "files" {
		return ErrUnsupportedResourceType
	}

	repoID, repoPath, _, err := p.resolveRepoAndPath(ctx, filePath)
	if err != nil {
		return err
	}
	parentDir := path.Dir(repoPath)
	if parentDir == "." || parentDir == "" {
		parentDir = "/"
	}
	fileName := path.Base(repoPath)

	// Seafile's resumable-upload support is optional. Probe it before consuming
	// the source stream so older servers retain the ordinary upload path.
	statusURL := fmt.Sprintf("%s/api/v2.1/repos/%s/file-uploaded-bytes/?parent_dir=%s&file_name=%s", p.BaseURL, repoID, url.QueryEscape(parentDir), url.QueryEscape(fileName))
	statusReq, err := p.newAuthRequest(ctx, http.MethodGet, statusURL, nil)
	if err != nil {
		return err
	}
	statusResp, err := p.HTTPClient.Do(statusReq)
	if err != nil {
		return fmt.Errorf("failed to check seafile resumable upload support: %w", err)
	}
	var uploaded struct {
		UploadedBytes int64 `json:"uploadedBytes"`
	}
	supportsResumable := statusResp.StatusCode == http.StatusOK && strings.EqualFold(statusResp.Header.Get("Accept-Ranges"), "bytes")
	if supportsResumable {
		err = json.NewDecoder(statusResp.Body).Decode(&uploaded)
	}
	statusResp.Body.Close()
	if err != nil {
		return fmt.Errorf("failed to decode seafile uploaded bytes: %w", err)
	}
	if !supportsResumable {
		return p.StreamUpload(ctx, resourceType, filePath, &ProgressReader{Reader: stream, ProgressChan: progressChan}, size)
	}
	if uploaded.UploadedBytes < 0 || uploaded.UploadedBytes > size {
		return fmt.Errorf("seafile returned invalid resumable upload offset")
	}
	if uploaded.UploadedBytes > 0 {
		// Source streams are not generally seekable, so resuming requires
		// linearly consuming the already-uploaded prefix before continuing.
		if _, err := io.CopyN(io.Discard, stream, uploaded.UploadedBytes); err != nil {
			return fmt.Errorf("failed to advance source stream for seafile resumable upload: %w", err)
		}
	}

	linkURL := fmt.Sprintf("%s/api2/repos/%s/upload-link/?p=%s", p.BaseURL, repoID, url.QueryEscape(parentDir))
	linkReq, err := p.newAuthRequest(ctx, http.MethodGet, linkURL, nil)
	if err != nil {
		return err
	}
	linkResp, err := p.HTTPClient.Do(linkReq)
	if err != nil {
		return fmt.Errorf("failed to get seafile upload link: %w", err)
	}
	if linkResp.StatusCode == http.StatusUnauthorized || linkResp.StatusCode == http.StatusForbidden {
		linkResp.Body.Close()
		p.invalidateToken()
		return ErrAuth
	}
	if linkResp.StatusCode != http.StatusOK {
		linkResp.Body.Close()
		return fmt.Errorf("seafile get upload link status %d", linkResp.StatusCode)
	}
	linkBytes, err := io.ReadAll(linkResp.Body)
	linkResp.Body.Close()
	if err != nil {
		return fmt.Errorf("failed to read upload link: %w", err)
	}
	uploadURL := strings.Trim(string(linkBytes), `"`)
	linkClient, crossOrigin, err := p.issuedLinkClient(uploadURL)
	if err != nil {
		return fmt.Errorf("seafile upload URL failed egress check: %w", err)
	}
	defer linkClient.CloseIdleConnections()

	for offset := uploaded.UploadedBytes; offset < size; {
		chunkSize := min(seafileResumableChunkSize, size-offset)
		if err := p.uploadResumableChunk(ctx, linkClient, !crossOrigin, uploadURL, parentDir, fileName, stream, offset, chunkSize, size, progressChan); err != nil {
			return err
		}
		offset += chunkSize
	}
	return nil
}

func (p *SeafileProvider) uploadResumableChunk(ctx context.Context, client *http.Client, authorize bool, uploadURL, parentDir, fileName string, stream io.Reader, offset, chunkSize, totalSize int64, progressChan chan<- int64) error {
	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)
	go func() {
		var writeErr error
		defer func() {
			_ = writer.Close()
			_ = pw.CloseWithError(writeErr)
		}()
		if err := writer.WriteField("parent_dir", parentDir); err != nil {
			writeErr = err
			return
		}
		if err := writer.WriteField("replace", "1"); err != nil {
			writeErr = err
			return
		}
		part, err := writer.CreateFormFile("file", fileName)
		if err != nil {
			writeErr = err
			return
		}
		_, writeErr = io.Copy(part, &ProgressReader{Reader: io.LimitReader(stream, chunkSize), ProgressChan: progressChan})
	}()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uploadURL, pr)
	if err != nil {
		_ = pr.Close()
		return fmt.Errorf("failed to create seafile resumable upload request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+chunkSize-1, totalSize))
	req.Header.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fileName))
	if authorize {
		if token, _ := p.getToken(ctx); token != "" {
			req.Header.Set("Authorization", "Token "+token)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		_ = pr.Close()
		return fmt.Errorf("failed to execute seafile resumable upload: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		p.invalidateToken()
		return ErrAuth
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("seafile resumable upload failed with status %d", resp.StatusCode)
	}
	return nil
}

func (p *SeafileProvider) FileExists(ctx context.Context, resourceType, filePath string) (bool, int64, error) {
	res, err := p.InspectResource(ctx, resourceType, filePath)
	if err != nil {
		if err == ErrNotFound {
			return false, 0, nil
		}
		return false, 0, err
	}
	return !res.IsDir, res.Size, nil
}

func (p *SeafileProvider) DeleteFile(ctx context.Context, resourceType, filePath string) error {
	if resourceType != "files" {
		return ErrUnsupportedResourceType
	}

	repoID, repoPath, _, err := p.resolveRepoAndPath(ctx, filePath)
	if err != nil {
		if err == ErrNotFound {
			return nil
		}
		return err
	}

	reqURL := fmt.Sprintf("%s/api2/repos/%s/file/?p=%s", p.BaseURL, repoID, url.QueryEscape(repoPath))
	req, err := p.newAuthRequest(ctx, "DELETE", reqURL, nil)
	if err != nil {
		return err
	}

	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to delete seafile item: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		p.invalidateToken()
		return ErrAuth
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("seafile delete item status %d", resp.StatusCode)
	}

	return nil
}

func (p *SeafileProvider) CreateDirectory(ctx context.Context, resourceType, dirPath string) error {
	if resourceType != "files" {
		return ErrUnsupportedResourceType
	}

	clean := strings.Trim(dirPath, "/")
	if clean == "" {
		return nil
	}

	parts := strings.Split(clean, "/")
	topName := parts[0]

	p.mu.RLock()
	cachedID, found := p.repoCache[topName]
	p.mu.RUnlock()

	var repoID string
	if found {
		repoID = cachedID
	} else {
		repos, err := p.listRepos(ctx)
		if err != nil {
			return err
		}
		for _, r := range repos {
			if r.Name == topName || r.ID == topName {
				repoID = r.ID
				break
			}
		}
	}

	if repoID == "" {
		if len(parts) == 1 {
			reqURL := fmt.Sprintf("%s/api2/repos/", p.BaseURL)
			form := url.Values{}
			form.Set("name", topName)

			req, err := p.newAuthRequest(ctx, "POST", reqURL, strings.NewReader(form.Encode()))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

			resp, err := p.HTTPClient.Do(req)
			if err != nil {
				return fmt.Errorf("failed to create seafile library: %w", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				p.invalidateToken()
				return ErrAuth
			}

			if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
				return fmt.Errorf("seafile create repo failed status %d", resp.StatusCode)
			}

			var created struct {
				RepoID string `json:"repo_id"`
				ID     string `json:"id"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&created)
			if created.RepoID != "" {
				repoID = created.RepoID
			} else {
				repoID = created.ID
			}
			if repoID != "" {
				p.mu.Lock()
				p.repoCache[topName] = repoID
				p.repoCache[repoID] = repoID
				p.mu.Unlock()
			}
			return nil
		}

		defID, _, err := p.getDefaultRepo(ctx)
		if err != nil {
			return err
		}
		repoID = defID
	}

	if len(parts) == 1 && repoID != "" {
		return nil
	}

	_, repoPath, _, err := p.resolveRepoAndPath(ctx, dirPath)
	if err != nil {
		return err
	}

	reqURL := fmt.Sprintf("%s/api2/repos/%s/dir/?p=%s", p.BaseURL, repoID, url.QueryEscape(repoPath))
	form := url.Values{}
	form.Set("operation", "mkdir")
	form.Set("create_parents", "true")

	req, err := p.newAuthRequest(ctx, "POST", reqURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to create seafile directory: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		p.invalidateToken()
		return ErrAuth
	}

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("seafile mkdir status %d", resp.StatusCode)
	}

	return nil
}

func (p *SeafileProvider) CreateParentDirectories(ctx context.Context, resourceType, filePath string) error {
	_, _, fullPath, err := p.resolveRepoAndPath(ctx, filePath)
	if err != nil {
		return err
	}

	parentDir := path.Dir(fullPath)
	if parentDir == "." || parentDir == "/" || parentDir == "" {
		return nil
	}
	return p.CreateDirectory(ctx, resourceType, parentDir)
}

func (p *SeafileProvider) RenameFile(ctx context.Context, resourceType, oldPath, newPath string) error {
	if resourceType != "files" {
		return ErrUnsupportedResourceType
	}

	sourceRepoID, sourceRepoPath, _, err := p.resolveRepoAndPath(ctx, oldPath)
	if err != nil {
		return err
	}
	destinationRepoID, destinationRepoPath, _, err := p.resolveRepoAndPath(ctx, newPath)
	if err != nil {
		return err
	}
	if sourceRepoID == "" || destinationRepoID == "" {
		return ErrManagerInvalidDestination
	}

	form := url.Values{}
	if sourceRepoID == destinationRepoID && path.Dir(sourceRepoPath) == path.Dir(destinationRepoPath) {
		form.Set("operation", "rename")
		form.Set("newname", path.Base(destinationRepoPath))
		return p.seafileFileOperation(ctx, sourceRepoID, sourceRepoPath, form)
	}

	// Seafile's native move keeps the source name. When the manager requests a
	// different final name, rename only after the move completes.
	form.Set("operation", "move")
	form.Set("dst_repo", destinationRepoID)
	form.Set("dst_dir", path.Dir(destinationRepoPath))
	if err := p.seafileFileOperation(ctx, sourceRepoID, sourceRepoPath, form); err != nil {
		return err
	}
	if path.Base(sourceRepoPath) == path.Base(destinationRepoPath) {
		return nil
	}

	movedPath := path.Join(path.Dir(destinationRepoPath), path.Base(sourceRepoPath))
	rename := url.Values{}
	rename.Set("operation", "rename")
	rename.Set("newname", path.Base(destinationRepoPath))
	if err := p.seafileFileOperation(ctx, destinationRepoID, movedPath, rename); err == nil {
		return nil
	}

	// The failed rename leaves a moved source. Attempt to restore its original
	// location, but never expose provider error details through the manager API.
	rollback := url.Values{}
	rollback.Set("operation", "move")
	rollback.Set("dst_repo", sourceRepoID)
	rollback.Set("dst_dir", path.Dir(sourceRepoPath))
	_ = p.seafileFileOperation(ctx, destinationRepoID, movedPath, rollback)
	return ErrManagerPartial
}

func (p *SeafileProvider) seafileFileOperation(ctx context.Context, repoID, repoPath string, form url.Values) error {
	var lastStatus int
	for _, endpoint := range []string{"file", "dir"} {
		reqURL := fmt.Sprintf("%s/api2/repos/%s/%s/?p=%s", p.BaseURL, repoID, endpoint, url.QueryEscape(repoPath))
		req, err := p.newAuthRequest(ctx, "POST", reqURL, strings.NewReader(form.Encode()))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, err := p.HTTPClient.Do(req)
		if err != nil {
			return fmt.Errorf("failed to rename seafile file: %w", err)
		}
		lastStatus = resp.StatusCode

		if resp.StatusCode == http.StatusOK {
			resp.Body.Close()
			return nil
		}
		if resp.StatusCode == http.StatusConflict {
			resp.Body.Close()
			return ErrManagerConflict
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			resp.Body.Close()
			p.invalidateToken()
			return ErrAuth
		}
		// If /file/ failed with 400 or 404, try /dir/ in case the target is a directory.
		if endpoint == "file" && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusNotFound) {
			resp.Body.Close()
			continue
		}
		if resp.StatusCode == http.StatusNotFound {
			resp.Body.Close()
			return ErrNotFound
		}
		resp.Body.Close()
		return fmt.Errorf("seafile rename or move file status %d", resp.StatusCode)
	}

	if lastStatus == http.StatusNotFound {
		return ErrNotFound
	}
	return fmt.Errorf("seafile rename or move file status %d", lastStatus)
}

func (p *SeafileProvider) GetFileHash(ctx context.Context, resourceType, filePath string) (string, error) {
	if resourceType != "files" {
		return "", ErrUnsupportedResourceType
	}
	return "", ErrChecksumNotAvailable
}

func (p *SeafileProvider) SupportsAtomicRename() bool {
	if p == nil {
		return defaultProviderCatalogue.supportsAtomicRename("seafile")
	}
	return p.catalogueTraits.supportsAtomicRename("seafile")
}

func (p *SeafileProvider) VerificationMode() VerificationMode {
	if p == nil {
		return defaultProviderCatalogue.verificationMode("seafile")
	}
	return p.catalogueTraits.verificationMode("seafile")
}
