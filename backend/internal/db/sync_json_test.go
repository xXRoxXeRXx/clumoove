package db

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"
)

func TestSyncJobMarshalJSONFormatsTokenExpiry(t *testing.T) {
	sourceExpiry := time.Date(2026, time.August, 12, 10, 30, 0, 0, time.UTC)
	targetExpiry := sourceExpiry.Add(time.Hour)

	payload, err := json.Marshal(SyncJob{
		SourceTokenExpiresAt: sql.NullTime{Time: sourceExpiry, Valid: true},
		TargetTokenExpiresAt: sql.NullTime{Time: targetExpiry, Valid: true},
	})
	if err != nil {
		t.Fatalf("MarshalJSON() error: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("Unmarshal() error: %v", err)
	}
	if got, want := decoded["source_token_expires_at"], sourceExpiry.Format(time.RFC3339); got != want {
		t.Errorf("source_token_expires_at = %#v, want %q", got, want)
	}
	if got, want := decoded["target_token_expires_at"], targetExpiry.Format(time.RFC3339); got != want {
		t.Errorf("target_token_expires_at = %#v, want %q", got, want)
	}
}

func TestSyncJobMarshalJSONProjectsProfileReferences(t *testing.T) {
	payload, err := json.Marshal(SyncJob{
		SourceProfileID: sql.NullString{String: "source-profile", Valid: true},
		TargetProfileID: sql.NullString{},
	})
	if err != nil {
		t.Fatalf("MarshalJSON() error: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("Unmarshal() error: %v", err)
	}
	if got, want := decoded["source_profile_id"], "source-profile"; got != want {
		t.Errorf("source_profile_id = %#v, want %q", got, want)
	}
	if got := decoded["target_profile_id"]; got != nil {
		t.Errorf("target_profile_id = %#v, want nil", got)
	}
}

func TestSyncJobMarshalJSONAlwaysSendsSelectedPaths(t *testing.T) {
	for name, tc := range map[string]struct {
		paths StringArray
		want  string
	}{
		"null is the whole root":  {nil, `[]`},
		"empty is the whole root": {StringArray{}, `[]`},
		"selection":               {StringArray{"/docs"}, `["/docs"]`},
	} {
		payload, err := json.Marshal(SyncJob{SelectedPaths: tc.paths})
		if err != nil {
			t.Fatalf("%s: MarshalJSON() error: %v", name, err)
		}
		var decoded map[string]json.RawMessage
		if err := json.Unmarshal(payload, &decoded); err != nil {
			t.Fatalf("%s: Unmarshal() error: %v", name, err)
		}
		if got := string(decoded["selected_paths"]); got != tc.want {
			t.Errorf("%s: selected_paths = %s, want %s", name, got, tc.want)
		}
	}
}
