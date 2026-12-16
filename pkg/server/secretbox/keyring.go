// Package secretbox seals Server-side secrets with an authenticated cipher and
// a key that is kept out of the database.
//
// It exists because several columns and private key files were stored in the
// clear and the fix has to be real encryption rather than a permission bit:
// model credentials encrypted with AES-256-GCM, a per-purpose key derived from
// one master key with HKDF, and the purpose plus a record identity bound into
// the authenticated data so a ciphertext copied to another column or row no
// longer decrypts.
//
// The master key lives in a file only the Server process can read. Losing it
// makes the sealed values unreadable, so it is part of the same backup as the
// database; that separation is the point. A previous key can be supplied to
// rotate: values sealed with it still open, and callers re-seal them with the
// current key.
package secretbox

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	masterKeySize = 32
	keyIDSize     = 8
	envelopeV1    = "v1"
)

var (
	// ErrCorrupt reports an envelope that is malformed or fails authentication.
	// It deliberately does not say which, so a caller cannot turn it into an
	// oracle for the key.
	ErrCorrupt = errors.New("sealed secret is corrupt")
	// ErrUnknownKey reports an envelope whose key id is neither the current nor
	// the configured previous key. It is a different failure from corruption:
	// the value may be intact and the key may be the one that is wrong.
	ErrUnknownKey = errors.New("sealed secret uses an unavailable key")
	// ErrInvalidKey reports key material that is not exactly 32 bytes.
	ErrInvalidKey = errors.New("master key must be exactly 32 bytes")
)

type key struct {
	id  string
	raw [masterKeySize]byte
}

// Keyring is the current key plus, during a rotation, the previous one. Reads
// accept both; writes always use the current key.
type Keyring struct {
	current  key
	previous *key
}

// New builds a keyring from raw key material. Intended for tests and for a
// deployment that injects the key rather than mounting it; the file loader is
// the normal path.
func New(current, previous []byte) (*Keyring, error) {
	currentKey, err := newKey(current)
	if err != nil {
		return nil, err
	}
	ring := &Keyring{current: currentKey}
	if len(previous) > 0 {
		previousKey, err := newKey(previous)
		if err != nil {
			return nil, fmt.Errorf("previous master key: %w", err)
		}
		if previousKey.id == currentKey.id {
			return nil, errors.New("previous master key duplicates the current key")
		}
		ring.previous = &previousKey
	}
	return ring, nil
}

func newKey(raw []byte) (key, error) {
	if len(raw) != masterKeySize {
		return key{}, ErrInvalidKey
	}
	item := key{}
	copy(item.raw[:], raw)
	digest := sha256.Sum256(raw)
	item.id = hex.EncodeToString(digest[:])[:keyIDSize]
	return item, nil
}

// LoadOrCreate reads the master key file, generating it with 0600 permissions
// on first use. The containing directory is created 0700.
func LoadOrCreate(path string) (*Keyring, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("master key file path is empty")
	}
	raw, err := readKeyFile(path)
	if err == nil {
		return New(raw, nil)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := createKeyFile(path); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	raw, err = readKeyFile(path)
	if err != nil {
		return nil, err
	}
	return New(raw, nil)
}

// LoadWithPrevious reads the current key and, when previousPath is set, the key
// retained for rotation. An unset previous path is not an error.
func LoadWithPrevious(path string, previousPath string) (*Keyring, error) {
	current, err := readKeyFile(path)
	if err != nil {
		return nil, err
	}
	var previous []byte
	if strings.TrimSpace(previousPath) != "" {
		previous, err = readKeyFile(previousPath)
		if err != nil {
			return nil, fmt.Errorf("read previous master key: %w", err)
		}
	}
	return New(current, previous)
}

func readKeyFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("master key path %q is not a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf(
			"master key %q must not be readable by group or others; run chmod 600",
			path,
		)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read master key: %w", err)
	}
	trimmed := bytes.TrimSpace(contents)
	if len(trimmed) == masterKeySize {
		return trimmed, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(string(trimmed))
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(string(trimmed))
	}
	if err != nil {
		return nil, errors.New("master key file is neither 32 raw bytes nor base64")
	}
	if len(decoded) != masterKeySize {
		return nil, ErrInvalidKey
	}
	return decoded, nil
}

func createKeyFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create master key directory: %w", err)
	}
	raw := make([]byte, masterKeySize)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Errorf("generate master key: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(raw) + "\n"
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.WriteString(encoded); err != nil {
		file.Close()
		os.Remove(path)
		return fmt.Errorf("write master key: %w", err)
	}
	if err := file.Sync(); err != nil {
		file.Close()
		os.Remove(path)
		return fmt.Errorf("flush master key: %w", err)
	}
	if err := file.Close(); err != nil {
		os.Remove(path)
		return fmt.Errorf("close master key: %w", err)
	}
	return nil
}

