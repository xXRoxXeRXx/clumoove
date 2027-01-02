package sanitize

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"backend/internal/storage"
)

func TestSanitizeFilename_ForbiddenChars(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		provider string
		expected string
		reason   string
	}{
		{
			name:     "SMB colon",
			input:    "Bericht: 2026.pdf",
			provider: "smb",
			expected: "Bericht_ 2026.pdf",
			reason:   "forbidden_char",
		},
		{
			name:     "SMB multiple forbidden chars",
			input:    "file<>name|test.doc",
			provider: "smb",
			expected: "file__name_test.doc",
			reason:   "forbidden_char",
		},
		{
			name:     "SMB question mark and asterisk",
			input:    "what?is*this.txt",
			provider: "smb",
			expected: "what_is_this.txt",
			reason:   "forbidden_char",
		},
		{
			name:     "SMB double quote",
			input:    `say"hello".txt`,
			provider: "smb",
			expected: "say_hello_.txt",
			reason:   "forbidden_char",
		},
		{
			name:     "SMB backslash",
			input:    `path\file.txt`,
			provider: "smb",
			expected: "path_file.txt",
			reason:   "forbidden_char",
		},
		{
			name:     "OneDrive Windows restrictions",
			input:    "CON: report?.txt ",
			provider: "onedrive",
			expected: "_CON_ report_.txt",
			reason:   "forbidden_char",
		},
		{
			name:     "Dropbox slash",
			input:    "dir/file.txt",
			provider: "dropbox",
			expected: "dir_file.txt",
			reason:   "forbidden_char",
		},
		{
			name:     "Google slash",
			input:    "a/b.txt",
			provider: "google",
			expected: "a_b.txt",
			reason:   "forbidden_char",
		},
		{
			name:     "MEGA slash",
			input:    "folder/file.txt",
			provider: "mega",
			expected: "folder_file.txt",
			reason:   "forbidden_char",
		},
		{
			name:     "Koofr slash and backslash",
			input:    `folder\\report/final.txt`,
			provider: "koofr",
			expected: "folder__report_final.txt",
			reason:   "forbidden_char",
		},
		{
			name:     "Box slash and backslash",
			input:    `folder\report/final.txt`,
			provider: "box",
			expected: "folder_report_final.txt",
			reason:   "forbidden_char",
		},
		{
			name:     "Seafile emoji",
			input:    "🚀 Internal Projects & Campaign Planning",
			provider: "seafile",
			expected: "_ Internal Projects & Campaign Planning",
			reason:   "unsupported_unicode_symbol",
		},
		{
			name:     "Nextcloud no forbidden",
			input:    "normal.pdf",
			provider: "nextcloud",
			expected: "normal.pdf",
		},
		{
			name:     "WebDAV no forbidden",
			input:    "report:2026.pdf",
			provider: "webdav",
			expected: "report:2026.pdf",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := SanitizeFilename(tt.input, tt.provider)
			if result.SanitizedName != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result.SanitizedName)
			}
			if tt.reason != "" && !result.Changed {
				t.Error("expected Changed=true")
			}
			if tt.reason != "" && !containsReason(result.Reasons, tt.reason) {
				t.Errorf("expected reason %q, got %v", tt.reason, result.Reasons)
			}
			if tt.reason == "" && result.Changed {
				t.Errorf("expected no change, but got Changed=true with %v", result.Reasons)
			}
		})
	}
}

func TestSanitizeFilename_ReservedNames(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"aux.txt", "_aux.txt"},
		{"CON.log", "_CON.log"},
		{"prn.dat", "_prn.dat"},
		{"NUL", "_NUL"},
		{"com1.txt", "_com1.txt"},
		{"LPT9.doc", "_LPT9.doc"},
		{"normal.txt", "normal.txt"},
		{"auxiliary.txt", "auxiliary.txt"},
		{"con.foo", "_con.foo"},
		{"AUX.bar", "_AUX.bar"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := SanitizeFilename(tt.input, "smb")
			if result.SanitizedName != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result.SanitizedName)
			}
		})
	}
}

