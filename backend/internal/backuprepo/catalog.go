package backuprepo

import (
	"bytes"
	"crypto/cipher"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
)

// A catalog copy lets another installation restore an encrypted repository from
// the target and the passphrase alone. It is one file: a magic, the length of a
// readable JSON header, the header, its checksum, and the encrypted catalog in
// chunks. The checksum tells a damaged header from a wrong passphrase. It does not
// protect against changes on purpose.
//
// The header holds the passphrase-protected private key, because nothing can be
// decrypted before it. It deliberately leaves out the public key: whoever knows
// that key could encrypt a forged catalog and forged blocks, and the target must
// not be able to. The private key contains it.

// ErrCatalogDamaged reports a catalog copy that is incomplete, was changed or
// does not follow the format.
var ErrCatalogDamaged = errors.New("backup catalog copy is damaged")

const (
	// CatalogDirectory is the directory of the catalog copies in a repository.
	CatalogDirectory = "catalog"

	// CatalogVersionFiles is the catalog copy version used by file backups
	// (including copies written before mail backups existed).
	CatalogVersionFiles = 1
	// CatalogVersionMails is the catalog copy version used by mail backups.
	// Older instances that only know version 1 refuse it with
	// ErrUnsupportedFormat instead of importing it incompletely.
	CatalogVersionMails = 2

	catalogChunkSize  = 1 << 20
	maxCatalogHeader  = 64 << 10
	catalogKeyLabel   = "clumoove backup catalog key\x00"
	catalogChunkLabel = "clumoove backup catalog chunk\x00"
)

// CatalogVersionForResourceType returns the catalog copy header version for a
// backup resource type.
func CatalogVersionForResourceType(resourceType string) int {
	if resourceType == "mails" {
		return CatalogVersionMails
	}
	return CatalogVersionFiles
}

func isSupportedCatalogVersion(version int) bool {
	return version == CatalogVersionFiles || version == CatalogVersionMails
}

var (
	catalogMagic       = [8]byte([]byte("CLMCAT01"))
	catalogNamePattern = regexp.MustCompile(`^([0-9]{18})\.catalog$`)
)

// CatalogName is the file name of the copy with a sequence number. Later copies
// have higher numbers.
func CatalogName(sequence int64) string { return fmt.Sprintf("%018d.catalog", sequence) }

// ParseCatalogName returns the sequence number of a file name from CatalogName.
func ParseCatalogName(name string) (int64, bool) {
	match := catalogNamePattern.FindStringSubmatch(name)
	if match == nil {
		return 0, false
	}
	sequence, err := strconv.ParseInt(match[1], 10, 64)
	return sequence, err == nil && sequence > 0
}

// CatalogHeader is the readable part of a catalog copy. Until the catalog has
// been decrypted, nothing in it is authenticated except the private key.
type CatalogHeader struct {
	Version      int
	RepositoryID string
	Sequence     int64
	Private      ProtectedKey
	wrappedKey   []byte
	// digest binds the encrypted catalog to the exact header.
	digest [sha256.Size]byte
}

type catalogHeaderJSON struct {
	Version       int    `json:"version"`
	FormatVersion int    `json:"format_version"`
	RepositoryID  string `json:"repository_id"`
	Sequence      int64  `json:"sequence"`
	KDFTime       uint32 `json:"kdf_time"`
	KDFMemoryKiB  uint32 `json:"kdf_memory_kib"`
	KDFThreads    uint8  `json:"kdf_threads"`
	Salt          []byte `json:"salt"`
	PrivateKey    []byte `json:"encrypted_private_key"`
	WrappedKey    []byte `json:"wrapped_catalog_key"`
}

func catalogKeyInfo(repositoryID string, sequence int64) []byte {
	return fmt.Appendf(nil, "%s%s\x00%d", catalogKeyLabel, repositoryID, sequence)
}

// CatalogWriter encrypts a catalog copy. Without Close, the copy is incomplete.
type CatalogWriter struct {
	destination io.Writer
	aead        cipher.AEAD
	digest      [sha256.Size]byte
	index       uint64
	buffer      []byte
}

// NewCatalogWriter writes the header of a v1 catalog copy and returns the
// writer for its content. The key of the copy is new and leaves only wrapped.
func NewCatalogWriter(destination io.Writer, repositoryID string, sequence int64, keys KeyPair) (*CatalogWriter, error) {
	return NewCatalogWriterForVersion(destination, repositoryID, sequence, CatalogVersionFiles, keys)
}

