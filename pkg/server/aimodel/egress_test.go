package aimodel

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"yce/pkg/server/store"
)

type testPKI struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestPKI(t *testing.T, commonName string) *testPKI {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 126))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testPKI{
		cert: cert,
		key:  key,
		pem:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

func (pki *testPKI) issue(t *testing.T, dnsNames []string, ips []net.IP) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 126))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "model test"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, pki.cert, &key.PublicKey, pki.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	certificate, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

func writeTestCAFile(t *testing.T, authorities ...*testPKI) string {
	t.Helper()
	var contents []byte
	for _, authority := range authorities {
		contents = append(contents, authority.pem...)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func startTestHTTPSServer(
	t *testing.T,
	certificate tls.Certificate,
	handler http.Handler,
) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tlsListener := tls.NewListener(listener, &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{certificate},
	})
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	t.Cleanup(func() {
		_ = server.Close()
		_ = tlsListener.Close()
	})
	go func() {
		_ = server.Serve(tlsListener)
	}()
	return listener.Addr().String()
}

type backendRequest struct {
	Path          string
	Authorization string
}

type modelBackend struct {
	address    string
	hits       atomic.Int32
	redirectTo string

	mu       sync.Mutex
	requests []backendRequest
}

func newModelBackend(t *testing.T, certificate tls.Certificate) *modelBackend {
	t.Helper()
	backend := &modelBackend{}
	backend.address = startTestHTTPSServer(t, certificate, http.HandlerFunc(backend.serve))
	return backend
}