func TestSanitizeFilename_LengthTruncation(t *testing.T) {
	longName := strings.Repeat("a", 252) + ".pdf"
	result := SanitizeFilename(longName, "smb")
	if utf8.RuneCountInString(result.SanitizedName) > 255 {
		t.Errorf("expected length <= 255 runes, got %d", utf8.RuneCountInString(result.SanitizedName))
	}
	if !strings.HasSuffix(result.SanitizedName, ".pdf") {
		t.Error("expected extension .pdf to be preserved")
	}
	if !result.Changed {
		t.Error("expected Changed=true")
	}
	if !containsReason(result.Reasons, "length_truncated") {
		t.Errorf("expected reason length_truncated, got %v", result.Reasons)
	}
}

func TestSanitizeFilename_HiDriveLengthTruncation(t *testing.T) {
	longName := strings.Repeat("a", 252) + ".pdf" // 256 chars total
	result := SanitizeFilename(longName, "hidrive")
	if len(result.SanitizedName) > 255 {
		t.Errorf("expected HiDrive filename length <= 255 bytes, got %d", len(result.SanitizedName))
	}
	if !strings.HasSuffix(result.SanitizedName, ".pdf") {
		t.Error("expected extension .pdf to be preserved")
	}
	if !result.Changed {
		t.Error("expected Changed=true")
	}
	if GetMaxPathLength("hidrive") != 1020 {
		t.Errorf("expected HiDrive max path length to be 1020, got %d", GetMaxPathLength("hidrive"))
	}
	if !IsPathTooLong(strings.Repeat("a", 1021), "hidrive") {
		t.Error("expected IsPathTooLong=true for 1021 chars on hidrive")
	}
	if IsPathTooLong(strings.Repeat("a", 1020), "hidrive") {
		t.Error("expected IsPathTooLong=false for 1020 chars on hidrive")
	}
	unicodeName := SanitizeFilename(strings.Repeat("é", 255), "hidrive")
	if len(unicodeName.SanitizedName) > 255 {
		t.Errorf("expected HiDrive Unicode filename length <= 255 bytes, got %d", len(unicodeName.SanitizedName))
	}
	if !unicodeName.Changed || !containsReason(unicodeName.Reasons, "length_truncated") {
		t.Errorf("expected HiDrive Unicode name to be truncated, got %+v", unicodeName)
	}
}

func TestSanitizeFilename_LongExtensionIsBounded(t *testing.T) {
	longName := "a" + strings.Repeat(".x", 200)
	result := SanitizeFilename(longName, "smb")
	if got := utf8.RuneCountInString(result.SanitizedName); got > 255 {
		t.Errorf("expected length <= 255 runes, got %d", got)
	}
	if !result.Changed || !containsReason(result.Reasons, "length_truncated") {
		t.Errorf("expected long extension to be truncated, got %+v", result)
	}
}

func TestSanitizeFilename_MegaLengthTruncation(t *testing.T) {
	longName := strings.Repeat("a", 252) + ".pdf"
	result := SanitizeFilename(longName, "mega")
	if utf8.RuneCountInString(result.SanitizedName) > 255 {
		t.Errorf("expected MEGA filename length <= 255 runes, got %d", utf8.RuneCountInString(result.SanitizedName))
	}
	if !strings.HasSuffix(result.SanitizedName, ".pdf") {
		t.Error("expected extension .pdf to be preserved")
	}
	if !containsReason(result.Reasons, "length_truncated") {
		t.Errorf("expected reason length_truncated, got %v", result.Reasons)
	}
}

func TestOneDriveLimitsAndCaseSensitivity(t *testing.T) {
	if GetMaxPathLength("onedrive") != 400 {
		t.Errorf("OneDrive path length = %d, want 400", GetMaxPathLength("onedrive"))
	}
	if !IsPathTooLong(strings.Repeat("a", 401), "onedrive") {
		t.Error("expected 401-character OneDrive path to be too long")
	}
	if !IsCaseInsensitive("onedrive") {
		t.Error("onedrive should be case-insensitive")
	}
	if IsPathTooLong(strings.Repeat("é", 300), "onedrive") {
		t.Error("expected 300 Unicode characters to fit in OneDrive's 400-character limit")
	}
	if !IsPathTooLong(strings.Repeat("é", 401), "onedrive") {
		t.Error("expected 401 Unicode characters to exceed OneDrive's 400-character limit")
	}
}

