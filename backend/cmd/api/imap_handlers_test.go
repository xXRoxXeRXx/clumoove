package main

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/auth"
	"backend/internal/crypto"
	"backend/internal/storage"
)

type stubIMAPConnectProvider struct {
	connectErr error
	items      []storage.CloudResource
	folders    []storage.MailFolder
	listErr    error
	sizes      map[string]int64
	sizeErr    error
}

func (s *stubIMAPConnectProvider) MailFolderSizes(_ context.Context, folders []string) (map[string]int64, error) {
	if s.sizeErr != nil {
		return nil, s.sizeErr
	}
	sizes := make(map[string]int64, len(folders))
	for _, folder := range folders {
		sizes[folder] = s.sizes[folder]
	}
	return sizes, nil
}

func (s *stubIMAPConnectProvider) ListMailFolders(context.Context) ([]storage.MailFolder, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.folders, nil
}

func (s *stubIMAPConnectProvider) Connect(context.Context) (bool, error) {
	if s.connectErr != nil {
		return false, s.connectErr
	}
	return true, nil
}

func (s *stubIMAPConnectProvider) Close() error { return nil }

func (s *stubIMAPConnectProvider) GetDirectoryListing(_ context.Context, resourceType, _ string) ([]storage.CloudResource, error) {
	if resourceType != "mails" {
		return nil, storage.ErrUnsupportedResourceType
	}
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.items, nil
}

func TestIMAPConnectionTestErrorCodes(t *testing.T) {
	const key = "01234567890123456789012345678901"
	password, err := crypto.EncryptWithDomain("app-secret", key, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("encrypt password: %v", err)
	}

	cases := []struct {
		name       string
		connectErr error
		wantCode   APIErrorCode
	}{
		{name: "wrong credentials", connectErr: storage.ErrIMAPAuth, wantCode: ErrIMAPAuthFailed},
		{name: "disabled IMAP", connectErr: storage.ErrIMAPDisabled, wantCode: ErrIMAPDisabled},
		{name: "invalid certificate", connectErr: storage.ErrTLSCertificate, wantCode: ErrIMAPCertificateInvalid},
		{name: "unreachable server", connectErr: storage.ErrServerUnreachable, wantCode: ErrIMAPServerUnreachable},
	}

	for _, tc := range cases {
		t.Run("profile_test/"+tc.name, func(t *testing.T) {
			database, _ := newBackupProfileConnectionTestDB(t, map[string][]driver.Value{
				"imap-1": profileTestRow("imap-1", "user-1", "imap", "imaps://mail.example.test:993", "alice@example.test", password),
			})
			server := &APIServer{
				db:            database,
				encryptionKey: key,
				rateLimiter:   allowAllFileRateLimiter{},
				providerFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (profileProvider, error) {
					return &stubIMAPConnectProvider{connectErr: tc.connectErr}, nil
				},
			}
			req := httptest.NewRequest(http.MethodPost, "/api/profiles/imap-1/test", nil)
			req.SetPathValue("id", "imap-1")
			req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
			rec := httptest.NewRecorder()

			server.connectionProfiles().handleTestProfile(rec, req)

			var resp struct {
				Success   bool         `json:"success"`
				ErrorCode APIErrorCode `json:"error_code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if rec.Code != http.StatusOK || resp.Success || resp.ErrorCode != tc.wantCode {
				t.Fatalf("response = (%d, %t, %q), want (200, false, %q)", rec.Code, resp.Success, resp.ErrorCode, tc.wantCode)
			}
		})

		t.Run("connect_test/"+tc.name, func(t *testing.T) {
			server := &APIServer{
				encryptionKey: key,
				rateLimiter:   allowAllFileRateLimiter{},
				providerFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (profileProvider, error) {
					return &stubIMAPConnectProvider{connectErr: tc.connectErr}, nil
				},
			}
			body, _ := json.Marshal(ConnectRequest{
				Role:           "source",
				SourceProvider: "imap",
				SourceURL:      "imaps://mail.example.test:993",
				SourceUsername: "alice@example.test",
				SourcePassword: "secret",
			})
			req := httptest.NewRequest(http.MethodPost, "/api/migration/connect/test", bytes.NewReader(body))
			req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
			rec := httptest.NewRecorder()

			server.migrations().handleConnectTest(rec, req)

			var resp struct {
				Success   bool         `json:"success"`
				ErrorCode APIErrorCode `json:"error_code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if rec.Code != http.StatusOK || resp.Success || resp.ErrorCode != tc.wantCode {
				t.Fatalf("response = (%d, %t, %q), want (200, false, %q)", rec.Code, resp.Success, resp.ErrorCode, tc.wantCode)
			}
		})
	}
}

