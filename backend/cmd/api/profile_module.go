package main

import (
	"database/sql"
	"net/http"

	"backend/internal/db"
	"backend/internal/maildiscovery"
	"backend/internal/storage"
)

// profileDependencies contains only the infrastructure required by the
// connection-profile feature module. Cross-cutting request concerns stay owned
// by the root server and are injected as narrow functions.
type profileDependencies struct {
	db                  *sql.DB
	store               db.ProfileStore
	encryptionKey       string
	profiles            *ownedProfileAccess
	rateLimiter         rateLimiter
	sharePointDiscovery *storage.SharePointDiscoveryClient
	mailDiscovery       *maildiscovery.Service
	requestEnv
}

type profileAPI struct {
	profileDependencies
}

func newProfileAPI(deps profileDependencies) *profileAPI {
	deps.requestEnv = deps.requestEnv.withDefaults("profile")
	if deps.store == nil {
		deps.store = storeFor(deps.db, db.NewProfileStore)
	}
	if deps.profiles == nil {
		deps.profiles = newOwnedProfileAccess(deps.db, deps.encryptionKey, nil, nil, nil)
		deps.profiles.store = deps.store
	}
	if deps.sharePointDiscovery == nil {
		deps.sharePointDiscovery = storage.NewSharePointDiscoveryClient()
	}
	if deps.mailDiscovery == nil {
		deps.mailDiscovery = maildiscovery.NewService()
	}
	return &profileAPI{profileDependencies: deps}
}

func (s *APIServer) connectionProfiles() *profileAPI {
	return newProfileAPI(profileDependencies{
		requestEnv:    s.requestEnv(),
		db:            s.db,
		store:         storeFor(s.db, db.NewProfileStore),
		encryptionKey: s.encryptionKey,
		profiles:      s.profiles(),
		rateLimiter:   s.rateLimiter,
		mailDiscovery: s.mailDiscovery,
	})
}

// routes returns the connection-profile feature's route definitions for gateway wiring.
func (api *profileAPI) routes() []routeSpec {
	return []routeSpec{
		{pattern: "GET /api/profiles", access: routeAuthenticated, handler: api.handleListProfiles},
		{pattern: "POST /api/profiles", access: routeAuthenticated, handler: api.handleCreateProfile},
		{pattern: "GET /api/profiles/{id}", access: routeAuthenticated, handler: api.handleGetProfile},
		{pattern: "PUT /api/profiles/{id}", access: routeAuthenticated, handler: api.handleUpdateConnectionProfile},
		{pattern: "DELETE /api/profiles/{id}", access: routeAuthenticated, handler: api.handleDeleteProfile},
		{pattern: "POST /api/profiles/{id}/test", access: routeAuthenticated, handler: api.handleTestProfile},
		{pattern: "POST /api/sharepoint/sites", access: routeAuthenticated, handler: api.handleSharePointSearchSites},
		{pattern: "POST /api/sharepoint/libraries", access: routeAuthenticated, handler: api.handleSharePointListLibraries},
		{pattern: "GET /api/mail/presets", access: routeAuthenticated, handler: api.handleMailPresets},
		{pattern: "POST /api/mail/discover", access: routeAuthenticated, handler: api.handleMailDiscover},
	}
}

func (api *profileAPI) registerRoutesWithHandler(mux *http.ServeMux, authenticated func(http.Handler) http.Handler, overrideHandler http.HandlerFunc) {
	registerAuthenticatedRouteSpecs("profile", mux, api.routes(), authenticated, overrideHandler)
}
