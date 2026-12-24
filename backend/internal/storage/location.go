package storage

import (
	"net/url"
	"strings"
)

// SameLocation reports whether two connections without OAuth lead to the same
// account. For S3 the bucket decides: the username is an access key, which is a
// credential that can be replaced. Differences that may matter, such as the case
// of a username, count as different.
func SameLocation(providerA, urlA, usernameA, providerB, urlB, usernameB string) bool {
	if providerA != providerB || normalizeLocation(urlA) != normalizeLocation(urlB) {
		return false
	}
	return providerA == "s3" || strings.TrimSpace(usernameA) == strings.TrimSpace(usernameB)
}

func normalizeLocation(raw string) string {
	raw = strings.TrimSpace(raw)
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	parsed.Scheme, parsed.Host = strings.ToLower(parsed.Scheme), strings.ToLower(parsed.Host)
	parsed.Path, parsed.RawPath = strings.TrimRight(parsed.Path, "/"), ""
	parsed.RawQuery = parsed.Query().Encode()
	return parsed.String()
}