func TestIMAPBrowseMailsAndRejectsFiles(t *testing.T) {
	server := &APIServer{
		rateLimiter: allowAllFileRateLimiter{},
		providerFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (profileProvider, error) {
			return &stubIMAPConnectProvider{
				items: []storage.CloudResource{
					{Path: "/INBOX", Name: "INBOX", IsDir: true},
					{Path: "/Entwürfe", Name: "Entwürfe", IsDir: true},
				},
			}, nil
		},
	}

	t.Run("lists mail folders", func(t *testing.T) {
		body, _ := json.Marshal(BrowseRequest{
			SourceProvider: "imap",
			SourceURL:      "imaps://mail.example.test:993",
			SourceUsername: "alice@example.test",
			SourcePassword: "secret",
			ResourceType:   "mails",
			Path:           "/",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/migration/browse", bytes.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
		rec := httptest.NewRecorder()

		server.migrations().handleBrowse(rec, req)

		var resp struct {
			Success bool                    `json:"success"`
			Items   []storage.CloudResource `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if rec.Code != http.StatusOK || !resp.Success || len(resp.Items) != 2 || resp.Items[1].Name != "Entwürfe" {
			t.Fatalf("browse response = (%d, %t, %+v)", rec.Code, resp.Success, resp.Items)
		}
	})

	t.Run("rejects files resource type on imap", func(t *testing.T) {
		body, _ := json.Marshal(BrowseRequest{
			SourceProvider: "imap",
			SourceURL:      "imaps://mail.example.test:993",
			SourceUsername: "alice@example.test",
			SourcePassword: "secret",
			ResourceType:   "files",
			Path:           "/",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/migration/browse", bytes.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
		rec := httptest.NewRecorder()

		server.migrations().handleBrowse(rec, req)

		var resp struct {
			Success   bool         `json:"success"`
			ErrorCode APIErrorCode `json:"error_code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if rec.Code != http.StatusOK || resp.Success || resp.ErrorCode != ErrInvalidResourceType {
			t.Fatalf("browse response = (%d, %t, %q), want (200, false, %q)", rec.Code, resp.Success, resp.ErrorCode, ErrInvalidResourceType)
		}
	})
}

func TestFileManagerExposesReadOnlyBrowsingForIMAPProfile(t *testing.T) {
	const key = "01234567890123456789012345678901"
	password, err := crypto.EncryptWithDomain("app-secret", key, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("encrypt password: %v", err)
	}
	database, _ := newBackupProfileConnectionTestDB(t, map[string][]driver.Value{
		"imap-1": profileTestRow("imap-1", "user-1", "imap", "imaps://mail.example.test:993", "alice@example.test", password),
	})
	server := &APIServer{
		db:            database,
		encryptionKey: key,
		rateLimiter:   allowAllFileRateLimiter{},
	}

	req := httptest.NewRequest(http.MethodPost, "/api/files/imap-1/capabilities", nil)
	req.SetPathValue("profileID", "imap-1")
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
	rec := httptest.NewRecorder()

	server.files().handleFileCapabilities(rec, req)
	assertReadOnlyMailCapabilities(t, rec)
}

func assertReadOnlyMailCapabilities(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	var resp struct {
		Success      bool `json:"success"`
		CanList      bool `json:"can_list"`
		Capabilities struct {
			Browse     bool `json:"browse"`
			Download   bool `json:"download"`
			Upload     bool `json:"upload"`
			Mkdir      bool `json:"mkdir"`
			Rename     bool `json:"rename"`
			Move       bool `json:"move"`
			Copy       bool `json:"copy"`
			DeleteFile bool `json:"delete_file"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	caps := resp.Capabilities
	if rec.Code != http.StatusOK || !resp.Success || !resp.CanList || !caps.Browse || !caps.Download {
		t.Fatalf("capabilities = (%d, %+v), want browsable mail profile", rec.Code, resp)
	}
	if caps.Upload || caps.Mkdir || caps.Rename || caps.Move || caps.Copy || caps.DeleteFile {
		t.Fatalf("mail file manager must stay read-only: %+v", caps)
	}
}

func TestIMAPMigrationStartValidation(t *testing.T) {
	const key = "01234567890123456789012345678901"
	server := &APIServer{
		encryptionKey: key,
		rateLimiter:   allowAllFileRateLimiter{},
	}
	doStart := func(payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/migration/start", bytes.NewBufferString(payload))
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
		rec := httptest.NewRecorder()
		server.migrations().handleStart(rec, req)
		return rec
	}

	t.Run("rejects OVERWRITE for mail with MAIL_CONFLICT_STRATEGY_INVALID", func(t *testing.T) {
		rec := doStart(`{
			"source_provider":"imap","source_url":"imaps://src.example.test:993","source_username":"a","source_password":"p",
			"target_provider":"imap","target_url":"imaps://tgt.example.test:993","target_username":"b","target_password":"p",
			"conflict_strategy":"OVERWRITE","mails":["/INBOX"]
		}`)
		assertAPIError(t, rec, http.StatusBadRequest, ErrMailConflictStrategy)
	})

	t.Run("rejects RENAME for mail with MAIL_CONFLICT_STRATEGY_INVALID", func(t *testing.T) {
		rec := doStart(`{
			"source_provider":"imap","source_url":"imaps://src.example.test:993","source_username":"a","source_password":"p",
			"target_provider":"imap","target_url":"imaps://tgt.example.test:993","target_username":"b","target_password":"p",
			"conflict_strategy":"RENAME","mails":["/INBOX"]
		}`)
		assertAPIError(t, rec, http.StatusBadRequest, ErrMailConflictStrategy)
	})

	t.Run("rejects Immich target for mail export with INVALID_RESOURCE_TYPE", func(t *testing.T) {
		rec := doStart(`{
			"source_provider":"imap","source_url":"imaps://src.example.test:993","source_username":"a","source_password":"p",
			"target_provider":"immich","target_url":"https://immich.example.test","target_username":"","target_password":"key",
			"conflict_strategy":"SKIP","mails":["/INBOX"]
		}`)
		assertAPIError(t, rec, http.StatusBadRequest, ErrInvalidResourceType)
	})

	t.Run("rejects file source to mail target with INVALID_RESOURCE_TYPE", func(t *testing.T) {
		rec := doStart(`{
			"source_provider":"webdav","source_url":"https://dav.example.test","source_username":"a","source_password":"p",
			"target_provider":"imap","target_url":"imaps://tgt.example.test:993","target_username":"b","target_password":"p",
			"conflict_strategy":"SKIP","paths":["/Docs"]
		}`)
		assertAPIError(t, rec, http.StatusBadRequest, ErrInvalidResourceType)
	})

	t.Run("rejects OVERWRITE for mail export with MAIL_CONFLICT_STRATEGY_INVALID", func(t *testing.T) {
		rec := doStart(`{
			"source_provider":"imap","source_url":"imaps://src.example.test:993","source_username":"a","source_password":"p",
			"target_provider":"webdav","target_url":"https://dav.example.test","target_username":"b","target_password":"p",
			"conflict_strategy":"OVERWRITE","mails":["/INBOX"]
		}`)
		assertAPIError(t, rec, http.StatusBadRequest, ErrMailConflictStrategy)
	})
}

func TestGmailAppPasswordWorksWithoutConfiguredGoogleOAuth(t *testing.T) {
	const key = "01234567890123456789012345678901"
	password, err := crypto.EncryptWithDomain("abcd efgh ijkl mnop", key, crypto.ConnectionCredentialDomain(false))
	if err != nil {
		t.Fatalf("encrypt app password: %v", err)
	}

	var gotProvider, gotURL, gotUser, gotPass string
	database, _ := newBackupProfileConnectionTestDB(t, map[string][]driver.Value{
		"gmail-app-1": profileTestRow("gmail-app-1", "user-1", "gmail", "imaps://imap.gmail.com:993", "ada@gmail.com", password),
	})
	// Deliberately leave oauthCredentials nil (no Google client configured).
	server := &APIServer{
		db:            database,
		encryptionKey: key,
		rateLimiter:   allowAllFileRateLimiter{},
		providerFactory: func(_ context.Context, provider, urlStr, username, pass string, _ ...storage.ProviderOption) (profileProvider, error) {
			gotProvider, gotURL, gotUser, gotPass = provider, urlStr, username, pass
			return &stubIMAPConnectProvider{}, nil
		},
	}

	req := httptest.NewRequest(http.MethodPost, "/api/profiles/gmail-app-1/test", nil)
	req.SetPathValue("id", "gmail-app-1")
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
	rec := httptest.NewRecorder()

	server.connectionProfiles().handleTestProfile(rec, req)

	var resp struct {
		Success   bool         `json:"success"`
		ErrorCode APIErrorCode `json:"error_code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if rec.Code != http.StatusOK || !resp.Success {
		t.Fatalf("profile test = (%d, %t, %q), want (200, true, \"\")", rec.Code, resp.Success, resp.ErrorCode)
	}
	if gotProvider != "gmail" || gotURL != "imaps://imap.gmail.com:993" || gotUser != "ada@gmail.com" || gotPass != "abcd efgh ijkl mnop" {
		t.Fatalf("factory args = (%q, %q, %q, %q), want gmail app password args", gotProvider, gotURL, gotUser, gotPass)
	}
}

func TestOutlookConnectionTestBrowseAndFileManagerRejection(t *testing.T) {
	const key = "01234567890123456789012345678901"
	accessEnc, err := crypto.EncryptWithDomain("access-token", key, crypto.ConnectionCredentialDomain(true))
	if err != nil {
		t.Fatalf("encrypt access token: %v", err)
	}

	t.Run("profile test maps disabled IMAP error", func(t *testing.T) {
		database, _ := newBackupProfileConnectionTestDB(t, map[string][]driver.Value{
			"outlook-1": profileTestRow("outlook-1", "user-1", "outlook", "oauth://outlook", "alice@contoso.test", accessEnc),
		})
		server := &APIServer{
			db:            database,
			encryptionKey: key,
			rateLimiter:   allowAllFileRateLimiter{},
			providerFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (profileProvider, error) {
				return &stubIMAPConnectProvider{connectErr: storage.ErrIMAPDisabled}, nil
			},
		}
		req := httptest.NewRequest(http.MethodPost, "/api/profiles/outlook-1/test", nil)
		req.SetPathValue("id", "outlook-1")
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
		rec := httptest.NewRecorder()

		server.connectionProfiles().handleTestProfile(rec, req)

		var resp struct {
			Success   bool         `json:"success"`
			ErrorCode APIErrorCode `json:"error_code"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if rec.Code != http.StatusOK || resp.Success || resp.ErrorCode != ErrIMAPDisabled {
			t.Fatalf("response = (%d, %t, %q), want (200, false, %q)", rec.Code, resp.Success, resp.ErrorCode, ErrIMAPDisabled)
		}
	})

	t.Run("browse lists mails and rejects files on outlook", func(t *testing.T) {
		server := &APIServer{
			rateLimiter: allowAllFileRateLimiter{},
			providerFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (profileProvider, error) {
				return &stubIMAPConnectProvider{
					items: []storage.CloudResource{
						{Path: "/INBOX", Name: "INBOX", IsDir: true},
					},
				}, nil
			},
		}
		body, _ := json.Marshal(BrowseRequest{
			SourceProvider: "outlook",
			SourceURL:      "oauth://outlook",
			SourceUsername: "alice@contoso.test",
			SourcePassword: "access-token",
			ResourceType:   "mails",
			Path:           "/",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/migration/browse", bytes.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
		rec := httptest.NewRecorder()
		server.migrations().handleBrowse(rec, req)

		var resp struct {
			Success bool                    `json:"success"`
			Items   []storage.CloudResource `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if rec.Code != http.StatusOK || !resp.Success || len(resp.Items) != 1 || resp.Items[0].Name != "INBOX" {
			t.Fatalf("browse response = (%d, %t, %+v)", rec.Code, resp.Success, resp.Items)
		}

		// File Manager browses outlook profile read-only.
		database, _ := newBackupProfileConnectionTestDB(t, map[string][]driver.Value{
			"outlook-1": profileTestRow("outlook-1", "user-1", "outlook", "oauth://outlook", "alice@contoso.test", accessEnc),
		})
		fmServer := &APIServer{
			db:            database,
			encryptionKey: key,
			rateLimiter:   allowAllFileRateLimiter{},
		}
		fmReq := httptest.NewRequest(http.MethodPost, "/api/files/outlook-1/capabilities", nil)
		fmReq.SetPathValue("profileID", "outlook-1")
		fmReq = fmReq.WithContext(context.WithValue(fmReq.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
		fmRec := httptest.NewRecorder()
		fmServer.files().handleFileCapabilities(fmRec, fmReq)
		assertReadOnlyMailCapabilities(t, fmRec)
	})
}

func TestHandleMailFoldersReturnsMappingAndExcludesSpamAndTrash(t *testing.T) {
	server := &APIServer{
		rateLimiter: allowAllFileRateLimiter{},
		providerFactory: func(_ context.Context, _ string, urlStr, _, _ string, _ ...storage.ProviderOption) (profileProvider, error) {
			if urlStr == "imaps://src.example.test:993" {
				return &stubIMAPConnectProvider{
					folders: []storage.MailFolder{
						{Path: "/INBOX", Name: "INBOX", Role: storage.MailRoleInbox},
						{Path: "/Gesendete Objekte", Name: "Gesendete Objekte", SpecialUse: "sent", Role: storage.MailRoleSent},
						{Path: "/Papierkorb", Name: "Papierkorb", Role: storage.MailRoleTrash},
						{Path: "/Werbung", Name: "Werbung", SpecialUse: "junk", Role: storage.MailRoleJunk},
						{Path: "/Projects", Name: "Projects"},
					},
				}, nil
			}
			return &stubIMAPConnectProvider{
				folders: []storage.MailFolder{
					{Path: "/INBOX", Name: "INBOX", Role: storage.MailRoleInbox},
					{Path: "/Sent Items", Name: "Sent Items", SpecialUse: "sent", Role: storage.MailRoleSent},
					{Path: "/Trash", Name: "Trash", Role: storage.MailRoleTrash},
					{Path: "/Junk", Name: "Junk", SpecialUse: "junk", Role: storage.MailRoleJunk},
				},
			}, nil
		},
	}

	body, _ := json.Marshal(ConnectRequest{
		SourceProvider: "imap",
		SourceURL:      "imaps://src.example.test:993",
		SourceUsername: "alice@example.test",
		SourcePassword: "secret",
		TargetProvider: "imap",
		TargetURL:      "imaps://tgt.example.test:993",
		TargetUsername: "bob@example.test",
		TargetPassword: "secret",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/migration/mail-folders", bytes.NewReader(body))
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
	rec := httptest.NewRecorder()

	server.migrations().handleMailFolders(rec, req)

	var resp struct {
		Success         bool                 `json:"success"`
		SourceFolders   []storage.MailFolder `json:"source_folders"`
		TargetFolders   []storage.MailFolder `json:"target_folders"`
		DefaultMapping  map[string]string    `json:"default_mapping"`
		DefaultSelected []string             `json:"default_selected"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if rec.Code != http.StatusOK || !resp.Success {
		t.Fatalf("response = (%d, %t, %s), want (200, true)", rec.Code, resp.Success, rec.Body.String())
	}
	if resp.DefaultMapping["/Gesendete Objekte"] != "/Sent Items" {
		t.Fatalf("DefaultMapping[/Gesendete Objekte] = %q, want /Sent Items", resp.DefaultMapping["/Gesendete Objekte"])
	}
	if resp.DefaultMapping["/Projects"] != "/Projects" {
		t.Fatalf("DefaultMapping[/Projects] = %q, want /Projects", resp.DefaultMapping["/Projects"])
	}
	for _, p := range resp.DefaultSelected {
		if p == "/Papierkorb" || p == "/Werbung" {
			t.Fatalf("expected spam/trash excluded from default_selected, got %v", resp.DefaultSelected)
		}
	}

	// Non-mail provider is rejected.
	badBody, _ := json.Marshal(ConnectRequest{
		SourceProvider: "nextcloud",
		SourceURL:      "https://nc.example.test",
		SourceUsername: "alice",
		SourcePassword: "secret",
		TargetProvider: "imap",
		TargetURL:      "imaps://tgt.example.test:993",
		TargetUsername: "bob@example.test",
		TargetPassword: "secret",
	})
	badReq := httptest.NewRequest(http.MethodPost, "/api/migration/mail-folders", bytes.NewReader(badBody))
	badReq = badReq.WithContext(context.WithValue(badReq.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
	badRec := httptest.NewRecorder()
	server.migrations().handleMailFolders(badRec, badReq)
	assertAPIError(t, badRec, http.StatusBadRequest, ErrInvalidResourceType)
}

func TestHandleMailFolderSizes(t *testing.T) {
	folders := []storage.MailFolder{{Path: "/INBOX", Role: storage.MailRoleInbox}, {Path: "/[Gmail]", NoSelect: true}, {Path: "/Work"}}
	for _, tt := range []struct {
		name       string
		provider   string
		stub       *stubIMAPConnectProvider
		wantStatus int
		want       string
	}{
		{"sizes", "imap", &stubIMAPConnectProvider{folders: folders, sizes: map[string]int64{"/INBOX": 2000, "/Work": 30}}, http.StatusOK,
			`{"folders":[{"path":"/INBOX","role":"inbox","size_bytes":2000},{"path":"/Work","size_bytes":30}],"success":true}`},
		{"provider limit", "imap", &stubIMAPConnectProvider{folders: folders, sizeErr: storage.ErrIMAPRateLimit}, http.StatusOK,
			`{"error_code":"IMAP_RATE_LIMITED","success":false}`},
		{"wrong password", "imap", &stubIMAPConnectProvider{connectErr: storage.ErrIMAPAuth}, http.StatusOK,
			`{"error_code":"IMAP_AUTH_FAILED","success":false}`},
		{"file storage", "nextcloud", &stubIMAPConnectProvider{}, http.StatusBadRequest, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := &APIServer{
				rateLimiter: allowAllFileRateLimiter{},
				providerFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (profileProvider, error) {
					return tt.stub, nil
				},
			}
			endpoint := "imaps://src.example.test:993"
			if tt.provider != "imap" {
				endpoint = "https://cloud.example.test"
			}
			body, _ := json.Marshal(BrowseRequest{SourceProvider: tt.provider, SourceURL: endpoint, SourceUsername: "alice", SourcePassword: "secret"})
			req := httptest.NewRequest(http.MethodPost, "/api/migration/mail-folders/sizes", bytes.NewReader(body))
			req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{UserID: "user-1"}))
			rec := httptest.NewRecorder()
			server.migrations().handleMailFolderSizes(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.wantStatus, rec.Body.String())
			}
			if tt.want == "" {
				assertAPIError(t, rec, http.StatusBadRequest, ErrInvalidResourceType)
			} else if got := strings.TrimSpace(rec.Body.String()); got != tt.want {
				t.Fatalf("body = %s, want %s", got, tt.want)
			}
		})
	}
}
