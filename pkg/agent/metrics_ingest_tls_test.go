package agent

import (
	"context"
	"crypto/x509"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"yce/pkg/shared/observability"
	"yce/pkg/shared/tlsconf"
)

func TestMetricsIngestCertificateCoversServiceAndAdvertisedHost(t *testing.T) {
	t.Parallel()

	certificate, caPEM, err := issueMetricsIngestCertificate(
		"yce-system",
		"https://host.docker.internal:8429",
		time.Now().UTC(),
	)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("issued CA is not valid PEM")
	}
	leaf := certificate.Leaf
	if leaf == nil {
		t.Fatal("issued certificate has no parsed leaf")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		DNSName: "yce-agent-metrics-ingest.yce-system.svc",
		Roots:   roots,
	}); err != nil {
		t.Fatalf("service DNS name rejected: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		DNSName: "host.docker.internal",
		Roots:   roots,
	}); err != nil {
		t.Fatalf("advertised host rejected: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		DNSName: "other.example.com",
		Roots:   roots,
	}); err == nil {
		t.Fatal("certificate accepted an unrelated name")
	}
}

func TestEnsureMetricsIngestCertificatePersistsAndReusesPair(t *testing.T) {
	t.Parallel()

	client := fake.NewSimpleClientset()
	ctx := context.Background()
	first, firstCA, err := ensureMetricsIngestCertificate(ctx, client, "yce-system", "")
	if err != nil {
		t.Fatal(err)
	}
	secret, err := client.CoreV1().Secrets("yce-system").Get(
		ctx, observability.IngestSecretName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(secret.Data[observability.IngestTLSCertificateKey]) == 0 ||
		len(secret.Data[observability.IngestTLSPrivateKeyKey]) == 0 ||
		len(firstCA) == 0 {
		t.Fatalf("secret does not carry the TLS pair: %v", secret.Data)
	}
	second, secondCA, err := ensureMetricsIngestCertificate(ctx, client, "yce-system", "")
	if err != nil {
		t.Fatal(err)
	}
	if string(second.Certificate[0]) != string(first.Certificate[0]) ||
		string(secondCA) != string(firstCA) {
		t.Fatal("a second call replaced an existing certificate")
	}
}

func TestMetricsIngestEndpointServesHTTPS(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()

	certificate, caPEM, err := issueMetricsIngestCertificate("yce-system", "", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	provider := newMetricsIngestTLS(certificate)
	config := DefaultConfig().MetricsIngest
	config.Address = address
	config.ReadHeaderTimeout = time.Second
	config.ReadTimeout = time.Second
	config.WriteTimeout = time.Second
	config.IdleTimeout = time.Second
	config.ShutdownTimeout = time.Second

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runMetricsIngestEndpoint(
			ctx,
			config,
			newMetricsIngestForwarder(config, newMetricsIngestTokens(nil, "yce-system"), slog.New(slog.DiscardHandler)),
			metricsIngestTLSConfig(provider),
			slog.New(slog.DiscardHandler),
		)
	}()
	defer func() {
		cancel()
		<-done
	}()

	client, err := tlsconf.HTTPClient(3*time.Second, "", caPEM)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		response, err := client.Post("https://"+address+"/api/v1/write", "application/x-protobuf", nil)
		if err == nil {
			// The request carries no token, so it is refused; the point is
			// that the TLS handshake and certificate verification succeeded.
			if response.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 from an unauthenticated write", response.StatusCode)
			}
			response.Body.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("HTTPS endpoint never became reachable: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
