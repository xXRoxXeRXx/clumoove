// Package transfer moves one file from a source to a target. Migration, sync and
// restore share it, so that upload choice, staging, promotion, timeouts and size
// verification behave the same everywhere. It knows nothing about tasks, claims
// or the database.
package transfer

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash"
	"io"
	"time"

	"backend/internal/storage"
	"backend/internal/throttle"
)

// Source opens the content of the file. It is called once per transfer.
type Source interface {
	StreamDownload(ctx context.Context, resourceType, path string) (io.ReadCloser, error)
}

type uploadTarget interface {
	StreamUpload(ctx context.Context, resourceType, path string, reader io.Reader, size int64) error
	StreamUploadChunked(ctx context.Context, resourceType, path string, reader io.Reader, size int64, progress chan<- int64) error
}

// Target is what every upload needs from the target provider.
type Target interface {
	uploadTarget
	storage.FileExister
}

// MetadataPolicy states how applying source file metadata to the target
// affects a transfer. Metadata is always applied after the destination has been
// finalized and size-verified, to the final (not staging) path. The zero value
// applies metadata without a timeout and never fails the transfer.
type MetadataPolicy struct {
	// Timeout bounds one ApplyMetadata call. Zero inherits the request context.
	Timeout time.Duration
	// FailOn reports whether an ApplyMetadata error fails the transfer. A nil
	// FailOn never fails it. Errors that do not fail the transfer are returned
	// in Result.MetadataErr so the caller decides whether to log them.
	FailOn func(error) bool
}

// Request contains the provider-facing part of a file transfer. It is
// intentionally independent of task persistence and queue lifecycle so it can
// be exercised with focused stream/existence adapters.
type Request struct {
	Context          context.Context
	Source           Source
	Target           Target
	SourceProvider   string
	TargetProvider   string
	ResourceType     string
	SourcePath       string
	TargetPath       string
	VerificationPath string
	TargetResourceID string
	UploadOptions    storage.UploadOptions
	FileSize         int64
	SourceHash       string
	Throttler        *throttle.MigrationThrottler
	// SourceThrottled is set by a source that applies the download limit itself.
	SourceThrottled bool
	// SourceBytes is set by a source that has to read a part of its data before it
	// can pass anything on. The timeout then allows for reading that many bytes in
	// addition to the upload, because the two alternate instead of overlapping.
	SourceBytes int64
	// Clock, if set, lets the source wait without using up the timeout.
	Clock *Clock
	// NeverResume avoids chunked uploads that continue partial data left at the
	// target path, for sources whose content may differ between attempts.
	NeverResume bool
	// FinishContext, if set, replaces Context once the upload is complete, for
	// callers that want to finish a file that is already uploaded.
	FinishContext context.Context
	Progress      chan<- int64
	// Finalize runs after the complete source stream has been uploaded and
	// before the destination is size-verified (for example, to promote an
	// overwrite temporary object).
	Finalize func(context.Context) error
	// AbortUpload runs when the upload or the source completeness check fails,
	// before Finalize, so a caller can remove its staging object. It is not
	// called for failures after Finalize has started.
	AbortUpload func(context.Context)
	// Metadata, when non-nil, applies UploadOptions.Metadata to the final path
	// through the target's optional MetadataApplier under the given policy. A
	// nil Metadata leaves the target untouched; a pointer to the zero
	// MetadataPolicy applies it and never fails the transfer. It is skipped
	// when there is no modification time or description to apply.
	Metadata *MetadataPolicy
}

// Result retains hashers that are complete when Run
// returns. Callers must read Sum before writing to either hasher again.
type Result struct {
	SourceAlgorithm string
	SourceHasher    hash.Hash
	TargetAlgorithm string
	TargetHasher    hash.Hash
	UploadReceipt   storage.UploadReceipt
	// MetadataErr is a metadata application failure the request's policy did
	// not treat as fatal.
	MetadataErr error
	// ConversionWarnings lists any provider-specific properties that were
	// dropped or simplified when converting the source record to an interchange
	// format (such as iCalendar or vCard).
	ConversionWarnings []string
}

// sourceHasherFor picks the hash streamed over the source bytes and the
// expected value to check it against. The provider's catalogue registration
// decides which algorithm is fixed and whether its listed hash is trusted.
func sourceHasherFor(provider, sourceHash string) (string, string, hash.Hash) {
	algo, expected := "SHA1", ""
	hasher, _ := storage.NewListedSourceHasher(algo)
	if sourceHash != "" && !storage.IgnoresListedSourceHash(provider) {
		parsed, value := storage.ParseHashString(sourceHash)
		if listed, ok := storage.NewListedSourceHasher(parsed); ok {
			algo, expected, hasher = parsed, value, listed
		}
	}
	if native := storage.NativeHashFor(provider); native.FixedOnSource {
		return native.Algorithm, expected, native.New()
	}
	return algo, expected, hasher
}

