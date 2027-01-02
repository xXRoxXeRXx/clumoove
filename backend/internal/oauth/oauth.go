package oauth

import (
	"context"
	"encoding/base64"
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
	"gmail": {
		AuthURL:     "https://accounts.google.com/o/oauth2/v2/auth",
		TokenURL:    "https://oauth2.googleapis.com/token",
		UserInfoURL: "https://www.googleapis.com/oauth2/v2/userinfo",
		Scopes: []string{
			"https://mail.google.com/",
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
	"outlook": {
		AuthURL:  "https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
		TokenURL: "https://login.microsoftonline.com/common/oauth2/v2.0/token",
		// Microsoft access tokens are scoped to a single resource: a token for
		// Exchange Online IMAP cannot call Microsoft Graph, so UserInfoURL is
		// intentionally empty and the mailbox address is read from id_token.
		Scopes: []string{"openid", "email", "offline_access", "https://outlook.office.com/IMAP.AccessAsUser.All"},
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
	"gmail":      {},
	"onedrive":   {},
	"sharepoint": {},
	"outlook":    {},
	"hidrive":    {},
	"box":        {},
}

// IsProvider reports whether provider uses the shared OAuth credential lifecycle.
func IsProvider(provider string) bool {
	_, ok := providerNames[provider]
	return ok
}

// UsesOAuth reports whether a specific connection uses OAuth credentials rather
// than a password or app password. Providers that only support OAuth always
// return true; dual-mode providers such as "gmail" use OAuth when their URL is
// oauth://<provider> and password auth otherwise.
func UsesOAuth(provider, rawURL string) bool {
	if !IsProvider(provider) {
		return false
	}
	if provider == "gmail" {
		return strings.EqualFold(strings.TrimSpace(rawURL), "oauth://gmail")
	}
	return true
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

// oneDriveOutlookScopes are optional read-only Microsoft Graph permissions
// requested only when the user explicitly opts in to Outlook calendars/contacts.
var oneDriveOutlookScopes = []string{"Calendars.Read", "Contacts.Read"}

// AuthURLOption customizes the authorization URL generated by GetAuthURL.
type AuthURLOption func(*authURLOptions)

type authURLOptions struct {
	includeOutlookScopes bool
}

// WithOutlookScopes requests read-only Outlook calendar and contact permissions
// (Calendars.Read, Contacts.Read) when connecting OneDrive. Ignored for other providers.
func WithOutlookScopes(include bool) AuthURLOption {
	return func(o *authURLOptions) {
		o.includeOutlookScopes = include
	}
}

// GetAuthURL builds the OAuth authorization redirect URL for provider.
func (s *CredentialSource) GetAuthURL(provider, redirectURI, state string, opts ...AuthURLOption) (string, error) {
	config, ok := s.providerConfig(provider)
	if !ok {
		return "", fmt.Errorf("unknown provider: %s", provider)
	}
	clientID, err := s.clientID(provider)
	if err != nil {
		return "", fmt.Errorf("client ID for %s is not configured", provider)
	}

	var options authURLOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}

	u, err := url.Parse(config.AuthURL)
	if err != nil {
		return "", err
	}

	scopes := config.Scopes
	if provider == "onedrive" && options.includeOutlookScopes {
		scopes = append(append([]string(nil), config.Scopes...), oneDriveOutlookScopes...)
	}

	q := u.Query()
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("state", state)
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	// Request offline access for Google and Gmail to receive a refresh_token.
	if provider == "google" || provider == "gmail" {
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
	Scope        string `json:"scope"`
	IDToken      string `json:"id_token"`
}

// ParseScopes splits a space-delimited OAuth scope string into deduplicated scope names.
func ParseScopes(raw string) []string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, scope := range fields {
		if _, dup := seen[scope]; dup {
			continue
		}
		seen[scope] = struct{}{}
		out = append(out, scope)
	}
	return out
}

// GrantedScopes returns the deduplicated list of OAuth scopes granted by the provider.
func (t *TokenResponse) GrantedScopes() []string {
	if t == nil {
		return nil
	}
	return ParseScopes(t.Scope)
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

	tr, status, body, err := s.requestToken(ctx, provider, config.TokenURL, data)
	if err != nil {
		return nil, err
	}
	if tr == nil {
		classified := ClassifyProviderError(provider, body.Error, body.SubError, body.ErrorDescription, body.ErrorCodes)
		return nil, &exchangeError{status: status, sentinel: classified}
	}
	return tr, nil
}

// tokenErrorBody holds the token endpoint error fields used for classification.
// It is controlled by the provider and must never reach callers or logs.
type tokenErrorBody struct {
	Error            string `json:"error"`
	SubError         string `json:"suberror"`
	ErrorDescription string `json:"error_description"`
	ErrorCodes       []int  `json:"error_codes"`
}

// requestToken posts data to the token endpoint. A nil TokenResponse with a nil
// error means the provider rejected the request with the returned status and
// error body. Microsoft app registrations limited to personal accounts reject
// the /common endpoint (AADSTS9002331), so those requests are repeated once
// against /consumers.
func (s *CredentialSource) requestToken(ctx context.Context, provider, tokenURL string, data url.Values) (*TokenResponse, int, tokenErrorBody, error) {
	tr, status, body, err := s.postTokenRequest(ctx, tokenURL, data)
	if err != nil || tr != nil || !isMicrosoftProvider(provider) || !isPersonalAccountsOnlyError(body) {
		return tr, status, body, err
	}
	consumersURL := withMicrosoftTenant(tokenURL, MicrosoftTenantConsumers)
	if consumersURL == tokenURL {
		return tr, status, body, err
	}
	return s.postTokenRequest(ctx, consumersURL, data)
}

func (s *CredentialSource) postTokenRequest(ctx context.Context, tokenURL string, data url.Values) (*TokenResponse, int, tokenErrorBody, error) {
	var body tokenErrorBody
	req, err := http.NewRequestWithContext(ctx, "POST", tokenURL, strings.NewReader(data.Encode()))
	if err != nil {
		return nil, 0, body, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.client().Do(req)
	if err != nil {
		return nil, 0, body, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// OAuth error bodies are controlled by an external provider and can include
		// credential hints. Callers use them only for classification. If the
		// bounded decode fails, drop partial fields: a malformed or oversized error
		// must not turn into a terminal failure based on an untrusted body.
		if err := decodeOAuthResponse(resp.Body, &body); err != nil {
			body = tokenErrorBody{}
		}
		return nil, resp.StatusCode, body, nil
	}

	var tr TokenResponse
	if err := decodeOAuthResponse(resp.Body, &tr); err != nil {
		return nil, resp.StatusCode, body, err
	}
	return &tr, resp.StatusCode, body, nil
}

// Account identifies who an access token belongs to.
type Account struct {
	// ID is the provider's stable identifier. Only it tells accounts apart.
	ID string
	// Name is for display. Several accounts can have the same one.
	Name string
}

// AccountFromToken identifies the signed-in account from a token exchange
// response. For providers whose access token cannot call a user-info endpoint
// (such as Microsoft IMAP / outlook), the mailbox address is extracted from the
// OIDC id_token returned directly by the token endpoint over TLS.
func (s *CredentialSource) AccountFromToken(ctx context.Context, provider string, token *TokenResponse) (Account, error) {
	if token == nil {
		return Account{}, errors.New("oauth: token response is nil")
	}
	if provider == "outlook" {
		return parseOIDCMailboxAccount(token.IDToken)
	}
	return s.GetAccount(ctx, provider, token.AccessToken)
}

type oidcIDTokenClaims struct {
	Sub               string `json:"sub"`
	OID               string `json:"oid"`
	Email             string `json:"email"`
	PreferredUsername string `json:"preferred_username"`
	UPN               string `json:"upn"`
}

func parseOIDCMailboxAccount(idToken string) (Account, error) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 || parts[1] == "" {
		return Account{}, errors.New("oauth: missing or malformed id_token")
	}
	if len(parts[1]) > int(maxOAuthResponseBodyBytes) {
		return Account{}, errors.New("oauth: id_token payload too large")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return Account{}, errors.New("oauth: invalid id_token encoding")
	}
	var claims oidcIDTokenClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return Account{}, errors.New("oauth: invalid id_token payload")
	}
	address := firstMailboxAddress(claims.Email, claims.PreferredUsername, claims.UPN)
	if address == "" {
		return Account{}, errors.New("oauth: id_token does not contain a mailbox address")
	}
	id := strings.TrimSpace(claims.OID)
	if id == "" {
		id = strings.TrimSpace(claims.Sub)
	}
	return Account{ID: id, Name: address}, nil
}

func firstMailboxAddress(candidates ...string) string {
	for _, candidate := range candidates {
		trimmed := strings.TrimSpace(candidate)
		if trimmed != "" && strings.Contains(trimmed, "@") && !strings.ContainsAny(trimmed, " \t\r\n") {
			return trimmed
		}
	}
	return ""
}

// ReportsAccount reports whether an access token of provider can look up its
// account. Outlook mail tokens cannot; their accounts are known by the mailbox
// address of the connection.
func ReportsAccount(provider string) bool {
	return IsProvider(provider) && provider != "outlook"
}

// GetUserInfo fetches the display name or account identifier for an access token.
func (s *CredentialSource) GetUserInfo(ctx context.Context, provider, token string) (string, error) {
	account, err := s.GetAccount(ctx, provider, token)
	return account.Name, err
}

// GetAccount fetches the account that an access token belongs to. The ID is
// empty if the provider does not report one.
func (s *CredentialSource) GetAccount(ctx context.Context, provider, token string) (Account, error) {
	config, ok := s.providerConfig(provider)
	if !ok {
		return Account{Name: "OAuth User"}, nil
	}
	switch provider {
	case "dropbox":
		var info struct {
			AccountID string `json:"account_id"`
			Name      struct {
				DisplayName string `json:"display_name"`
			} `json:"name"`
			Email string `json:"email"`
		}
		err := s.fetchUserInfo(ctx, provider, http.MethodPost, config.UserInfoURL, token, &info)
		return newAccount(err, info.AccountID, info.Name.DisplayName, info.Email)
	case "google":
		var info struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Email string `json:"email"`
		}
		err := s.fetchUserInfo(ctx, provider, http.MethodGet, config.UserInfoURL, token, &info)
		return newAccount(err, info.ID, info.Name, info.Email)
	case "gmail":
		var info struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Email string `json:"email"`
		}
		err := s.fetchUserInfo(ctx, provider, http.MethodGet, config.UserInfoURL, token, &info)
		// IMAP XOAUTH2 requires the mailbox email address as the SASL user.
		return newAccount(err, info.ID, info.Email, info.Name)
	case "hidrive":
		var info struct {
			Account string `json:"account"`
			Alias   string `json:"alias"`
		}
		err := s.fetchUserInfo(ctx, provider, http.MethodGet, config.UserInfoURL, token, &info)
		// The account ID, such as 54321.1, names one user. The alias can be changed.
		return newAccount(err, info.Account, info.Alias, info.Account, "HiDrive User")
	case "onedrive", "sharepoint":
		var info struct {
			DisplayName       string `json:"displayName"`
			Mail              string `json:"mail"`
			UserPrincipalName string `json:"userPrincipalName"`
			ID                string `json:"id"`
		}
		err := s.fetchUserInfo(ctx, provider, http.MethodGet, config.UserInfoURL, token, &info)
		fallback := "OneDrive User"
		if provider == "sharepoint" {
			fallback = "SharePoint User"
		}
		return newAccount(err, info.ID, info.DisplayName, info.Mail, info.UserPrincipalName, info.ID, fallback)
	case "outlook":
		// Outlook mail tokens are scoped to Exchange Online IMAP and cannot call
		// Microsoft Graph. Return a neutral placeholder if called without id_token.
		return Account{Name: "Outlook User"}, nil
	case "box":
		var info struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Login string `json:"login"`
		}
		err := s.fetchUserInfo(ctx, provider, http.MethodGet, config.UserInfoURL, token, &info)
		return newAccount(err, info.ID, info.Name, info.Login, "Box User")
	default:
		return Account{Name: "OAuth User"}, nil
	}
}

