package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"backend/internal/version"
)

const maxOAuthResponseBodyBytes int64 = 1 << 20

type ProviderConfig struct {
	AuthURL     string
	TokenURL    string
	UserInfoURL string
	Scopes      []string
}

// providerConfigs holds the static endpoints and scopes for each provider. Client
// identity (ID/secret) is loaded at runtime from instance_oauth_providers via a
// CredentialSource instance.
var providerConfigs = map[string]ProviderConfig{
	"dropbox": {
		AuthURL:     "https://www.dropbox.com/oauth2/authorize",
		TokenURL:    "https://api.dropboxapi.com/oauth2/token",
		UserInfoURL: "https://api.dropboxapi.com/2/users/get_current_account",
	},
	"google": {
		AuthURL:     "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:    "https://oauth2.googleapis.com/token",
		UserInfoURL: "https://www.googleapis.com/oauth2/v2/userinfo",
		Scopes: []string{
			"https://www.googleapis.com/auth/drive",
			"https://www.googleapis.com/auth/calendar",
			"https://www.googleapis.com/auth/contacts",
			"https://www.googleapis.com/auth/userinfo.email",
			"https://www.googleapis.com/auth/userinfo.profile",
		},
	},
	"onedrive": {
		AuthURL:     "https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
		TokenURL:    "https://login.microsoftonline.com/common/oauth2/v2.0/token",
		UserInfoURL: "https://graph.microsoft.com/v1.0/me?$select=displayName,mail,userPrincipalName,id",
		// Files.ReadWrite.All is required to access files shared with the user;
		// Files.ReadWrite alone is insufficient for remote OneDrive items.
		Scopes: []string{"openid", "profile", "offline_access", "User.Read", "Files.ReadWrite.All"},
	},
	"sharepoint": {
		AuthURL:     "https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
		TokenURL:    "https://login.microsoftonline.com/common/oauth2/v2.0/token",
		UserInfoURL: "https://graph.microsoft.com/v1.0/me?$select=displayName,mail,userPrincipalName,id",
		// Sites.ReadWrite.All is required to search SharePoint sites, list document
		// libraries, and read/write files inside a chosen library.
		Scopes: []string{"openid", "profile", "offline_access", "User.Read", "Files.ReadWrite.All", "Sites.ReadWrite.All"},
	},
	// HiDrive treats "admin,rw" as one comma-separated scope string.
	"hidrive": {
		AuthURL:     "https://my.hidrive.com/client/authorize",
		TokenURL:    "https://my.hidrive.com/oauth2/token",
		UserInfoURL: "https://api.hidrive.strato.com/2.1/user/me?fields=account,alias",
		Scopes:      []string{"admin,rw"},
	},
	// Box omits scope so Box uses all scopes configured in the Box Developer Console.
	"box": {
		AuthURL:     "https://account.box.com/api/oauth2/authorize",
		TokenURL:    "https://api.box.com/oauth2/token",
		UserInfoURL: "https://api.box.com/2.0/users/me",
	},
}

type userAgentTransport struct {
	base http.RoundTripper
}

func (t *userAgentTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	currentUA := req.Header.Get("User-Agent")
	if currentUA == "" || strings.HasPrefix(currentUA, "Go-http-client") {
		req = req.Clone(req.Context())
		req.Header.Set("User-Agent", version.UserAgent())
	}
	return t.base.RoundTrip(req)
}

func wrapOAuthHTTPClient(httpClient *http.Client) *http.Client {
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				IdleConnTimeout: 30 * time.Second,
				MaxIdleConns:    10,
			},
		}
	} else {
		copied := *httpClient
		httpClient = &copied
	}
	tr := httpClient.Transport
	if tr == nil {
		tr = http.DefaultTransport
	}
	httpClient.Transport = &userAgentTransport{base: tr}
	return httpClient
}

var providerNames = map[string]struct{}{
	"dropbox":    {},
	"google":     {},
	"onedrive":   {},
	"sharepoint": {},
	"hidrive":    {},
	"box":        {},
}

// IsProvider reports whether provider uses the shared OAuth credential lifecycle.
func IsProvider(provider string) bool {
	_, ok := providerNames[provider]
	return ok
}

func (s *CredentialSource) providerConfig(provider string) (ProviderConfig, bool) {
	if s != nil && s.configs != nil {
		cfg, ok := s.configs[provider]
		return cfg, ok
	}
	cfg, ok := providerConfigs[provider]
	return cfg, ok
}

