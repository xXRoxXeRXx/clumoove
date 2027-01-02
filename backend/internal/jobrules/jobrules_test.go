package jobrules

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

var (
	now     = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	webdav  = Endpoint{Provider: "webdav"}
	immich  = Endpoint{Provider: "immich"}
	dropbox = Endpoint{Provider: "dropbox"}
	imapEP  = Endpoint{Provider: "imap"}
	gmailEP = Endpoint{Provider: "gmail", URL: "imaps://imap.gmail.com:993"}
	outlook = Endpoint{Provider: "outlook", HasRefreshToken: true}
)

func assertRule(t *testing.T, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func TestSharedLimits(t *testing.T) {
	for _, tc := range []struct {
		threads, wantDefaulted int
		wantCheck, wantCreate  error
	}{
		{-1, 0, ErrThreadsOutOfRange, ErrThreadsOutOfRange},
		{0, 8, ErrThreadsOutOfRange, nil},
		{1, 1, nil, nil},
		{16, 16, nil, nil},
		{17, 0, ErrThreadsOutOfRange, ErrThreadsOutOfRange},
	} {
		assertRule(t, CheckThreads(tc.threads), tc.wantCheck)
		got, err := ThreadsOrDefault(tc.threads)
		assertRule(t, err, tc.wantCreate)
		if err == nil && got != tc.wantDefaulted {
			t.Fatalf("ThreadsOrDefault(%d) = %d, want %d", tc.threads, got, tc.wantDefaulted)
		}
	}
	for limit, want := range map[int]error{-1: ErrBandwidthOutOfRange, 0: nil, 1000: nil, 1001: ErrBandwidthOutOfRange} {
		assertRule(t, CheckBandwidth(limit), want)
	}
}

func TestNewMigration(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Migration)
		want   error
	}{
		"valid":                       {func(*Migration) {}, nil},
		"unknown provider":            {func(m *Migration) { m.Source.Provider = "nope" }, ErrProviderUnsupported},
		"imap to imap valid":          {func(m *Migration) { m.Source = imapEP; m.Target = imapEP; m.Paths = nil; m.Mails = []string{"/INBOX"} }, nil},
		"gmail app-pass to imap":      {func(m *Migration) { m.Source = gmailEP; m.Target = imapEP; m.Paths = nil; m.Mails = []string{"/INBOX"} }, nil},
		"gmail oauth to imap":         {func(m *Migration) { m.Source = Endpoint{Provider: "gmail", URL: "oauth://gmail", HasRefreshToken: true}; m.Target = imapEP; m.Paths = nil; m.Mails = []string{"/INBOX"} }, nil},
		"gmail oauth without refresh": {func(m *Migration) { m.Source = Endpoint{Provider: "gmail", URL: "oauth://gmail"}; m.Target = imapEP; m.Paths = nil; m.Mails = []string{"/INBOX"} }, ErrRefreshTokenMissing},
		"outlook to imap valid":       {func(m *Migration) { m.Source = outlook; m.Target = imapEP; m.Paths = nil; m.Mails = []string{"/INBOX"} }, nil},
		"outlook without refresh":     {func(m *Migration) { m.Source = Endpoint{Provider: "outlook"}; m.Target = imapEP; m.Paths = nil; m.Mails = []string{"/INBOX"} }, ErrRefreshTokenMissing},
		"imap to file export valid":   {func(m *Migration) { m.Source = imapEP; m.Target = webdav; m.Paths = nil; m.Mails = []string{"/INBOX"} }, nil},
		"gmail to file export valid":  {func(m *Migration) { m.Source = gmailEP; m.Target = Endpoint{Provider: "s3"}; m.Paths = nil; m.Mails = []string{"/INBOX"} }, nil},
		"outlook to file export":      {func(m *Migration) { m.Source = outlook; m.Target = Endpoint{Provider: "nextcloud"}; m.Paths = nil; m.Mails = []string{"/INBOX"} }, nil},
		"imap to immich rejected":     {func(m *Migration) { m.Source = imapEP; m.Target = immich; m.Paths = nil; m.Mails = []string{"/INBOX"} }, ErrInvalidResourceType},
		"mail export overwrite":       {func(m *Migration) { m.Source = imapEP; m.Target = webdav; m.Paths = nil; m.Mails = []string{"/INBOX"}; m.ConflictStrategy = "OVERWRITE" }, ErrMailConflictStrategy},
		"mail export rename":          {func(m *Migration) { m.Source = imapEP; m.Target = webdav; m.Paths = nil; m.Mails = []string{"/INBOX"}; m.ConflictStrategy = "RENAME" }, ErrMailConflictStrategy},
		"file source to imap invalid": {func(m *Migration) { m.Source = webdav; m.Target = imapEP }, ErrInvalidResourceType},
		"imap with files paths":       {func(m *Migration) { m.Source = imapEP; m.Target = imapEP; m.Paths = []string{"/a"}; m.Mails = []string{"/INBOX"} }, ErrInvalidResourceType},
		"imap overwrite rejected":     {func(m *Migration) { m.Source = imapEP; m.Target = imapEP; m.Paths = nil; m.Mails = []string{"/INBOX"}; m.ConflictStrategy = "OVERWRITE" }, ErrMailConflictStrategy},
		"imap rename rejected":        {func(m *Migration) { m.Source = imapEP; m.Target = imapEP; m.Paths = nil; m.Mails = []string{"/INBOX"}; m.ConflictStrategy = "RENAME" }, ErrMailConflictStrategy},
		"file source with mails":      {func(m *Migration) { m.Mails = []string{"/INBOX"} }, ErrInvalidResourceType},
		"nothing selected":            {func(m *Migration) { m.Paths = nil }, ErrNoSourcePaths},
		"source without refresh":      {func(m *Migration) { m.Source = dropbox }, ErrRefreshTokenMissing},
		"target without refresh":      {func(m *Migration) { m.Target = dropbox }, ErrRefreshTokenMissing},
		"unsupported calendars":       {func(m *Migration) { m.Target = immich; m.Calendars = []string{"c"} }, ErrInvalidResourceType},
		"unsupported contacts":        {func(m *Migration) { m.Target = immich; m.Contacts = []string{"c"} }, ErrInvalidResourceType},
		"unknown strategy":            {func(m *Migration) { m.ConflictStrategy = "MERGE" }, ErrConflictStrategyInvalid},
		"immich target overwrites":    {func(m *Migration) { m.Target = immich; m.ConflictStrategy = "OVERWRITE" }, ErrImmichConflictStrategy},
		"immich source overwrites":    {func(m *Migration) { m.Source = immich; m.ConflictStrategy = "OVERWRITE" }, nil},
		"too many threads":            {func(m *Migration) { m.Threads = 17 }, ErrThreadsOutOfRange},
		"negative threads":            {func(m *Migration) { m.Threads = -1 }, ErrThreadsOutOfRange},
		"too much bandwidth":          {func(m *Migration) { m.BandwidthLimitMbps = 1001 }, ErrBandwidthOutOfRange},
		"malformed start time":        {func(m *Migration) { m.ScheduledTime = "tomorrow" }, ErrInvalidScheduledTime},
		"past start time":             {func(m *Migration) { m.ScheduledTime = "2026-01-02T03:04:04Z" }, ErrScheduledTimePast},
	} {
		t.Run(name, func(t *testing.T) {
			m := Migration{Source: webdav, Target: webdav, Paths: []string{"/a"}}
			tc.change(&m)
			_, _, err := NewMigration(m, now)
			assertRule(t, err, tc.want)
		})
	}
}