// newAccount uses the first name that is not empty.
func newAccount(err error, id string, names ...string) (Account, error) {
	if err != nil {
		return Account{}, err
	}
	account := Account{ID: id}
	for _, name := range names {
		if name != "" {
			account.Name = name
			break
		}
	}
	return account, nil
}

func (s *CredentialSource) fetchUserInfo(ctx context.Context, provider, method, url, token string, info any) error {
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader("null")
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("failed to fetch %s user info: status %d", provider, resp.StatusCode)
	}
	return decodeOAuthResponse(resp.Body, info)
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
	if !isMicrosoftProvider(provider) {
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
	// registrationMismatch marks errors caused by the operator's Microsoft app
	// registration. The refresh token itself is still valid, so these must stay
	// retryable until the registration is corrected.
	registrationMismatch bool
}

func (e *refreshError) Error() string {
	return fmt.Sprintf("token refresh failed with status: %d", e.status)
}

func (e *refreshError) Unwrap() error {
	if e.registrationMismatch {
		return ErrAccountTypeNotAllowed
	}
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
	if provider == "outlook" && len(config.Scopes) > 0 {
		data.Set("scope", strings.Join(config.Scopes, " "))
	}

	tr, status, body, err := s.requestToken(ctx, provider, config.TokenURL, data)
	if err != nil {
		return nil, err
	}
	if tr == nil {
		return nil, &refreshError{
			status:               status,
			code:                 body.Error,
			registrationMismatch: isMicrosoftProvider(provider) && isRegistrationMismatchError(body),
		}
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

	return tr, nil
}

func decodeOAuthResponse(body io.Reader, destination any) error {
	return json.NewDecoder(io.LimitReader(body, maxOAuthResponseBodyBytes)).Decode(destination)
}