// Version reports the key id new envelopes are sealed with. It is safe to show
// in an API response: it identifies the key without describing it.
func (ring *Keyring) Version() string {
	if ring == nil {
		return ""
	}
	return ring.current.id
}

// Subkey derives independent key material for a purpose other than sealing --
// archive authentication, for example. The derivation is domain-separated from
// the encryption keys by its own info string prefix.
func (ring *Keyring) Subkey(purpose string) []byte {
	return deriveSubkey(purpose, ring.current.raw[:])
}

// Subkeys returns the current subkey and, while rotating, the previous one.
// Verification accepts any of them: segments written before a master key
// rotation are still authentic, and only new segments use the current key.
func (ring *Keyring) Subkeys(purpose string) [][]byte {
	if ring == nil {
		return nil
	}
	keys := [][]byte{deriveSubkey(purpose, ring.current.raw[:])}
	if ring.previous != nil {
		keys = append(keys, deriveSubkey(purpose, ring.previous.raw[:]))
	}
	return keys
}

func deriveSubkey(purpose string, raw []byte) []byte {
	derived, err := hkdf.Key(sha256.New, raw, nil, "yce/secretbox/subkey/"+purpose, 32)
	if err != nil {
		// The length is fixed and valid, so the only failure is a programming
		// error; returning nil makes the caller's HMAC unusable rather than
		// silently keying it with something else.
		return nil
	}
	return derived
}

func deriveKey(raw []byte, purpose string) ([]byte, error) {
	return hkdf.Key(sha256.New, raw, nil, "yce/secretbox/seal/"+purpose, 32)
}

func associatedData(purpose, context string) []byte {
	return []byte("yce-secret-v1|" + purpose + "|" + context)
}

// Seal encrypts plaintext with AES-256-GCM. The returned envelope names the key
// that produced it, so rotation can tell old from new without decrypting.
func (ring *Keyring) Seal(purpose, context string, plaintext []byte) (string, error) {
	if ring == nil {
		return "", errors.New("master key is not configured")
	}
	if purpose == "" {
		return "", errors.New("seal purpose is empty")
	}
	keyBytes, err := deriveKey(ring.current.raw[:], purpose)
	if err != nil {
		return "", fmt.Errorf("derive seal key: %w", err)
	}
	block, err := aes.NewCipher(keyBytes)
	if err != nil {
		return "", fmt.Errorf("create seal cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("create seal AEAD: %w", err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate seal nonce: %w", err)
	}
	ciphertext := aead.Seal(nonce, nonce, plaintext, associatedData(purpose, context))
	return envelopeV1 + "." + ring.current.id + "." +
		base64.RawURLEncoding.EncodeToString(ciphertext), nil
}

// Open decrypts an envelope. A wrong key, a tampered value or a mismatched
// purpose/context all fail closed.
func (ring *Keyring) Open(purpose, context, envelope string) ([]byte, error) {
	if ring == nil {
		return nil, errors.New("master key is not configured")
	}
	version, keyID, payload, err := splitEnvelope(envelope)
	if err != nil {
		return nil, err
	}
	if version != envelopeV1 {
		return nil, ErrCorrupt
	}
	selected := ring.lookup(keyID)
	if selected == nil {
		return nil, ErrUnknownKey
	}
	keyBytes, err := deriveKey(selected.raw[:], purpose)
	if err != nil {
		return nil, ErrCorrupt
	}
	block, err := aes.NewCipher(keyBytes)
	if err != nil {
		return nil, ErrCorrupt
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrCorrupt
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil || len(raw) < aead.NonceSize()+aead.Overhead() {
		return nil, ErrCorrupt
	}
	nonce := raw[:aead.NonceSize()]
	plaintext, err := aead.Open(nil, nonce, raw[aead.NonceSize():], associatedData(purpose, context))
	if err != nil {
		return nil, ErrCorrupt
	}
	return plaintext, nil
}

func (ring *Keyring) lookup(keyID string) *key {
	if ring.current.id == keyID {
		return &ring.current
	}
	if ring.previous != nil && ring.previous.id == keyID {
		return ring.previous
	}
	return nil
}

// NeedsRotation reports whether an envelope was sealed with the previous key or
// carries a version this build does not write. A malformed value is left to
// Open to reject; reporting it as needing rotation would hide a corruption.
func (ring *Keyring) NeedsRotation(envelope string) bool {
	if ring == nil {
		return false
	}
	version, keyID, _, err := splitEnvelope(envelope)
	return err == nil && version == envelopeV1 && keyID != ring.current.id
}

// EnvelopeVersion reports the key id an envelope names, for a settings API that
// shows whether a credential is configured and which key protects it.
func EnvelopeVersion(envelope string) (string, bool) {
	version, keyID, _, err := splitEnvelope(envelope)
	if err != nil || version != envelopeV1 {
		return "", false
	}
	return keyID, true
}

func splitEnvelope(envelope string) (string, string, string, error) {
	parts := strings.Split(envelope, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", "", ErrCorrupt
	}
	return parts[0], parts[1], parts[2], nil
}
