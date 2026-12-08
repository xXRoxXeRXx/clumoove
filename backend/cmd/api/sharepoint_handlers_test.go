package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"backend/internal/storage"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}

func TestSharePointDiscoveryEndpoints(t *testing.T) {
	graphServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer expired-token":
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		case "Bearer forbidden-token":
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		case "Bearer valid-token":
		default:
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/sites":
			if r.URL.Query().Get("search") == "boom" {
				http.Error(w, "raw internal graph error text", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":          "contoso.sharepoint.com,11111111-1111-1111-1111-111111111111,22222222-2222-2222-2222-222222222222",
						"displayName": "Engineering",
						"name":        "engineering",
						"webUrl":      "https://contoso.sharepoint.com/sites/engineering",
					},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1.0/sites/contoso.sharepoint.com,11111111-1111-1111-1111-111111111111,22222222-2222-2222-2222-222222222222/drives":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"value": []map[string]any{
					{
						"id":        "b!engDocs001",
						"name":      "Documents",
						"webUrl":    "https://contoso.sharepoint.com/sites/engineering/Shared%20Documents",
						"driveType": "documentLibrary",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer graphServer.Close()

	discoveryClient, err := storage.NewSharePointTestDiscoveryClient(graphServer.URL+"/v1.0", graphServer.Client())
	if err != nil {
		t.Fatalf("NewSharePointTestDiscoveryClient() error = %v", err)
	}

	api := newFakeStoreProfileAPI(newFakeProfileStore())
	api.sharePointDiscovery = discoveryClient

	t.Run("search sites succeeds", func(t *testing.T) {
		rec := servePostAsUser(t, api.registerRoutesWithHandler, "/api/sharepoint/sites", "user-1", mustJSON(t, map[string]any{
			"access_token": "valid-token",
			"query":        "eng",
		}))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		var body struct {
			Success bool                     `json:"success"`
			Sites   []storage.SharePointSite `json:"sites"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if !body.Success || len(body.Sites) != 1 || body.Sites[0].DisplayName != "Engineering" {
			t.Fatalf("unexpected sites response: %+v", body)
		}
	})

	t.Run("list site libraries succeeds with connection_url", func(t *testing.T) {
		rec := servePostAsUser(t, api.registerRoutesWithHandler, "/api/sharepoint/libraries", "user-1", mustJSON(t, map[string]any{
			"access_token": "valid-token",
			"site_id":      "contoso.sharepoint.com,11111111-1111-1111-1111-111111111111,22222222-2222-2222-2222-222222222222",
		}))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		var body struct {
			Success   bool                        `json:"success"`
			Libraries []storage.SharePointLibrary `json:"libraries"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if !body.Success || len(body.Libraries) != 1 || body.Libraries[0].ConnectionURL != "oauth://sharepoint/b!engDocs001" {
			t.Fatalf("unexpected libraries response: %+v", body)
		}
	})

	t.Run("invalid site_id rejected with typed error", func(t *testing.T) {
		for _, badSite := range []string{"", "https://contoso.sharepoint.com/sites/x", "a/b", "../root"} {
			rec := servePostAsUser(t, api.registerRoutesWithHandler, "/api/sharepoint/libraries", "user-1", mustJSON(t, map[string]any{
				"access_token": "valid-token",
				"site_id":      badSite,
			}))
			assertAPIError(t, rec, http.StatusBadRequest, ErrSharePointSiteIDInvalid)
		}
	})

	t.Run("missing token returns typed auth required", func(t *testing.T) {
		rec := servePostAsUser(t, api.registerRoutesWithHandler, "/api/sharepoint/sites", "user-1", mustJSON(t, map[string]any{
			"query": "eng",
		}))
		assertAPIError(t, rec, http.StatusUnauthorized, ErrSharePointAuthRequired)
	})

	t.Run("graph 401 and 403 and 500 map to typed errors without raw provider text", func(t *testing.T) {
		rec401 := servePostAsUser(t, api.registerRoutesWithHandler, "/api/sharepoint/sites", "user-1", mustJSON(t, map[string]any{
			"access_token": "expired-token",
		}))
		assertAPIError(t, rec401, http.StatusUnauthorized, ErrSharePointAuthRequired)

		rec403 := servePostAsUser(t, api.registerRoutesWithHandler, "/api/sharepoint/sites", "user-1", mustJSON(t, map[string]any{
			"access_token": "forbidden-token",
		}))
		assertAPIError(t, rec403, http.StatusForbidden, ErrSharePointPermissionDenied)

		rec500 := servePostAsUser(t, api.registerRoutesWithHandler, "/api/sharepoint/sites", "user-1", mustJSON(t, map[string]any{
			"access_token": "valid-token",
			"query":        "boom",
		}))
		assertAPIError(t, rec500, http.StatusBadGateway, ErrSharePointSitesFailed)
		if strings.Contains(rec500.Body.String(), "raw internal graph") {
			t.Fatalf("response leaked raw Graph error text: %s", rec500.Body.String())
		}
	})
}

func TestCreateSharePointProfileValidatesLibraryURL(t *testing.T) {
	store := newFakeProfileStore()
	api := newFakeStoreProfileAPI(store)

	bad := servePostAsUser(t, api.registerRoutesWithHandler, "/api/profiles", "user-1", mustJSON(t, map[string]any{
		"name":     "SP Bad",
		"provider": "sharepoint",
		"url":      "https://contoso.sharepoint.com/sites/eng",
		"password": "token",
	}))
	assertAPIError(t, bad, http.StatusBadRequest, ErrSharePointLibraryInvalid)

	good := servePostAsUser(t, api.registerRoutesWithHandler, "/api/profiles", "user-1", mustJSON(t, map[string]any{
		"name":     "SP Docs",
		"provider": "sharepoint",
		"url":      "oauth://sharepoint/b!engDocs001",
		"password": "token",
	}))
	if good.Code != http.StatusCreated {
		t.Fatalf("valid sharepoint profile status = %d, want 201; body = %s", good.Code, good.Body.String())
	}
}
