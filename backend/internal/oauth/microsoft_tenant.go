package oauth

import (
	"fmt"
	"slices"
	"strings"
)

// Microsoft identity platform tenants supported by OneDrive and SharePoint.
const (
	// MicrosoftTenantCommon accepts work, school, and personal accounts. It
	// requires a multitenant app registration that also allows personal accounts.
	MicrosoftTenantCommon = "common"
	// MicrosoftTenantConsumers is the only tenant accepted for app registrations
	// limited to personal Microsoft accounts.
	MicrosoftTenantConsumers = "consumers"
)

const (
	aadCodeNotMultitenant       = 50194
	aadCodePersonalAccountsOnly = 9002331
)

// ParseMicrosoftTenant validates a configured tenant. Empty selects common.
func ParseMicrosoftTenant(raw string) (string, error) {
	switch tenant := strings.ToLower(strings.TrimSpace(raw)); tenant {
	case "":
		return MicrosoftTenantCommon, nil
	case MicrosoftTenantCommon, MicrosoftTenantConsumers:
		return tenant, nil
	default:
		return "", fmt.Errorf("must be %q or %q", MicrosoftTenantCommon, MicrosoftTenantConsumers)
	}
}

// CredentialSourceOption customizes a CredentialSource.
type CredentialSourceOption func(*CredentialSource)

// WithMicrosoftTenant selects the tenant used for Microsoft sign-in and token
// requests. An empty tenant keeps the default.
func WithMicrosoftTenant(tenant string) CredentialSourceOption {
	return func(s *CredentialSource) {
		if tenant == "" || tenant == MicrosoftTenantCommon {
			return
		}
		configs := make(map[string]ProviderConfig, len(s.configs))
		for provider, cfg := range s.configs {
			if isMicrosoftProvider(provider) {
				cfg.AuthURL = withMicrosoftTenant(cfg.AuthURL, tenant)
				cfg.TokenURL = withMicrosoftTenant(cfg.TokenURL, tenant)
			}
			configs[provider] = cfg
		}
		s.configs = configs
	}
}

func isMicrosoftProvider(provider string) bool {
	return provider == "onedrive" || provider == "sharepoint" || provider == "outlook"
}

func withMicrosoftTenant(endpoint, tenant string) string {
	return strings.Replace(endpoint, "/"+MicrosoftTenantCommon+"/", "/"+tenant+"/", 1)
}

func hasAADCode(body tokenErrorBody, code int) bool {
	return slices.Contains(body.ErrorCodes, code) ||
		strings.Contains(strings.ToUpper(body.ErrorDescription), fmt.Sprintf("AADSTS%d:", code))
}

func isPersonalAccountsOnlyError(body tokenErrorBody) bool {
	return hasAADCode(body, aadCodePersonalAccountsOnly)
}

// isRegistrationMismatchError reports errors that mean the app registration does
// not accept the endpoint, which says nothing about the refresh token.
func isRegistrationMismatchError(body tokenErrorBody) bool {
	return isPersonalAccountsOnlyError(body) || hasAADCode(body, aadCodeNotMultitenant)
}
