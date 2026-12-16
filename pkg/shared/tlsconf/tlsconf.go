// Package tlsconf centralizes the transport security decisions the Server and
// the Agent share: what counts as a trusted peer, which URL schemes are
// allowed, and how a listener reloads a rotated certificate.
//
// It exists so that "verify the certificate" is one implementation rather than
// one per outbound service. A service that forgets RootCAs or quietly sets
// InsecureSkipVerify is a plaintext connection with extra steps, and that is
// exactly the kind of drift a shared constructor prevents.
package tlsconf

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// ErrInsecureScheme is returned for any endpoint that is not HTTPS. The
// product does not offer a plaintext fallback: an operator who typed http://
// gets an error naming the scheme, not a silent downgrade.
var ErrInsecureScheme = errors.New("endpoint must use https")

// RequireHTTPS validates an absolute HTTPS URL without credentials. When
// allowPath is false only an origin (an empty path or "/") is accepted, which
// is what callers that append their own paths need.
func RequireHTTPS(raw string, allowPath bool) (*url.URL, error) {
	if strings.TrimSpace(raw) != raw || raw == "" {
		return nil, errors.New("endpoint must not be empty or padded")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse endpoint: %w", err)
	}
	if parsed.Scheme != "https" {
		return nil, fmt.Errorf("%w, got %q", ErrInsecureScheme, parsed.Scheme)
	}
	if parsed.Host == "" {
		return nil, errors.New("endpoint must include a host")
	}
	if parsed.User != nil {
		return nil, errors.New("endpoint must not contain credentials")
	}
	if parsed.Fragment != "" {
		return nil, errors.New("endpoint must not contain a fragment")
	}
	if !allowPath {
		if parsed.RawQuery != "" {
			return nil, errors.New("endpoint must not contain a query")
		}
		if parsed.Path != "" && parsed.Path != "/" {
			return nil, errors.New("endpoint must be an origin")
		}
	}
	return parsed, nil
}

// RootCAs returns the system roots extended with an optional private CA. A
// caller that supplied a CA file gets both its private chain and public roots,
// which is what a mixed deployment needs and never widens trust to a CA nobody
// configured.
func RootCAs(caFile string, caPEM []byte) (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if caFile != "" {
		if strings.TrimSpace(caFile) != caFile {
			return nil, errors.New("CA certificate file path must not be padded")
		}
		contents, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read CA certificate file: %w", err)
		}
		if !pool.AppendCertsFromPEM(contents) {
			return nil, errors.New("CA certificate file does not contain a valid certificate")
		}
	}
	if len(caPEM) != 0 && !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("CA certificate does not contain a valid certificate")
	}
	return pool, nil
}

// ClientTLSConfig is the only TLS client configuration the Server builds for
// endpoints it reaches over HTTPS. It refuses anything below TLS 1.2, verifies
// the chain and the service name, and has no switch that turns either off.
func ClientTLSConfig(caFile string, caPEM []byte) (*tls.Config, error) {
	roots, err := RootCAs(caFile, caPEM)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    roots,
	}, nil
}

// HTTPClient builds a client that never follows a redirect. Every caller of
// this package either sends a credential or expects a fixed endpoint; a
// redirect is a configuration change, not something to chase. Refusing it also
// removes the https-to-http downgrade path entirely.
func HTTPClient(timeout time.Duration, caFile string, caPEM []byte) (*http.Client, error) {
	tlsConfig, err := ClientTLSConfig(caFile, caPEM)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ForceAttemptHTTP2:     true,
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		MaxIdleConns:          10,
		IdleConnTimeout:       90 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// ServerTLSConfig returns the listener configuration and a reloadable
// certificate. The certificate is reloaded from disk when either file changes,
// so a rotation is a file replacement rather than a restart.
func ServerTLSConfig(certFile, keyFile string) (*tls.Config, *ReloadingCertificate, error) {
	reloader, err := NewReloadingCertificate(certFile, keyFile)
	if err != nil {
		return nil, nil, err
	}
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: reloader.GetCertificate,
	}, reloader, nil
}