func (backend *modelBackend) serve(writer http.ResponseWriter, request *http.Request) {
	backend.hits.Add(1)
	payload, _ := io.ReadAll(request.Body)
	var body struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(payload, &body)
	backend.mu.Lock()
	backend.requests = append(backend.requests, backendRequest{
		Path:          request.URL.Path,
		Authorization: request.Header.Get("Authorization"),
	})
	redirectTo := backend.redirectTo
	backend.mu.Unlock()
	if redirectTo != "" {
		http.Redirect(writer, request, redirectTo, http.StatusTemporaryRedirect)
		return
	}
	if strings.HasSuffix(request.URL.Path, responsesPath) {
		if body.Stream {
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"proxied\"}\n\n")
			_, _ = fmt.Fprint(writer, "data: {\"type\":\"response.completed\",\"response\":{\"output\":[],\"usage\":{\"input_tokens\":3,\"output_tokens\":2}}}\n\n")
			_, _ = fmt.Fprint(writer, "data: [DONE]\n\n")
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(writer, `{"output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}]}`)
		return
	}
	if body.Stream {
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"proxied\"}}]}\n\n")
		_, _ = fmt.Fprint(writer, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n")
		_, _ = fmt.Fprint(writer, "data: [DONE]\n\n")
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(writer, `{"choices":[{"index":0}]}`)
}

func (backend *modelBackend) recorded() []backendRequest {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	return append([]backendRequest(nil), backend.requests...)
}

type connectProxy struct {
	address string

	mu       sync.Mutex
	backends map[string]string
	reject   bool
	connect  atomic.Int32
}

func newConnectProxy(t *testing.T, certificate tls.Certificate, backends map[string]string) *connectProxy {
	t.Helper()
	proxy := &connectProxy{backends: backends}
	proxy.address = startTestHTTPSServer(t, certificate, http.HandlerFunc(proxy.serve))
	return proxy
}

func (proxy *connectProxy) setBackend(host, address string) {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	proxy.backends[host] = address
}

func (proxy *connectProxy) setReject(reject bool) {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	proxy.reject = reject
}

func (proxy *connectProxy) serve(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodConnect {
		http.Error(writer, "CONNECT required", http.StatusMethodNotAllowed)
		return
	}
	proxy.connect.Add(1)
	host, _, err := net.SplitHostPort(request.Host)
	if err != nil {
		host = request.Host
	}
	proxy.mu.Lock()
	backend, allowed := proxy.backends[host]
	reject := proxy.reject
	proxy.mu.Unlock()
	if reject || !allowed || backend == "" {
		http.Error(writer, "target not allowed", http.StatusForbidden)
		return
	}
	upstream, err := net.DialTimeout("tcp", backend, 3*time.Second)
	if err != nil {
		http.Error(writer, "upstream unavailable", http.StatusBadGateway)
		return
	}
	hijacker, ok := writer.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(writer, "hijack unavailable", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	if err := buffered.Flush(); err != nil {
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	go func() {
		_, _ = io.Copy(upstream, buffered)
		_ = upstream.Close()
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		_ = client.Close()
	}()
}

func testTarget(protocol APIProtocol, baseURL string) Target {
	return Target{
		BaseURL:         baseURL,
		Model:           "model-test",
		APIProtocol:     protocol,
		APIKey:          "sk-test-secret",
		MaxOutputTokens: 1_024,
		Timeout:         5 * time.Second,
	}
}

func TestValidateProxyURL(t *testing.T) {
	t.Parallel()
	for _, valid := range []string{
		"",
		"https://proxy.example.internal",
		"https://proxy.example.internal:1",
		"https://proxy.example.internal:3128",
		"https://proxy.example.internal:65535",
		"https://192.0.2.10:8443",
		"https://[2001:db8::10]",
		"https://[2001:db8::10]:1",
		"https://[2001:db8::10]:3128",
		"https://[2001:db8::10]:65535",
	} {
		if err := ValidateProxyURL(valid); err != nil {
			t.Fatalf("ValidateProxyURL(%q) = %v, want nil", valid, err)
		}
	}
	for _, invalid := range []string{
		"http://proxy.example.internal:3128",
		"https://user:pass@proxy.example.internal:3128",
		"https://proxy.example.internal:3128/path",
		"https://proxy.example.internal:3128/",
		"https://proxy.example.internal:3128?x=1",
		"https://proxy.example.internal:3128?",
		"https://proxy.example.internal:3128#fragment",
		"https://proxy.example.internal:3128#",
		"https://proxy.example.internal:0",
		"https://proxy.example.internal:65536",
		"https://proxy.example.internal:99999",
		"https://proxy.example.internal:",
		" https://proxy.example.internal:3128",
		"https://proxy.example.internal:3128 ",
		"proxy.example.internal:3128",
		"https://",
	} {
		if err := ValidateProxyURL(invalid); err == nil {
			t.Fatalf("ValidateProxyURL(%q) accepted an invalid proxy URL", invalid)
		}
	}
	for _, secret := range []string{
		"https://user:topsecret-marker@proxy.example.internal:3128",
		"https://proxy.example.internal:3128?token=topsecret-marker",
		"https://proxy.example.internal:3128#topsecret-marker",
		"https://proxy.example.internal:3128/topsecret-marker",
		"https://proxy.example.internal:65536?token=topsecret-marker",
	} {
		err := ValidateProxyURL(secret)
		if err == nil {
			t.Fatalf("ValidateProxyURL accepted an invalid proxy URL with a secret marker")
		}
		if strings.Contains(err.Error(), "topsecret-marker") ||
			strings.Contains(err.Error(), "proxy.example.internal") {
			t.Fatalf("ValidateProxyURL error leaked the invalid input: %q", err)
		}
	}
}

// The same client configuration must carry both the Probe and the actual
// streaming Complete call through the configured proxy.
func TestProbeAndCompleteShareHTTPSProxyConfiguration(t *testing.T) {
	t.Parallel()
	proxyCA := newTestPKI(t, "proxy test CA")
	targetCA := newTestPKI(t, "target test CA")
	caFile := writeTestCAFile(t, proxyCA, targetCA)

	backend := newModelBackend(t, targetCA.issue(t, []string{"model.test"}, nil))
	proxy := newConnectProxy(t, proxyCA.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}), map[string]string{
		"model.test": backend.address,
	})
	prober, err := NewHTTPProberWithConfig(ClientConfig{
		CACertificateFile: caFile,
		ProxyURL:          "https://127.0.0.1" + portOf(t, proxy.address),
	})
	if err != nil {
		t.Fatal(err)
	}
	target := testTarget(APIProtocolChatCompletions, "https://model.test/v1")
	outcome := prober.Probe(context.Background(), target)
	if !outcome.Succeeded || outcome.Status != http.StatusOK {
		t.Fatalf("probe through proxy failed: %+v", outcome)
	}
	completion, err := prober.Complete(context.Background(), target, CompletionInput{
		Messages: []Message{{Role: RoleUser, Text: "ping"}},
	})
	if err != nil {
		t.Fatalf("complete through proxy failed: %v", err)
	}
	if completion.Text != "proxied" || !completion.Streamed {
		t.Fatalf("unexpected streamed completion: %+v", completion)
	}
	requests := backend.recorded()
	if len(requests) != 2 {
		t.Fatalf("backend saw %d requests, want 2: %+v", len(requests), requests)
	}
	for _, request := range requests {
		if request.Authorization != "Bearer sk-test-secret" {
			t.Fatalf("credential not forwarded through proxy: %+v", request)
		}
	}
	if proxy.connect.Load() == 0 {
		t.Fatal("model traffic did not use the configured proxy")
	}
}

func portOf(t *testing.T, address string) string {
	t.Helper()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	return ":" + port
}

// The service's connectivity test and runtime generation must use the same
// deployment-level client settings.
func TestServiceTestAndCompleteUseTheSameProxyClient(t *testing.T) {
	t.Parallel()
	proxyCA := newTestPKI(t, "proxy test CA")
	targetCA := newTestPKI(t, "target test CA")
	caFile := writeTestCAFile(t, proxyCA, targetCA)
	backend := newModelBackend(t, targetCA.issue(t, []string{"model.test"}, nil))
	proxy := newConnectProxy(t, proxyCA.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}), map[string]string{
		"model.test": backend.address,
	})
	prober, err := NewHTTPProberWithConfig(ClientConfig{
		CACertificateFile: caFile,
		ProxyURL:          "https://127.0.0.1" + portOf(t, proxy.address),
	})
	if err != nil {
		t.Fatal(err)
	}
	settingsStore := &fakeStore{settings: testStoredSettings("https://model.test/v1")}
	service := NewService(settingsStore, prober)
	outcome, err := service.Test(context.Background())
	if err != nil || !outcome.Succeeded {
		t.Fatalf("service.Test() = %+v, %v", outcome, err)
	}
	completion, _, err := service.Complete(context.Background(), CompletionInput{
		Messages: []Message{{Role: RoleUser, Text: "ping"}},
	})
	if err != nil || completion.Text != "proxied" {
		t.Fatalf("service.Complete() = %+v, %v", completion, err)
	}
	if backend.hits.Load() != 2 || proxy.connect.Load() == 0 {
		t.Fatalf("backend hits=%d proxy connects=%d", backend.hits.Load(), proxy.connect.Load())
	}
}

