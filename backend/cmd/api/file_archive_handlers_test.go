package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"backend/internal/db"
	"backend/internal/storage"
)

func archiveTestResolved(provider storage.ManagerProvider) *resolvedFileProfile {
	manager, err := storage.NewFileManager("nextcloud", provider)
	if err != nil {
		panic(err)
	}
	return &resolvedFileProfile{
		profile: &db.ConnectionProfile{Provider: "nextcloud"},
		manager: manager,
		ctx:     context.Background(),
		close:   func() {},
	}
}

func archiveDirectory(path string) storage.CloudResource {
	return storage.CloudResource{Path: path, Name: pathBase(path), IsDir: true}
}

func archiveFile(path string, size int64) storage.CloudResource {
	return storage.CloudResource{Path: path, Name: pathBase(path), Size: size}
}

func pathBase(value string) string {
	for i := len(value) - 1; i >= 0; i-- {
		if value[i] == '/' {
			return value[i+1:]
		}
	}
	return value
}

func TestPlanFileArchiveTraversesBreadthFirst(t *testing.T) {
	provider := &legacyFileManagerTestProvider{listings: map[string][]storage.CloudResource{
		"/docs":        {archiveDirectory("/docs/nested"), archiveFile("/docs/a.txt", 2)},
		"/docs/nested": {archiveFile("/docs/nested/b.txt", 3)},
	}}
	members, err := planFileArchive(archiveTestResolved(provider), []batchReference{{reference: fileReference{Kind: "directory", Locator: storage.ManagerLocator{Path: "/docs"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 2 || members[0].name != "docs/a.txt" || members[1].name != "docs/nested/b.txt" {
		t.Fatalf("members = %#v", members)
	}
}

func TestPlanFileArchiveRejectsCyclesAndLimits(t *testing.T) {
	tests := []struct {
		name     string
		listings map[string][]storage.CloudResource
	}{
		{
			name: "cycle",
			listings: map[string][]storage.CloudResource{
				"/docs":      {archiveDirectory("/docs/loop")},
				"/docs/loop": {archiveDirectory("/docs")},
			},
		},
		{
			name: "declared byte limit",
			listings: map[string][]storage.CloudResource{
				"/docs": {archiveFile("/docs/large.bin", fileArchiveMaximumBytes+1)},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := planFileArchive(archiveTestResolved(&legacyFileManagerTestProvider{listings: test.listings}), []batchReference{{reference: fileReference{Kind: "directory", Locator: storage.ManagerLocator{Path: "/docs"}}}})
			if !errors.Is(err, storage.ErrManagerDirectoryCycle) && !errors.Is(err, storage.ErrManagerDirectoryTooLarge) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestWriteFileArchiveAddsFailureManifest(t *testing.T) {
	provider := &legacyFileManagerTestProvider{downloadErr: errors.New("provider failure")}
	var output bytes.Buffer
	if err := writeFileArchive(&output, archiveTestResolved(provider), []fileArchiveMember{{locator: storage.ManagerLocator{Path: "/missing.txt"}, name: "missing.txt"}}, fileArchiveMaximumBytes); err != nil {
		t.Fatal(err)
	}
	reader, err := zip.NewReader(bytes.NewReader(output.Bytes()), int64(output.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if len(reader.File) != 1 || reader.File[0].Name != "_clumoove-failures.json" {
		t.Fatalf("archive entries = %#v", reader.File)
	}
	stream, err := reader.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	manifest, err := io.ReadAll(stream)
	if err != nil || !bytes.Contains(manifest, []byte(ErrFilesProviderUnavailable)) || bytes.Contains(manifest, []byte("missing.txt")) {
		t.Fatalf("manifest = %q, err = %v", manifest, err)
	}
}

// underReportingProvider declares one byte per file but delivers five.
func underReportingProvider() *legacyFileManagerTestProvider {
	return &legacyFileManagerTestProvider{
		downloadContent: "12345",
		listings:        map[string][]storage.CloudResource{"/": {archiveFile("/a.txt", 1), archiveFile("/b.txt", 1)}},
	}
}

func TestWriteFileArchiveEnforcesReceivedBytes(t *testing.T) {
	resolved := archiveTestResolved(underReportingProvider())
	members := []fileArchiveMember{
		{locator: storage.ManagerLocator{Path: "/a.txt"}, name: "a.txt", size: 1},
		{locator: storage.ManagerLocator{Path: "/b.txt"}, name: "b.txt", size: 1},
	}

	var exact bytes.Buffer
	if err := writeFileArchive(&exact, resolved, members, 10); err != nil {
		t.Fatalf("archive at the exact limit: %v", err)
	}
	reader, err := zip.NewReader(bytes.NewReader(exact.Bytes()), int64(exact.Len()))
	if err != nil || len(reader.File) != 2 {
		t.Fatalf("archive at the exact limit is incomplete: reader = %+v, err = %v", reader, err)
	}

	var exceeded bytes.Buffer
	if err := writeFileArchive(&exceeded, resolved, members, 9); !errors.Is(err, errFileByteLimit) {
		t.Fatalf("error = %v, want %v", err, errFileByteLimit)
	}
	if _, err := zip.NewReader(bytes.NewReader(exceeded.Bytes()), int64(exceeded.Len())); err == nil {
		t.Fatal("archive over the limit was finalized as a valid ZIP")
	}
}

func TestStreamFileArchiveAbortsResponseOverLimit(t *testing.T) {
	resolved := archiveTestResolved(underReportingProvider())
	members := []fileArchiveMember{{locator: storage.ManagerLocator{Path: "/a.txt"}, name: "a.txt", size: 1}}
	for _, test := range []struct {
		name      string
		limit     int64
		wantAbort bool
	}{
		{name: "within limit", limit: 5},
		{name: "over limit", limit: 4, wantAbort: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				streamFileArchive(w, resolved, members, test.limit)
			}))
			defer server.Close()
			response, err := http.Get(server.URL)
			if err == nil {
				_, err = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
			}
			if (err != nil) != test.wantAbort {
				t.Fatalf("download error = %v, want abort = %t", err, test.wantAbort)
			}
		})
	}
}
