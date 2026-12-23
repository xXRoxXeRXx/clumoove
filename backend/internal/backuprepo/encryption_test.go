package backuprepo

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
)

const (
	testRepositoryID  = "11111111-2222-3333-4444-555555555555"
	otherRepositoryID = "99999999-2222-3333-4444-555555555555"
	testPassphrase    = "correct horse battery staple"
)

func mustKeyPair(t *testing.T, repositoryID, passphrase string) KeyPair {
	t.Helper()
	pair, err := GenerateKeyPair(repositoryID, []byte(passphrase))
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	return pair
}

func mustDataKey(t *testing.T, pair KeyPair, repositoryID string) (*DataKey, []byte) {
	t.Helper()
	key, wrapped, err := NewDataKey(repositoryID, pair.PublicKey)
	if err != nil {
		t.Fatalf("NewDataKey: %v", err)
	}
	return key, wrapped
}

func mustFormatV2(t *testing.T) Format {
	t.Helper()
	format, err := FormatForVersion(2)
	if err != nil {
		t.Fatal(err)
	}
	return format
}

func mustSeal(t *testing.T, key *DataKey, plaintext string) StoredBlock {
	t.Helper()
	block, err := mustFormatV2(t).SealBlock(Entry{Hash: sha256.Sum256([]byte(plaintext)), Data: []byte(plaintext)}, key)
	if err != nil {
		t.Fatalf("SealBlock: %v", err)
	}
	return block
}

func TestPassphraseUnlocksDataKeysWrappedWithThePublicKey(t *testing.T) {
	pair := mustKeyPair(t, testRepositoryID, testPassphrase)
	key, wrapped := mustDataKey(t, pair, testRepositoryID)
	block := mustSeal(t, key, "note")

	private, err := pair.Unlock(testRepositoryID, []byte(testPassphrase))
	if err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	defer private.Destroy()
	unwrapped, err := private.UnwrapDataKey(key.ID(), wrapped)
	if err != nil {
		t.Fatalf("UnwrapDataKey: %v", err)
	}
	// A restore keeps the raw key and loads it again after a worker restart.
	reloaded, err := LoadDataKey(testRepositoryID, unwrapped.ID(), unwrapped.Bytes())
	if err != nil {
		t.Fatalf("LoadDataKey: %v", err)
	}
	for name, key := range map[string]*DataKey{"unwrapped": unwrapped, "reloaded": reloaded} {
		if got, err := mustFormatV2(t).OpenBlock(block.BlockRef, block.Payload, key); err != nil || string(got) != "note" {
			t.Errorf("OpenBlock with %s key = %q, %v; want note", name, got, err)
		}
	}
}

func TestPassphraseIsNormalized(t *testing.T) {
	// Keyboards differ in whether they send a precomposed or combining umlaut.
	pair := mustKeyPair(t, testRepositoryID, "gr\u00fcne Wiese am Bach")
	if _, err := pair.Unlock(testRepositoryID, []byte("gru\u0308ne Wiese am Bach")); err != nil {
		t.Errorf("Unlock with decomposed passphrase: %v", err)
	}
}