// targetHasherFor returns the target provider's declared native hash.
func targetHasherFor(provider string) (string, hash.Hash) {
	native := storage.NativeHashFor(provider)
	return native.Algorithm, native.New()
}

func upload(ctx context.Context, target uploadTarget, resourceType, targetPath string, reader io.Reader, fileSize int64, progress chan<- int64, opts storage.UploadOptions, neverResume bool) (storage.UploadResult, error) {
	if resourceType != "files" {
		if uploader, ok := target.(storage.RecordUploader); ok {
			warnings, err := uploader.UploadRecord(ctx, resourceType, targetPath, reader)
			return storage.UploadResult{ConversionWarnings: warnings}, err
		}
	}
	if neverResume && storage.ResumesChunkedUploads(target) {
		return storage.UploadResult{}, target.StreamUpload(ctx, resourceType, targetPath, reader, fileSize)
	}
	result, err := storage.StreamUploadWithOptions(ctx, target, resourceType, targetPath, reader, fileSize, progress, opts)
	if !errors.Is(err, storage.ErrCapabilityUnsupported) {
		return result, err
	}
	if fileSize > storage.DefaultChunkedUploadThreshold {
		return storage.UploadResult{}, target.StreamUploadChunked(ctx, resourceType, targetPath, reader, fileSize, progress)
	}
	return storage.UploadResult{}, target.StreamUpload(ctx, resourceType, targetPath, reader, fileSize)
}

// maxRecordBytes bounds the in-memory copy of one calendar or contact record.
const maxRecordBytes = 64 << 20

// bufferRecord reads a calendar or contact record and returns it with its actual
// size. Records are rendered on download, so the size recorded while indexing is
// only an estimate: an edit in between changes it without being an error.
func bufferRecord(stream io.Reader) (io.Reader, int64, error) {
	record, err := io.ReadAll(io.LimitReader(stream, maxRecordBytes+1))
	if err != nil {
		return nil, 0, err
	}
	if len(record) > maxRecordBytes {
		return nil, 0, fmt.Errorf("%w: record exceeds %d bytes", storage.ErrPermanentTransfer, maxRecordBytes)
	}
	return bytes.NewReader(record), int64(len(record)), nil
}

// The timeout of a transfer: every 50 MiB add one minute, up to timeoutMax. The
// download and the upload get the same one, so that neither ends before the other.
const (
	timeoutBase     = 5 * time.Minute
	timeoutPerChunk = 1 * time.Minute
	timeoutMax      = 12 * time.Hour
)

func timeout(size int64) time.Duration {
	if size <= 0 {
		return timeoutBase
	}
	return min(timeoutBase+time.Duration(size/storage.DefaultChunkedUploadThreshold)*timeoutPerChunk, timeoutMax)
}

// transferDeadline adds the time that a bandwidth limit makes unavoidable, which
// would otherwise end the transfer of every large file under a low limit.
func transferDeadline(req Request) time.Duration {
	size := req.FileSize + req.SourceBytes
	limit := timeout(size)
	if req.Throttler != nil {
		limit += req.Throttler.MinDuration(size)
	}
	return limit
}