// NewCatalogWriterForVersion writes the header of a catalog copy of the given
// version and returns the writer for its content.
func NewCatalogWriterForVersion(destination io.Writer, repositoryID string, sequence int64, version int, keys KeyPair) (*CatalogWriter, error) {
	if !isSupportedCatalogVersion(version) {
		return nil, fmt.Errorf("%w: catalog copy %d", ErrUnsupportedFormat, version)
	}
	if repositoryID == "" || sequence <= 0 || len(keys.Private.Ciphertext) == 0 || len(keys.Private.Salt) == 0 {
		return nil, ErrInvalidKeyMaterial
	}
	public, err := dataKeyKEM().NewPublicKey(keys.PublicKey)
	if err != nil {
		return nil, ErrInvalidKeyMaterial
	}
	raw := make([]byte, aesKeySize)
	defer clear(raw)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return nil, fmt.Errorf("generate catalog key: %w", err)
	}
	wrapped, err := hpke.Seal(public, hpke.HKDFSHA256(), hpke.AES256GCM(), catalogKeyInfo(repositoryID, sequence), raw)
	if err != nil {
		return nil, ErrInvalidKeyMaterial
	}
	aead, err := newAEAD(raw)
	if err != nil {
		return nil, err
	}
	header, err := json.Marshal(catalogHeaderJSON{
		Version: version, FormatVersion: int(FormatVersionEncrypted), RepositoryID: repositoryID, Sequence: sequence,
		KDFTime: keys.Private.KDF.Time, KDFMemoryKiB: keys.Private.KDF.MemoryKiB, KDFThreads: keys.Private.KDF.Threads,
		Salt: keys.Private.Salt, PrivateKey: keys.Private.Ciphertext, WrappedKey: wrapped,
	})
	if err != nil {
		return nil, err
	}
	prefix := binary.BigEndian.AppendUint32(append([]byte(nil), catalogMagic[:]...), uint32(len(header)))
	digest := sha256.Sum256(header)
	if _, err := destination.Write(append(append(prefix, header...), digest[:]...)); err != nil {
		return nil, fmt.Errorf("write catalog header: %w", err)
	}
	return &CatalogWriter{destination: destination, aead: aead, digest: digest, buffer: make([]byte, 0, catalogChunkSize)}, nil
}

func (w *CatalogWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		// A full chunk waits for more data, because the last one is marked.
		if len(w.buffer) == catalogChunkSize {
			if err := w.flush(false); err != nil {
				return written, err
			}
		}
		n := min(len(data), catalogChunkSize-len(w.buffer))
		w.buffer = append(w.buffer, data[:n]...)
		data = data[n:]
		written += n
	}
	return written, nil
}

// Close writes the last chunk. It does not close the destination.
func (w *CatalogWriter) Close() error { return w.flush(true) }

func (w *CatalogWriter) flush(final bool) error {
	sealed := w.aead.Seal(nil, nil, w.buffer, catalogChunkData(w.digest, w.index, final))
	prefix := binary.BigEndian.AppendUint32([]byte{finalByte(final)}, uint32(len(sealed)))
	if _, err := w.destination.Write(append(prefix, sealed...)); err != nil {
		return fmt.Errorf("write catalog chunk: %w", err)
	}
	w.index++
	w.buffer = w.buffer[:0]
	return nil
}

func finalByte(final bool) byte {
	if final {
		return 1
	}
	return 0
}

// catalogChunkData is the associated data of a chunk. With the position and the
// end mark in it, chunks cannot be reordered, dropped or cut off.
func catalogChunkData(digest [sha256.Size]byte, index uint64, final bool) []byte {
	data := append([]byte(catalogChunkLabel), digest[:]...)
	return append(binary.BigEndian.AppendUint64(data, index), finalByte(final))
}

