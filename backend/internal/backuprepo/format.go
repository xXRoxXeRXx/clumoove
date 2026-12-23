package backuprepo

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
)

// ErrUnsupportedFormat reports a repository format version this build cannot
// read or write. It says nothing about the integrity of the repository, so
// callers must never treat it as damage.
var ErrUnsupportedFormat = errors.New("unsupported backup repository format version")

// MarkerName is the repository marker's file name in every format version. A
// later format keeps the v1 name on purpose: older workers look for it there
// and stop when its content is not theirs.
const MarkerName = "format-v1.json"

// Format is the wire format of one backup repository. Obtain it only through
// FormatForVersion, with the version recorded for the backup job.
type Format interface {
	// Marker returns the exact content of the repository marker.
	Marker(repositoryID string) []byte
	// EmptyPackSize is the encoded size of a pack without blocks.
	EmptyPackSize() int64
	// EntrySize is the number of bytes that entry adds to an encoded pack.
	EntrySize(entry Entry) int64
	// EncodePack writes a complete pack.
	EncodePack(destination io.Writer, entries []Entry) (Pack, error)
	// ValidatePack parses a pack and checks it against its catalogued ID.
	// callback may be nil and receives each payload offset and block.
	ValidatePack(source io.Reader, expectedID [sha256.Size]byte, callback func(offset int64, entry Entry) error) (Pack, error)
	// PayloadLength is the stored length of a block with plaintextSize bytes.
	PayloadLength(plaintextSize int) int
	// DecodeBlock checks a single stored payload, as read by a range request,
	// and returns the block's plaintext.
	DecodeBlock(payload []byte, expectedHash [sha256.Size]byte) ([]byte, error)
}

// FormatForVersion returns the format for a backup job's recorded version.
// Any other version, including an unset one, yields ErrUnsupportedFormat;
// there is deliberately no default and no detection from stored contents.
func FormatForVersion(version int) (Format, error) {
	switch version {
	case int(FormatVersion):
		return formatV1{}, nil
	default:
		return nil, fmt.Errorf("%w: %d", ErrUnsupportedFormat, version)
	}
}

type formatV1 struct{}

func (formatV1) Marker(repositoryID string) []byte {
	return fmt.Appendf(nil, "{\"repository_id\":%q,\"format_version\":1,\"block_size\":4194304,\"target_pack_size\":67108864,\"compression\":\"none\"}\n", repositoryID)
}

func (formatV1) EmptyPackSize() int64 { return packPrefixSize + packFooterSize }

func (formatV1) EntrySize(entry Entry) int64 { return int64(sha256.Size + 4 + len(entry.Data)) }

func (formatV1) EncodePack(destination io.Writer, entries []Entry) (Pack, error) {
	return EncodePack(destination, entries)
}

func (formatV1) ValidatePack(source io.Reader, expectedID [sha256.Size]byte, callback func(offset int64, entry Entry) error) (Pack, error) {
	return ValidatePack(source, expectedID, callback)
}

func (formatV1) PayloadLength(plaintextSize int) int { return plaintextSize }

func (formatV1) DecodeBlock(payload []byte, expectedHash [sha256.Size]byte) ([]byte, error) {
	if sha256.Sum256(payload) != expectedHash {
		return nil, errors.New("block payload hash mismatch")
	}
	return payload, nil
}
