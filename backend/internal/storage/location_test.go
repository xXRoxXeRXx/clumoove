package storage

import "testing"

func TestSameLocation(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		a, b [3]string
		want bool
	}{
		"equal":             {[3]string{"webdav", "https://dav.example.test/files", "alice"}, [3]string{"webdav", "https://dav.example.test/files", "alice"}, true},
		"notation":          {[3]string{"webdav", "https://dav.example.test/files", "alice"}, [3]string{"webdav", "https://DAV.example.test/files/ ", " alice"}, true},
		"other provider":    {[3]string{"webdav", "https://dav.example.test", "alice"}, [3]string{"nextcloud", "https://dav.example.test", "alice"}, false},
		"other host":        {[3]string{"webdav", "https://dav.example.test", "alice"}, [3]string{"webdav", "https://dav.example.org", "alice"}, false},
		"other path":        {[3]string{"webdav", "https://dav.example.test/a", "alice"}, [3]string{"webdav", "https://dav.example.test/A", "alice"}, false},
		"other user":        {[3]string{"sftp", "sftp://host.example.test:22", "alice"}, [3]string{"sftp", "sftp://host.example.test:22", "Alice"}, false},
		"new S3 access key": {[3]string{"s3", "s3://bucket?endpoint=https%3A%2F%2Fs3.example.test&region=eu", "KEY1"}, [3]string{"s3", "s3://bucket?region=eu&endpoint=https://s3.example.test", "KEY2"}, true},
		"other S3 bucket":   {[3]string{"s3", "s3://bucket?region=eu", "KEY1"}, [3]string{"s3", "s3://other?region=eu", "KEY1"}, false},
		"other S3 endpoint": {[3]string{"s3", "s3://bucket?endpoint=https://a.example.test", "KEY1"}, [3]string{"s3", "s3://bucket?endpoint=https://b.example.test", "KEY1"}, false},
	} {
		if got := SameLocation(test.a[0], test.a[1], test.a[2], test.b[0], test.b[1], test.b[2]); got != test.want {
			t.Errorf("%s: SameLocation = %v, want %v", name, got, test.want)
		}
	}
}
