package restore

import (
	"context"
	"fmt"
	"testing"

	"backend/internal/backuprepo"
	"backend/internal/storage"
)

func mustFormatV1(t *testing.T) backuprepo.Format {
	t.Helper()
	format, err := backuprepo.FormatForVersion(1)
	if err != nil {
		t.Fatal(err)
	}
	return format
}

func TestUnsupportedFormatVersionFailsRestoreItemWithoutReadingPacks(t *testing.T) {
	// Version 2 can be written, but not restored yet.
	for _, version := range []int{0, 2, 99} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			repoSrv := newBoxRestoreFakeServer("box-repo-token")
			defer repoSrv.close()
			targetSrv := newBoxRestoreFakeServer("box-target-token")
			defer targetSrv.close()
			// The repository holds a valid v1 pack, which must not be tried.
			coord, store := newBoxRestoreTestSetupWithTargetFactory(t, repoSrv, targetSrv, []byte("payload"), "/restored/target.txt", "RENAME",
				func(context.Context, string, string, string, string, ...storage.ProviderOption) (RestoreTarget, error) {
					t.Error("restore target was opened for an unsupported repository format")
					return nil, context.Canceled
				})
			store.repoConn.FormatVersion = version

			if worked, err := coord.PollOnce(context.Background()); err != nil || !worked {
				t.Fatalf("PollOnce() = (%v, %v), want (true, nil)", worked, err)
			}

			if store.failedCode != "BACKUP_REPOSITORY_FORMAT_UNSUPPORTED" || store.retriedCode != "" || store.completed {
				t.Errorf("item = (failed %q, retried %q, completed %v), want a permanent BACKUP_REPOSITORY_FORMAT_UNSUPPORTED", store.failedCode, store.retriedCode, store.completed)
			}
			repoSrv.mu.Lock()
			defer repoSrv.mu.Unlock()
			if repoSrv.fullDownloads != 0 || len(repoSrv.downloadRanges) != 0 {
				t.Errorf("repository downloads: full=%d ranges=%v, want none", repoSrv.fullDownloads, repoSrv.downloadRanges)
			}
		})
	}
}