func TestNewMigrationDefaultsAndStartTime(t *testing.T) {
	in := Migration{Source: webdav, Target: webdav, Paths: []string{"/a"}}
	want := in
	want.ConflictStrategy, want.TargetDir, want.Threads = "SKIP", "/", 8
	got, startAt, err := NewMigration(in, now)
	if err != nil || !startAt.IsZero() || !reflect.DeepEqual(got, want) {
		t.Fatalf("NewMigration() = %+v, %v, %v; want %+v", got, startAt, err, want)
	}

	in.ScheduledTime = "2026-01-02T04:00:00Z"
	if _, startAt, err = NewMigration(in, now); err != nil || !startAt.Equal(time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)) {
		t.Fatalf("scheduled start = %v, %v", startAt, err)
	}

	// Mail migrations default to 4 parallel connections instead of 8.
	mailIn := Migration{Source: imapEP, Target: imapEP, Mails: []string{"/INBOX"}}
	mailGot, _, err := NewMigration(mailIn, now)
	if err != nil {
		t.Fatalf("NewMigration(mail) error = %v", err)
	}
	if mailGot.Threads != 4 {
		t.Fatalf("mail default Threads = %d, want 4", mailGot.Threads)
	}
	if mailGot.ConflictStrategy != "SKIP" {
		t.Fatalf("mail default ConflictStrategy = %q, want SKIP", mailGot.ConflictStrategy)
	}

	// Mail export to file storage defaults to 4 threads, SKIP, and preserves TargetDir.
	exportIn := Migration{Source: imapEP, Target: webdav, Mails: []string{"/INBOX"}, TargetDir: "/MailExport"}
	exportGot, _, err := NewMigration(exportIn, now)
	if err != nil {
		t.Fatalf("NewMigration(mail export) error = %v", err)
	}
	if exportGot.Threads != 4 || exportGot.ConflictStrategy != "SKIP" || exportGot.TargetDir != "/MailExport" {
		t.Fatalf("mail export defaults = %+v, want Threads=4 ConflictStrategy=SKIP TargetDir=/MailExport", exportGot)
	}
}