func TestSharePointLimitsAndCaseSensitivity(t *testing.T) {
	if GetMaxPathLength("sharepoint") != 400 {
		t.Errorf("SharePoint path length = %d, want 400", GetMaxPathLength("sharepoint"))
	}
	if !IsPathTooLong(strings.Repeat("é", 401), "sharepoint") {
		t.Error("expected 401 Unicode characters to exceed SharePoint's 400-character limit")
	}
	if IsPathTooLong(strings.Repeat("é", 300), "sharepoint") {
		t.Error("expected 300 Unicode characters to fit in SharePoint's 400-character limit")
	}
	if !IsCaseInsensitive("sharepoint") {
		t.Error("sharepoint should be case-insensitive")
	}
	res := SanitizeFilename("CON:file?.txt ", "sharepoint")
	if res.SanitizedName != "_CON_file_.txt" {
		t.Errorf("SanitizeFilename(sharepoint) = %q, want %q", res.SanitizedName, "_CON_file_.txt")
	}
}

func TestSanitizeFilename_S3LongName(t *testing.T) {
	longName := strings.Repeat("b", 1020) + ".txt"
	result := SanitizeFilename(longName, "s3")
	if result.Changed {
		t.Error("expected no change for S3 name within 1024 limit")
	}
}

func TestSanitizeFilename_EmptyName(t *testing.T) {
	result := SanitizeFilename("", "smb")
	if result.SanitizedName != "unnamed_file" {
		t.Errorf("expected unnamed_file, got %q", result.SanitizedName)
	}
	if !result.Changed {
		t.Error("expected Changed=true")
	}
}

func TestSanitizeFilename_TrailingSpacesAndDots(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"file.txt ", "file.txt"},
		{"file.txt.", "file.txt"},
		{"file.txt. ", "file.txt"},
		{"file .txt", "file .txt"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := SanitizeFilename(tt.input, "smb")
			if result.SanitizedName != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result.SanitizedName)
			}
		})
	}
}

func TestSanitizeFilename_MultipleIssues(t *testing.T) {
	result := SanitizeFilename("CON:file?.txt", "smb")
	if result.SanitizedName != "_CON_file_.txt" {
		t.Errorf("expected _CON_file_.txt, got %q", result.SanitizedName)
	}
	if !containsReason(result.Reasons, "forbidden_char") {
		t.Error("expected forbidden_char reason")
	}
	if !containsReason(result.Reasons, "reserved_name") {
		t.Error("expected reserved_name reason")
	}
}

func TestSanitizeFilename_NoChange(t *testing.T) {
	result := SanitizeFilename("normal.pdf", "nextcloud")
	if result.Changed {
		t.Error("expected no change")
	}
	if result.SanitizedName != "normal.pdf" {
		t.Errorf("expected normal.pdf, got %q", result.SanitizedName)
	}
}

func TestIsCaseInsensitive(t *testing.T) {
	if !IsCaseInsensitive("dropbox") {
		t.Error("dropbox should be case-insensitive")
	}
	if !IsCaseInsensitive("google") {
		t.Error("google should be case-insensitive")
	}
	if !IsCaseInsensitive("smb") {
		t.Error("smb should be case-insensitive")
	}
	if !IsCaseInsensitive("koofr") {
		t.Error("koofr should be case-insensitive")
	}
	if !IsCaseInsensitive("box") {
		t.Error("box should be case-insensitive")
	}
	if IsCaseInsensitive("nextcloud") {
		t.Error("nextcloud should be case-sensitive")
	}
	if IsCaseInsensitive("webdav") {
		t.Error("webdav should be case-sensitive")
	}
	if IsCaseInsensitive("sftp") {
		t.Error("sftp should be case-sensitive")
	}
}

