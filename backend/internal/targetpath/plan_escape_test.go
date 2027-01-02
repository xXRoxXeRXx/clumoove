package targetpath

import "testing"

func TestPlanStaysBelowTargetDir(t *testing.T) {
	for _, tc := range []struct{ source, dir, want string }{
		{"/../../outside", "/exports/mail", "/exports/mail/outside"},
		{"../outside", "/exports", "/exports/outside"},
		{"/a/../../b", "/exports", "/exports/b"},
		{"/../b", "", "/b"},
		{"../b", "", "b"},
		{"a/b", "", "a/b"},
		{"", "", "."},
		{"", "/exports", "/exports"},
	} {
		for _, provider := range []string{"webdav", "immich"} {
			if got := Plan(tc.source, tc.dir, provider); got != tc.want {
				t.Errorf("Plan(%q, %q, %s) = %q, want %q", tc.source, tc.dir, provider, got, tc.want)
			}
		}
	}
}