func TestNewMigrationMailFolderMapping(t *testing.T) {
	// Valid mapping (including two source folders mapped to the same target) is normalized.
	mailIn := Migration{
		Source: imapEP,
		Target: imapEP,
		Mails:  []string{"/INBOX", "/Gesendete Objekte", "/OldSent"},
		MailFolderMapping: map[string]string{
			"Gesendete Objekte": "Sent Items",
			"/OldSent":          "/Sent Items",
		},
		ScheduledTime: "2026-01-02T04:00:00Z",
	}
	got, startAt, err := NewMigration(mailIn, now)
	if err != nil {
		t.Fatalf("NewMigration(mail mapping) error = %v", err)
	}
	if startAt.IsZero() {
		t.Fatalf("expected non-zero scheduled start time")
	}
	wantMap := map[string]string{
		"/Gesendete Objekte": "/Sent Items",
		"/OldSent":           "/Sent Items",
	}
	if !reflect.DeepEqual(got.MailFolderMapping, wantMap) {
		t.Fatalf("MailFolderMapping = %v, want %v", got.MailFolderMapping, wantMap)
	}

	// Non-mail migration with mail_folder_mapping is rejected.
	_, _, err = NewMigration(Migration{
		Source:            webdav,
		Target:            webdav,
		Paths:             []string{"/a"},
		MailFolderMapping: map[string]string{"/Sent": "/Sent Items"},
	}, now)
	assertRule(t, err, ErrInvalidResourceType)

	// Invalid folder paths in mail_folder_mapping are rejected.
	for name, badMap := range map[string]map[string]string{
		"empty target":     {"/Sent": ""},
		"root target":      {"/Sent": "/"},
		"traversal target": {"/Sent": "/../Secret"},
		"empty source":     {"": "/Sent"},
		"root source":      {"/": "/Sent"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := NewMigration(Migration{
				Source:            imapEP,
				Target:            imapEP,
				Mails:             []string{"/INBOX"},
				MailFolderMapping: badMap,
			}, now)
			assertRule(t, err, ErrMailFolderMappingInvalid)
		})
	}
}

