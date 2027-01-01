package oauth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMicrosoftTokenRequestsFallBackToConsumers(t *testing.T) {
	t.Parallel()
	const personalOnly = `{"error":"invalid_request","error_description":"AADSTS9002331: Use the /consumers endpoint.","error_codes":[9002331]}`
	consumersResponse, consumersStatus := `{"access_token":"new","expires_in":3600}`, http.StatusOK
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if strings.HasPrefix(r.URL.Path, "/common/") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, personalOnly)
			return
		}
		w.WriteHeader(consumersStatus)
		_, _ = io.WriteString(w, consumersResponse)
	}))
	defer server.Close()
	creds := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{"onedrive": {TokenURL: server.URL + "/common/token"}}, "onedrive")

	token, err := creds.RefreshToken(context.Background(), "onedrive", "refresh")
	if err != nil || token.AccessToken != "new" || token.RefreshToken != "refresh" {
		t.Fatalf("RefreshToken() = %+v, %v", token, err)
	}
	if _, err := creds.ExchangeCode(context.Background(), "onedrive", "code", "https://clumoove.example/cb"); err != nil {
		t.Fatalf("ExchangeCode() = %v", err)
	}
	if got := strings.Join(paths, " "); got != "/common/token /consumers/token /common/token /consumers/token" {
		t.Errorf("requests = %s", got)
	}

	consumersResponse, consumersStatus = `{"error":"invalid_grant"}`, http.StatusBadRequest
	if _, err := creds.RefreshToken(context.Background(), "onedrive", "refresh"); !errors.Is(err, ErrRefreshTokenInvalid) {
		t.Errorf("revoked token error = %v, want ErrRefreshTokenInvalid", err)
	}
}

func TestMicrosoftRegistrationMismatchIsNotRevocation(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized} {
		for _, code := range []string{"9002331", "50194"} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"unauthorized_client","error_codes":[`+code+`]}`)
			}))
			creds := newTestCredentialSource(t, server.Client(), map[string]ProviderConfig{"onedrive": {TokenURL: server.URL}}, "onedrive")
			_, err := creds.RefreshToken(context.Background(), "onedrive", "refresh")
			server.Close()
			if errors.Is(err, ErrRefreshTokenInvalid) || !errors.Is(err, ErrAccountTypeNotAllowed) {
				t.Errorf("status %d code %s: err = %v, want ErrAccountTypeNotAllowed only", status, code, err)
			}
		}
	}
}

func TestWithMicrosoftTenant(t *testing.T) {
	t.Parallel()
	loader := func() (map[string]Credentials, error) {
		return map[string]Credentials{"onedrive": {ClientID: "id"}, "google": {ClientID: "id"}}, nil
	}
	creds := NewCredentialSource(loader, testEncryptionKey, WithMicrosoftTenant(MicrosoftTenantConsumers))
	authURL, err := creds.GetAuthURL("onedrive", "https://clumoove.example/cb", "state")
	if err != nil || !strings.HasPrefix(authURL, "https://login.microsoftonline.com/consumers/oauth2/v2.0/authorize?") {
		t.Errorf("GetAuthURL() = %s, %v", authURL, err)
	}
	outlookURL, err := creds.GetAuthURL("outlook", "https://clumoove.example/cb", "state")
	if err != nil || !strings.HasPrefix(outlookURL, "https://login.microsoftonline.com/consumers/oauth2/v2.0/authorize?") {
		t.Errorf("GetAuthURL(outlook) = %s, %v", outlookURL, err)
	}
	if !strings.Contains(providerConfigs["onedrive"].AuthURL, "/common/") {
		t.Error("the option must not change the shared defaults")
	}
	if _, err := ParseMicrosoftTenant("contoso"); err == nil {
		t.Error("ParseMicrosoftTenant() accepted an unsupported tenant")
	}
}