func testStoredSettings(baseURL string) store.AIModelSettings {
	return store.AIModelSettings{
		Enabled:             true,
		BaseURL:             baseURL,
		Model:               "model-test",
		APIProtocol:         string(APIProtocolChatCompletions),
		APIKey:              "sk-test-secret",
		ContextWindowTokens: 64_000,
		MaxOutputTokens:     1_024,
		RequestTimeout:      5 * time.Second,
	}
}

// The logical model hostname stays fixed while the proxy's upstream address
// changes behind the stable proxy egress.
func TestProxyStableEgressFollowsUpstreamAddressChange(t *testing.T) {
	t.Parallel()
	proxyCA := newTestPKI(t, "proxy test CA")
	targetCA := newTestPKI(t, "target test CA")
	caFile := writeTestCAFile(t, proxyCA, targetCA)
	first := newModelBackend(t, targetCA.issue(t, []string{"model.test"}, nil))
	second := newModelBackend(t, targetCA.issue(t, []string{"model.test"}, nil))
	proxy := newConnectProxy(t, proxyCA.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}), map[string]string{
		"model.test": first.address,
	})
	prober, err := NewHTTPProberWithConfig(ClientConfig{
		CACertificateFile: caFile,
		ProxyURL:          "https://127.0.0.1" + portOf(t, proxy.address),
	})
	if err != nil {
		t.Fatal(err)
	}
	target := testTarget(APIProtocolResponses, "https://model.test/v1")
	if outcome := prober.Probe(context.Background(), target); !outcome.Succeeded {
		t.Fatalf("first probe failed: %+v", outcome)
	}
	if first.hits.Load() != 1 || second.hits.Load() != 0 {
		t.Fatalf("first backend hits=%d second hits=%d", first.hits.Load(), second.hits.Load())
	}
	proxy.setBackend("model.test", second.address)
	// Drop the existing tunnel so the next request establishes a fresh one
	// through the unchanged stable proxy address.
	prober.client.CloseIdleConnections()
	completion, err := prober.Complete(context.Background(), target, CompletionInput{
		Messages: []Message{{Role: RoleUser, Text: "ping"}},
	})
	if err != nil || completion.Text != "proxied" {
		t.Fatalf("second completion failed: %+v, %v", completion, err)
	}
	if first.hits.Load() != 1 || second.hits.Load() != 1 {
		t.Fatalf("after change first hits=%d second hits=%d", first.hits.Load(), second.hits.Load())
	}
}

