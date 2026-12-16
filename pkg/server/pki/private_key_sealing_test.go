package pki

import (
	"bytes"
	"encoding/pem"
	"errors"
	"os"
	"testing"
	"time"

	"yce/pkg/server/secretbox"
)

func testKeyring(t *testing.T, fill byte) *secretbox.Keyring {
	t.Helper()
	ring, err := secretbox.New(bytes.Repeat([]byte{fill}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	return ring
}

func testConfig(directory string, sealer *secretbox.Keyring) Config {
	return Config{
		Directory:                directory,
		AgentClientCAValidity:    10 * 365 * 24 * time.Hour,
		AgentListenerCAValidity:  20 * 365 * 24 * time.Hour,
		AgentListenerValidity:    10 * 365 * 24 * time.Hour,
		AgentListenerRenewBefore: 365 * 24 * time.Hour,
		ListenerDNSNames:         []string{"localhost"},
		ListenerIPAddresses:      []string{"127.0.0.1"},
		Sealer:                   sealer,
	}
}

func TestCAKeysAreSealedButListenerLeafKeyStaysReadable(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	ring := testKeyring(t, 0x21)
	config := testConfig(directory, ring)
	paths := managedPaths(directory)
	now := time.Now().UTC().Truncate(time.Second)
	if err := generateAll(paths, config, now); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{paths.AgentClientCAPrivateKey, paths.AgentListenerCAPrivateKey} {
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		block, _ := pem.Decode(contents)
		if block == nil || block.Type != sealedPrivateKeyType {
			t.Fatalf("%s is not a sealed private key", path)
		}
		if bytes.Contains(contents, []byte("PRIVATE KEY-----")) &&
			block.Type != sealedPrivateKeyType {
			t.Fatalf("%s still contains a plaintext key", path)
		}
	}
	leaf, err := os.ReadFile(paths.AgentListenerPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(leaf)
	if block == nil || block.Type != "PRIVATE KEY" {
		t.Fatal("the Agent Listener leaf key must remain a standard PEM for the TLS stack")
	}
	if _, err := loadAndValidate(paths, now, ring); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAndValidate(paths, now, testKeyring(t, 0x22)); !errors.Is(err, secretbox.ErrUnknownKey) {
		t.Fatalf("wrong master key error = %v, want ErrUnknownKey", err)
	}
}

func TestPlaintextCAKeysAreSealedByUpgrade(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	paths := managedPaths(directory)
	now := time.Now().UTC().Truncate(time.Second)
	if err := generateAll(paths, testConfig(directory, nil), now); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(paths.AgentClientCAPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if block, _ := pem.Decode(before); block == nil || block.Type != "PRIVATE KEY" {
		t.Fatal("fixture key is not plaintext")
	}

	ring := testKeyring(t, 0x23)
	if err := protectCAKeys(paths, ring); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(paths.AgentClientCAPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if block, _ := pem.Decode(after); block == nil || block.Type != sealedPrivateKeyType {
		t.Fatal("upgrade did not seal the client CA key")
	}
	signerPEM, err := ClientCAPrivateKeyPEM(paths.AgentClientCAPrivateKey, ring)
	if err != nil {
		t.Fatal(err)
	}
	if block, _ := pem.Decode(signerPEM); block == nil || block.Type != "PRIVATE KEY" {
		t.Fatal("decrypted signer PEM is not a private key")
	}
	if !bytes.Equal(signerPEM, before) {
		t.Fatal("sealing changed the CA private key the enrollment signer reads")
	}
}

func TestCAKeyReSealsWhenPreviousKeyIsPresent(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	oldKey := bytes.Repeat([]byte{0x41}, 32)
	newKey := bytes.Repeat([]byte{0x42}, 32)
	paths := managedPaths(directory)
	now := time.Now().UTC().Truncate(time.Second)
	oldRing, err := secretbox.New(oldKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := generateAll(paths, testConfig(directory, oldRing), now); err != nil {
		t.Fatal(err)
	}

	rotating, err := secretbox.New(newKey, oldKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := protectCAKeys(paths, rotating); err != nil {
		t.Fatal(err)
	}
	currentOnly, err := secretbox.New(newKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ClientCAPrivateKeyPEM(paths.AgentClientCAPrivateKey, currentOnly); err != nil {
		t.Fatalf("rotated key is not readable with the current key alone: %v", err)
	}

	contents, err := os.ReadFile(paths.AgentClientCAPrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	if rotating.NeedsRotation(string(mustBlockBytes(t, contents))) {
		t.Fatal("rotation left the key on the previous key")
	}
}

func mustBlockBytes(t *testing.T, contents []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(contents)
	if block == nil {
		t.Fatal("PEM is invalid")
	}
	return block.Bytes
}
