package backuprepo

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"slices"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/crypto/argon2"
	"golang.org/x/text/unicode/norm"
)

// Key errors never say anything about the integrity of stored packs, so
// callers must not mark packs or snapshots as damaged because of them.
var (
	// ErrWrongPassphrase reports a passphrase that does not open the
	// repository's private key.
	ErrWrongPassphrase = errors.New("wrong backup passphrase")
	// ErrDataKeyUnavailable reports an encrypted block whose data key is absent.
	ErrDataKeyUnavailable = errors.New("backup data key is unavailable")
	// ErrInvalidKeyMaterial reports a stored key that is malformed or does not
	// belong to its repository.
	ErrInvalidKeyMaterial = errors.New("backup key material is invalid")
)

// IsKeyError reports whether err is about keys rather than stored data.
func IsKeyError(err error) bool {
	return errors.Is(err, ErrWrongPassphrase) || errors.Is(err, ErrDataKeyUnavailable) || errors.Is(err, ErrInvalidKeyMaterial)
}

// Labels keep ciphertexts of one purpose from being accepted for another. They
// are part of the stored format and must not change.
const (
	privateKeyLabel = "clumoove backup private key\x00"
	dataKeyLabel    = "clumoove backup data key\x00"
	blockLabel      = "clumoove backup block\x00"

	aesKeySize = 32
	saltSize   = 16
)

// MinPassphraseLength is the minimum for new passphrases. The frontend checks the
// same number.
const MinPassphraseLength = 12

// PassphraseLongEnough applies MinPassphraseLength to a new passphrase. It
// counts characters after the normalization that key derivation uses, so the
// result does not depend on the keyboard either.
func PassphraseLongEnough(passphrase []byte) bool {
	normalized := norm.NFC.Append(nil, passphrase...)
	defer clear(normalized)
	return utf8.RuneCount(normalized) >= MinPassphraseLength
}

// minPassphraseCharacters is how many different characters a new passphrase needs.
const minPassphraseCharacters = 6

// PassphraseTooSimple finds new passphrases that a guesser tries first: few
// different characters, only digits, or a shorter text repeated. The protected
// private key lies at the target, where guessing cannot be limited. Passing the
// check does not make a passphrase strong. The frontend applies the same rules.
func PassphraseTooSimple(passphrase []byte) bool {
	normalized := norm.NFC.Append(nil, passphrase...)
	defer clear(normalized)
	characters := bytes.Runes(normalized)
	defer clear(characters)
	different := map[rune]struct{}{}
	onlyDigits := true
	for _, character := range characters {
		different[character] = struct{}{}
		onlyDigits = onlyDigits && character >= '0' && character <= '9'
	}
	if onlyDigits || len(different) < minPassphraseCharacters {
		return true
	}
	for period := 1; period <= len(characters)/2; period++ {
		if len(characters)%period == 0 && slices.Equal(characters[period:], characters[:len(characters)-period]) {
			return true
		}
	}
	return false
}

// KDFParams are the Argon2id cost parameters a private key was protected with.
type KDFParams struct {
	Time      uint32
	MemoryKiB uint32
	Threads   uint8
}

// defaultKDF is the second recommended option of RFC 9106, section 4. Raising
// it only affects newly protected keys, because each keeps its parameters.
var defaultKDF = KDFParams{Time: 3, MemoryKiB: 64 * 1024, Threads: 4}

// valid bounds parameters read from the database: argon2 panics on zero values,
// and an absurd memory cost would take the process down.
func (p KDFParams) valid() bool {
	return p.Time >= 1 && p.Time <= 64 && p.Threads >= 1 && p.MemoryKiB >= 8*uint32(p.Threads) && p.MemoryKiB <= 1<<20
}

// ProtectedKey is a private key encrypted with a passphrase. It is safe to
// store, but must not be logged or returned to clients.
type ProtectedKey struct {
	KDF        KDFParams
	Salt       []byte
	Ciphertext []byte
}

// KeyPair is the storable form of a repository key pair.
type KeyPair struct {
	PublicKey []byte
	Private   ProtectedKey
}

// GenerateKeyPair creates the key pair of a new repository. The private key
// leaves this function only encrypted with the passphrase. Callers enforce the
// passphrase policy.
func GenerateKeyPair(repositoryID string, passphrase []byte) (KeyPair, error) {
	if repositoryID == "" || len(passphrase) == 0 {
		return KeyPair{}, errors.New("repository ID and passphrase are required")
	}
	private, err := dataKeyKEM().GenerateKey()
	if err != nil {
		return KeyPair{}, fmt.Errorf("generate repository key pair: %w", err)
	}
	raw, err := private.Bytes()
	if err != nil {
		return KeyPair{}, fmt.Errorf("serialize repository private key: %w", err)
	}
	defer clear(raw)
	protected, err := protectPrivateKey(repositoryID, raw, passphrase)
	if err != nil {
		return KeyPair{}, err
	}
	return KeyPair{PublicKey: private.PublicKey().Bytes(), Private: protected}, nil
}