func TestNewSync(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Sync)
		want   error
	}{
		"unknown provider":   {func(s *Sync) { s.Target.Provider = "nope" }, ErrProviderUnsupported},
		"immich":             {func(s *Sync) { s.Source = immich }, ErrImmichSyncUnsupported},
		"imap source":        {func(s *Sync) { s.Source = imapEP }, ErrProviderUnsupported},
		"imap target":        {func(s *Sync) { s.Target = imapEP }, ErrProviderUnsupported},
		"gmail source":       {func(s *Sync) { s.Source = gmailEP }, ErrProviderUnsupported},
		"gmail target":       {func(s *Sync) { s.Target = gmailEP }, ErrProviderUnsupported},
		"outlook source":     {func(s *Sync) { s.Source = outlook }, ErrProviderUnsupported},
		"outlook target":     {func(s *Sync) { s.Target = outlook }, ErrProviderUnsupported},
		"missing refresh":    {func(s *Sync) { s.Source = dropbox }, ErrRefreshTokenMissing},
		"with refresh":       {func(s *Sync) { s.Source = Endpoint{Provider: "dropbox", HasRefreshToken: true} }, nil},
		"unlisted interval":  {func(s *Sync) { s.IntervalMinutes = 90 }, ErrSyncIntervalInvalid},
		"negative interval":  {func(s *Sync) { s.IntervalMinutes = -5 }, ErrSyncIntervalInvalid},
		"too many threads":   {func(s *Sync) { s.Threads = 17 }, ErrThreadsOutOfRange},
		"negative bandwidth": {func(s *Sync) { s.BandwidthLimitMbps = -1 }, ErrBandwidthOutOfRange},
	} {
		t.Run(name, func(t *testing.T) {
			s := Sync{Source: webdav, Target: webdav}
			tc.change(&s)
			_, err := NewSync(s)
			assertRule(t, err, tc.want)
		})
	}

	want := Sync{
		Source: webdav, Target: webdav,
		SyncScope:       SyncScope{SelectedPaths: []string{}, TargetDir: "/", Direction: "one_way", ConflictStrategy: "OVERWRITE"},
		IntervalMinutes: 15, Threads: 8,
	}
	if got, err := NewSync(Sync{Source: webdav, Target: webdav}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("defaults = %+v, %v; want %+v", got, err, want)
	}
}

// Creating and editing a sync job must agree on every scope and interval.
func TestSyncCreateAndEditAgree(t *testing.T) {
	for name, tc := range map[string]struct {
		scope SyncScope
		want  error
	}{
		"whole root":        {SyncScope{SelectedPaths: []string{}}, nil},
		"all settings":      {SyncScope{SelectedPaths: []string{"/a"}, TargetDir: "/b", Direction: "two_way", ConflictStrategy: "RENAME"}, nil},
		"unknown direction": {SyncScope{SelectedPaths: []string{"/a"}, Direction: "sideways"}, ErrSyncDirectionInvalid},
		"unknown strategy":  {SyncScope{SelectedPaths: []string{"/a"}, ConflictStrategy: "MERGE"}, ErrConflictStrategyInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			_, createErr := NewSync(Sync{Source: webdav, Target: webdav, SyncScope: tc.scope})
			assertRule(t, createErr, tc.want)
			_, editErr := EditSyncScope("webdav", "webdav", tc.scope)
			assertRule(t, editErr, tc.want)
		})
	}
	for _, minutes := range []int{1, 5, 10, 15, 30, 60, 90, 360, 1440, 2880} {
		_, createErr := NewSync(Sync{Source: webdav, Target: webdav, IntervalMinutes: minutes})
		if editErr := CheckSyncInterval(minutes, 15); !errors.Is(createErr, editErr) {
			t.Fatalf("interval %d: create = %v, edit = %v", minutes, createErr, editErr)
		}
	}
}

