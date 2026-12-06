package queue

import (
	"context"
	"errors"
	"testing"

	"backend/internal/db"
)

type fakeQueueTaskStore struct {
	db.TaskStore
	runningHashes []string
	listErr       error
}

func (f *fakeQueueTaskStore) ListRunningWorkerHashes(context.Context) ([]string, error) {
	return f.runningHashes, f.listErr
}

func TestGetAbandonedWorkerQueuesThroughTaskStore(t *testing.T) {
	q := &Queue{}

	if _, err := q.GetAbandonedWorkerQueues(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil TaskStore")
	}

	errStore := &fakeQueueTaskStore{listErr: errors.New("db down")}
	if _, err := q.GetAbandonedWorkerQueues(context.Background(), errStore); err == nil {
		t.Fatal("expected store error to propagate")
	}
}