// ChangePassphrase returns the same key pair, protected with replacement
// instead of current. It derives two keys, one after the other, so it takes one
// slot of a DerivationLimiter. Callers enforce the passphrase policy.
func (p KeyPair) ChangePassphrase(repositoryID string, current, replacement []byte) (KeyPair, error) {
	if len(replacement) == 0 {
		return KeyPair{}, errors.New("a new passphrase is required")
	}
	private, err := p.Unlock(repositoryID, current)
	if err != nil {
		return KeyPair{}, err
	}
	defer private.Destroy()
	raw, err := private.key.Bytes()
	if err != nil {
		return KeyPair{}, fmt.Errorf("serialize repository private key: %w", err)
	}
	defer clear(raw)
	protected, err := protectPrivateKey(repositoryID, raw, replacement)
	if err != nil {
		return KeyPair{}, err
	}
	return KeyPair{PublicKey: p.PublicKey, Private: protected}, nil
}

func protectPrivateKey(repositoryID string, raw, passphrase []byte) (ProtectedKey, error) {
	salt := make([]byte, saltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return ProtectedKey{}, fmt.Errorf("generate passphrase salt: %w", err)
	}
	protected := ProtectedKey{KDF: defaultKDF, Salt: salt}
	aead, err := protected.aead(passphrase)
	if err != nil {
		return ProtectedKey{}, err
	}
	protected.Ciphertext = aead.Seal(nil, nil, raw, []byte(privateKeyLabel+repositoryID))
	return protected, nil
}

// Unlock opens the private key. It takes the memory configured in the key's
// KDFParams, so callers bound how many run at once.
func (p KeyPair) Unlock(repositoryID string, passphrase []byte) (*PrivateKey, error) {
	if len(p.PublicKey) == 0 {
		return nil, ErrInvalidKeyMaterial
	}
	private, err := p.Private.Unlock(repositoryID, passphrase)
	if err != nil {
		return nil, err
	}
	if string(private.PublicKey()) != string(p.PublicKey) {
		return nil, ErrInvalidKeyMaterial
	}
	return private, nil
}

// Unlock opens a protected key whose public key is not known, as in a catalog
// copy. Otherwise use KeyPair.Unlock, which compares the two.
func (p ProtectedKey) Unlock(repositoryID string, passphrase []byte) (*PrivateKey, error) {
	if len(p.Salt) == 0 || len(p.Ciphertext) == 0 || !p.KDF.valid() {
		return nil, ErrInvalidKeyMaterial
	}
	aead, err := p.aead(passphrase)
	if err != nil {
		return nil, err
	}
	raw, err := aead.Open(nil, nil, p.Ciphertext, []byte(privateKeyLabel+repositoryID))
	if err != nil {
		return nil, ErrWrongPassphrase
	}
	defer clear(raw)
	private, err := dataKeyKEM().NewPrivateKey(raw)
	if err != nil {
		return nil, ErrInvalidKeyMaterial
	}
	return &PrivateKey{repositoryID: repositoryID, key: private}, nil
}

func (p ProtectedKey) aead(passphrase []byte) (cipher.AEAD, error) {
	// Keyboards and systems encode the same character differently, and a
	// passphrase that cannot be reset must not depend on that.
	// Append, unlike Bytes, never returns the caller's buffer.
	normalized := norm.NFC.Append(nil, passphrase...)
	defer clear(normalized)
	key := argon2.IDKey(normalized, p.Salt, p.KDF.Time, p.KDF.MemoryKiB, p.KDF.Threads, aesKeySize)
	defer clear(key)
	return newAEAD(key)
}

// PrivateKey is an unlocked repository private key. It exists in memory only.
type PrivateKey struct {
	repositoryID string
	key          hpke.PrivateKey
}

// PublicKey returns the storable public key. The backup target must not learn it.
func (k *PrivateKey) PublicKey() []byte { return k.key.PublicKey().Bytes() }

// UnwrapDataKey opens a wrapped data key that was stored under id.
func (k *PrivateKey) UnwrapDataKey(id string, wrapped []byte) (*DataKey, error) {
	if k == nil || k.key == nil {
		return nil, ErrInvalidKeyMaterial
	}
	raw, err := hpke.Open(k.key, hpke.HKDFSHA256(), hpke.AES256GCM(), dataKeyInfo(k.repositoryID, id), wrapped)
	if err != nil {
		return nil, ErrInvalidKeyMaterial
	}
	defer clear(raw)
	return LoadDataKey(k.repositoryID, id, raw)
}