// Two different deployment profiles: direct with a private CA, and proxied
// with a private CA bundle. Both paths must serve Probe and Complete.
func TestTwoDeploymentProfilesDirectAndProxy(t *testing.T) {
	t.Parallel()
	t.Run("direct-private-ca", func(t *testing.T) {
		t.Parallel()
		targetCA := newTestPKI(t, "direct target CA")
		caFile := writeTestCAFile(t, targetCA)
		backend := newModelBackend(t, targetCA.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}))
		prober, err := NewHTTPProberWithConfig(ClientConfig{CACertificateFile: caFile})
		if err != nil {
			t.Fatal(err)
		}
		target := testTarget(APIProtocolChatCompletions, "https://"+backend.address+"/v1")
		if outcome := prober.Probe(context.Background(), target); !outcome.Succeeded {
			t.Fatalf("direct probe failed: %+v", outcome)
		}
		completion, err := prober.Complete(context.Background(), target, CompletionInput{
			Messages: []Message{{Role: RoleUser, Text: "ping"}},
		})
		if err != nil || completion.Text != "proxied" {
			t.Fatalf("direct completion = %+v, %v", completion, err)
		}
	})
	t.Run("proxied-private-ca-bundle", func(t *testing.T) {
		t.Parallel()
		proxyCA := newTestPKI(t, "proxy CA")
		targetCA := newTestPKI(t, "proxied target CA")
		caFile := writeTestCAFile(t, proxyCA, targetCA)
		backend := newModelBackend(t, targetCA.issue(t, []string{"model.test"}, nil))
		proxy := newConnectProxy(t, proxyCA.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}), map[string]string{
			"model.test": backend.address,
		})
		prober, err := NewHTTPProberWithConfig(ClientConfig{
			CACertificateFile: caFile,
			ProxyURL:          "https://127.0.0.1" + portOf(t, proxy.address),
		})
		if err != nil {
			t.Fatal(err)
		}
		target := testTarget(APIProtocolChatCompletions, "https://model.test/v1")
		if outcome := prober.Probe(context.Background(), target); !outcome.Succeeded {
			t.Fatalf("proxy probe failed: %+v", outcome)
		}
		completion, err := prober.Complete(context.Background(), target, CompletionInput{
			Messages: []Message{{Role: RoleUser, Text: "ping"}},
		})
		if err != nil || completion.Text != "proxied" {
			t.Fatalf("proxy completion = %+v, %v", completion, err)
		}
	})
}

