package backuprepo

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
)

// ErrUnsupportedFormat reports a repository format version this build cannot
// read or write. It says nothing about the integrity of the repository, so
// callers must never treat it as damage.
var ErrUnsupportedFormat = errors.New("unsupported backup repository format version")

// CodeUnsupportedFormat is the error code that runs, maintenance tasks and
// restore items record for ErrUnsupportedFormat. It never implies damaged data.
const CodeUnsupportedFormat = "BACKUP_REPOSITORY_FORMAT_UNSUPPORTED"

// MarkerName is the repository marker's file name in every format version. A
// later format keeps the v1 name on purpose: older workers look for it there
// and stop when its content is not theirs.
const MarkerName = "format-v1.json"

// BlockID is the random identity of an encrypted block.
type BlockID [16]byte

// BlockRef is what the catalog knows about a block's content. Encrypted packs
// contain only the ID, and v1 packs only the Hash.
type BlockRef struct {
	ID BlockID
	// Hash is the SHA-256 of the plaintext.
	Hash [sha256.Size]byte
}

// StoredBlock is a block as it lies in a pack: plaintext in v1, nonce,
// ciphertext and tag in v2. It can be copied to another pack without a key.
type StoredBlock struct {
	BlockRef
	Payload []byte
}

// Format is the wire format of one backup repository. Obtain it only through
// FormatForVersion, with the version recorded for the backup job.
//
// Only SealBlock and OpenBlock need a data key, and only if Encrypted reports
// true. Packs are written, checked and copied without one.
type Format interface {
	// Marker returns the exact content of the repository marker.
	Marker(repositoryID string) []byte
	// Encrypted reports whether blocks need a data key.
	Encrypted() bool
	// EmptyPackSize is the encoded size of a pack without blocks.
	EmptyPackSize() int64
	// EntrySize is the number of bytes that entry adds to an encoded pack.
	EntrySize(entry Entry) int64
	// PayloadLength is the stored length of a block with plaintextSize bytes.
	PayloadLength(plaintextSize int) int
	// SealBlock turns a plaintext block into its stored form. The result
	// carries both the block's ID and its hash for the catalog.
	SealBlock(entry Entry, key *DataKey) (StoredBlock, error)
	// OpenBlock returns the plaintext of a stored payload, read from a pack or
	// by a range request. block must come from the catalog, not from the pack.
	// IsKeyError tells a key problem from a damaged or misplaced block.
	OpenBlock(block BlockRef, payload []byte, key *DataKey) ([]byte, error)
	// EncodePack writes a complete pack.
	EncodePack(destination io.Writer, blocks []StoredBlock) (Pack, error)
	// ValidatePack parses a pack and checks it against its catalogued ID.
	// callback may be nil and receives each payload offset and block.
	ValidatePack(source io.Reader, expectedID [sha256.Size]byte, callback func(offset int64, block StoredBlock) error) (Pack, error)
}

// FormatForVersion returns the format for a backup job's recorded version.
// Any other version, including an unset one, yields ErrUnsupportedFormat;
// there is deliberately no default and no detection from stored contents.
func FormatForVersion(version int) (Format, error) {
	switch version {
	case int(FormatVersion):
		return formatV1{}, nil
	case int(FormatVersionEncrypted):
		return formatV2{}, nil
	default:
		return nil, fmt.Errorf("%w: %d", ErrUnsupportedFormat, version)
	}
}

type formatV1 struct{}

func (formatV1) Marker(repositoryID string) []byte {
	return fmt.Appendf(nil, "{\"repository_id\":%q,\"format_version\":1,\"block_size\":4194304,\"target_pack_size\":67108864,\"compression\":\"none\"}\n", repositoryID)
}

func (formatV1) Encrypted() bool { return false }

func (formatV1) EmptyPackSize() int64 { return packPrefixSize + packFooterSize }

func (formatV1) EntrySize(entry Entry) int64 { return int64(sha256.Size + 4 + len(entry.Data)) }

func (formatV1) PayloadLength(plaintextSize int) int { return plaintextSize }

