package backuprepo

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"testing"
	"testing/iotest"
)

const (
	catalogRepository = "11111111-2222-3333-4444-555555555555"
	catalogPassphrase = "correct horse battery staple"
)

func writeCatalog(t *testing.T, keys KeyPair, sequence int64, content []byte) []byte {
	t.Helper()
	var file bytes.Buffer
	writer, err := NewCatalogWriter(&file, catalogRepository, sequence, keys)
	if err != nil {
		t.Fatal(err)
	}
	for part := range slices.Chunk(content, 700_001) {
		if n, err := writer.Write(part); err != nil || n != len(part) {
			t.Fatalf("Write() = %d, %v", n, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return file.Bytes()
}

func readCatalog(file []byte, passphrase string) ([]byte, error) {
	source := bytes.NewReader(file)
	header, err := ReadCatalogHeader(source)
	if err != nil {
		return nil, err
	}
	private, err := header.Private.Unlock(catalogRepository, []byte(passphrase))
	if err != nil {
		return nil, err
	}
	key, err := private.UnwrapCatalogKey(header)
	if err != nil {
		return nil, err
	}
	content, err := OpenCatalog(source, header, key)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(content)
}

func TestCatalogCopyNeedsOnlyThePassphrase(t *testing.T) {
	keys, err := GenerateKeyPair(catalogRepository, []byte(catalogPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int{0, 1, catalogChunkSize - 1, catalogChunkSize, catalogChunkSize + 1, 3 * catalogChunkSize} {
		content := make([]byte, size)
		_, _ = rand.Read(content)
		file := writeCatalog(t, keys, 7, content)
		got, err := readCatalog(file, catalogPassphrase)
		if err != nil || !bytes.Equal(got, content) {
			t.Fatalf("size %d: read %d bytes, %v", size, len(got), err)
		}
	}
	file := writeCatalog(t, keys, 7, []byte("content"))
	if _, err := readCatalog(file, "another passphrase"); !errors.Is(err, ErrWrongPassphrase) {
		t.Errorf("wrong passphrase: %v", err)
	}
	header, err := ReadCatalogHeader(bytes.NewReader(file))
	if err != nil || header.Sequence != 7 || header.RepositoryID != catalogRepository {
		t.Errorf("header = %+v, %v", header, err)
	}
	private, err := header.Private.Unlock(catalogRepository, []byte(catalogPassphrase))
	if err != nil || !bytes.Equal(private.PublicKey(), keys.PublicKey) {
		t.Errorf("public key was not recovered: %v", err)
	}
}

// With the public key, the target could encrypt a forged catalog.
func TestCatalogCopyDoesNotRevealThePublicKey(t *testing.T) {
	keys, err := GenerateKeyPair(catalogRepository, []byte(catalogPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	file := writeCatalog(t, keys, 1, []byte("secret file name"))
	for _, secret := range [][]byte{keys.PublicKey, []byte(base64.StdEncoding.EncodeToString(keys.PublicKey)), []byte("secret file name")} {
		if bytes.Contains(file, secret) {
			t.Errorf("the copy contains %q", secret)
		}
	}
}

func TestChangedCatalogCopiesAreRejected(t *testing.T) {
	keys, err := GenerateKeyPair(catalogRepository, []byte(catalogPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	file := writeCatalog(t, keys, 1, make([]byte, 2*catalogChunkSize+10))
	header, err := ReadCatalogHeader(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	private, err := header.Private.Unlock(catalogRepository, []byte(catalogPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	key, err := private.UnwrapCatalogKey(header)
	if err != nil {
		t.Fatal(err)
	}
	read := func(file []byte) error {
		source := bytes.NewReader(file)
		header, err := ReadCatalogHeader(source)
		if err != nil {
			return err
		}
		content, err := OpenCatalog(source, header, key)
		if err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, content)
		return err
	}
	const chunk = 5 + catalogChunkSize + blockOverhead
	start := len(file) - (5 + 10 + blockOverhead) - 2*chunk
	flipped := bytes.Clone(file)
	flipped[len(flipped)-1] ^= 1
	swapped := bytes.Clone(file)
	copy(swapped[start:], file[start+chunk:start+2*chunk])
	copy(swapped[start+chunk:], file[start:start+chunk])
	ended := bytes.Clone(file[:start+chunk])
	ended[start] = 1
	sequence := bytes.Replace(file, []byte(`"sequence":1`), []byte(`"sequence":2`), 1)
	for name, changed := range map[string][]byte{
		"empty": {}, "only the magic": file[:8], "cut in the header": file[:40], "cut in a chunk": file[:start+100], "cut between chunks": file[:start+chunk],
		"flipped bit": flipped, "swapped chunks": swapped, "earlier chunk marked as the last": ended,
		"trailing data": append(bytes.Clone(file), 0), "changed header": sequence,
	} {
		if err := read(changed); !errors.Is(err, ErrCatalogDamaged) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := read(file); err != nil {
		t.Errorf("unchanged copy: %v", err)
	}
	broken := errors.New("connection lost")
	source := io.MultiReader(bytes.NewReader(file[:start+100]), iotest.ErrReader(broken))
	header, _ = ReadCatalogHeader(source)
	content, _ := OpenCatalog(source, header, key)
	if _, err := io.Copy(io.Discard, content); !errors.Is(err, broken) || errors.Is(err, ErrCatalogDamaged) {
		t.Errorf("a lost connection must not count as damage: %v", err)
	}
}

func TestCatalogHeaderCannotDemandAnExpensiveDerivation(t *testing.T) {
	keys, err := GenerateKeyPair(catalogRepository, []byte(catalogPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*KDFParams){
		func(p *KDFParams) { p.Time++ }, func(p *KDFParams) { p.MemoryKiB *= 2 }, func(p *KDFParams) { p.Threads++ },
	} {
		changed := keys
		change(&changed.Private.KDF)
		if _, err := ReadCatalogHeader(bytes.NewReader(writeCatalog(t, changed, 1, nil))); !errors.Is(err, ErrUnsupportedFormat) {
			t.Errorf("%+v: %v", changed.Private.KDF, err)
		}
	}
	unknown, _ := json.Marshal(catalogHeaderJSON{Version: 3, FormatVersion: 2})
	digest := sha256.Sum256(unknown)
	file := append(append([]byte("CLMCAT01\x00\x00\x00"), byte(len(unknown))), unknown...)
	if _, err := ReadCatalogHeader(bytes.NewReader(append(file, digest[:]...))); !errors.Is(err, ErrUnsupportedFormat) {
		t.Errorf("unknown version: %v", err)
	}
}

func TestCatalogCopyVersions(t *testing.T) {
	if got := CatalogVersionForResourceType(""); got != CatalogVersionFiles {
		t.Errorf("CatalogVersionForResourceType(\"\") = %d, want %d", got, CatalogVersionFiles)
	}
	if got := CatalogVersionForResourceType("files"); got != CatalogVersionFiles {
		t.Errorf("CatalogVersionForResourceType(\"files\") = %d, want %d", got, CatalogVersionFiles)
	}
	if got := CatalogVersionForResourceType("mails"); got != CatalogVersionMails {
		t.Errorf("CatalogVersionForResourceType(\"mails\") = %d, want %d", got, CatalogVersionMails)
	}

	keys, err := GenerateKeyPair(catalogRepository, []byte(catalogPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{CatalogVersionFiles, CatalogVersionMails} {
		var buf bytes.Buffer
		w, err := NewCatalogWriterForVersion(&buf, catalogRepository, 3, version, keys)
		if err != nil {
			t.Fatalf("version %d: NewCatalogWriterForVersion() = %v", version, err)
		}
		payload := []byte("catalog payload")
		if _, err := w.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		header, err := ReadCatalogHeader(bytes.NewReader(buf.Bytes()))
		if err != nil {
			t.Fatalf("version %d: ReadCatalogHeader() = %v", version, err)
		}
		if header.Version != version {
			t.Errorf("version %d: header.Version = %d", version, header.Version)
		}
		got, err := readCatalog(buf.Bytes(), catalogPassphrase)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("version %d: readCatalog() = (%q, %v), want %q", version, got, err, payload)
		}
	}
	for _, bad := range []int{0, 3, -1} {
		var buf bytes.Buffer
		if _, err := NewCatalogWriterForVersion(&buf, catalogRepository, 1, bad, keys); !errors.Is(err, ErrUnsupportedFormat) {
			t.Errorf("version %d: NewCatalogWriterForVersion() = %v, want ErrUnsupportedFormat", bad, err)
		}
	}
}

func TestCatalogNames(t *testing.T) {
	if got, ok := ParseCatalogName(CatalogName(42)); !ok || got != 42 {
		t.Errorf("ParseCatalogName() = %d, %v", got, ok)
	}
	for _, name := range []string{"", "42.catalog", "000000000000000000.catalog", CatalogName(42) + ".part", "x" + CatalogName(42)} {
		if _, ok := ParseCatalogName(name); ok {
			t.Errorf("%q was accepted", name)
		}
	}
}

func TestPassphraseTooSimple(t *testing.T) {
	for passphrase, simple := range map[string]bool{
		"aaaaaaaaaaaa": true, "ababababcdcd": true, "123456789012": true, "passwordpassword": true, "passwort passwort ": true, "üüüüüüüüüüüü": true,
		"twelve chars": false, "correct horse battery staple": false, "k7m2q-x9w4r": false,
	} {
		if got := PassphraseTooSimple([]byte(passphrase)); got != simple {
			t.Errorf("PassphraseTooSimple(%q) = %v", passphrase, got)
		}
	}
}
