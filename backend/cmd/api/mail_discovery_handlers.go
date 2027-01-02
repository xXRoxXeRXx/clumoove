package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"backend/internal/maildiscovery"
)

const mailDiscoverJSONBodyLimit = 4 << 10 // 4 KiB

type mailPresetsResponse struct {
	Presets []maildiscovery.Preset `json:"presets"`
}

type mailDiscoverRequest struct {
	Domain string `json:"domain"`
}

func decodeStrictJSONBody(w http.ResponseWriter, r *http.Request, dst any, limit int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		writeValidationError(w, ErrInvalidBody)
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeValidationError(w, ErrInvalidBody)
		return false
	}
	return true
}

func (api *profileAPI) handleMailPresets(w http.ResponseWriter, r *http.Request) {
	if _, authenticated := api.requireUserID(w, r); !authenticated {
		return
	}
	writeJSON(w, http.StatusOK, mailPresetsResponse{
		Presets: maildiscovery.SelectablePresets(),
	})
}

func (api *profileAPI) handleMailDiscover(w http.ResponseWriter, r *http.Request) {
	if _, authenticated := api.requireUserID(w, r); !authenticated {
		return
	}
	if !api.rateLimiter.Allow(r.Context(), "mail-discover", api.clientIP(r), mailDiscoverRateLimit, mailDiscoverRateWindow) {
		writeError(w, http.StatusTooManyRequests, ErrRateLimited)
		return
	}

	var req mailDiscoverRequest
	if !decodeStrictJSONBody(w, r, &req, mailDiscoverJSONBodyLimit) {
		return
	}

	result, err := api.mailDiscovery.Discover(r.Context(), req.Domain)
	if err != nil {
		if errors.Is(err, maildiscovery.ErrInvalidDomain) {
			writeValidationError(w, ErrMailDomainInvalid)
			return
		}
		writeError(w, http.StatusInternalServerError, ErrInternalError)
		return
	}

	writeJSON(w, http.StatusOK, result)
}