func TestEditSync(t *testing.T) {
	_, err := EditSyncScope("webdav", "webdav", SyncScope{})
	assertRule(t, err, ErrNoSourcePaths)
	_, err = EditSyncScope("webdav", "immich", SyncScope{SelectedPaths: []string{}})
	assertRule(t, err, ErrImmichSyncUnsupported)

	got, err := EditSyncScope("webdav", "webdav", SyncScope{SelectedPaths: []string{}})
	if want := (SyncScope{SelectedPaths: []string{}, TargetDir: "/"}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("EditSyncScope() = %+v, %v; want %+v", got, err, want)
	}

	assertRule(t, CheckSyncInterval(90, 90), nil)
	assertRule(t, CheckSyncInterval(60, 90), nil)
	assertRule(t, CheckSyncInterval(45, 90), ErrSyncIntervalInvalid)
	assertRule(t, CheckSyncInterval(0, 0), ErrSyncIntervalInvalid)
}

func TestNewBackup(t *testing.T) {
	for name, tc := range map[string]struct {
		change   func(*Backup)
		want     error
		wantType string
	}{
		"valid":                  {func(*Backup) {}, nil, "files"},
		"unknown provider":       {func(b *Backup) { b.Source.Provider = "nope" }, ErrProviderUnsupported, ""},
		"immich":                 {func(b *Backup) { b.Target = immich }, ErrImmichBackupUnsupported, ""},
		"imap source defaults to mails":    {func(b *Backup) { b.Source = imapEP; b.SelectedPaths = []string{"/"} }, nil, "mails"},
		"imap source explicit mails":       {func(b *Backup) { b.Source = imapEP; b.ResourceType = "mails"; b.SelectedPaths = []string{"/INBOX"} }, nil, "mails"},
		"imap source explicit files":       {func(b *Backup) { b.Source = imapEP; b.ResourceType = "files" }, ErrProviderUnsupported, ""},
		"imap target":                      {func(b *Backup) { b.Target = imapEP }, ErrProviderUnsupported, ""},
		"imap to imap":                     {func(b *Backup) { b.Source = imapEP; b.Target = imapEP; b.ResourceType = "mails" }, ErrProviderUnsupported, ""},
		"gmail source":                     {func(b *Backup) { b.Source = gmailEP; b.SelectedPaths = []string{"/"} }, nil, "mails"},
		"gmail target":                     {func(b *Backup) { b.Target = gmailEP }, ErrProviderUnsupported, ""},
		"outlook source":                   {func(b *Backup) { b.Source = outlook; b.SelectedPaths = []string{"/"} }, nil, "mails"},
		"outlook target":                   {func(b *Backup) { b.Target = outlook }, ErrProviderUnsupported, ""},
		"missing refresh":                  {func(b *Backup) { b.Target = dropbox }, ErrRefreshTokenMissing, ""},
		"no paths":                         {func(b *Backup) { b.SelectedPaths = nil }, ErrBackupPathsInvalid, ""},
		"relative path":                    {func(b *Backup) { b.SelectedPaths = []string{"a"} }, ErrBackupPathsInvalid, ""},
		"parent reference":                 {func(b *Backup) { b.SelectedPaths = []string{"/a/../b"} }, ErrBackupPathsInvalid, ""},
		"backslash":                        {func(b *Backup) { b.SelectedPaths = []string{`/a\b`} }, ErrBackupPathsInvalid, ""},
		"duplicate paths":                  {func(b *Backup) { b.SelectedPaths = []string{"/a", "/a/"} }, ErrBackupPathsInvalid, ""},
		"nested paths":                     {func(b *Backup) { b.SelectedPaths = []string{"/a/b", "/a"} }, ErrBackupPathsInvalid, ""},
		"root and child":                   {func(b *Backup) { b.SelectedPaths = []string{"/", "/a"} }, ErrBackupPathsInvalid, ""},
		"paths with same prefix":           {func(b *Backup) { b.SelectedPaths = []string{"/a", "/ab"} }, nil, "files"},
		"no target folder":                 {func(b *Backup) { b.TargetDir = "" }, ErrFolderPathInvalid, ""},
		"target in source":                 {func(b *Backup) { b.SameAccount = true; b.TargetDir = "/docs/x" }, ErrBackupSourceTargetOverlap, ""},
		"source in target":                 {func(b *Backup) { b.SameAccount = true; b.TargetDir = "/" }, ErrBackupSourceTargetOverlap, ""},
		"other account":                    {func(b *Backup) { b.TargetDir = "/docs/x" }, nil, "files"},
		"invalid tuning":                   {func(b *Backup) { b.Threads = 17 }, ErrThreadsOutOfRange, ""},
		"explicit files":                   {func(b *Backup) { b.ResourceType = "files" }, nil, "files"},
		"mails on file source":             {func(b *Backup) { b.ResourceType = "mails" }, ErrProviderUnsupported, ""},
		"unsupported calendars resource":   {func(b *Backup) { b.ResourceType = "calendars" }, ErrInvalidResourceType, ""},
		"unknown resource":                 {func(b *Backup) { b.ResourceType = "notes" }, ErrInvalidResourceType, ""},
	} {
		t.Run(name, func(t *testing.T) {
			b := Backup{
				Source: webdav, Target: webdav, SelectedPaths: []string{"/docs/"}, TargetDir: "/backup/",
				BackupTuning: BackupTuning{CronExpression: "0 4 * * *", Timezone: "UTC", RetentionCount: 7, Threads: 2},
			}
			tc.change(&b)
			got, _, err := NewBackup(b, now)
			assertRule(t, err, tc.want)
			if tc.want == nil && got.ResourceType != tc.wantType {
				t.Errorf("ResourceType = %q, want %q", got.ResourceType, tc.wantType)
			}
		})
	}
}

