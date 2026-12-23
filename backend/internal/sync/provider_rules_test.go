package sync

import (
	"testing"
	"time"

	"backend/internal/db"
)

func TestReservedSharePointPathsStayOutOfSync(t *testing.T) {
	newSide := func() (map[string]fileState, map[string]bool, map[string]string) {
		return map[string]fileState{"/Forms/a.docx": {}, "/Docs/_vti_x/b.txt": {}, "/Docs/~$c.docx": {}, "/Docs/Forms/d.txt": {}},
			map[string]bool{"/": true, "/Forms": true, "/Docs": true, "/Docs/_vti_x": true, "/Docs/Forms": true},
			map[string]string{"/Forms": "etag"}
	}
	drop := func(provider, targetDir string) (map[string]fileState, map[string]bool, map[string]string) {
		files, dirs, etags := newSide()
		dropReservedCounterparts("job", "source", provider, files, dirs, etags, func(p string) string { return getTargetAbsPath(p, targetDir) })
		return files, dirs, etags
	}

	files, dirs, etags := drop("sharepoint", "/")
	if _, ok := files["/Docs/Forms/d.txt"]; !ok || len(files) != 1 {
		t.Errorf("files = %v, want only the nested Forms file", files)
	}
	if dirs["/Forms"] || dirs["/Docs/_vti_x"] || !dirs["/"] || !dirs["/Docs"] || !dirs["/Docs/Forms"] || len(etags) != 0 {
		t.Errorf("dirs = %v, etags = %v", dirs, etags)
	}
	if files, _, _ = drop("sharepoint", "/Backup"); len(files) != 2 {
		t.Errorf("below a target folder /Forms is not reserved, files = %v", files)
	}
	if files, _, _ = drop("onedrive", "/"); len(files) != 4 {
		t.Errorf("OneDrive reserves nothing, files = %v", files)
	}

	// An entry left in an earlier baseline must not delete the user's file.
	source := map[string]fileState{"/Forms/a.docx": {Path: "/Forms/a.docx", Size: 1}}
	dropReservedCounterparts("job", "source", "sharepoint", source, map[string]bool{}, map[string]string{}, cleanRelPath)
	prev := map[string]db.SyncState{"/Forms/a.docx": {Size: 1}}
	renames, tasks := calculateFileDelta("job", "two_way", "OVERWRITE", true, source, map[string]fileState{}, prev, prev, contentRewriters{source: "onedrive", target: "sharepoint"})
	if len(renames)+len(tasks) != 0 {
		t.Errorf("tasks = %+v %+v, want none", renames, tasks)
	}
}

func TestRewrittenOfficeFilesMatchWithoutBaseline(t *testing.T) {
	edited := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, path, source, target string
		sourceTime, targetTime     time.Time
		sourceSize, targetSize     int64
		prev                       map[string]db.SyncState
		wantTasks                  int
	}{
		{"rewritten copy", "/Budget.xlsx", "nextcloud", "sharepoint", edited, edited, 48213, 49004, nil, 0},
		{"rewritten copy with upload time", "/Budget.xlsx", "nextcloud", "sharepoint", edited, edited.Add(time.Hour), 48213, 49004, nil, 0},
		{"SharePoint as source", "/Budget.xlsx", "sharepoint", "nextcloud", edited.Add(time.Hour), edited, 49004, 48213, nil, 0},
		{"source edited later", "/Budget.xlsx", "nextcloud", "sharepoint", edited.Add(time.Hour), edited, 48213, 49004, nil, 2},
		{"empty copy", "/Budget.xlsx", "nextcloud", "sharepoint", edited, edited, 48213, 0, nil, 2},
		{"other file type", "/notes.txt", "nextcloud", "sharepoint", edited, edited, 10, 11, nil, 2},
		{"other target", "/Budget.xlsx", "nextcloud", "onedrive", edited, edited, 48213, 49004, nil, 2},
		{"target edit with baseline", "/Budget.xlsx", "nextcloud", "sharepoint", edited, edited, 48213, 50000, map[string]db.SyncState{"/Budget.xlsx": {Size: 48213}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			renames, tasks := calculateFileDelta("job", "two_way", "RENAME", false,
				map[string]fileState{tc.path: {Path: tc.path, Size: tc.sourceSize, LastModified: tc.sourceTime}},
				map[string]fileState{tc.path: {Path: tc.path, Size: tc.targetSize, LastModified: tc.targetTime}},
				tc.prev, tc.prev, contentRewriters{source: tc.source, target: tc.target})
			if got := len(renames) + len(tasks); got != tc.wantTasks {
				t.Errorf("tasks = %+v %+v, want %d", renames, tasks, tc.wantTasks)
			}
		})
	}
}