// ReadCatalogHeader reads the header of a catalog copy. A read error other than
// the end of the file is returned as it is.
func ReadCatalogHeader(source io.Reader) (*CatalogHeader, error) {
	var prefix [len(catalogMagic) + 4]byte
	if _, err := io.ReadFull(source, prefix[:]); err != nil {
		return nil, catalogReadError(err)
	}
	length := binary.BigEndian.Uint32(prefix[len(catalogMagic):])
	if !bytes.Equal(prefix[:len(catalogMagic)], catalogMagic[:]) || length == 0 || length > maxCatalogHeader {
		return nil, ErrCatalogDamaged
	}
	raw := make([]byte, length)
	if _, err := io.ReadFull(source, raw); err != nil {
		return nil, catalogReadError(err)
	}
	var digest [sha256.Size]byte
	if _, err := io.ReadFull(source, digest[:]); err != nil {
		return nil, catalogReadError(err)
	}
	if sha256.Sum256(raw) != digest {
		return nil, ErrCatalogDamaged
	}
	var header catalogHeaderJSON
	if err := json.Unmarshal(raw, &header); err != nil {
		return nil, ErrCatalogDamaged
	}
	if !isSupportedCatalogVersion(header.Version) || header.FormatVersion != int(FormatVersionEncrypted) {
		return nil, fmt.Errorf("%w: catalog copy %d of format %d", ErrUnsupportedFormat, header.Version, header.FormatVersion)
	}
	kdf := KDFParams{Time: header.KDFTime, MemoryKiB: header.KDFMemoryKiB, Threads: header.KDFThreads}
	if header.RepositoryID == "" || header.Sequence <= 0 || !kdf.valid() {
		return nil, ErrCatalogDamaged
	}
	// The header comes from the target, which must not choose how much memory
	// and time a derivation takes here.
	if kdf.Time > defaultKDF.Time || kdf.MemoryKiB > defaultKDF.MemoryKiB || kdf.Threads > defaultKDF.Threads {
		return nil, fmt.Errorf("%w: key derivation cost", ErrUnsupportedFormat)
	}
	return &CatalogHeader{
		Version: header.Version, RepositoryID: header.RepositoryID, Sequence: header.Sequence,
		Private:    ProtectedKey{KDF: kdf, Salt: header.Salt, Ciphertext: header.PrivateKey},
		wrappedKey: header.WrappedKey, digest: digest,
	}, nil
}

func catalogReadError(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return ErrCatalogDamaged
	}
	return fmt.Errorf("read catalog copy: %w", err)
}

// UnwrapCatalogKey opens the key of a catalog copy. The caller encrypts the
// result before storing it and clears it after use.
func (k *PrivateKey) UnwrapCatalogKey(header *CatalogHeader) ([]byte, error) {
	if k == nil || k.key == nil || header.RepositoryID != k.repositoryID {
		return nil, ErrInvalidKeyMaterial
	}
	raw, err := hpke.Open(k.key, hpke.HKDFSHA256(), hpke.AES256GCM(), catalogKeyInfo(header.RepositoryID, header.Sequence), header.wrappedKey)
	if err != nil || len(raw) != aesKeySize {
		clear(raw)
		return nil, ErrInvalidKeyMaterial
	}
	return raw, nil
}

// OpenCatalog decrypts the content that follows a header. The reader returns
// io.EOF only after it has confirmed that the copy is complete.
func OpenCatalog(source io.Reader, header *CatalogHeader, key []byte) (io.Reader, error) {
	if len(key) != aesKeySize {
		return nil, ErrInvalidKeyMaterial
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	return &catalogReader{source: source, aead: aead, digest: header.digest}, nil
}

type catalogReader struct {
	source  io.Reader
	aead    cipher.AEAD
	digest  [sha256.Size]byte
	index   uint64
	pending []byte
	final   bool
	err     error
}

func (r *catalogReader) Read(target []byte) (int, error) {
	if len(target) == 0 {
		return 0, nil
	}
	for len(r.pending) == 0 {
		if r.err == nil {
			r.err = r.next()
		}
		if r.err != nil {
			return 0, r.err
		}
	}
	n := copy(target, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (r *catalogReader) next() error {
	if r.final {
		var extra [1]byte
		if _, err := io.ReadFull(r.source, extra[:]); err == nil {
			return ErrCatalogDamaged
		} else if !errors.Is(err, io.EOF) {
			return catalogReadError(err)
		}
		return io.EOF
	}
	var prefix [5]byte
	if _, err := io.ReadFull(r.source, prefix[:]); err != nil {
		return catalogReadError(err)
	}
	length := binary.BigEndian.Uint32(prefix[1:])
	if prefix[0] > 1 || length < blockOverhead || length > catalogChunkSize+blockOverhead {
		return ErrCatalogDamaged
	}
	sealed := make([]byte, length)
	if _, err := io.ReadFull(r.source, sealed); err != nil {
		return catalogReadError(err)
	}
	r.final = prefix[0] == 1
	plaintext, err := r.aead.Open(nil, nil, sealed, catalogChunkData(r.digest, r.index, r.final))
	if err != nil {
		return ErrCatalogDamaged
	}
	r.index++
	r.pending = plaintext
	return nil
}