func (formatV1) SealBlock(entry Entry, _ *DataKey) (StoredBlock, error) {
	return StoredBlock{BlockRef: BlockRef{Hash: entry.Hash}, Payload: entry.Data}, nil
}

func (formatV1) OpenBlock(block BlockRef, payload []byte, _ *DataKey) ([]byte, error) {
	if sha256.Sum256(payload) != block.Hash {
		return nil, errors.New("block payload hash mismatch")
	}
	return payload, nil
}

func (formatV1) EncodePack(destination io.Writer, blocks []StoredBlock) (Pack, error) {
	entries := make([]Entry, len(blocks))
	for i, block := range blocks {
		entries[i] = Entry{Hash: block.Hash, Data: block.Payload}
	}
	return EncodePack(destination, entries)
}

func (formatV1) ValidatePack(source io.Reader, expectedID [sha256.Size]byte, callback func(offset int64, block StoredBlock) error) (Pack, error) {
	if callback == nil {
		return ValidatePack(source, expectedID, nil)
	}
	return ValidatePack(source, expectedID, func(offset int64, entry Entry) error {
		return callback(offset, StoredBlock{BlockRef: BlockRef{Hash: entry.Hash}, Payload: entry.Data})
	})
}

// blockOverhead is the nonce and tag that AES-GCM adds to an encrypted block.
const blockOverhead = 12 + 16

// formatV2 stores encrypted blocks. A pack holds neither content hashes nor
// data key references; both stay in the catalog.
type formatV2 struct{}

func (formatV2) Marker(repositoryID string) []byte {
	return fmt.Appendf(nil, "{\"repository_id\":%q,\"format_version\":2,\"block_size\":4194304,\"target_pack_size\":67108864,\"compression\":\"none\",\"encryption\":\"aes-256-gcm\"}\n", repositoryID)
}

func (formatV2) Encrypted() bool { return true }

func (formatV2) EmptyPackSize() int64 { return packPrefixSize + packFooterSize }

func (f formatV2) EntrySize(entry Entry) int64 {
	return int64(len(BlockID{}) + 4 + f.PayloadLength(len(entry.Data)))
}

func (formatV2) PayloadLength(plaintextSize int) int { return plaintextSize + blockOverhead }

func (formatV2) SealBlock(entry Entry, key *DataKey) (StoredBlock, error) {
	if len(entry.Data) == 0 || len(entry.Data) > BlockSize {
		return StoredBlock{}, fmt.Errorf("invalid block length: %d", len(entry.Data))
	}
	block := StoredBlock{BlockRef: BlockRef{Hash: entry.Hash}}
	if _, err := io.ReadFull(rand.Reader, block.ID[:]); err != nil {
		return StoredBlock{}, fmt.Errorf("generate block ID: %w", err)
	}
	var err error
	if block.Payload, err = key.seal(block.ID, entry.Data); err != nil {
		return StoredBlock{}, err
	}
	return block, nil
}

func (formatV2) OpenBlock(block BlockRef, payload []byte, key *DataKey) ([]byte, error) {
	plaintext, err := key.open(block.ID, payload)
	if err != nil {
		return nil, err
	}
	if sha256.Sum256(plaintext) != block.Hash {
		return nil, errors.New("block content hash mismatch")
	}
	return plaintext, nil
}

func (formatV2) EncodePack(destination io.Writer, blocks []StoredBlock) (Pack, error) {
	return layoutV2.encode(destination, len(blocks), func(i int) ([]byte, []byte) {
		return blocks[i].ID[:], blocks[i].Payload
	})
}

func (formatV2) ValidatePack(source io.Reader, expectedID [sha256.Size]byte, callback func(offset int64, block StoredBlock) error) (Pack, error) {
	return layoutV2.validate(source, expectedID, func(offset int64, label, payload []byte) error {
		if callback == nil {
			return nil
		}
		return callback(offset, StoredBlock{BlockRef: BlockRef{ID: BlockID(label)}, Payload: payload})
	})
}
