package processor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"backend/internal/storage"
	"backend/internal/transfer"
)

type memoryTransferProvider struct {
	fakeProvider
	download   []byte
	files      map[string][]byte
	uploads    []string
	renames    []string
	storeShort bool
	verifyMode storage.VerificationMode
}

func (p *memoryTransferProvider) CreateParentDirectories(context.Context, string, string) error {
	return nil
}

func (p *memoryTransferProvider) VerificationMode() storage.VerificationMode {
	if p.verifyMode == "" {
		return storage.VerificationSizeOnly
	}
	return p.verifyMode
}

func (p *memoryTransferProvider) GetFileHash(context.Context, string, string) (string, error) {
	return "", storage.ErrChecksumNotAvailable
}

func (p *memoryTransferProvider) StreamDownload(_ context.Context, _, _ string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(p.download)), nil
}

func (p *memoryTransferProvider) StreamUpload(_ context.Context, _, filePath string, stream io.Reader, _ int64) error {
	data, err := io.ReadAll(stream)
	if err != nil {
		return err
	}
	if p.storeShort && len(data) > 0 {
		data = data[:len(data)-1]
	}
	p.uploads = append(p.uploads, filePath)
	p.files[filePath] = data
	return nil
}

func (p *memoryTransferProvider) StreamUploadChunked(ctx context.Context, kind, filePath string, stream io.Reader, size int64, _ chan<- int64) error {
	return p.StreamUpload(ctx, kind, filePath, stream, size)
}

func (p *memoryTransferProvider) FileExists(_ context.Context, _, filePath string) (bool, int64, error) {
	data, ok := p.files[filePath]
	return ok, int64(len(data)), nil
}

func (p *memoryTransferProvider) DeleteFile(_ context.Context, _, filePath string) error {
	delete(p.files, filePath)
	return nil
}

func (p *memoryTransferProvider) RenameFile(_ context.Context, _, oldPath, newPath string) error {
	data, ok := p.files[oldPath]
	if !ok {
		return fmt.Errorf("rename source %q missing", oldPath)
	}
	p.renames = append(p.renames, oldPath+"->"+newPath)
	delete(p.files, oldPath)
	p.files[newPath] = data
	return nil
}

// typedMemoryTransferProvider adds storage.TransferUploader on top of
// memoryTransferProvider, recording UploadOptions for typed upload assertions.
type typedMemoryTransferProvider struct {
	memoryTransferProvider
	uploadOpts []storage.UploadOptions
}

func (p *typedMemoryTransferProvider) StreamUploadWithOptions(ctx context.Context, kind, filePath string, stream io.Reader, size int64, opts storage.UploadOptions) (storage.UploadResult, error) {
	p.uploadOpts = append(p.uploadOpts, opts)
	return storage.UploadResult{}, p.StreamUpload(ctx, kind, filePath, stream, size)
}

func (p *typedMemoryTransferProvider) StreamUploadChunkedWithOptions(ctx context.Context, kind, filePath string, stream io.Reader, size int64, _ chan<- int64, opts storage.UploadOptions) (storage.UploadResult, error) {
	return p.StreamUploadWithOptions(ctx, kind, filePath, stream, size, opts)
}

type streamOnlyTransferSource struct {
	data []byte
}

func (s *streamOnlyTransferSource) StreamDownload(_ context.Context, _, _ string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.data)), nil
}

// metadataCall records one ApplyMetadata invocation.
type metadataCall struct {
	path         string
	meta         storage.FileMetadata
	finalPresent bool
	hasDeadline  bool
}

// metadataRecorder is the shared ApplyMetadata fake for migration and sync tests.
type metadataRecorder struct {
	err   error
	calls []metadataCall
}

func (r *metadataRecorder) record(ctx context.Context, files map[string][]byte, filePath string, meta storage.FileMetadata) error {
	_, present := files[filePath]
	_, deadline := ctx.Deadline()
	r.calls = append(r.calls, metadataCall{path: filePath, meta: meta, finalPresent: present, hasDeadline: deadline})
	return r.err
}

type metadataTransferTarget struct {
	memoryTransferProvider
	metadataRecorder
}

func (t *metadataTransferTarget) ApplyMetadata(ctx context.Context, _, filePath string, meta storage.FileMetadata) error {
	return t.record(ctx, t.files, filePath, meta)
}

