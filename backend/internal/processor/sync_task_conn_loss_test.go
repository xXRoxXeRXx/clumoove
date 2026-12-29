package processor

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"

	"backend/internal/storage"
)

type connLossSyncs struct{ failureFakeSyncs }

func (*connLossSyncs) AddSyncJobLiveBytesForGeneration(context.Context, string, int, int64) error {
	return nil
}

// connLossProvider is both sides of the sync and can lose its connection.
type connLossProvider struct {
	*typedMemoryTransferProvider
	down bool
}

func (p *connLossProvider) Connect(context.Context) (bool, error) {
	if p.down {
		return false, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	}
	return true, nil
}
func (*connLossProvider) Close() error { return nil }
func (*connLossProvider) InspectResource(context.Context, string, string) (storage.CloudResource, error) {
	return storage.CloudResource{}, nil
}
func (*connLossProvider) GetDirectoryListing(context.Context, string, string) ([]storage.CloudResource, error) {
	return nil, nil
}
func (*connLossProvider) CreateDirectory(context.Context, string, string) error { return nil }

func TestSyncConnectionLossStreakEndsWithASuccessfulTask(t *testing.T) {
	for _, action := range []string{"upload", "download", "mkdir", "delete", "conflict_copy"} {
		t.Run(action, func(t *testing.T) {
			task := newSyncFailureTask()
			task.ResourceType = "files"
			task.FilePath = "a.txt"
			task.FileSize = 4
			task.Metadata, _ = json.Marshal(map[string]string{"action": action})
			job := newSyncFailureJob("RUNNING")
			job.TargetDir = "/dst"
			syncs := &connLossSyncs{failureFakeSyncs{job: job}}
			provider := &connLossProvider{typedMemoryTransferProvider: newSyncFakeTarget(true)}
			provider.download = []byte("data")
			provider.files["/dst/a.txt"] = []byte("old!")
			p, err := NewProcessor(Config{
				WorkerID: "w-test", Syncs: syncs, Tasks: &failureFakeTasks{task: task},
				MaxThreads: 1, ProviderSlots: make(chan struct{}, 1),
				ProviderFactory: func(context.Context, string, string, string, string, ...storage.ProviderOption) (PooledProvider, error) {
					return provider, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			run := func(down bool) {
				provider.down = down
				pool := p.newWorkerPool()
				defer pool.Close()
				p.dispatchClaimedTask(context.Background(), syncFailurePayload(), 0, pool)
			}
			paused := func() bool {
				for _, call := range syncs.calls {
					if call == "job:3:PAUSED_CONNECTION_LOSS" {
						return true
					}
				}
				return false
			}

			run(true)
			run(true)
			run(false)
			if len(syncs.terminal) != 1 || syncs.terminal[0].Status != "COMPLETED" {
				t.Fatalf("the task did not succeed: %v", syncs.calls)
			}
			if _, ok := p.connLossTaskAttempts.Load(task.ID); ok {
				t.Error("the counter of the task was kept after it succeeded")
			}
			run(true)
			if paused() {
				t.Fatalf("an isolated connection loss paused the job: %v", syncs.calls)
			}
			run(true)
			run(true)
			if !paused() {
				t.Fatalf("three consecutive losses did not pause the job: %v", syncs.calls)
			}
		})
	}
}

func TestSkippedSyncTaskDoesNotEndTheConnectionLossStreak(t *testing.T) {
	syncs := &failureFakeSyncs{job: newSyncFailureJob("RUNNING")}
	task := newSyncFailureTask()
	p := syncFailureProcessor(syncs, task)
	p.recordConnLoss(task.SyncJobID)
	p.recordConnLossTask(task.ID)
	task.Status = "SKIPPED"

	if err := p.finishSyncTask(context.Background(), task, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.connLossTaskAttempts.Load(task.ID); ok {
		t.Error("the counter of a finished task was kept")
	}
	if got := p.recordConnLoss(task.SyncJobID); got != 2 {
		t.Errorf("job losses = %d, want 2", got)
	}
}

var _ SyncStore = (*connLossSyncs)(nil)
