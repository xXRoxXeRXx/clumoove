package backup

import (
	"strings"

	"backend/internal/oauth"
	"backend/internal/storage"
)

// Connection identifies the storage account of one side of a backup or restore
// without credentials.
type Connection struct {
	Provider  string
	URL       string
	Username  string
	ProfileID string
	// AccountID is the provider-assigned OAuth account identifier, when
	// recorded on a job or fetched from the provider.
	AccountID string
	// OAuthUser is the OAuth user identifier stored on a saved profile, when
	// available.
	OAuthUser string
}

// SameAccountForOverlap reports whether a and b may lead to the same storage
// account for backup or restore overlap checks. When in doubt it returns true
// so a backup or restore cannot write into its own repository: URL and username
// case are ignored, S3 buckets match across access keys, SharePoint libraries
// match across accounts, and local connections always match.
func SameAccountForOverlap(a, b Connection) bool {
	providerA := strings.ToLower(strings.TrimSpace(a.Provider))
	providerB := strings.ToLower(strings.TrimSpace(b.Provider))
	if providerA == "" || providerA != providerB {
		return false
	}
	if providerA == "local" {
		return true
	}
	if providerA == "sharepoint" {
		// The URL names the library, which several accounts can share.
		return storage.SameLocation(providerA, strings.ToLower(a.URL), "", providerB, strings.ToLower(b.URL), "")
	}
	if !oauth.UsesOAuth(providerA, a.URL) {
		return storage.SameLocation(
			providerA, strings.ToLower(a.URL), strings.ToLower(a.Username),
			providerB, strings.ToLower(b.URL), strings.ToLower(b.Username),
		)
	}
	if a.AccountID != "" && b.AccountID != "" {
		return a.AccountID == b.AccountID
	}
	oauthUserA := strings.TrimSpace(a.OAuthUser)
	oauthUserB := strings.TrimSpace(b.OAuthUser)
	if oauthUserA != "" && oauthUserB != "" {
		return strings.EqualFold(oauthUserA, oauthUserB)
	}
	if a.ProfileID != "" && a.ProfileID == b.ProfileID {
		return true
	}
	nameA := strings.TrimSpace(a.Username)
	nameB := strings.TrimSpace(b.Username)
	return !UnknownOAuthName(nameA, providerA) && !UnknownOAuthName(nameB, providerB) && strings.EqualFold(nameA, nameB)
}

// SameLocationForCredentialReplacement reports whether a and b describe the
// same storage location when replacing saved backup credentials. When in doubt
// it returns false so credentials for a different account cannot overwrite a
// job's connection: username and URL path case must match, S3 buckets match
// across access keys, SharePoint checks the library URL, and other OAuth
// providers match by provider (and AccountID when known on both sides), leaving
// live account verification to the provider check after connecting.
func SameLocationForCredentialReplacement(a, b Connection) bool {
	if a.Provider == "" || a.Provider != b.Provider {
		return false
	}
	if oauth.UsesOAuth(a.Provider, a.URL) {
		if a.Provider == "sharepoint" && !storage.SameLocation(a.Provider, a.URL, "", b.Provider, b.URL, "") {
			return false
		}
		if a.AccountID != "" && b.AccountID != "" {
			return a.AccountID == b.AccountID
		}
		return true
	}
	return storage.SameLocation(a.Provider, a.URL, a.Username, b.Provider, b.URL, b.Username)
}

// UnknownOAuthName reports whether a stored OAuth username only stands for an
// unknown display name.
func UnknownOAuthName(name, provider string) bool {
	return name == "" || strings.EqualFold(name, provider) || name == "OAuth User" || name == "HiDrive User"
}
