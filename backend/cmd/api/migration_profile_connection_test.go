package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"backend/internal/auth"
	"backend/internal/crypto"
	"backend/internal/storage"
)

func TestSnapshotRequestConnectionKeepsRequestCredentialsWithoutProfile(t *testing.T) {
	const key = "01234567890123456789012345678901"
	profiles := &ownedProfileAccess{encryptionKey: key}
	request := httptest.NewRequest(http.MethodPost, "/api/migration/connect", nil)
	request = request.WithContext(storage.WithLocalUserScope(context.WithValue(request.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}), "user-1"))

	got, err := profiles.SnapshotRequest(request.Context(), auth.GetUserIDFromContext(request.Context()), requestConnectionInput{
		Provider:     "local",
		Password:     "request-secret",
		RefreshToken: "request-refresh",
	})
	if err != nil {
		t.Fatalf("SnapshotRequest() error = %v", err)
	}
	if got.Provider != "local" || !got.HasPassword || !got.HasRefreshToken {
		t.Fatalf("request-supplied snapshot metadata = %+v", got)
	}
	if dec, _ := crypto.DecryptWithDomain(got.Creds.PasswordEncrypted, key, crypto.ConnectionCredentialDomain(false)); dec != "request-secret" {
		t.Fatalf("snapshot password = %q, want request-secret", dec)
	}
	if dec, _ := crypto.DecryptWithDomain(got.Creds.RefreshTokenEncrypted.String, key, crypto.DomainOAuthRefreshToken); dec != "request-refresh" {
		t.Fatalf("snapshot refresh token = %q, want request-refresh", dec)
	}
}

func TestHandleConnectTestConnectionResults(t *testing.T) {
	server := &APIServer{
		rateLimiter: allowAllFileRateLimiter{},
		providerFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (profileProvider, error) {
			return &legacyFileManagerTestProvider{}, nil
		},
	}

	t.Run("successful connection", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/api/migration/connect/test", bytes.NewBufferString(`{"role":"source","source_provider":"nextcloud","source_url":"https://cloud.example.test"}`))
		request = request.WithContext(storage.WithLocalUserScope(context.WithValue(request.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}), "user-1"))
		recorder := httptest.NewRecorder()

		server.migrations().handleConnectTest(recorder, request)

		if recorder.Code != http.StatusOK || recorder.Body.String() != "{\"success\":true}\n" {
			t.Fatalf("response = %d %s, want successful connection", recorder.Code, recorder.Body.String())
		}
	})

	t.Run("unsupported provider stays machine readable", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/api/migration/connect/test", bytes.NewBufferString(`{"role":"target","target_provider":"not-a-provider"}`))
		request = request.WithContext(storage.WithLocalUserScope(context.WithValue(request.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}), "user-1"))
		recorder := httptest.NewRecorder()

		server.migrations().handleConnectTest(recorder, request)

		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusBadRequest, recorder.Body.String())
		}
		var response struct {
			Success   bool         `json:"success"`
			ErrorCode APIErrorCode `json:"error_code"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if response.Success || response.ErrorCode != ErrProviderUnsupported {
			t.Fatalf("response = %#v, want machine-readable unsupported provider", response)
		}
	})

	t.Run("provider creation failure stays machine readable", func(t *testing.T) {
		server.providerFactory = func(context.Context, string, string, string, string, ...storage.ProviderOption) (profileProvider, error) {
			return nil, errors.New("provider unavailable")
		}
		defer func() {
			server.providerFactory = func(context.Context, string, string, string, string, ...storage.ProviderOption) (profileProvider, error) {
				return &legacyFileManagerTestProvider{}, nil
			}
		}()
		request := httptest.NewRequest(http.MethodPost, "/api/migration/connect/test", bytes.NewBufferString(`{"role":"source","source_provider":"nextcloud","source_url":"https://cloud.example.test"}`))
		request = request.WithContext(storage.WithLocalUserScope(context.WithValue(request.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}), "user-1"))
		recorder := httptest.NewRecorder()

		server.migrations().handleConnectTest(recorder, request)

		assertAPIError(t, recorder, http.StatusOK, ErrSourceUrlInvalid)
	})

	t.Run("selected profile is not found", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/api/migration/connect/test", bytes.NewBufferString(`{"role":"source","source_profile_id":"missing-profile"}`))
		request = request.WithContext(storage.WithLocalUserScope(context.WithValue(request.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}), "user-1"))
		recorder := httptest.NewRecorder()

		server.migrations().handleConnectTest(recorder, request)

		assertAPIError(t, recorder, http.StatusNotFound, ErrProfileNotFound)
	})
}

func TestMigrationBrowseAndStartProfileFailures(t *testing.T) {
	server := &APIServer{
		rateLimiter: allowAllFileRateLimiter{},
		providerFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (profileProvider, error) {
			return &legacyFileManagerTestProvider{listings: map[string][]storage.CloudResource{"/": {{Name: "document", Path: "document"}}}}, nil
		},
	}

	t.Run("browse succeeds through provider factory", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/api/migration/browse", bytes.NewBufferString(`{"source_provider":"nextcloud","source_url":"https://cloud.example.test","resource_type":"files"}`))
		recorder := httptest.NewRecorder()

		server.migrations().handleBrowse(recorder, request)

		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusOK, recorder.Body.String())
		}
		var response struct {
			Success bool                    `json:"success"`
			Items   []storage.CloudResource `json:"items"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if !response.Success || len(response.Items) != 1 || response.Items[0].Path != "document" {
			t.Fatalf("browse response did not preserve provider result")
		}
	})

	t.Run("browse rejects an unavailable source profile with 200 logical failure", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/api/migration/browse", bytes.NewBufferString(`{"source_profile_id":"missing-profile","resource_type":"files"}`))
		request = request.WithContext(context.WithValue(request.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
		recorder := httptest.NewRecorder()

		server.migrations().handleBrowse(recorder, request)

		assertAPIError(t, recorder, http.StatusOK, ErrProfileNotFound)
	})

	t.Run("start rejects an unavailable source profile", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodPost, "/api/migration/start", bytes.NewBufferString(`{"source_profile_id":"missing-profile","paths":["/"]}`))
		request = request.WithContext(context.WithValue(request.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
		recorder := httptest.NewRecorder()

		server.migrations().handleStart(recorder, request)

		assertAPIError(t, recorder, http.StatusNotFound, ErrProfileNotFound)
	})
}