// TestTransferRunAppliesMetadataToFinalPathUnderPolicy runs the real
// per-caller policies, so one table covers the migration and sync paths.
func TestTransferRunAppliesMetadataToFinalPathUnderPolicy(t *testing.T) {
	data := []byte("metadata policy")
	modified := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	withTime := storage.FileMetadata{ModifiedTime: modified}
	authErr := fmt.Errorf("denied: %w", storage.ErrAuth)
	otherErr := errors.New("props rejected")
	cases := []struct {
		name         string
		policy       *transfer.MetadataPolicy
		meta         storage.FileMetadata
		applyErr     error
		wantCalls    int
		wantFatalErr error // returned by transfer.Run
		wantMetaErr  error // reported in transfer.Result.MetadataErr
		wantDeadline bool
	}{
		{name: "nil policy never applies", meta: withTime},
		{name: "empty metadata is skipped", policy: &migrationMetadataPolicy},
		{name: "migration applies without a deadline", policy: &migrationMetadataPolicy, meta: withTime, wantCalls: 1},
		{name: "description alone is applied", policy: &migrationMetadataPolicy, meta: storage.FileMetadata{Description: "note"}, wantCalls: 1},
		{name: "migration never fails on auth", policy: &migrationMetadataPolicy, meta: withTime, applyErr: authErr, wantCalls: 1, wantMetaErr: authErr},
		{name: "migration reports other failures", policy: &migrationMetadataPolicy, meta: withTime, applyErr: otherErr, wantCalls: 1, wantMetaErr: otherErr},
		{name: "migration reports unsupported platform", policy: &migrationMetadataPolicy, meta: withTime, applyErr: storage.ErrUnsupportedOnPlatform, wantCalls: 1, wantMetaErr: storage.ErrUnsupportedOnPlatform},
		{name: "sync succeeds under a deadline", policy: &syncMetadataPolicy, meta: withTime, wantCalls: 1, wantDeadline: true},
		{name: "sync fails on auth", policy: &syncMetadataPolicy, meta: withTime, applyErr: authErr, wantCalls: 1, wantFatalErr: authErr, wantDeadline: true},
		{name: "sync ignores other failures", policy: &syncMetadataPolicy, meta: withTime, applyErr: otherErr, wantCalls: 1, wantMetaErr: otherErr, wantDeadline: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			target := &metadataTransferTarget{memoryTransferProvider: memoryTransferProvider{files: map[string][]byte{}}}
			target.err = c.applyErr
			req := transfer.Request{
				Context:          context.Background(),
				Source:           &streamOnlyTransferSource{data: data},
				Target:           target,
				ResourceType:     "files",
				SourcePath:       "/source",
				TargetPath:       "/target.tmp",
				VerificationPath: "/target",
				FileSize:         int64(len(data)),
				UploadOptions:    storage.UploadOptions{Metadata: c.meta},
				Metadata:         c.policy,
				// Promote the staging object so the final path exists when metadata runs.
				Finalize: func(context.Context) error {
					target.files["/target"] = target.files["/target.tmp"]
					delete(target.files, "/target.tmp")
					return nil
				},
			}
			result, err := transfer.Run(req)
			if c.wantFatalErr != nil {
				if !errors.Is(err, c.wantFatalErr) {
					t.Fatalf("error = %v, want %v", err, c.wantFatalErr)
				}
			} else if err != nil {
				t.Fatalf("transfer.Run() error = %v", err)
			}
			if len(target.calls) != c.wantCalls {
				t.Fatalf("ApplyMetadata calls = %v, want %d", target.calls, c.wantCalls)
			}
			if c.wantCalls > 0 {
				call := target.calls[0]
				if call.path != "/target" || !call.finalPresent {
					t.Fatalf("metadata applied to %q (final present=%v), want the promoted /target", call.path, call.finalPresent)
				}
				if !call.meta.ModifiedTime.Equal(c.meta.ModifiedTime) || call.meta.Description != c.meta.Description {
					t.Fatalf("applied metadata = %+v, want %+v", call.meta, c.meta)
				}
				if call.hasDeadline != c.wantDeadline {
					t.Fatalf("metadata context has deadline = %v, want %v", call.hasDeadline, c.wantDeadline)
				}
			}
			if c.wantFatalErr == nil && !errors.Is(result.MetadataErr, c.wantMetaErr) {
				t.Fatalf("MetadataErr = %v, want %v", result.MetadataErr, c.wantMetaErr)
			}
		})
	}
}
