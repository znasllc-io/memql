// Package recoverybundle builds the nightly recovery bundle: a file holding an
// installation's Kubernetes Secrets and restore configuration, sealed so that
// only the installation's master key (MEMQL_MASTER_KEY) opens it.
//
// This file is the sealed file format only. Layout:
//
//	line 1: Magic
//	line 2: one line of compact JSON (Header), at most MaxHeaderBytes
//	rest:   AES-256-GCM ciphertext of the gzip'd payload, with associated
//	        data = lines 1 and 2 byte for byte, followed by the 16-byte GCM
//	        tag (what Go's Seal returns; OpenSSL's EVP API takes the tag apart)
//
// The header's salt and nonce are standard base64 with padding (RFC 4648
// section 4), which is how encoding/json writes a []byte.
//
// Design record: docs/superpowers/specs/2026-11-25-recovery-bundle-design.md
// section 3.
package recoverybundle

import (
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/backup"
)

const (
	// Magic is line 1. The trailing digit is the format version; a later
	// format changes it, and Open then says ErrUnsupported rather than
	// guessing.
	Magic = "MEMQL-RECOVERY-BUNDLE 1\n"
	// HKDFInfo binds the derived key to this format, so the master key's
	// other uses (and later bundle formats) never derive the same key.
	HKDFInfo = "memql.recovery-bundle.v1"

	// MaxHeaderBytes bounds line 2 so a hostile file cannot make Open buffer
	// an unbounded "header" before anything is verified.
	MaxHeaderBytes = 64 << 10
	// MaxPayloadBytes bounds the plaintext, before compression on Seal and
	// after decompression on Open (a gzip bomb is the reason for the latter).
	MaxPayloadBytes = 64 << 20
	// MaxFileBytes bounds a whole file, checked before anything is read.
	MaxFileBytes = 128 << 20

	kdfName  = "HKDF-SHA256"
	aeadName = "AES-256-GCM"
	compName = "gzip"

	saltBytes  = 32
	nonceBytes = 12

	magicPrefix = "MEMQL-RECOVERY-BUNDLE "
)

var (
	ErrNotABundle  = errors.New("recovery bundle: not a recovery bundle")
	ErrUnsupported = errors.New("recovery bundle: unsupported")
	ErrWrongKey    = errors.New("recovery bundle: sealed under a different master key")
	ErrTampered    = errors.New("recovery bundle: failed authentication (damaged or altered)")
	ErrTooLarge    = errors.New("recovery bundle: too large")
)

// KDFParams names the key derivation and carries its public inputs.
type KDFParams struct {
	Name string `json:"name"`
	Salt []byte `json:"salt"`
	Info string `json:"info"`
}

// AEADParams names the cipher and carries its nonce.
type AEADParams struct {
	Name  string `json:"name"`
	Nonce []byte `json:"nonce"`
}

// Header is line 2. It is readable without the key (an operator can tell
// which key a file wants), and authenticated because it is associated data.
type Header struct {
	CreatedAt      time.Time  `json:"createdAt"`
	KeyFingerprint string     `json:"keyFingerprint"`
	KDF            KDFParams  `json:"kdf"`
	AEAD           AEADParams `json:"aead"`
	Compression    string     `json:"compression"`
}

// ParseMasterKey trims surrounding whitespace and requires exactly 64 hex
// characters (32 bytes), the rule component/secret applies to the same key.
func ParseMasterKey(hexKey string) ([]byte, error) {
	k := strings.TrimSpace(hexKey)
	if len(k) != 64 {
		return nil, fmt.Errorf("master key must be 64 hex characters, got %d", len(k))
	}
	raw, err := hex.DecodeString(k)
	if err != nil {
		return nil, errors.New("master key must be 64 hex characters")
	}
	return raw, nil
}

func deriveAEAD(raw, salt []byte) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, raw, salt, HKDFInfo, 32)
	if err != nil {
		return nil, err
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(blk)
}

