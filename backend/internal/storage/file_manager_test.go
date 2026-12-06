package storage

import (
	"errors"
	"io"
	"strings"
	"testing"
)

type zeroReadNoEOFReader struct{}

func (zeroReadNoEOFReader) Read([]byte) (int, error) {
	return 0, nil
}

func TestExactSizeReader(t *testing.T) {
	tests := []struct {
		name           string
		content        string
		size           int64
		wantErr        bool
		wantUnexpected bool
	}{
		{name: "exact body", content: "hello", size: 5},
		{name: "short body", content: "hell", size: 5, wantErr: true, wantUnexpected: true},
		{name: "trailing body", content: "hello!", size: 5, wantErr: true},
		{name: "empty exact size", content: "", size: 0},
		{name: "non-empty indexed as zero", content: "data", size: 0, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := NewExactSizeReader(strings.NewReader(tt.content), tt.size)
			got, copyErr := io.ReadAll(reader)
			if tt.wantUnexpected && !errors.Is(copyErr, io.ErrUnexpectedEOF) {
				t.Fatalf("ReadAll() error = %v, want io.ErrUnexpectedEOF", copyErr)
			}
			if copyErr != nil && !errors.Is(copyErr, ErrUploadSizeMismatch) {
				t.Fatalf("ReadAll() error = %v, want ErrUploadSizeMismatch", copyErr)
			}
			if string(got) != tt.content[:min(len(tt.content), int(tt.size))] {
				t.Fatalf("ReadAll() = %q", got)
			}
			err := reader.Verify()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Verify() error = %v, wantErr %t", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrUploadSizeMismatch) {
				t.Fatalf("Verify() error = %v, want ErrUploadSizeMismatch", err)
			}
		})
	}
}

func TestExactSizeReaderVerifyWithoutRead(t *testing.T) {
	nonEmpty := NewExactSizeReader(strings.NewReader("data"), 0)
	if err := nonEmpty.Verify(); !errors.Is(err, ErrUploadSizeMismatch) {
		t.Fatalf("Verify() without Read error = %v, want ErrUploadSizeMismatch", err)
	}

	empty := NewExactSizeReader(strings.NewReader(""), 0)
	if err := empty.Verify(); err != nil {
		t.Fatalf("Verify() without Read for empty stream: %v", err)
	}
	if err := empty.Verify(); err != nil {
		t.Fatalf("successful Verify() is not idempotent: %v", err)
	}

	noProgress := NewExactSizeReader(zeroReadNoEOFReader{}, 0)
	if err := noProgress.Verify(); err == nil {
		t.Fatal("Verify() accepted a probe returning (0, nil)")
	}
}