func TestCheckBackupTuning(t *testing.T) {
	valid := BackupTuning{CronExpression: "0 4 * * *", Timezone: "UTC", RetentionCount: 7, Threads: 2}
	next, err := CheckBackupTuning(valid, now)
	if err != nil || !next.Equal(time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)) {
		t.Fatalf("next run = %v, %v", next, err)
	}
	for name, tc := range map[string]struct {
		change func(*BackupTuning)
		want   error
	}{
		"cron":               {func(b *BackupTuning) { b.CronExpression = "bad" }, ErrBackupCronInvalid},
		"timezone":           {func(b *BackupTuning) { b.Timezone = "Mars/Base" }, ErrBackupTimezoneInvalid},
		"no retention":       {func(b *BackupTuning) { b.RetentionCount = 0 }, ErrBackupRetentionInvalid},
		"too much retention": {func(b *BackupTuning) { b.RetentionCount = 366 }, ErrBackupRetentionInvalid},
		"no threads":         {func(b *BackupTuning) { b.Threads = 0 }, ErrThreadsOutOfRange},
	} {
		t.Run(name, func(t *testing.T) {
			tuning := valid
			tc.change(&tuning)
			_, err := CheckBackupTuning(tuning, now)
			assertRule(t, err, tc.want)
		})
	}
}

func TestCheckRefreshTokensGmailDualAuthMode(t *testing.T) {
	assertRule(t, checkRefreshTokens(Endpoint{Provider: "gmail", URL: "oauth://gmail", HasRefreshToken: false}), ErrRefreshTokenMissing)
	assertRule(t, checkRefreshTokens(Endpoint{Provider: "gmail", URL: "oauth://gmail", HasRefreshToken: true}), nil)
	assertRule(t, checkRefreshTokens(Endpoint{Provider: "gmail", URL: "imaps://imap.gmail.com:993", HasRefreshToken: false}), nil)
}