func (s *CredentialSource) client() *http.Client {
	if s != nil && s.httpClient != nil {
		return s.httpClient
	}
	return wrapOAuthHTTPClient(nil)
}

// GetAuthURL builds the OAuth authorization redirect URL for provider.
func (s *CredentialSource) GetAuthURL(provider, redirectURI, state string) (string, error) {
	config, ok := s.providerConfig(provider)
	if !ok {
		return "", fmt.Errorf("unknown provider: %s", provider)
	}
	clientID, err := s.clientID(provider)
	if err != nil {
		return "", fmt.Errorf("client ID for %s is not configured", provider)
	}

	u, err := url.Parse(config.AuthURL)
	if err != nil {
		return "", err
	}

	q := u.Query()
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("state", state)
	if len(config.Scopes) > 0 {
		q.Set("scope", strings.Join(config.Scopes, " "))
	}
	// Request offline access for Google to receive a refresh_token.
	if provider == "google" {
		q.Set("access_type", "offline")
		q.Set("prompt", "consent") // force consent screen so refresh_token is always returned
	}
	// Request offline access for Dropbox to receive a refresh_token.
	if provider == "dropbox" {
		q.Set("token_access_type", "offline")
	}
	u.RawQuery = q.Encode()

	return u.String(), nil
}

type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

// ExchangeCode exchanges an authorization code for access and refresh tokens.
func (s *CredentialSource) ExchangeCode(ctx context.Context, provider, code, redirectURI string) (*TokenResponse, error) {
	config, ok := s.providerConfig(provider)
	if !ok {
		return nil, fmt.Errorf("unknown provider: %s", provider)
	}
	clientID, err := s.clientID(provider)
	if err != nil {
		return nil, fmt.Errorf("client ID for %s is not configured", provider)
	}
	clientSecret, err := s.clientSecret(provider)
	if err != nil {
		return nil, fmt.Errorf("client secret for %s is not configured", provider)
	}

	data := url.Values{}
	data.Set("code", code)
	data.Set("grant_type", "authorization_code")
	data.Set("client_id", clientID)
	data.Set("client_secret", clientSecret)
	data.Set("redirect_uri", redirectURI)

	req, err := http.NewRequestWithContext(ctx, "POST", config.TokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var errResp struct {
			Error            string `json:"error"`
			SubError         string `json:"suberror"`
			ErrorDescription string `json:"error_description"`
			ErrorCodes       []int  `json:"error_codes"`
		}
		_ = decodeOAuthResponse(resp.Body, &errResp)
		classified := ClassifyProviderError(provider, errResp.Error, errResp.SubError, errResp.ErrorDescription, errResp.ErrorCodes)
		return nil, &exchangeError{status: resp.StatusCode, sentinel: classified}
	}

	var tr TokenResponse
	if err := decodeOAuthResponse(resp.Body, &tr); err != nil {
		return nil, err
	}

	return &tr, nil
}