func TestSyncAndBackupProfileFailuresRemainMachineReadable(t *testing.T) {
	server := &APIServer{rateLimiter: allowAllFileRateLimiter{}}
	requestContext := func(request *http.Request) *http.Request {
		return request.WithContext(context.WithValue(request.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
	}

	t.Run("sync source profile is not found", func(t *testing.T) {
		request := requestContext(httptest.NewRequest(http.MethodPost, "/api/sync", bytes.NewBufferString(`{"source_profile_id":"missing-profile"}`)))
		recorder := httptest.NewRecorder()

		server.syncs().handleCreateSync(recorder, request)

		assertAPIError(t, recorder, http.StatusNotFound, ErrProfileNotFound)
	})

	t.Run("backup source profile is not found", func(t *testing.T) {
		request := requestContext(httptest.NewRequest(http.MethodPost, "/api/backups", bytes.NewBufferString(`{"source_profile_id":"missing-profile","target_profile_id":"target-profile","unencrypted":true}`)))
		recorder := httptest.NewRecorder()

		server.backups().handleCreateBackup(recorder, request)

		assertAPIError(t, recorder, http.StatusNotFound, ErrProfileNotFound)
	})

	t.Run("file transfer source profile is not found", func(t *testing.T) {
		transferServer := &APIServer{rateLimiter: allowAllFileRateLimiter{}, encryptionKey: "01234567890123456789012345678901"}
		ref, err := sealFileReference(fileReference{
			UserID:       "user-1",
			ProfileID:    "missing-profile",
			ResourceType: "files",
			Kind:         "file",
			Locator:      storage.ManagerLocator{Path: "/report.pdf"},
		}, transferServer.encryptionKey)
		if err != nil {
			t.Fatalf("sealFileReference() error = %v", err)
		}
		request := requestContext(httptest.NewRequest(http.MethodPost, "/api/files/profiles/missing-profile/transfers", bytes.NewBufferString(`{"refs":["`+ref+`"],"target_profile_id":"target-profile","operation":"COPY"}`)))
		request.SetPathValue("profileID", "missing-profile")
		recorder := httptest.NewRecorder()

		transferServer.files().handleFileTransferCreate(recorder, request)

		assertAPIError(t, recorder, http.StatusNotFound, ErrProfileNotFound)
	})
}

func assertAPIError(t *testing.T, recorder *httptest.ResponseRecorder, wantStatus int, wantCode APIErrorCode) {
	t.Helper()
	if recorder.Code != wantStatus {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, wantStatus, recorder.Body.String())
	}
	var response struct {
		ErrorCode APIErrorCode `json:"error_code"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.ErrorCode != wantCode {
		t.Fatalf("error code = %q, want %q", response.ErrorCode, wantCode)
	}
}
