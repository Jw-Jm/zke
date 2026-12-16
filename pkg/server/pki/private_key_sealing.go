package pki

import (
	"encoding/pem"
	"errors"
	"fmt"
	"os"

	"yce/pkg/server/secretbox"
)

// The two CA private keys are sealed at rest. The Agent Listener leaf key is
// not: the QUIC/TLS stack loads it as a standard PEM file and is outside this
// package's write set, so sealing it here would break the listener. It stays
// 0600 on the data volume; the signing keys — the ones that can mint new Agent
// identities — are the material this file protects.
const (
	clientCAKeyPurpose   = "pki.agent_client_ca_key"
	clientCAKeyContext   = "server-pki:agent-client-ca"
	listenerCAKeyPurpose = "pki.agent_listener_ca_key"
	listenerCAKeyContext = "server-pki:agent-listener-ca"
	sealedPrivateKeyType = "YCE ENCRYPTED PRIVATE KEY"
)

func sealKeyPEM(
	sealer *secretbox.Keyring,
	purpose string,
	context string,
	plaintextPEM []byte,
) ([]byte, error) {
	if sealer == nil {
		return plaintextPEM, nil
	}
	sealed, err := sealer.Seal(purpose, context, plaintextPEM)
	if err != nil {
		return nil, fmt.Errorf("seal %s: %w", context, err)
	}
	return pem.EncodeToMemory(&pem.Block{
		Type:  sealedPrivateKeyType,
		Bytes: []byte(sealed),
	}), nil
}

// unsealKeyPEM returns the PEM a caller can parse, and whether it was sealed.
// A plaintext key is returned unchanged so an upgrade can read what the
// previous release wrote.
func unsealKeyPEM(
	sealer *secretbox.Keyring,
	purpose string,
	context string,
	contents []byte,
) ([]byte, bool, error) {
	block, _ := pem.Decode(contents)
	if block == nil {
		return nil, false, fmt.Errorf("%s private key PEM is invalid", context)
	}
	if block.Type != sealedPrivateKeyType {
		return contents, false, nil
	}
	if sealer == nil {
		return nil, true, fmt.Errorf(
			"%s private key is sealed but no master key is configured; restore the original master key",
			context,
		)
	}
	plaintext, err := sealer.Open(purpose, context, string(block.Bytes))
	if err != nil {
		return nil, true, fmt.Errorf("unseal %s private key: %w", context, err)
	}
	if err := validatePrivateKeyPEM(plaintext); err != nil {
		return nil, true, fmt.Errorf("unsealed %s private key: %w", context, err)
	}
	return plaintext, true, nil
}

func validatePrivateKeyPEM(contents []byte) error {
	block, _ := pem.Decode(contents)
	if block == nil {
		return errors.New("private key PEM is invalid")
	}
	switch block.Type {
	case "PRIVATE KEY", "EC PRIVATE KEY", "RSA PRIVATE KEY":
		return nil
	default:
		return errors.New("private key PEM type is unsupported")
	}
}

// sealPlaintextKeyFile upgrades a key written by an earlier release. It writes
// atomically and only after the sealed envelope has been produced, so a failure
// leaves the readable plaintext in place for the next start.
func sealPlaintextKeyFile(
	sealer *secretbox.Keyring,
	path string,
	purpose string,
	context string,
) (bool, error) {
	if sealer == nil {
		return false, nil
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	block, _ := pem.Decode(contents)
	if block == nil {
		return false, fmt.Errorf("%s private key PEM is invalid", context)
	}
	if block.Type == sealedPrivateKeyType {
		return false, nil
	}
	sealed, err := sealKeyPEM(sealer, purpose, context, contents)
	if err != nil {
		return false, err
	}
	if err := atomicWrite(path, sealed, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// rotateKeyFile re-seals a key that was sealed with the previous master key.
// The plaintext exists only in memory for the duration of the rewrite.
func rotateKeyFile(
	sealer *secretbox.Keyring,
	path string,
	purpose string,
	context string,
) (bool, error) {
	if sealer == nil {
		return false, nil
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	block, _ := pem.Decode(contents)
	if block == nil || block.Type != sealedPrivateKeyType {
		return false, nil
	}
	envelope := string(block.Bytes)
	if !sealer.NeedsRotation(envelope) {
		return false, nil
	}
	plaintext, err := sealer.Open(purpose, context, envelope)
	if err != nil {
		return false, fmt.Errorf("open %s private key for rotation: %w", context, err)
	}
	next, err := sealKeyPEM(sealer, purpose, context, plaintext)
	if err != nil {
		return false, err
	}
	if err := atomicWrite(path, next, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// ClientCAPrivateKeyPEM reads the Agent Client CA key for the enrollment
// signer. The file is sealed, so the signer is built from the decrypted PEM
// rather than from the file contents directly.
func ClientCAPrivateKeyPEM(path string, sealer *secretbox.Keyring) ([]byte, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	plaintext, _, err := unsealKeyPEM(sealer, clientCAKeyPurpose, clientCAKeyContext, contents)
	if err != nil {
		return nil, err
	}
	return plaintext, nil
}
