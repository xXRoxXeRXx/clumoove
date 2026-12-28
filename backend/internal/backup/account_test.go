package backup

import "testing"

func TestConnectionAccountComparisons(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		a, b        Connection
		wantOverlap bool
		wantCreds   bool
	}{
		// WebDAV
		{
			name:        "webdav identical",
			a:           Connection{Provider: "webdav", URL: "https://dav.example.test/files", Username: "alice"},
			b:           Connection{Provider: "webdav", URL: "https://dav.example.test/files", Username: "alice"},
			wantOverlap: true,
			wantCreds:   true,
		},
		{
			name:        "webdav trailing slash and host case",
			a:           Connection{Provider: "webdav", URL: "https://dav.example.test/files", Username: "alice"},
			b:           Connection{Provider: "webdav", URL: "https://DAV.example.test/files/", Username: " alice "},
			wantOverlap: true,
			wantCreds:   true,
		},
		{
			name:        "webdav username case differs",
			a:           Connection{Provider: "webdav", URL: "https://dav.example.test/files", Username: "alice"},
			b:           Connection{Provider: "webdav", URL: "https://dav.example.test/files", Username: "Alice"},
			wantOverlap: true,
			wantCreds:   false,
		},
		{
			name:        "webdav path case differs",
			a:           Connection{Provider: "webdav", URL: "https://dav.example.test/Files", Username: "alice"},
			b:           Connection{Provider: "webdav", URL: "https://dav.example.test/files", Username: "alice"},
			wantOverlap: true,
			wantCreds:   false,
		},
		{
			name:        "webdav different user",
			a:           Connection{Provider: "webdav", URL: "https://dav.example.test/files", Username: "alice"},
			b:           Connection{Provider: "webdav", URL: "https://dav.example.test/files", Username: "bob"},
			wantOverlap: false,
			wantCreds:   false,
		},
		{
			name:        "webdav edited profile with different URL",
			a:           Connection{Provider: "webdav", URL: "https://a.example.test", Username: "alice", ProfileID: "p-1"},
			b:           Connection{Provider: "webdav", URL: "https://b.example.test", Username: "alice", ProfileID: "p-1"},
			wantOverlap: false,
			wantCreds:   false,
		},
		{
			name:        "different providers",
			a:           Connection{Provider: "webdav", URL: "https://dav.example.test", Username: "alice"},
			b:           Connection{Provider: "nextcloud", URL: "https://dav.example.test", Username: "alice"},
			wantOverlap: false,
			wantCreds:   false,
		},

		// S3
		{
			name:        "s3 same bucket different access keys",
			a:           Connection{Provider: "s3", URL: "s3://bucket?endpoint=https%3A%2F%2Fs3.example.test&region=eu", Username: "KEY1"},
			b:           Connection{Provider: "s3", URL: "s3://bucket?region=eu&endpoint=https://s3.example.test", Username: "KEY2"},
			wantOverlap: true,
			wantCreds:   true,
		},
		{
			name:        "s3 trailing slash and different access key",
			a:           Connection{Provider: "s3", URL: "https://s3.example.test/bucket", Username: "KEY1"},
			b:           Connection{Provider: "s3", URL: "https://s3.example.test/bucket/", Username: "KEY2"},
			wantOverlap: true,
			wantCreds:   true,
		},
		{
			name:        "s3 bucket path case differs",
			a:           Connection{Provider: "s3", URL: "https://s3.example.test/Bucket", Username: "KEY1"},
			b:           Connection{Provider: "s3", URL: "https://s3.example.test/bucket", Username: "KEY2"},
			wantOverlap: true,
			wantCreds:   false,
		},
		{
			name:        "s3 different bucket",
			a:           Connection{Provider: "s3", URL: "s3://bucket-a?region=eu", Username: "KEY1"},
			b:           Connection{Provider: "s3", URL: "s3://bucket-b?region=eu", Username: "KEY1"},
			wantOverlap: false,
			wantCreds:   false,
		},

		// OAuth (non-SharePoint)
		{
			name:        "oauth same account ID despite different URL and name",
			a:           Connection{Provider: "google", URL: "oauth://google", Username: "Ada", AccountID: "acct-1"},
			b:           Connection{Provider: "google", URL: "https://www.googleapis.com", Username: "google", AccountID: "acct-1"},
			wantOverlap: true,
			wantCreds:   true,
		},
		{
			name:        "oauth different account ID despite same profile and name",
			a:           Connection{Provider: "google", URL: "oauth://google", Username: "Ada", ProfileID: "p-1", AccountID: "acct-1"},
			b:           Connection{Provider: "google", URL: "oauth://google", Username: "Ada", ProfileID: "p-1", AccountID: "acct-2"},
			wantOverlap: false,
			wantCreds:   false,
		},
		{
			name:        "oauth same oauth_user case-insensitive",
			a:           Connection{Provider: "onedrive", URL: "oauth://onedrive", OAuthUser: "Ada@Contoso.test"},
			b:           Connection{Provider: "onedrive", URL: "oauth://onedrive", OAuthUser: "ada@contoso.test"},
			wantOverlap: true,
			wantCreds:   true,
		},
		{
			name:        "oauth different oauth_user",
			a:           Connection{Provider: "onedrive", URL: "oauth://onedrive", OAuthUser: "ada@contoso.test", Username: "Ada"},
			b:           Connection{Provider: "onedrive", URL: "oauth://onedrive", OAuthUser: "bob@contoso.test", Username: "Ada"},
			wantOverlap: false,
			wantCreds:   true, // pre-connect credential check verifies live account ID after connecting
		},
		{
			name:        "oauth unrecorded same profile ID",
			a:           Connection{Provider: "dropbox", URL: "oauth://dropbox", Username: "dropbox", ProfileID: "p-1"},
			b:           Connection{Provider: "dropbox", URL: "https://api.dropbox.com", Username: "dropbox", ProfileID: "p-1"},
			wantOverlap: true,
			wantCreds:   true,
		},
		{
			name:        "oauth unrecorded same display name different case",
			a:           Connection{Provider: "google", URL: "oauth://google", Username: "Ada"},
			b:           Connection{Provider: "google", URL: "oauth://google", Username: "ada"},
			wantOverlap: true,
			wantCreds:   true,
		},
		{
			name:        "oauth unrecorded fallback placeholder names",
			a:           Connection{Provider: "google", URL: "oauth://google", Username: "google"},
			b:           Connection{Provider: "google", URL: "oauth://google", Username: "google"},
			wantOverlap: false,
			wantCreds:   true, // pre-connect credential check allows live account/repository verification
		},
		{
			name:        "oauth different providers",
			a:           Connection{Provider: "google", AccountID: "acct-1"},
			b:           Connection{Provider: "dropbox", AccountID: "acct-1"},
			wantOverlap: false,
			wantCreds:   false,
		},

		// SharePoint
		{
			name:        "sharepoint same library different accounts",
			a:           Connection{Provider: "sharepoint", URL: "oauth://sharepoint/sites/team", AccountID: "acct-1"},
			b:           Connection{Provider: "sharepoint", URL: "oauth://sharepoint/sites/team/", AccountID: "acct-2"},
			wantOverlap: true,
			wantCreds:   false,
		},
		{
			name:        "sharepoint same library pre-connect",
			a:           Connection{Provider: "sharepoint", URL: "oauth://sharepoint/sites/team", AccountID: "acct-1"},
			b:           Connection{Provider: "sharepoint", URL: "oauth://sharepoint/sites/team/"},
			wantOverlap: true,
			wantCreds:   true,
		},
		{
			name:        "sharepoint same library path case differs",
			a:           Connection{Provider: "sharepoint", URL: "oauth://sharepoint/sites/Team"},
			b:           Connection{Provider: "sharepoint", URL: "oauth://sharepoint/sites/team"},
			wantOverlap: true,
			wantCreds:   false,
		},
		{
			name:        "sharepoint different library same account",
			a:           Connection{Provider: "sharepoint", URL: "oauth://sharepoint/sites/a", AccountID: "acct-1"},
			b:           Connection{Provider: "sharepoint", URL: "oauth://sharepoint/sites/b", AccountID: "acct-1"},
			wantOverlap: false,
			wantCreds:   false,
		},

		// Local storage
		{
			name:        "local both empty",
			a:           Connection{Provider: "local"},
			b:           Connection{Provider: "local"},
			wantOverlap: true,
			wantCreds:   true,
		},
		{
			name:        "local ignores unexpected metadata for overlap only",
			a:           Connection{Provider: "local", Username: "alice"},
			b:           Connection{Provider: "local", Username: "Alice"},
			wantOverlap: true,
			wantCreds:   false,
		},
		{
			name:        "local vs webdav",
			a:           Connection{Provider: "local"},
			b:           Connection{Provider: "webdav"},
			wantOverlap: false,
			wantCreds:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := SameAccountForOverlap(tc.a, tc.b); got != tc.wantOverlap {
				t.Errorf("SameAccountForOverlap(%+v, %+v) = %v, want %v", tc.a, tc.b, got, tc.wantOverlap)
			}
			if got := SameLocationForCredentialReplacement(tc.a, tc.b); got != tc.wantCreds {
				t.Errorf("SameLocationForCredentialReplacement(%+v, %+v) = %v, want %v", tc.a, tc.b, got, tc.wantCreds)
			}
		})
	}
}