func TestCallersKeepTheirPassphraseBuffer(t *testing.T) {
	passphrase := []byte(testPassphrase)
	pair, err := GenerateKeyPair(testRepositoryID, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pair.Unlock(testRepositoryID, passphrase); err != nil || string(passphrase) != testPassphrase {
		t.Errorf("Unlock after reuse = %v, passphrase %q", err, passphrase)
	}
}

func TestChangedPassphraseOpensTheSameKeyPair(t *testing.T) {
	const newPassphrase = "a different passphrase"
	pair := mustKeyPair(t, testRepositoryID, testPassphrase)
	key, wrapped := mustDataKey(t, pair, testRepositoryID)
	if _, err := pair.ChangePassphrase(testRepositoryID, []byte("wrong"), []byte(newPassphrase)); !errors.Is(err, ErrWrongPassphrase) {
		t.Errorf("change with a wrong passphrase = %v, want ErrWrongPassphrase", err)
	}
	if _, err := pair.ChangePassphrase(testRepositoryID, []byte(testPassphrase), nil); err == nil {
		t.Error("changed to an empty passphrase")
	}
	changed, err := pair.ChangePassphrase(testRepositoryID, []byte(testPassphrase), []byte(newPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(changed.PublicKey, pair.PublicKey) || bytes.Equal(changed.Private.Salt, pair.Private.Salt) {
		t.Error("want the same key pair, protected with a new salt")
	}
	private, err := changed.Unlock(testRepositoryID, []byte(newPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := private.UnwrapDataKey(key.ID(), wrapped); err != nil {
		t.Errorf("open an earlier data key: %v", err)
	}
	if _, err := changed.Unlock(testRepositoryID, []byte(testPassphrase)); !errors.Is(err, ErrWrongPassphrase) {
		t.Errorf("old passphrase after the change = %v, want ErrWrongPassphrase", err)
	}
	if _, err := pair.Unlock(testRepositoryID, []byte(testPassphrase)); err != nil {
		t.Errorf("the original value was modified: %v", err)
	}
}

func TestPassphraseLengthCountsCharacters(t *testing.T) {
	for passphrase, want := range map[string]bool{
		"elevenchars":                          false,
		"twelve chars":                         true,
		"\u00fc\u00fc\u00fc\u00fc\u00fc\u00fc": false, // 12 bytes
		"\u00fc\u00fc\u00fc\u00fc\u00fc\u00fc\u00fc\u00fc\u00fc\u00fc\u00fc\u00fc": true,
		"u\u0308u\u0308u\u0308u\u0308u\u0308u\u0308":                               false, // the same 6 characters, decomposed
		"\U0001F511\U0001F511\U0001F511\U0001F511\U0001F511\U0001F511":             false, // 12 UTF-16 units
		"": false,
	} {
		if got := PassphraseLongEnough([]byte(passphrase)); got != want {
			t.Errorf("PassphraseLongEnough(%q) = %v, want %v", passphrase, got, want)
		}
	}
}

func TestUnlockReportsKeyErrors(t *testing.T) {
	pair := mustKeyPair(t, testRepositoryID, testPassphrase)
	tests := []struct {
		name       string
		repository string
		passphrase string
		change     func(*KeyPair)
		want       error
	}{
		{name: "wrong passphrase", passphrase: "correct horse battery stapl", want: ErrWrongPassphrase},
		{name: "empty passphrase", passphrase: "", want: ErrWrongPassphrase},
		{name: "another repository", repository: otherRepositoryID, want: ErrWrongPassphrase},
		{name: "public key of another repository", change: func(p *KeyPair) {
			p.PublicKey = mustKeyPair(t, testRepositoryID, testPassphrase).PublicKey
		}, want: ErrInvalidKeyMaterial},
		{name: "missing key", change: func(p *KeyPair) { *p = KeyPair{} }, want: ErrInvalidKeyMaterial},
		{name: "excessive derivation memory", change: func(p *KeyPair) { p.Private.KDF.MemoryKiB = 1 << 31 }, want: ErrInvalidKeyMaterial},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			candidate, repository, passphrase := pair, testRepositoryID, testPassphrase
			if test.repository != "" {
				repository = test.repository
			}
			if test.change == nil && test.repository == "" {
				passphrase = test.passphrase
			}
			if test.change != nil {
				test.change(&candidate)
			}
			_, err := candidate.Unlock(repository, []byte(passphrase))
			if !errors.Is(err, test.want) || !IsKeyError(err) {
				t.Errorf("Unlock error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestUnwrapDataKeyRejectsForeignKeys(t *testing.T) {
	pair := mustKeyPair(t, testRepositoryID, testPassphrase)
	key, wrapped := mustDataKey(t, pair, testRepositoryID)
	private, err := pair.Unlock(testRepositoryID, []byte(testPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	other, _ := mustDataKey(t, pair, testRepositoryID)
	_, foreignRepository := mustDataKey(t, pair, otherRepositoryID)
	for name, attempt := range map[string]struct {
		id      string
		wrapped []byte
	}{
		"other key ID":        {other.ID(), wrapped},
		"another repository":  {key.ID(), foreignRepository},
		"changed wrapped key": {key.ID(), mutate(wrapped, len(wrapped)-1)},
		"truncated":           {key.ID(), wrapped[:10]},
		"missing wrapped key": {key.ID(), nil},
	} {
		if _, err := private.UnwrapDataKey(attempt.id, attempt.wrapped); !errors.Is(err, ErrInvalidKeyMaterial) {
			t.Errorf("%s: error = %v, want ErrInvalidKeyMaterial", name, err)
		}
	}
}

func TestKeysAreNotPrintable(t *testing.T) {
	pair := mustKeyPair(t, testRepositoryID, testPassphrase)
	key, _ := mustDataKey(t, pair, testRepositoryID)
	private, err := pair.Unlock(testRepositoryID, []byte(testPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []any{key, *key, private, *private} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%x", "%d", "%s"} {
			if got := fmt.Sprintf(verb, secret); got != "[REDACTED]" {
				t.Errorf("Sprintf(%s, %T) = %q, want it redacted", verb, secret, got)
			}
		}
		if got, err := json.Marshal(secret); err != nil || string(got) != "{}" {
			t.Errorf("json.Marshal(%T) = %s, %v; want {}", secret, got, err)
		}
	}
}

// TestV2PackWireFormat reads the pack without the package's own parser, so a
// change to the stored bytes cannot go unnoticed.
func TestV2PackWireFormat(t *testing.T) {
	format := mustFormatV2(t)
	key, _ := mustDataKey(t, mustKeyPair(t, testRepositoryID, testPassphrase), testRepositoryID)
	block := mustSeal(t, key, "note")
	var encoded bytes.Buffer
	pack, err := format.EncodePack(&encoded, []StoredBlock{block})
	if err != nil {
		t.Fatal(err)
	}
	data := encoded.Bytes()

	const payloadLength = 12 + 4 + 16
	if len(data) != 16+16+4+payloadLength+20 || pack.Size != int64(len(data)) || pack.ID != sha256.Sum256(data) {
		t.Fatalf("pack = %d bytes, metadata %+v", len(data), pack)
	}
	if got := format.EmptyPackSize() + format.EntrySize(Entry{Data: []byte("note")}); got != pack.Size {
		t.Errorf("predicted size = %d, want %d", got, pack.Size)
	}
	if format.PayloadLength(4) != payloadLength {
		t.Errorf("PayloadLength(4) = %d, want %d", format.PayloadLength(4), payloadLength)
	}
	if string(data[:16]) != "CLMPACK2\x00\x02\x00\x00\x00\x00\x00\x00" {
		t.Errorf("pack prefix = %q", data[:16])
	}
	if !bytes.Equal(data[16:32], block.ID[:]) || binary.BigEndian.Uint32(data[32:36]) != payloadLength {
		t.Errorf("entry header = %x", data[16:36])
	}
	footer := data[36+payloadLength:]
	if string(footer[:8]) != "CLMEND02" || binary.BigEndian.Uint32(footer[8:12]) != 1 || binary.BigEndian.Uint64(footer[12:]) != 36+payloadLength {
		t.Errorf("footer = %x", footer)
	}

	cipherBlock, err := aes.NewCipher(key.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(cipherBlock)
	if err != nil {
		t.Fatal(err)
	}
	additional := append([]byte("clumoove backup block\x00\x00\x02"), block.ID[:]...)
	additional = append(additional, testRepositoryID...)
	plaintext, err := aead.Open(nil, data[36:48], data[48:36+payloadLength], additional)
	if err != nil || string(plaintext) != "note" {
		t.Errorf("payload = %q, %v; want note", plaintext, err)
	}
}

func TestV2MarkerKeepsTheRepositoryIdentity(t *testing.T) {
	const want = `{"repository_id":"11111111-2222-3333-4444-555555555555","format_version":2,"block_size":4194304,"target_pack_size":67108864,"compression":"none","encryption":"aes-256-gcm"}` + "\n"
	if got := string(mustFormatV2(t).Marker(testRepositoryID)); got != want {
		t.Errorf("marker = %q, want %q", got, want)
	}
}

func TestV2BlocksOfDifferentRunsMoveBetweenPacksWithoutAKey(t *testing.T) {
	format := mustFormatV2(t)
	pair := mustKeyPair(t, testRepositoryID, testPassphrase)
	firstKey, _ := mustDataKey(t, pair, testRepositoryID)
	secondKey, _ := mustDataKey(t, pair, testRepositoryID)
	blocks := []StoredBlock{mustSeal(t, firstKey, "first"), mustSeal(t, firstKey, "dead"), mustSeal(t, secondKey, "second")}
	var original bytes.Buffer
	pack, err := format.EncodePack(&original, blocks)
	if err != nil {
		t.Fatal(err)
	}

	var copied []StoredBlock
	if _, err := format.ValidatePack(bytes.NewReader(original.Bytes()), pack.ID, func(_ int64, block StoredBlock) error {
		if block.ID != blocks[1].ID {
			copied = append(copied, block)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var compacted bytes.Buffer
	replacement, err := format.EncodePack(&compacted, copied)
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	keys := []*DataKey{firstKey, secondKey}
	hashes := []BlockRef{blocks[0].BlockRef, blocks[2].BlockRef}
	if _, err := format.ValidatePack(bytes.NewReader(compacted.Bytes()), replacement.ID, func(_ int64, block StoredBlock) error {
		index := len(got)
		plaintext, err := format.OpenBlock(hashes[index], block.Payload, keys[index])
		got = append(got, string(plaintext))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != "[first second]" {
		t.Errorf("blocks after compaction = %v", got)
	}
}

func TestOpenBlockRejectsManipulatedV2Blocks(t *testing.T) {
	format := mustFormatV2(t)
	pair := mustKeyPair(t, testRepositoryID, testPassphrase)
	key, _ := mustDataKey(t, pair, testRepositoryID)
	block, sibling := mustSeal(t, key, "one block"), mustSeal(t, key, "two block")
	foreignKey, err := LoadDataKey(otherRepositoryID, key.ID(), key.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	foreign := mustSeal(t, foreignKey, "one block")
	otherRun, _ := mustDataKey(t, pair, testRepositoryID)

	for name, attempt := range map[string]struct {
		ref     BlockRef
		payload []byte
		key     *DataKey
	}{
		"changed nonce":                    {block.BlockRef, mutate(block.Payload, 0), key},
		"changed ciphertext":               {block.BlockRef, mutate(block.Payload, 12), key},
		"changed tag":                      {block.BlockRef, mutate(block.Payload, len(block.Payload)-1), key},
		"truncated":                        {block.BlockRef, block.Payload[:20], key},
		"swapped within the repository":    {block.BlockRef, sibling.Payload, key},
		"swapped with matching block ID":   {BlockRef{ID: sibling.ID, Hash: block.Hash}, sibling.Payload, key},
		"another repository with same key": {foreign.BlockRef, foreign.Payload, key},
		"data key of another run":          {block.BlockRef, block.Payload, otherRun},
	} {
		if got, err := format.OpenBlock(attempt.ref, attempt.payload, attempt.key); err == nil || got != nil || IsKeyError(err) {
			t.Errorf("%s: OpenBlock = %q, %v; want a corruption error", name, got, err)
		}
	}
}

func TestV2BlocksNeedAUsableKey(t *testing.T) {
	format := mustFormatV2(t)
	key, _ := mustDataKey(t, mustKeyPair(t, testRepositoryID, testPassphrase), testRepositoryID)
	block := mustSeal(t, key, "note")
	key.Destroy()
	for name, key := range map[string]*DataKey{"missing": nil, "destroyed": key} {
		if _, err := format.OpenBlock(block.BlockRef, block.Payload, key); !errors.Is(err, ErrDataKeyUnavailable) || !IsKeyError(err) {
			t.Errorf("%s key: OpenBlock error = %v, want ErrDataKeyUnavailable", name, err)
		}
		if _, err := format.SealBlock(Entry{Hash: sha256.Sum256([]byte("x")), Data: []byte("x")}, key); !errors.Is(err, ErrDataKeyUnavailable) {
			t.Errorf("%s key: SealBlock error = %v, want ErrDataKeyUnavailable", name, err)
		}
	}
}

func TestV2ValidatePackRejectsDamageWithoutAKey(t *testing.T) {
	format := mustFormatV2(t)
	key, _ := mustDataKey(t, mustKeyPair(t, testRepositoryID, testPassphrase), testRepositoryID)
	first, second := mustSeal(t, key, "first"), mustSeal(t, key, "other")
	var encoded, swapped bytes.Buffer
	pack, err := format.EncodePack(&encoded, []StoredBlock{first, second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := format.EncodePack(&swapped, []StoredBlock{second, first}); err != nil {
		t.Fatal(err)
	}
	var plain bytes.Buffer
	v1Pack, err := EncodePack(&plain, []Entry{{Hash: sha256.Sum256([]byte("note")), Data: []byte("note")}})
	if err != nil {
		t.Fatal(err)
	}
	data := encoded.Bytes()
	if _, err := format.ValidatePack(bytes.NewReader(data), pack.ID, nil); err != nil {
		t.Fatalf("intact pack: %v", err)
	}
	for name, test := range map[string]struct {
		data []byte
		id   [sha256.Size]byte
	}{
		"truncated":       {data[:len(data)-1], pack.ID},
		"trailing data":   {append(bytes.Clone(data), 1), pack.ID},
		"changed ID":      {mutate(data, 16), pack.ID},
		"changed payload": {mutate(data, 40), pack.ID},
		"changed footer":  {mutate(data, len(data)-1), pack.ID},
		"swapped blocks":  {swapped.Bytes(), pack.ID},
		"v1 pack":         {plain.Bytes(), v1Pack.ID},
	} {
		if _, err := format.ValidatePack(bytes.NewReader(test.data), test.id, nil); err == nil {
			t.Errorf("%s: ValidatePack accepted the pack", name)
		}
	}
	v1, err := FormatForVersion(1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v1.ValidatePack(bytes.NewReader(data), pack.ID, nil); err == nil {
		t.Error("v1 accepted a v2 pack")
	}
}

func TestV2EncryptsAFullSizeBlock(t *testing.T) {
	format := mustFormatV2(t)
	key, _ := mustDataKey(t, mustKeyPair(t, testRepositoryID, testPassphrase), testRepositoryID)
	block := mustSeal(t, key, string(make([]byte, BlockSize)))
	var encoded bytes.Buffer
	pack, err := format.EncodePack(&encoded, []StoredBlock{block})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := format.ValidatePack(&encoded, pack.ID, nil); err != nil {
		t.Error(err)
	}
	if len(block.Payload) != 4194332 {
		t.Errorf("payload = %d bytes, want the block size plus nonce and tag", len(block.Payload))
	}
}