// Run transfers one file: it streams the source to the target while hashing it,
// checks that the source was complete, finalizes the upload, verifies the size at
// the target and applies metadata.
func Run(req Request) (Result, error) {
	if req.Context == nil || req.Source == nil || req.Target == nil {
		return Result{}, fmt.Errorf("transfer requires context and providers")
	}
	deadline := transferDeadline(req)
	withTimeout := context.WithTimeout
	if req.Clock != nil {
		// One context for both directions, as they share the clock.
		ctx, cancel := req.Clock.start(req.Context, deadline)
		defer cancel()
		withTimeout = func(context.Context, time.Duration) (context.Context, context.CancelFunc) {
			return ctx, func() {}
		}
	}
	downloadCtx, cancelDownload := withTimeout(req.Context, deadline)
	defer cancelDownload()
	stream, err := req.Source.StreamDownload(downloadCtx, req.ResourceType, req.SourcePath)
	if err != nil {
		return Result{}, fmt.Errorf("failed to download from source: %w", err)
	}
	defer stream.Close()
	var conversionWarnings []string
	if wp, ok := stream.(storage.ConversionWarningProvider); ok {
		conversionWarnings = wp.ConversionWarnings()
	}

	sourceAlgo, expectedHash, sourceHasher := sourceHasherFor(req.SourceProvider, req.SourceHash)
	targetAlgo, targetHasher := targetHasherFor(req.TargetProvider)
	var hashWriter io.Writer = sourceHasher
	if sourceAlgo == targetAlgo {
		targetHasher = nil
	} else {
		hashWriter = io.MultiWriter(sourceHasher, targetHasher)
	}

	var downloadReader io.Reader = stream
	if req.Throttler != nil && !req.SourceThrottled {
		downloadReader = throttle.NewThrottledReader(downloadCtx, downloadReader, req.Throttler)
	}
	if req.ResourceType != "files" {
		downloadReader, req.FileSize, err = bufferRecord(downloadReader)
		if err != nil {
			return Result{}, fmt.Errorf("failed to download from source: %w", err)
		}
	}
	reader := storage.NewExactSizeReader(downloadReader, req.FileSize)
	hashingReader := io.TeeReader(reader, hashWriter)
	uploadCtx, cancelUpload := withTimeout(req.Context, deadline)
	defer cancelUpload()
	uploadOpts := req.UploadOptions
	if expectedHash != "" && uploadOpts.Checksum == "" {
		uploadOpts.Checksum = fmt.Sprintf("%s:%s", sourceAlgo, expectedHash)
	}
	uploadReader := io.Reader(hashingReader)
	if req.FileSize <= storage.DefaultChunkedUploadThreshold {
		uploadReader = &storage.ProgressReader{Reader: hashingReader, ProgressChan: req.Progress}
	}
	if req.Throttler != nil {
		uploadReader = throttle.NewUploadThrottledReader(uploadCtx, uploadReader, req.Throttler)
	}
	uploadResult, err := upload(uploadCtx, req.Target, req.ResourceType, req.TargetPath, uploadReader, req.FileSize, req.Progress, uploadOpts, req.NeverResume)
	if err != nil {
		if req.AbortUpload != nil {
			req.AbortUpload(req.Context)
		}
		return Result{}, fmt.Errorf("upload to target failed: %w", explainTimeout(uploadCtx, err))
	}
	if err := reader.Verify(); err != nil {
		if req.AbortUpload != nil {
			req.AbortUpload(req.Context)
		}
		return Result{}, explainTimeout(uploadCtx, err)
	}
	if req.FinishContext != nil {
		req.Context = req.FinishContext
	}
	if req.Finalize != nil {
		if err := req.Finalize(req.Context); err != nil {
			return Result{}, err
		}
	}
	if req.ResourceType == "files" {
		verificationPath := req.VerificationPath
		if verificationPath == "" {
			verificationPath = req.TargetPath
		}
		targetResourceID := uploadResult.Receipt.TargetResourceID
		if targetResourceID == "" {
			targetResourceID = req.TargetResourceID
		}
		exists, size, err := storage.VerifyTargetSizeByResourceID(req.Context, req.Target, req.ResourceType, verificationPath, targetResourceID)
		if err != nil {
			return Result{}, fmt.Errorf("failed to verify target size: %w", err)
		}
		if !exists || !storage.TargetSizeMatches(req.TargetProvider, verificationPath, size, req.FileSize) {
			return Result{}, fmt.Errorf("target size mismatch: got %d bytes, expected %d", size, req.FileSize)
		}
	}
	metadataFatal, metadataErr := applyMetadata(req)
	if metadataFatal {
		return Result{}, metadataErr
	}
	return Result{
		SourceAlgorithm:    sourceAlgo,
		SourceHasher:       sourceHasher,
		TargetAlgorithm:    targetAlgo,
		TargetHasher:       targetHasher,
		UploadReceipt:      uploadResult.Receipt,
		MetadataErr:        metadataErr,
		ConversionWarnings: append(conversionWarnings, uploadResult.ConversionWarnings...),
	}, nil
}

// applyMetadata applies the request's metadata under its policy. It
// reports whether the policy makes a failure fatal, with the application error.
func applyMetadata(req Request) (fatal bool, err error) {
	if req.Metadata == nil {
		return false, nil
	}
	meta := req.UploadOptions.Metadata
	if meta.ModifiedTime.IsZero() && meta.Description == "" {
		return false, nil
	}
	finalPath := req.VerificationPath
	if finalPath == "" {
		finalPath = req.TargetPath
	}
	ctx := req.Context
	if req.Metadata.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Metadata.Timeout)
		defer cancel()
	}
	err = storage.ApplyMetadata(ctx, req.Target, req.ResourceType, finalPath, meta)
	if errors.Is(err, storage.ErrCapabilityUnsupported) {
		return false, nil
	}
	return err != nil && req.Metadata.FailOn != nil && req.Metadata.FailOn(err), err
}

// WorkerHash is the stream hash recorded on a task. When the source and target
// algorithms differ it is the hash of the bytes written to the target, which
// the verifier promotes when it matches the target provider's native algorithm.
func (r Result) WorkerHash() string {
	algorithm, hasher := r.SourceAlgorithm, r.SourceHasher
	if r.TargetHasher != nil {
		algorithm, hasher = r.TargetAlgorithm, r.TargetHasher
	}
	return fmt.Sprintf("%s:%s", algorithm, formatHash(algorithm, hasher))
}

func formatHash(algo string, hasher hash.Hash) string {
	sum := hasher.Sum(nil)
	if algo == "QUICKXOR" {
		return base64.StdEncoding.EncodeToString(sum)
	}
	return fmt.Sprintf("%x", sum)
}