// Seal compresses and encrypts payload under a key derived from the master
// key and a fresh random salt. AES-256-GCM is used because it authenticates
// the header as associated data in one pass and is in the standard library.
func Seal(masterKeyHex string, payload []byte, now time.Time) ([]byte, Header, error) {
	if len(payload) > MaxPayloadBytes {
		return nil, Header{}, fmt.Errorf("%w: payload is %d bytes, limit %d", ErrTooLarge, len(payload), MaxPayloadBytes)
	}
	raw, err := ParseMasterKey(masterKeyHex)
	if err != nil {
		return nil, Header{}, err
	}
	h := Header{
		CreatedAt:      now.UTC(),
		KeyFingerprint: backup.KeyFingerprint(canonicalKey(masterKeyHex)),
		KDF:            KDFParams{Name: kdfName, Salt: make([]byte, saltBytes), Info: HKDFInfo},
		AEAD:           AEADParams{Name: aeadName, Nonce: make([]byte, nonceBytes)},
		Compression:    compName,
	}
	if _, err := rand.Read(h.KDF.Salt); err != nil {
		return nil, Header{}, err
	}
	if _, err := rand.Read(h.AEAD.Nonce); err != nil {
		return nil, Header{}, err
	}
	aead, err := deriveAEAD(raw, h.KDF.Salt)
	if err != nil {
		return nil, Header{}, err
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(payload); err != nil {
		return nil, Header{}, err
	}
	if err := zw.Close(); err != nil {
		return nil, Header{}, err
	}
	line, err := json.Marshal(h)
	if err != nil {
		return nil, Header{}, err
	}
	if len(line) > MaxHeaderBytes {
		return nil, Header{}, ErrTooLarge
	}
	prefix := append(append([]byte(Magic), line...), '\n')
	// The output is a buffer of its own holding a copy of the prefix: an AEAD's
	// dst and additionalData must not share memory, and passing prefix as both
	// was safe only because a full slice expression forced Seal to reallocate.
	dst := make([]byte, len(prefix), len(prefix)+gz.Len()+aead.Overhead())
	copy(dst, prefix)
	out := aead.Seal(dst, h.AEAD.Nonce, gz.Bytes(), prefix)
	return out, h, nil
}

// split returns the header line and the offset where ciphertext begins.
func split(file []byte) (line []byte, bodyOff int, err error) {
	if !bytes.HasPrefix(file, []byte(Magic)) {
		// Only a short run of digits ending in a newline is a later format.
		// Anything else (a damaged newline, binary junk) is not a bundle, and
		// the scan is bounded so no file can make the error large.
		if bytes.HasPrefix(file, []byte(magicPrefix)) {
			tail := file[len(magicPrefix):]
			if len(tail) > 8 {
				tail = tail[:8]
			}
			if i := bytes.IndexByte(tail, '\n'); i > 0 && allDigits(tail[:i]) {
				return nil, 0, fmt.Errorf("%w: format %q", ErrUnsupported, tail[:i])
			}
		}
		return nil, 0, ErrNotABundle
	}
	rest := file[len(Magic):]
	window := rest
	if len(window) > MaxHeaderBytes+1 {
		window = window[:MaxHeaderBytes+1]
	}
	// The window ends one byte past the longest header, so a newline found in
	// it ends a header of at most MaxHeaderBytes, and none found means the
	// header is longer than that or not terminated at all.
	i := bytes.IndexByte(window, '\n')
	if i < 0 {
		if len(rest) > MaxHeaderBytes {
			return nil, 0, fmt.Errorf("%w: header over %d bytes", ErrTooLarge, MaxHeaderBytes)
		}
		return nil, 0, fmt.Errorf("%w: header line is not terminated", ErrNotABundle)
	}
	return rest[:i], len(Magic) + i + 1, nil
}

func allDigits(b []byte) bool {
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// canonicalKey is the one spelling of a master key every fingerprint in this
// package uses: trimmed, lower-case hex. The same key typed in either case
// decrypts, so it must also fingerprint identically.
func canonicalKey(masterKeyHex string) string {
	return strings.ToLower(strings.TrimSpace(masterKeyHex))
}

// KeyFingerprintOf validates the key and returns the fingerprint Seal writes
// and Open compares (the key-fingerprint subcommand must print exactly this).
func KeyFingerprintOf(masterKeyHex string) (string, error) {
	if _, err := ParseMasterKey(masterKeyHex); err != nil {
		return "", err
	}
	return backup.KeyFingerprint(canonicalKey(masterKeyHex)), nil
}

// ReadHeader parses lines 1 and 2 only. It authenticates nothing; Open does.
func ReadHeader(file []byte) (Header, error) {
	h, _, err := readHeader(file)
	return h, err
}

// readHeader is ReadHeader and the offset where the ciphertext begins.
func readHeader(file []byte) (Header, int, error) {
	line, off, err := split(file)
	if err != nil {
		return Header{}, 0, err
	}
	h, err := parseHeader(line)
	return h, off, err
}

func parseHeader(line []byte) (Header, error) {
	var h Header
	if err := json.Unmarshal(line, &h); err != nil {
		// Neither message quotes the line: it is read before anything has
		// authenticated it.
		if json.Valid(line) {
			return Header{}, fmt.Errorf("%w: a header field has the wrong type or encoding", ErrNotABundle)
		}
		return Header{}, fmt.Errorf("%w: header is not JSON", ErrNotABundle)
	}
	if h.KDF.Name != kdfName {
		return Header{}, fmt.Errorf("%w: key derivation %q", ErrUnsupported, h.KDF.Name)
	}
	if h.AEAD.Name != aeadName {
		return Header{}, fmt.Errorf("%w: cipher %q", ErrUnsupported, h.AEAD.Name)
	}
	if h.Compression != compName {
		return Header{}, fmt.Errorf("%w: compression %q", ErrUnsupported, h.Compression)
	}
	if h.KDF.Info != HKDFInfo {
		return Header{}, fmt.Errorf("%w: key derivation info %q", ErrUnsupported, h.KDF.Info)
	}
	if len(h.KDF.Salt) != saltBytes || len(h.AEAD.Nonce) != nonceBytes {
		return Header{}, fmt.Errorf("%w: salt or nonce has the wrong length", ErrNotABundle)
	}
	return h, nil
}

// Open verifies and decrypts a file and returns the decompressed payload. The
// fingerprint is compared BEFORE decrypting so a file sealed under another key
// is reported as that (ErrWrongKey, which tells the operator what to look
// for), not as damage (ErrTampered). Decompression stops at MaxPayloadBytes.
func Open(file []byte, masterKeyHex string) (Header, []byte, error) {
	if len(file) > MaxFileBytes {
		return Header{}, nil, fmt.Errorf("%w: file over %d bytes", ErrTooLarge, MaxFileBytes)
	}
	h, off, err := readHeader(file)
	if err != nil {
		return Header{}, nil, err
	}
	raw, err := ParseMasterKey(masterKeyHex)
	if err != nil {
		return h, nil, err
	}
	if h.KeyFingerprint != backup.KeyFingerprint(canonicalKey(masterKeyHex)) {
		return h, nil, ErrWrongKey
	}
	aead, err := deriveAEAD(raw, h.KDF.Salt)
	if err != nil {
		return h, nil, err
	}
	gz, err := aead.Open(nil, h.AEAD.Nonce, file[off:], file[:off])
	if err != nil {
		return h, nil, ErrTampered
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return h, nil, fmt.Errorf("%w: payload is not gzip", ErrTampered)
	}
	out, err := io.ReadAll(io.LimitReader(zr, MaxPayloadBytes+1))
	if err != nil {
		return h, nil, fmt.Errorf("%w: payload does not decompress", ErrTampered)
	}
	if len(out) > MaxPayloadBytes {
		return h, nil, fmt.Errorf("%w: payload over %d bytes", ErrTooLarge, MaxPayloadBytes)
	}
	return h, out, nil
}
