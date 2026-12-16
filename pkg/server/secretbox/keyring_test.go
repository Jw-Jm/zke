package secretbox

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func newTestKey(t *testing.T) []byte {
	t.Helper()
	raw := make([]byte, masterKeySize)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestSealOpenRoundTripBindsPurposeAndContext(t *testing.T) {
	t.Parallel()

	ring, err := New(newTestKey(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := ring.Seal("ai_model_api_key", "row:primary", []byte("sk-super-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "sk-super-secret") {
		t.Fatal("envelope contains the plaintext")
	}
	opened, err := ring.Open("ai_model_api_key", "row:primary", sealed)
	if err != nil {
		t.Fatal(err)
	}
	if string(opened) != "sk-super-secret" {
		t.Fatalf("opened = %q", opened)
	}
	if _, err := ring.Open("other_purpose", "row:primary", sealed); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("cross-purpose open error = %v, want ErrCorrupt", err)
	}
	if _, err := ring.Open("ai_model_api_key", "row:other", sealed); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("cross-context open error = %v, want ErrCorrupt", err)
	}
}

func TestOpenRejectsWrongKeyAndTampering(t *testing.T) {
	t.Parallel()

	ring, err := New(newTestKey(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := ring.Seal("audit_archive", "segment:1", []byte("payload"))
	if err != nil {
		t.Fatal(err)
	}

	other, err := New(newTestKey(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Open("audit_archive", "segment:1", sealed); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("wrong-key open error = %v, want ErrUnknownKey", err)
	}

	parts := strings.Split(sealed, ".")
	payload, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	payload[len(payload)-1] ^= 0x01
	tampered := parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString(payload)
	if _, err := ring.Open("audit_archive", "segment:1", tampered); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("tampered open error = %v, want ErrCorrupt", err)
	}

	if _, err := ring.Open("audit_archive", "segment:1", "v2.deadbeef.AAAA"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("downgrade open error = %v, want ErrCorrupt", err)
	}
}

func TestPreviousKeyReadsAndIsMarkedForRotation(t *testing.T) {
	t.Parallel()

	oldKey := newTestKey(t)
	newKey := newTestKey(t)
	oldRing, err := New(oldKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := oldRing.Seal("pki_private_key", "agent-client-ca", []byte("pem"))
	if err != nil {
		t.Fatal(err)
	}

	rotated, err := New(newKey, oldKey)
	if err != nil {
		t.Fatal(err)
	}
	if !rotated.NeedsRotation(sealed) {
		t.Fatal("old envelope must be marked for rotation")
	}
	opened, err := rotated.Open("pki_private_key", "agent-client-ca", sealed)
	if err != nil {
		t.Fatal(err)
	}
	if string(opened) != "pem" {
		t.Fatalf("opened = %q", opened)
	}
	if rotated.NeedsRotation(mustSeal(t, rotated, "pki_private_key", "agent-client-ca")) {
		t.Fatal("a current envelope must not be marked for rotation")
	}
}

func mustSeal(t *testing.T, ring *Keyring, purpose, context string) string {
	t.Helper()
	sealed, err := ring.Seal(purpose, context, []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func TestLoadOrCreateWritesPrivateKeyFileOnce(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "secrets", "master.key")
	first, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	if first.Version() != second.Version() {
		t.Fatal("reloading the master key changed its version")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("master key permissions = %o, want 600", info.Mode().Perm())
		}
		directory, err := os.Stat(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		if directory.Mode().Perm() != 0o700 {
			t.Fatalf("master key directory permissions = %o, want 700", directory.Mode().Perm())
		}
	}
}

func TestLoadRejectsLoosePermissionsAndInvalidLength(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	path := filepath.Join(directory, "master.key")
	if err := os.WriteFile(path, bytes.Repeat([]byte{7}, masterKeySize), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		// The umask can narrow the mode requested by WriteFile; set it
		// explicitly so this test asserts the rejection regardless of umask.
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := LoadOrCreate(path); err == nil {
		t.Fatal("a group-readable master key was accepted")
	}
	if err := os.Chmod(path, 0o600); err != nil && runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(path); err != nil {
		t.Fatal(err)
	}

	short := filepath.Join(directory, "short.key")
	if err := os.WriteFile(short, []byte("too-short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(short); err == nil {
		t.Fatal("a short master key was accepted")
	}
}