func TestPrivateCANegativeCasesVerifyTargetAndProxyIdentity(t *testing.T) {
	t.Parallel()
	t.Run("untrusted target CA", func(t *testing.T) {
		t.Parallel()
		trusted := newTestPKI(t, "trusted CA")
		unrelated := newTestPKI(t, "unrelated target CA")
		caFile := writeTestCAFile(t, trusted)
		backend := newModelBackend(t, unrelated.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}))
		prober, err := NewHTTPProberWithConfig(ClientConfig{CACertificateFile: caFile})
		if err != nil {
			t.Fatal(err)
		}
		outcome := prober.Probe(context.Background(), testTarget(APIProtocolChatCompletions, "https://"+backend.address+"/v1"))
		if outcome.Succeeded || outcome.Failure != FailureUnreachable ||
			!strings.Contains(outcome.Detail, "证书校验失败") {
			t.Fatalf("unrelated target CA was not rejected as a certificate failure: %+v", outcome)
		}
	})
	t.Run("untrusted proxy CA", func(t *testing.T) {
		t.Parallel()
		trusted := newTestPKI(t, "trusted CA")
		unrelated := newTestPKI(t, "unrelated proxy CA")
		targetCA := newTestPKI(t, "target CA")
		caFile := writeTestCAFile(t, trusted)
		backend := newModelBackend(t, targetCA.issue(t, []string{"model.test"}, nil))
		proxy := newConnectProxy(t, unrelated.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}), map[string]string{
			"model.test": backend.address,
		})
		prober, err := NewHTTPProberWithConfig(ClientConfig{
			CACertificateFile: caFile,
			ProxyURL:          "https://127.0.0.1" + portOf(t, proxy.address),
		})
		if err != nil {
			t.Fatal(err)
		}
		outcome := prober.Probe(context.Background(), testTarget(APIProtocolChatCompletions, "https://model.test/v1"))
		if outcome.Succeeded || outcome.Failure != FailureUnreachable ||
			!strings.Contains(outcome.Detail, "证书校验失败") {
			t.Fatalf("untrusted proxy CA was not rejected as a certificate failure: %+v", outcome)
		}
		if backend.hits.Load() != 0 {
			t.Fatal("request reached the target despite an untrusted proxy identity")
		}
	})
	t.Run("wrong proxy hostname", func(t *testing.T) {
		t.Parallel()
		proxyCA := newTestPKI(t, "proxy CA")
		targetCA := newTestPKI(t, "target CA")
		caFile := writeTestCAFile(t, proxyCA, targetCA)
		backend := newModelBackend(t, targetCA.issue(t, []string{"model.test"}, nil))
		proxy := newConnectProxy(t, proxyCA.issue(t, []string{"wrong-proxy.test"}, nil), map[string]string{
			"model.test": backend.address,
		})
		prober, err := NewHTTPProberWithConfig(ClientConfig{
			CACertificateFile: caFile,
			ProxyURL:          "https://127.0.0.1" + portOf(t, proxy.address),
		})
		if err != nil {
			t.Fatal(err)
		}
		outcome := prober.Probe(context.Background(), testTarget(APIProtocolChatCompletions, "https://model.test/v1"))
		if outcome.Succeeded || outcome.Failure != FailureUnreachable ||
			!strings.Contains(outcome.Detail, "证书校验失败") {
			t.Fatalf("wrong proxy SAN was not rejected as a certificate failure: %+v", outcome)
		}
		if backend.hits.Load() != 0 {
			t.Fatal("request reached the target despite a proxy identity mismatch")
		}
	})
	t.Run("wrong target proxy hostname", func(t *testing.T) {
		t.Parallel()
		proxyCA := newTestPKI(t, "proxy CA")
		targetCA := newTestPKI(t, "target CA")
		caFile := writeTestCAFile(t, proxyCA, targetCA)
		backend := newModelBackend(t, targetCA.issue(t, []string{"wrong.test"}, nil))
		proxy := newConnectProxy(t, proxyCA.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}), map[string]string{
			"model.test": backend.address,
		})
		prober, err := NewHTTPProberWithConfig(ClientConfig{
			CACertificateFile: caFile,
			ProxyURL:          "https://127.0.0.1" + portOf(t, proxy.address),
		})
		if err != nil {
			t.Fatal(err)
		}
		outcome := prober.Probe(context.Background(), testTarget(APIProtocolChatCompletions, "https://model.test/v1"))
		if outcome.Succeeded || outcome.Failure != FailureUnreachable ||
			!strings.Contains(outcome.Detail, "证书校验失败") {
			t.Fatalf("wrong target SAN was not rejected as a certificate failure: %+v", outcome)
		}
	})
}