// GetUserInfo fetches the display name or account identifier for an access token.
func (s *CredentialSource) GetUserInfo(ctx context.Context, provider, token string) (string, error) {
	config, ok := s.providerConfig(provider)
	if !ok {
		return "OAuth User", nil
	}
	httpClient := s.client()

	switch provider {
	case "dropbox":
		req, err := http.NewRequestWithContext(ctx, "POST", config.UserInfoURL, strings.NewReader("null"))
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("failed to fetch user info: status %d", resp.StatusCode)
		}

		var info struct {
			Name struct {
				DisplayName string `json:"display_name"`
			} `json:"name"`
			Email string `json:"email"`
		}
		if err := decodeOAuthResponse(resp.Body, &info); err != nil {
			return "", err
		}

		if info.Name.DisplayName != "" {
			return info.Name.DisplayName, nil
		}
		return info.Email, nil
	case "google":
		req, err := http.NewRequestWithContext(ctx, "GET", config.UserInfoURL, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := httpClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("failed to fetch google user info: status %d", resp.StatusCode)
		}

		var info struct {
			Name  string `json:"name"`
			Email string `json:"email"`
		}
		if err := decodeOAuthResponse(resp.Body, &info); err != nil {
			return "", err
		}

		if info.Name != "" {
			return info.Name, nil
		}
		return info.Email, nil
	case "hidrive":
		req, err := http.NewRequestWithContext(ctx, "GET", config.UserInfoURL, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := httpClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("failed to fetch hidrive user info: status %d", resp.StatusCode)
		}

		var info struct {
			Account string `json:"account"`
			Alias   string `json:"alias"`
		}
		if err := decodeOAuthResponse(resp.Body, &info); err != nil {
			return "", err
		}

		if info.Alias != "" {
			return info.Alias, nil
		}
		if info.Account != "" {
			return info.Account, nil
		}
		return "HiDrive User", nil
	case "onedrive", "sharepoint":
		req, err := http.NewRequestWithContext(ctx, "GET", config.UserInfoURL, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := httpClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("failed to fetch %s user info: status %d", provider, resp.StatusCode)
		}
		var info struct {
			DisplayName       string `json:"displayName"`
			Mail              string `json:"mail"`
			UserPrincipalName string `json:"userPrincipalName"`
			ID                string `json:"id"`
		}
		if err := decodeOAuthResponse(resp.Body, &info); err != nil {
			return "", err
		}
		for _, value := range []string{info.DisplayName, info.Mail, info.UserPrincipalName, info.ID} {
			if value != "" {
				return value, nil
			}
		}
		if provider == "sharepoint" {
			return "SharePoint User", nil
		}
		return "OneDrive User", nil
	case "box":
		req, err := http.NewRequestWithContext(ctx, "GET", config.UserInfoURL, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := httpClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("failed to fetch box user info: status %d", resp.StatusCode)
		}

		var info struct {
			Name  string `json:"name"`
			Login string `json:"login"`
		}
		if err := decodeOAuthResponse(resp.Body, &info); err != nil {
			return "", err
		}

		if info.Name != "" {
			return info.Name, nil
		}
		if info.Login != "" {
			return info.Login, nil
		}
		return "Box User", nil
	default:
		return "OAuth User", nil
	}
}

// ErrRefreshTokenInvalid indicates that the OAuth provider rejected credentials
// needed to refresh a token. Callers must treat it as permanent, not retryable.
var ErrRefreshTokenInvalid = errors.New("oauth: refresh token invalid or revoked")

// ErrAdminConsentRequired indicates that a Microsoft 365 tenant requires an
// administrator to grant consent before the user can connect.
var ErrAdminConsentRequired = errors.New("oauth: administrator consent required")

// ErrAccountTypeNotAllowed indicates that the operator's Microsoft app
// registration does not allow the account type (for example, personal-only
// registration when signing in with a work or school account).
var ErrAccountTypeNotAllowed = errors.New("oauth: account type not allowed by app registration")

// exchangeError intentionally keeps provider error details out of Error(), so
// callers may log it safely without leaking raw provider text.
type exchangeError struct {
	status   int
	sentinel error
}

func (e *exchangeError) Error() string {
	return fmt.Sprintf("token exchange failed with status: %d", e.status)
}

func (e *exchangeError) Unwrap() error {
	return e.sentinel
}

func (e *exchangeError) HTTPStatus() int { return e.status }

// ClassifyProviderError inspects OAuth error parameters returned by a provider
// during authorization callback or token exchange and maps known Microsoft
// registration or admin-consent failures to typed sentinel errors. Raw provider
// text is only inspected here and never returned.
func ClassifyProviderError(provider, errCode, subError, errDescription string, errorCodes []int) error {
	if provider != "onedrive" && provider != "sharepoint" {
		return nil
	}

	// Check numeric Microsoft AADSTS error codes first (from token responses).
	for _, code := range errorCodes {
		if sentinel := classifyMicrosoftAADCode(code); sentinel != nil {
			return sentinel
		}
	}

	// Check AADSTS codes embedded in error_description (from authorization callbacks
	// or token responses).
	descUpper := strings.ToUpper(errDescription)
	if sentinel := classifyMicrosoftDescription(descUpper); sentinel != nil {
		return sentinel
	}

	lowerCode := strings.ToLower(strings.TrimSpace(errCode))
	lowerSub := strings.ToLower(strings.TrimSpace(subError))

	switch lowerCode {
	case "consent_required", "admin_consent_required":
		return ErrAdminConsentRequired
	case "unauthorized_client":
		return ErrAccountTypeNotAllowed
	}

	switch lowerSub {
	case "consent_required", "admin_consent_required":
		return ErrAdminConsentRequired
	}

	return nil
}

func classifyMicrosoftAADCode(code int) error {
	switch code {
	case 65001, 90094, 900941:
		return ErrAdminConsentRequired
	case 50020, 500200, 500207, 50194, 700016, 9002331:
		return ErrAccountTypeNotAllowed
	default:
		return nil
	}
}

