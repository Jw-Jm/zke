package tlsconf

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type testCA struct {
	certificate *x509.Certificate
	privateKey  *ecdsa.PrivateKey
	pem         []byte
}

func newTestCA(t *testing.T) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{
		certificate: certificate,
		privateKey:  key,
		pem:         pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

func (ca testCA) issue(t *testing.T, serial int64, notBefore, notAfter time.Time, dnsNames []string, ips []net.IP) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "test-server"},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.certificate, &key.PublicKey, ca.privateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certificatePEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return pair, certificatePEM
}

func writePair(t *testing.T, directory string, certificatePEM []byte, pair tls.Certificate) (string, string) {
	t.Helper()
	certificateFile := filepath.Join(directory, "tls.crt")
	keyFile := filepath.Join(directory, "tls.key")
	if err := os.WriteFile(certificateFile, certificatePEM, 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(pair.PrivateKey.(*ecdsa.PrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certificateFile, keyFile
}

func TestRequireHTTPS(t *testing.T) {
	t.Parallel()
	if _, err := RequireHTTPS("https://yce.example.com", false); err != nil {
		t.Fatalf("https origin rejected: %v", err)
	}
	if _, err := RequireHTTPS("https://yce.example.com/api/v1/write", true); err != nil {
		t.Fatalf("https path rejected: %v", err)
	}
	for name, raw := range map[string]string{
		"plaintext":   "http://yce.example.com",
		"credentials": "https://user:pass@yce.example.com",
		"padded":      " https://yce.example.com",
		"no host":     "https:///path",
		"query":       "https://yce.example.com?x=1",
	} {
		if _, err := RequireHTTPS(raw, false); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := RequireHTTPS("http://yce.example.com", false); !errors.Is(err, ErrInsecureScheme) {
		t.Fatalf("plaintext error = %v, want ErrInsecureScheme", err)
	}
}

func TestHTTPClientVerifiesPrivateCAAndName(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	pair, certificatePEM := ca.issue(t, 2, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), nil, []net.IP{net.ParseIP("127.0.0.1")})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte("ok"))
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()

	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, ca.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := HTTPClient(5*time.Second, caFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Get(server.URL)
	if err != nil {
		t.Fatalf("trusted private CA rejected: %v", err)
	}
	response.Body.Close()

	otherCA := newTestCA(t)
	untrusted, err := HTTPClient(5*time.Second, "", otherCA.pem)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := untrusted.Get(server.URL); err == nil {
		t.Fatal("client accepted a certificate from an unrelated CA")
	}

	wrongName, err := HTTPClient(5*time.Second, caFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	wrongName.Transport.(*http.Transport).TLSClientConfig.ServerName = "other.example.com"
	if _, err := wrongName.Get(server.URL); err == nil {
		t.Fatal("client accepted a certificate for another name")
	}

	expiredPair, _ := ca.issue(t, 3, time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour), nil, []net.IP{net.ParseIP("127.0.0.1")})
	expiredServer := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	expiredServer.TLS = &tls.Config{Certificates: []tls.Certificate{expiredPair}, MinVersion: tls.VersionTLS12}
	expiredServer.StartTLS()
	defer expiredServer.Close()
	if _, err := client.Get(expiredServer.URL); err == nil {
		t.Fatal("client accepted an expired certificate")
	}

	// The leaf is returned so the helper's unused variable stays honest if the
	// test grows a chain assertion later.
	_ = certificatePEM
}

func TestHTTPClientRefusesRedirects(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	pair, certificatePEM := ca.issue(t, 4, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), nil, []net.IP{net.ParseIP("127.0.0.1")})
	directory := t.TempDir()
	_, _ = writePair(t, directory, certificatePEM, pair)
	target := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer target.Close()
	redirector := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, target.URL, http.StatusFound)
	}))
	redirector.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	redirector.StartTLS()
	defer redirector.Close()

	caFile := filepath.Join(directory, "ca.crt")
	if err := os.WriteFile(caFile, ca.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := HTTPClient(5*time.Second, caFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Get(redirector.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want the unfollowed redirect", response.StatusCode)
	}
}

func TestReloadingCertificateSwapsAndKeepsLastGoodOnFailure(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	first, firstPEM := ca.issue(t, 10, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), nil, []net.IP{net.ParseIP("127.0.0.1")})
	directory := t.TempDir()
	certificateFile, keyFile := writePair(t, directory, firstPEM, first)
	reloader, err := NewReloadingCertificate(certificateFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := reloader.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Leaf.SerialNumber.Int64() != 10 {
		t.Fatalf("serial = %d, want 10", loaded.Leaf.SerialNumber.Int64())
	}

	second, secondPEM := ca.issue(t, 11, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), nil, []net.IP{net.ParseIP("127.0.0.1")})
	writePair(t, directory, secondPEM, second)
	// Some filesystems have coarse modification times; the size is part of the
	// identity check, so touching the content is enough even then.
	loaded, err = reloader.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Leaf.SerialNumber.Int64() != 11 {
		t.Fatalf("serial after rotation = %d, want 11", loaded.Leaf.SerialNumber.Int64())
	}

	if err := os.WriteFile(certificateFile, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err = reloader.GetCertificate(nil)
	if err != nil {
		t.Fatalf("failed reload dropped the last good certificate: %v", err)
	}
	if loaded.Leaf.SerialNumber.Int64() != 11 {
		t.Fatalf("serial after failed reload = %d, want the last good 11", loaded.Leaf.SerialNumber.Int64())
	}
	if reloader.LastError() == nil {
		t.Fatal("failed reload was not recorded")
	}
}

func TestNewReloadingCertificateRejectsExpired(t *testing.T) {
	t.Parallel()
	ca := newTestCA(t)
	pair, certificatePEM := ca.issue(t, 12, time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour), nil, nil)
	certificateFile, keyFile := writePair(t, t.TempDir(), certificatePEM, pair)
	if _, err := NewReloadingCertificate(certificateFile, keyFile); err == nil {
		t.Fatal("expired certificate was accepted")
	}
}
