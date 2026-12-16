package tlsconf

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// ReloadingCertificate serves one certificate and re-reads it when either file
// changes on disk.
//
// A failed reload keeps the previous pair in service and records the error
// instead of dropping every connection: a half-copied keypair during rotation
// must not take the Console down. The failure is visible through LastError, and
// an operator who only ever replaces both files atomically never sees it.
type ReloadingCertificate struct {
	certificateFile string
	privateKeyFile  string

	mutex       sync.RWMutex
	certificate *tls.Certificate
	certModTime time.Time
	keyModTime  time.Time
	certSize    int64
	keySize     int64
	lastError   error
}

// NewReloadingCertificate loads the pair once, refusing an expired or
// not-yet-valid certificate. A listener that starts with a certificate nobody
// should trust is a deployment error, not a warning.
func NewReloadingCertificate(certificateFile, privateKeyFile string) (*ReloadingCertificate, error) {
	if certificateFile == "" || privateKeyFile == "" {
		return nil, errors.New("TLS certificate and private key files are both required")
	}
	reloader := &ReloadingCertificate{
		certificateFile: certificateFile,
		privateKeyFile:  privateKeyFile,
	}
	if err := reloader.Reload(); err != nil {
		return nil, err
	}
	return reloader, nil
}

// Reload reads both files and swaps the pair. It is exported so a caller that
// already knows a rotation happened can apply it immediately.
func (reloader *ReloadingCertificate) Reload() error {
	certificatePEM, err := os.ReadFile(reloader.certificateFile)
	if err != nil {
		return fmt.Errorf("read TLS certificate: %w", err)
	}
	privateKeyPEM, err := os.ReadFile(reloader.privateKeyFile)
	if err != nil {
		return fmt.Errorf("read TLS private key: %w", err)
	}
	pair, err := tls.X509KeyPair(certificatePEM, privateKeyPEM)
	if err != nil {
		return fmt.Errorf("load TLS certificate and private key: %w", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return fmt.Errorf("parse TLS leaf certificate: %w", err)
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) {
		return fmt.Errorf("TLS certificate is not valid before %s", leaf.NotBefore.UTC().Format(time.RFC3339))
	}
	if now.After(leaf.NotAfter) {
		return fmt.Errorf("TLS certificate expired at %s", leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if len(leaf.ExtKeyUsage) != 0 {
		serverAuth := false
		for _, usage := range leaf.ExtKeyUsage {
			if usage == x509.ExtKeyUsageServerAuth || usage == x509.ExtKeyUsageAny {
				serverAuth = true
				break
			}
		}
		if !serverAuth {
			return errors.New("TLS certificate is not valid for server authentication")
		}
	}
	pair.Leaf = leaf

	certificateInfo, err := os.Stat(reloader.certificateFile)
	if err != nil {
		return fmt.Errorf("stat TLS certificate: %w", err)
	}
	keyInfo, err := os.Stat(reloader.privateKeyFile)
	if err != nil {
		return fmt.Errorf("stat TLS private key: %w", err)
	}

	reloader.mutex.Lock()
	reloader.certificate = &pair
	reloader.certModTime = certificateInfo.ModTime()
	reloader.keyModTime = keyInfo.ModTime()
	reloader.certSize = certificateInfo.Size()
	reloader.keySize = keyInfo.Size()
	reloader.lastError = nil
	reloader.mutex.Unlock()
	return nil
}

// LastError reports the most recent failed reload, or nil.
func (reloader *ReloadingCertificate) LastError() error {
	reloader.mutex.RLock()
	defer reloader.mutex.RUnlock()
	return reloader.lastError
}

// GetCertificate is the tls.Config hook. It checks the file identity before
// every handshake, which is two stats on a path the kernel already caches; a
// handshake is several orders of magnitude more expensive.
func (reloader *ReloadingCertificate) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	certificateInfo, certErr := os.Stat(reloader.certificateFile)
	keyInfo, keyErr := os.Stat(reloader.privateKeyFile)

	reloader.mutex.RLock()
	certificate := reloader.certificate
	changed := certErr != nil || keyErr != nil ||
		!certificateInfo.ModTime().Equal(reloader.certModTime) ||
		certificateInfo.Size() != reloader.certSize ||
		!keyInfo.ModTime().Equal(reloader.keyModTime) ||
		keyInfo.Size() != reloader.keySize
	reloader.mutex.RUnlock()

	if changed {
		if err := reloader.Reload(); err != nil {
			reloader.mutex.Lock()
			reloader.lastError = err
			reloader.mutex.Unlock()
		} else {
			reloader.mutex.RLock()
			certificate = reloader.certificate
			reloader.mutex.RUnlock()
		}
	}
	if certificate == nil {
		return nil, errors.New("no TLS certificate is loaded")
	}
	return certificate, nil
}