func TestProxyRejectionNeverFallsBackToDirectAccess(t *testing.T) {
	// Environment proxy exclusions must not bypass an explicitly configured
	// egress proxy.
	t.Setenv("NO_PROXY", "*")
	t.Setenv("no_proxy", "*")
	t.Setenv("HTTPS_PROXY", "https://env-proxy.invalid:1")
	t.Setenv("https_proxy", "https://env-proxy.invalid:1")

	proxyCA := newTestPKI(t, "proxy CA")
	targetCA := newTestPKI(t, "target CA")
	caFile := writeTestCAFile(t, proxyCA, targetCA)
	directBackend := newModelBackend(t, targetCA.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}))
	proxy := newConnectProxy(t, proxyCA.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}), map[string]string{})
	proxy.setReject(true)
	prober, err := NewHTTPProberWithConfig(ClientConfig{
		CACertificateFile: caFile,
		ProxyURL:          "https://127.0.0.1" + portOf(t, proxy.address),
	})
	if err != nil {
		t.Fatal(err)
	}
	target := testTarget(APIProtocolChatCompletions, "https://"+directBackend.address+"/v1")
	outcome := prober.Probe(context.Background(), target)
	if outcome.Succeeded || outcome.Failure != FailureUnreachable || outcome.Status != 0 {
		t.Fatalf("proxy rejection was not reported as unreachable: %+v", outcome)
	}
	if !strings.Contains(outcome.Detail, "代理拒绝") {
		t.Fatalf("proxy rejection was not named in the detail: %q", outcome.Detail)
	}
	if strings.Contains(outcome.Detail, "sk-test-secret") ||
		strings.Contains(outcome.Detail, directBackend.address) ||
		strings.Contains(outcome.Detail, proxy.address) {
		t.Fatalf("proxy rejection detail leaked an endpoint or credential: %q", outcome.Detail)
	}
	if _, err := prober.Complete(context.Background(), target, CompletionInput{
		Messages: []Message{{Role: RoleUser, Text: "ping"}},
	}); FailureOf(err) != CallTransport {
		t.Fatalf("proxy rejection Completion error = %v (%s)", err, FailureOf(err))
	}
	if proxy.connect.Load() == 0 {
		t.Fatal("explicit proxy was never contacted")
	}
	if directBackend.hits.Load() != 0 {
		t.Fatal("model client bypassed the rejected proxy and accessed the target directly")
	}
}

func TestProxyClientPreservesRedirectAndTimeoutBehavior(t *testing.T) {
	t.Parallel()
	proxyCA := newTestPKI(t, "proxy CA")
	targetCA := newTestPKI(t, "target CA")
	caFile := writeTestCAFile(t, proxyCA, targetCA)
	backend := newModelBackend(t, targetCA.issue(t, []string{"model.test"}, nil))
	backend.redirectTo = "/v1/redirected"
	proxy := newConnectProxy(t, proxyCA.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}), map[string]string{
		"model.test": backend.address,
	})
	prober, err := NewHTTPProberWithConfig(ClientConfig{
		CACertificateFile: caFile,
		ProxyURL:          "https://127.0.0.1" + portOf(t, proxy.address),
	})
	if err != nil {
		t.Fatal(err)
	}
	target := testTarget(APIProtocolChatCompletions, "https://model.test/v1")
	outcome := prober.Probe(context.Background(), target)
	if outcome.Succeeded || outcome.Failure != FailureUnexpectedResponse || outcome.Status != http.StatusTemporaryRedirect {
		t.Fatalf("redirect through proxy was not refused: %+v", outcome)
	}
	for _, request := range backend.recorded() {
		if request.Path == "/v1/redirected" {
			t.Fatal("redirect through proxy was followed")
		}
	}
	// The probe timeout still bounds the whole proxied request. Use a handler
	// that waits for the client to cancel rather than a fixed
	// delay, so a timeout test ends immediately when the client gives up.
	timeoutBackendAddress := startTestHTTPSServer(t, targetCA.issue(t, []string{"timeout.test"}, nil),
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			select {
			case <-request.Context().Done():
			case <-time.After(2 * time.Second):
			}
			writer.WriteHeader(http.StatusOK)
		}))
	proxy.setBackend("timeout.test", timeoutBackendAddress)
	timeoutTarget := testTarget(APIProtocolChatCompletions, "https://timeout.test/v1")
	timeoutTarget.Timeout = 300 * time.Millisecond
	timeoutOutcome := prober.Probe(context.Background(), timeoutTarget)
	if timeoutOutcome.Succeeded || timeoutOutcome.Failure != FailureTimeout {
		t.Fatalf("proxied timeout was not classified as timeout: %+v", timeoutOutcome)
	}
}
