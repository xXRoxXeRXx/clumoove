package restore

import (
	"context"
	"io"
	"sync/atomic"

	"backend/internal/backuprepo"
	"backend/internal/storage"
	"backend/internal/throttle"
	"backend/internal/transfer"
)

// backupSource rebuilds one file from its backup blocks as the source of a
// transfer. It opens a single stream.
type backupSource struct {
	// rebuild writes the file. It must fail if the content is not what the backup
	// recorded, because the end of the stream releases the file to the target.
	rebuild func(ctx context.Context, destination io.Writer) error
	// clock keeps the wait for a pack reader out of the timeout of the transfer.
	clock *transfer.Clock
	// err is why the file could not be rebuilt. Uploads do not always pass on the
	// error of their reader. It is only set once the stream is closed.
	err error
}

func (s *backupSource) StreamDownload(ctx context.Context, _, _ string) (io.ReadCloser, error) {
	ctx, cancel := context.WithCancel(ctx)
	reader, writer := io.Pipe()
	stream := &rebuiltFile{PipeReader: reader, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(stream.done)
		err := s.rebuild(ctx, writer)
		if !stream.closed.Load() { // Otherwise the error only says that the upload ended early.
			s.err = err
		}
		_ = writer.CloseWithError(err)
	}()
	return stream, nil
}

type rebuiltFile struct {
	*io.PipeReader
	cancel context.CancelFunc
	closed atomic.Bool
	done   chan struct{}
}

// Close waits for the rebuild to end, because it uses the connection to the
// repository and the data keys, which the caller releases next.
func (f *rebuiltFile) Close() error {
	f.closed.Store(true)
	f.cancel()
	err := f.PipeReader.Close()
	<-f.done
	return err
}

// newBackupSource reads the blocks as ranges if the repository allows it and as
// full packs otherwise. The download limit applies to what is read from the
// repository, which can be more than the size of the file.
func (c *Coordinator) newBackupSource(repository RepositorySource, format backuprepo.Format, recipes []BlockRecipe, size int64, expected [32]byte, throttler *throttle.MigrationThrottler) *backupSource {
	limited := func(ctx context.Context, reader io.ReadCloser) io.ReadCloser {
		return &throttledReadCloser{ReadCloser: reader, reader: throttle.NewThrottledReader(ctx, reader, throttler)}
	}
	var openRange RangeOpener
	if storage.SupportsRangeDownload(repository) {
		openRange = func(ctx context.Context, packPath string, offset, length int64) (io.ReadCloser, error) {
			reader, err := storage.StreamDownloadRange(ctx, repository, "files", packPath, offset, length)
			if err != nil {
				return nil, err
			}
			return limited(ctx, reader), nil
		}
	}
	clock := &transfer.Clock{}
	openPack := func(ctx context.Context, packPath string) (io.ReadCloser, error) {
		if err := clock.Wait(func() error { return c.packReaders.Acquire(ctx) }); err != nil {
			return nil, err
		}
		reader, err := repository.StreamDownload(ctx, "files", packPath)
		if err != nil {
			c.packReaders.Release()
			return nil, err
		}
		return &limitedReadCloser{ReadCloser: limited(ctx, reader), release: c.packReaders.Release}, nil
	}
	return &backupSource{clock: clock, rebuild: func(ctx context.Context, destination io.Writer) error {
		return ReconstructFileWithRanges(ctx, format, destination, recipes, size, expected, openRange, openPack)
	}}
}

// repositoryBytes is the most that rebuilding a file reads from the repository.
// Without ranges, every run of blocks from the same pack reads that whole pack.
func repositoryBytes(recipes []BlockRecipe, ranges bool) int64 {
	var total int64
	for i, recipe := range recipes {
		switch {
		case ranges:
			total += int64(recipe.PayloadLength)
		case i == 0 || recipe.PackPath != recipes[i-1].PackPath || recipe.PackSHA256 != recipes[i-1].PackSHA256:
			total += backuprepo.MaxPackSize
		}
	}
	return total
}

type limitedReadCloser struct {
	io.ReadCloser
	release func()
}

func (r *limitedReadCloser) Close() error {
	err := r.ReadCloser.Close()
	r.release()
	return err
}

type throttledReadCloser struct {
	io.ReadCloser
	reader io.Reader
}

func (r *throttledReadCloser) Read(p []byte) (int, error) { return r.reader.Read(p) }
