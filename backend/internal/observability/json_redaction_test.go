package observability

import (
	"strings"
	"testing"
)

func TestRedactJSONMembers(t *testing.T) {
	for _, input := range []string{
		`provider said {"access_token":"LEAK"}`,
		`{"user":"x", "password" : "LEAK with spaces, and \" quotes LEAK"}`,
		`{"data":{"client_secret":"LEAK"},"ok":true}`,
		`body="{\"refresh_token\":\"LEAK more\"}"`,
		`{"api_key":12345LEAK}`,
	} {
		if got := Redact(input); strings.Contains(got, "LEAK") {
			t.Errorf("Redact(%s) leaked: %s", input, got)
		}
	}
	if got := Redact(`{"error_code":"SAFE","count":3}`); !strings.Contains(got, "SAFE") || !strings.Contains(got, "3") {
		t.Errorf("Redact() removed safe values: %s", got)
	}
}
