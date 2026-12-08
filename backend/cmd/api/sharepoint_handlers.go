package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"backend/internal/storage"
)

type sharePointSitesRequest struct {
	AccessToken string `json:"access_token"`
	ProfileID   string `json:"profile_id"`
	Query       string `json:"query"`
}

type sharePointLibrariesRequest struct {
	AccessToken string `json:"access_token"`
	ProfileID   string `json:"profile_id"`
	SiteID      string `json:"site_id"`
}

func (api *profileAPI) resolveSharePointToken(w http.ResponseWriter, r *http.Request, userID, accessToken, profileID string) (string, bool) {
	if token := strings.TrimSpace(accessToken); token != "" {
		return token, true
	}
	if strings.TrimSpace(profileID) == "" {
		writeError(w, http.StatusUnauthorized, ErrSharePointAuthRequired)
		return "", false
	}
	token, err := api.profiles.ResolveOwnedOAuthToken(r.Context(), userID, profileID, "sharepoint")
	if err != nil {
		if errors.Is(err, errProfileInvalidProvider) {
			writeError(w, http.StatusBadRequest, ErrProfileInvalidProvider)
			return "", false
		}
		if errors.Is(err, errProfileNotFound) || errors.Is(err, errProfileNotOwned) {
			writeError(w, http.StatusNotFound, ErrProfileNotFound)
			return "", false
		}
		api.logf(r, "resolveSharePointToken: failed for profile %s: %v", profileID, err)
		writeError(w, http.StatusUnauthorized, ErrSharePointAuthRequired)
		return "", false
	}
	if strings.TrimSpace(token) == "" {
		writeError(w, http.StatusUnauthorized, ErrSharePointAuthRequired)
		return "", false
	}
	return token, true
}

func (api *profileAPI) writeSharePointDiscoveryError(w http.ResponseWriter, r *http.Request, operation string, fallbackCode APIErrorCode, err error) {
	api.logf(r, "%s: %v", operation, err)
	switch {
	case errors.Is(err, storage.ErrInvalidSharePointSiteID):
		writeError(w, http.StatusBadRequest, ErrSharePointSiteIDInvalid)
	case errors.Is(err, storage.ErrAuth):
		writeError(w, http.StatusUnauthorized, ErrSharePointAuthRequired)
	case errors.Is(err, storage.ErrPermission):
		writeError(w, http.StatusForbidden, ErrSharePointPermissionDenied)
	default:
		writeError(w, http.StatusBadGateway, fallbackCode)
	}
}

func (api *profileAPI) handleSharePointSearchSites(w http.ResponseWriter, r *http.Request) {
	if !api.rateLimiter.Allow(r.Context(), "sharepoint-discovery", api.clientIP(r), profileRateLimit, connectRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}

	var req sharePointSitesRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}

	token, ok := api.resolveSharePointToken(w, r, userID, req.AccessToken, req.ProfileID)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	sites, err := api.sharePointDiscovery.SearchSites(ctx, token, req.Query)
	if err != nil {
		api.writeSharePointDiscoveryError(w, r, "handleSharePointSearchSites", ErrSharePointSitesFailed, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success": true,
		"sites":   sites,
	})
}

func (api *profileAPI) handleSharePointListLibraries(w http.ResponseWriter, r *http.Request) {
	if !api.rateLimiter.Allow(r.Context(), "sharepoint-discovery", api.clientIP(r), profileRateLimit, connectRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}
	userID, authenticated := api.requireUserID(w, r)
	if !authenticated {
		return
	}

	var req sharePointLibrariesRequest
	if !decodeJSONBody(w, r, &req, normalJSONBodyLimit) {
		return
	}

	if err := storage.ValidateSharePointSiteID(req.SiteID); err != nil {
		writeError(w, http.StatusBadRequest, ErrSharePointSiteIDInvalid)
		return
	}

	token, ok := api.resolveSharePointToken(w, r, userID, req.AccessToken, req.ProfileID)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	libraries, err := api.sharePointDiscovery.ListSiteLibraries(ctx, token, req.SiteID)
	if err != nil {
		api.writeSharePointDiscoveryError(w, r, "handleSharePointListLibraries", ErrSharePointLibrariesFailed, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"success":   true,
		"libraries": libraries,
	})
}