func classifyMicrosoftDescription(descUpper string) error {
	for _, code := range []string{"AADSTS65001", "AADSTS90094", "AADSTS900941"} {
		if strings.Contains(descUpper, code) {
			return ErrAdminConsentRequired
		}
	}
	for _, code := range []string{"AADSTS50194", "AADSTS9002331", "AADSTS50020", "AADSTS500200", "AADSTS500207", "AADSTS700016"} {
		if strings.Contains(descUpper, code) {
			return ErrAccountTypeNotAllowed
		}
	}
	if strings.Contains(descUpper, "ADMIN CONSENT") ||
		strings.Contains(descUpper, "NEED ADMIN APPROVAL") ||
		strings.Contains(descUpper, "ADMINISTRATOR HAS NOT CONSENTED") {
		return ErrAdminConsentRequired
	}
	return nil
}

// refreshError intentionally keeps provider error details out of Error(), so
// callers may log it safely. Its internal code is used only for classification.
type refreshError struct {
	status int
	code   string
}

func (e *refreshError) Error() string {
	return fmt.Sprintf("token refresh failed with status: %d", e.status)
}

func (e *refreshError) Unwrap() error {
	if e.status == http.StatusUnauthorized || (e.status == http.StatusBadRequest && isInvalidRefreshCode(e.code)) {
		return ErrRefreshTokenInvalid
	}
	return nil
}

// ErrorKind supplies the stable observability category without exposing the
// provider's error code. Other HTTP failures fall through to HTTPStatus.
func (e *refreshError) ErrorKind() string {
	if errors.Is(e, ErrRefreshTokenInvalid) {
		return "authentication"
	}
	return ""
}

// HTTPStatus lets generic observability preserve the status-derived category
// for transient provider errors such as 429 and 5xx.
func (e *refreshError) HTTPStatus() int { return e.status }

func isInvalidRefreshCode(code string) bool {
	switch strings.ToLower(code) {
	case "invalid_grant", "invalid_client", "invalid_token", "unauthorized_client":
		return true
	default:
		return false
	}
}

// RefreshToken exchanges a refresh token for a new access (and possibly refresh) token.
// If the provider does not return a new refresh token (e.g. Google), the original
// refresh token is preserved in the returned TokenResponse.
func (s *CredentialSource) RefreshToken(ctx context.Context, provider, refreshToken string) (*TokenResponse, error) {
	config, ok := s.providerConfig(provider)
	if !ok {
		return nil, fmt.Errorf("unknown provider: %s", provider)
	}
	clientID, err := s.clientID(provider)
	if err != nil {
		return nil, fmt.Errorf("client ID for %s is not configured", provider)
	}
	clientSecret, err := s.clientSecret(provider)
	if err != nil {
		return nil, fmt.Errorf("client secret for %s is not configured", provider)
	}

	data := url.Values{}
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", refreshToken)
	data.Set("client_id", clientID)
	data.Set("client_secret", clientSecret)

	req, err := http.NewRequestWithContext(ctx, "POST", config.TokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// OAuth error bodies are controlled by an external provider and can include
		// credential hints. Do not surface their contents to callers, logs, or the
		// persisted migration status. Read only the standard error code to classify
		// an invalid refresh credential as permanent.
		var errResp struct {
			Error string `json:"error"`
		}
		// If the bounded decode fails, leave code empty and classify this as
		// retryable. A malformed or oversized provider error must not turn into a
		// terminal migration failure based on an untrusted response body.
		_ = decodeOAuthResponse(resp.Body, &errResp)
		return nil, &refreshError{status: resp.StatusCode, code: errResp.Error}
	}

	var tr TokenResponse
	if err := decodeOAuthResponse(resp.Body, &tr); err != nil {
		return nil, err
	}

	// Google and some providers don't return a new refresh_token on every refresh;
	// preserve the original so we can keep rotating.
	if tr.RefreshToken == "" {
		tr.RefreshToken = refreshToken
	}
	// Default expiry to 1 hour if provider didn't specify
	if tr.ExpiresIn == 0 {
		tr.ExpiresIn = 3600
	}

	return &tr, nil
}

func decodeOAuthResponse(body io.Reader, destination any) error {
	return json.NewDecoder(io.LimitReader(body, maxOAuthResponseBodyBytes)).Decode(destination)
}