func TestGetForbiddenChars(t *testing.T) {
	smbChars := GetForbiddenChars("smb")
	if len(smbChars) != 9 {
		t.Errorf("expected 9 forbidden chars for SMB, got %d", len(smbChars))
	}

	dropboxChars := GetForbiddenChars("dropbox")
	if len(dropboxChars) != 1 || dropboxChars[0] != '/' {
		t.Errorf("expected [/] for dropbox, got %v", dropboxChars)
	}

	megaChars := GetForbiddenChars("mega")
	if len(megaChars) != 1 || megaChars[0] != '/' {
		t.Errorf("expected [/] for mega, got %v", megaChars)
	}
	koofrChars := GetForbiddenChars("koofr")
	if len(koofrChars) != 2 || koofrChars[0] != '\\' || koofrChars[1] != '/' {
		t.Errorf("expected [\\\\ /] for koofr, got %v", koofrChars)
	}
	boxChars := GetForbiddenChars("box")
	if len(boxChars) != 2 || boxChars[0] != '\\' || boxChars[1] != '/' {
		t.Errorf("expected [\\\\ /] for box, got %v", boxChars)
	}

	s3Chars := GetForbiddenChars("s3")
	if s3Chars != nil {
		t.Errorf("expected nil for s3, got %v", s3Chars)
	}

	for _, provider := range []string{"opencloud", "hidrive", "local", "ftp"} {
		chars := GetForbiddenChars(provider)
		if len(chars) != 1 || chars[0] != '/' {
			t.Errorf("expected [/] for %s, got %v", provider, chars)
		}
	}
}

func TestSanitizeFilename_SeafileEmojiSequence(t *testing.T) {
	result := SanitizeFilename("copyright\u00a9\ufe0f-family\U0001f468\u200d\U0001f469\u200d\U0001f467", "seafile")
	if result.SanitizedName != "copyright_-family___" {
		t.Errorf("expected symbols and their selectors to be replaced, got %q", result.SanitizedName)
	}
	if strings.ContainsRune(result.SanitizedName, '\ufe0f') || strings.ContainsRune(result.SanitizedName, '\u200d') {
		t.Errorf("expected no orphaned emoji selectors, got %q", result.SanitizedName)
	}
}

func TestSanitizeErrorRedactsCredentialsWithoutCorruptingOtherParameters(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"https://bearer-token@example.test/path", "https://***:***@example.test/path"},
		{"https://user%3Apass@example.test/path", "https://***:***@example.test/path"},
		{"https://files.example?owner=a@b", "https://files.example?owner=a@b"},
		{"request failed: https://example.test/?api_key=secret-value&mytoken=preserve", "request failed: https://example.test/?api_key=***&mytoken=preserve"},
		{"https://example.test/?client_secret=a&refresh_token=b&signature=c", "https://example.test/?client_secret=***&refresh_token=***&signature=***"},
	}
	for _, test := range tests {
		if got := SanitizeError(test.input); got != test.want {
			t.Errorf("SanitizeError(%q) = %q, want %q", test.input, got, test.want)
		}
	}
}

func TestSanitizeFilename_BoxRules(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		expected string
		changed  bool
		reason   string
	}{
		{name: "dot reserved", input: ".", expected: "_.", changed: true, reason: "reserved_name"},
		{name: "dotdot reserved", input: "..", expected: "_..", changed: true, reason: "reserved_name"},
		{name: "trailing space trimmed", input: "report.pdf ", expected: "report.pdf", changed: true, reason: "trailing_chars"},
		{name: "leading and trailing spaces trimmed", input: "  report.pdf  ", expected: "report.pdf", changed: true, reason: "trailing_chars"},
		{name: "spaced dot trimmed then reserved", input: " . ", expected: "_.", changed: true, reason: "reserved_name"},
		{name: "only spaces becomes unnamed_file", input: "   ", expected: "unnamed_file", changed: true, reason: "empty_after_sanitize"},
		{name: "trailing dot allowed on box", input: "report.pdf.", expected: "report.pdf.", changed: false},
		{name: "windows reserved allowed on box", input: "CON.txt", expected: "CON.txt", changed: false},
		{name: "normal name unchanged", input: "Quarterly Report (Q1).pdf", expected: "Quarterly Report (Q1).pdf", changed: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := SanitizeFilename(tc.input, "box")
			if res.SanitizedName != tc.expected || res.Changed != tc.changed {
				t.Fatalf("SanitizeFilename(%q, box) = %+v, want name=%q changed=%v", tc.input, res, tc.expected, tc.changed)
			}
			if tc.reason != "" && !containsReason(res.Reasons, tc.reason) {
				t.Fatalf("expected reason %q in %v", tc.reason, res.Reasons)
			}
		})
	}

	longName := strings.Repeat("a", 252) + ".pdf"
	longRes := SanitizeFilename(longName, "box")
	if utf8.RuneCountInString(longRes.SanitizedName) != 255 || !strings.HasSuffix(longRes.SanitizedName, ".pdf") || !longRes.Changed {
		t.Fatalf("Box 255-char truncation = %+v", longRes)
	}
}