// Destroy drops the key. Its memory is released, but Go cannot erase it.
func (k *PrivateKey) Destroy() {
	if k != nil {
		k.key = nil
	}
}

// Format keeps the key out of logs and error messages for every fmt verb.
func (PrivateKey) Format(state fmt.State, _ rune) { _, _ = io.WriteString(state, "[REDACTED]") }

// DataKey encrypts and decrypts the blocks written by one backup run, bound to
// their repository. It is safe for concurrent use until Destroy is called.
type DataKey struct {
	id           string
	repositoryID string
	raw          []byte
	aead         cipher.AEAD
}

// NewDataKey generates a data key and wraps it with the repository's public
// key. Store the wrapped key under the data key's ID before using the key.
func NewDataKey(repositoryID string, publicKey []byte) (*DataKey, []byte, error) {
	public, err := dataKeyKEM().NewPublicKey(publicKey)
	if err != nil {
		return nil, nil, ErrInvalidKeyMaterial
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return nil, nil, fmt.Errorf("generate data key ID: %w", err)
	}
	raw := make([]byte, aesKeySize)
	defer clear(raw)
	if _, err := io.ReadFull(rand.Reader, raw); err != nil {
		return nil, nil, fmt.Errorf("generate data key: %w", err)
	}
	key, err := LoadDataKey(repositoryID, id.String(), raw)
	if err != nil {
		return nil, nil, err
	}
	wrapped, err := hpke.Seal(public, hpke.HKDFSHA256(), hpke.AES256GCM(), dataKeyInfo(repositoryID, key.id), raw)
	if err != nil {
		return nil, nil, ErrInvalidKeyMaterial
	}
	return key, wrapped, nil
}

// LoadDataKey rebuilds a data key from the value returned by Bytes.
func LoadDataKey(repositoryID, id string, raw []byte) (*DataKey, error) {
	if repositoryID == "" || id == "" || len(raw) != aesKeySize {
		return nil, ErrInvalidKeyMaterial
	}
	aead, err := newAEAD(raw)
	if err != nil {
		return nil, err
	}
	return &DataKey{id: id, repositoryID: repositoryID, raw: append([]byte(nil), raw...), aead: aead}, nil
}

// ID is the reference that blocks keep to this key.
func (k *DataKey) ID() string { return k.id }

// Bytes returns a copy of the plaintext key. Callers must encrypt it before
// storing it anywhere and clear it after use.
func (k *DataKey) Bytes() []byte { return append([]byte(nil), k.raw...) }

// Destroy makes the key unusable and clears the copy held here.
func (k *DataKey) Destroy() {
	if k != nil {
		clear(k.raw)
		k.raw, k.aead = nil, nil
	}
}

// Format keeps the key out of logs and error messages for every fmt verb.
func (DataKey) Format(state fmt.State, _ rune) { _, _ = io.WriteString(state, "[REDACTED]") }

func (k *DataKey) seal(id BlockID, plaintext []byte) ([]byte, error) {
	if k == nil || k.aead == nil {
		return nil, ErrDataKeyUnavailable
	}
	return k.aead.Seal(nil, nil, plaintext, k.blockData(id)), nil
}

func (k *DataKey) open(id BlockID, payload []byte) ([]byte, error) {
	if k == nil || k.aead == nil {
		return nil, ErrDataKeyUnavailable
	}
	plaintext, err := k.aead.Open(nil, nil, payload, k.blockData(id))
	if err != nil {
		return nil, errors.New("encrypted block is damaged or belongs elsewhere")
	}
	return plaintext, nil
}

// blockData is the associated data of a block: label, format version, block ID
// and repository ID. Only the last field varies in length. It leaves out the
// pack, so compaction can move the block.
func (k *DataKey) blockData(id BlockID) []byte {
	data := append([]byte(blockLabel), byte(FormatVersionEncrypted>>8), byte(FormatVersionEncrypted))
	data = append(data, id[:]...)
	return append(data, k.repositoryID...)
}

// dataKeyKEM selects HPKE (RFC 9180) base mode with X25519.
func dataKeyKEM() hpke.KEM { return hpke.DHKEM(ecdh.X25519()) }

func dataKeyInfo(repositoryID, dataKeyID string) []byte {
	return []byte(dataKeyLabel + repositoryID + "\x00" + dataKeyID)
}

// newAEAD returns AES-256-GCM that prepends a random nonce to each ciphertext.
func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrInvalidKeyMaterial
	}
	return cipher.NewGCMWithRandomNonce(block)
}