func containsReason(reasons []string, reason string) bool {
	for _, r := range reasons {
		if r == reason {
			return true
		}
	}
	return false
}

func TestAllProvidersNameRulesTable(t *testing.T) {
	slash := []rune{'/'}
	slashes := []rune{'\\', '/'}
	windows := []rune{'\\', '/', ':', '*', '?', '"', '<', '>', '|'}

	tests := []struct {
		provider            string
		forbidden           []rune
		maxNameLen          int
		nameLenInBytes      bool
		maxPathLen          int
		pathLenInRunes      bool
		caseInsensitive     bool
		windowsReserved     bool
		replaceUnicodeSym   bool
		boxSpacesAndDotRule bool
	}{
		{"nextcloud", slash, 255, false, 4096, false, false, false, false, false},
		{"opencloud", slash, 255, false, 4096, false, false, false, false, false},
		{"webdav", slash, 255, false, 4096, false, false, false, false, false},
		{"dropbox", slash, 255, false, 4096, false, true, false, false, false},
		{"google", slash, 255, false, 4096, false, true, false, false, false},
		{"onedrive", windows, 255, false, 400, true, true, true, false, false},
		{"sharepoint", windows, 255, false, 400, true, true, true, false, false},
		{"hidrive", slash, 255, true, 1020, false, false, false, false, false},
		{"smb", windows, 255, false, 4096, false, true, true, false, false},
		{"s3", nil, 1024, false, 4096, false, false, false, false, false},
		{"sftp", slash, 255, false, 4096, false, false, false, false, false},
		{"ftp", slash, 255, false, 4096, false, false, false, false, false},
		{"magentacloud", slash, 255, false, 4096, false, false, false, false, false},
		{"koofr", slashes, 255, false, 4096, false, true, false, false, false},
		{"local", slash, 255, false, 4096, false, false, false, false, false},
		{"immich", nil, 255, false, 4096, false, false, false, false, false},
		{"seafile", slash, 255, false, 4096, false, false, false, true, false},
		{"mega", slash, 255, false, 4096, false, false, false, false, false},
		{"box", slashes, 255, false, 4096, false, true, false, false, true},
		{"imap", slash, 255, false, 4096, false, false, false, false, false},
		{"gmail", slash, 255, false, 4096, false, false, false, false, false},
		{"outlook", slash, 255, false, 4096, false, false, false, false, false},
	}

	if len(tests) != len(storage.ValidProviders) {
		t.Fatalf("table has %d providers, want %d (%v)", len(tests), len(storage.ValidProviders), storage.ValidProviders)
	}

	seen := make(map[string]bool, len(tests))
	for _, tc := range tests {
		seen[tc.provider] = true
		t.Run(tc.provider, func(t *testing.T) {
			if _, ok := storage.NameRulesFor(tc.provider); !ok {
				t.Fatalf("NameRulesFor(%q) returned ok=false", tc.provider)
			}
			if got := GetForbiddenChars(tc.provider); !reflect.DeepEqual(got, tc.forbidden) {
				t.Errorf("GetForbiddenChars(%q) = %q, want %q", tc.provider, got, tc.forbidden)
			}
			if got := getMaxFilenameLength(tc.provider); got != tc.maxNameLen {
				t.Errorf("getMaxFilenameLength(%q) = %d, want %d", tc.provider, got, tc.maxNameLen)
			}
			if got := GetMaxPathLength(tc.provider); got != tc.maxPathLen {
				t.Errorf("GetMaxPathLength(%q) = %d, want %d", tc.provider, got, tc.maxPathLen)
			}
			if got := IsCaseInsensitive(tc.provider); got != tc.caseInsensitive {
				t.Errorf("IsCaseInsensitive(%q) = %t, want %t", tc.provider, got, tc.caseInsensitive)
			}

			// Verify filename length unit (bytes vs runes) using 2-byte UTF-8 rune 'ä'.
			multibyteName := strings.Repeat("ä", tc.maxNameLen)
			nameRes := SanitizeFilename(multibyteName, tc.provider)
			if tc.nameLenInBytes {
				if !nameRes.Changed || len(nameRes.SanitizedName) > tc.maxNameLen {
					t.Errorf("expected byte-based truncation for %q, got %+v (len=%d)", tc.provider, nameRes, len(nameRes.SanitizedName))
				}
			} else if nameRes.Changed {
				t.Errorf("expected rune-based limit to accept %d 'ä' runes for %q, got changed=%v", tc.maxNameLen, tc.provider, nameRes.Changed)
			}

			// Verify path length unit (runes vs bytes) using 2-byte UTF-8 rune 'ä'.
			multibytePath := "/" + strings.Repeat("ä", tc.maxPathLen-1)
			tooLong := IsPathTooLong(multibytePath, tc.provider)
			if tc.pathLenInRunes && tooLong {
				t.Errorf("IsPathTooLong(%q) = true for %d-rune path, want false", tc.provider, tc.maxPathLen)
			}
			if !tc.pathLenInRunes && !tooLong {
				t.Errorf("IsPathTooLong(%q) = false for %d-byte path, want true", tc.provider, len(multibytePath))
			}

			// Verify Windows reserved + trailing rules.
			conRes := SanitizeFilename("CON.txt", tc.provider)
			if got := conRes.SanitizedName == "_CON.txt"; got != tc.windowsReserved {
				t.Errorf("SanitizeFilename(CON.txt, %q) = %q, windowsReserved=%t", tc.provider, conRes.SanitizedName, tc.windowsReserved)
			}
			trailRes := SanitizeFilename("note. ", tc.provider)
			if tc.windowsReserved {
				if trailRes.SanitizedName != "note" {
					t.Errorf("SanitizeFilename('note. ', %q) = %q, want 'note'", tc.provider, trailRes.SanitizedName)
				}
			} else if tc.boxSpacesAndDotRule {
				if trailRes.SanitizedName != "note." {
					t.Errorf("SanitizeFilename('note. ', %q) = %q, want 'note.'", tc.provider, trailRes.SanitizedName)
				}
			} else if trailRes.SanitizedName != "note. " {
				t.Errorf("SanitizeFilename('note. ', %q) = %q, want unchanged", tc.provider, trailRes.SanitizedName)
			}

			// Verify Unicode symbol replacement (Seafile).
			emojiRes := SanitizeFilename("🚀 plan.txt", tc.provider)
			if got := emojiRes.SanitizedName == "_ plan.txt"; got != tc.replaceUnicodeSym {
				t.Errorf("SanitizeFilename('🚀 plan.txt', %q) = %q, replaceUnicodeSym=%t", tc.provider, emojiRes.SanitizedName, tc.replaceUnicodeSym)
			}

			// Verify Box surrounding spaces & dot names.
			dotRes := SanitizeFilename("..", tc.provider)
			if got := dotRes.SanitizedName == "_.."; got != tc.boxSpacesAndDotRule {
				t.Errorf("SanitizeFilename('..', %q) = %q, boxSpacesAndDotRule=%t", tc.provider, dotRes.SanitizedName, tc.boxSpacesAndDotRule)
			}
		})
	}

	for _, p := range storage.ValidProviders {
		if !seen[p] {
			t.Errorf("ValidProvider %q is missing from TestAllProvidersNameRulesTable", p)
		}
	}
}
