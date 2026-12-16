package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"yce/pkg/shared/observability"
)

const metricsIngestCertificateValidity = 365 * 24 * time.Hour

// ensureMetricsIngestCertificate creates the self-signed pair the collector
// endpoint serves, or returns the one already stored beside the ingest token.
//
// The certificate lives in the same Secret as the token because the collector
// already mounts that object; a second Secret would be another thing to keep in
// sync. The collector projects only ca.crt, so the private key never enters the
// collector Pod.
func ensureMetricsIngestCertificate(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	advertisedURL string,
) (tls.Certificate, []byte, error) {
	secret, err := client.CoreV1().Secrets(namespace).Get(
		ctx,
		observability.IngestSecretName,
		metav1.GetOptions{},
	)
	secretMissing := apierrors.IsNotFound(err)
	switch {
	case err == nil:
		if !managedByAgent(secret.Labels) {
			return tls.Certificate{}, nil, errors.New(
				"existing metrics ingest Secret is not managed by YCE",
			)
		}
		if certificate, caPEM, ok := certificateFromIngestSecret(secret); ok {
			return certificate, caPEM, nil
		}
	case !apierrors.IsNotFound(err):
		return tls.Certificate{}, nil, err
	}

	certificate, caPEM, err := issueMetricsIngestCertificate(namespace, advertisedURL, time.Now().UTC())
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(certificate.PrivateKey.(*ecdsa.PrivateKey))
	if err != nil {
		return tls.Certificate{}, nil, errors.New("marshal metrics ingest private key")
	}
	data := map[string][]byte{
		observability.IngestTLSCertificateKey: caPEM,
		observability.IngestTLSPrivateKeyKey: pem.EncodeToMemory(
			&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER},
		),
		observability.IngestTLSCAKey: caPEM,
	}

	if secretMissing {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      observability.IngestSecretName,
				Namespace: namespace,
				Labels:    observability.CollectorLabels(),
			},
			Type: corev1.SecretTypeOpaque,
			Data: data,
		}
		if _, err := client.CoreV1().Secrets(namespace).Create(
			ctx, secret, metav1.CreateOptions{},
		); err != nil && !apierrors.IsAlreadyExists(err) {
			return tls.Certificate{}, nil, err
		}
		return certificate, caPEM, nil
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	for key, value := range data {
		secret.Data[key] = value
	}
	if _, err := client.CoreV1().Secrets(namespace).Update(
		ctx, secret, metav1.UpdateOptions{},
	); err != nil {
		return tls.Certificate{}, nil, err
	}
	return certificate, caPEM, nil
}

func certificateFromIngestSecret(secret *corev1.Secret) (tls.Certificate, []byte, bool) {
	certificatePEM := secret.Data[observability.IngestTLSCertificateKey]
	keyPEM := secret.Data[observability.IngestTLSPrivateKeyKey]
	caPEM := secret.Data[observability.IngestTLSCAKey]
	if len(certificatePEM) == 0 || len(keyPEM) == 0 || len(caPEM) == 0 {
		return tls.Certificate{}, nil, false
	}
	pair, err := tls.X509KeyPair(certificatePEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, nil, false
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || time.Now().After(leaf.NotAfter) {
		return tls.Certificate{}, nil, false
	}
	pair.Leaf = leaf
	return pair, caPEM, true
}

func issueMetricsIngestCertificate(
	namespace string,
	advertisedURL string,
	now time.Time,
) (tls.Certificate, []byte, error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, errors.New("generate metrics ingest private key")
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return tls.Certificate{}, nil, errors.New("generate metrics ingest certificate serial")
	}
	dnsNames := []string{
		"localhost",
		fmt.Sprintf("%s.%s.svc", observability.IngestServiceName, namespace),
		fmt.Sprintf("%s.%s.svc.cluster.local", observability.IngestServiceName, namespace),
	}
	if advertisedURL != "" {
		if parsed, err := url.Parse(advertisedURL); err == nil && parsed.Hostname() != "" {
			dnsNames = append(dnsNames, parsed.Hostname())
		}
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: fmt.Sprintf("%s.%s.svc", observability.IngestServiceName, namespace),
		},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(metricsIngestCertificateValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	if err != nil {
		return tls.Certificate{}, nil, errors.New("sign metrics ingest certificate")
	}
	certificatePEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(privateKey)
	if err != nil {
		return tls.Certificate{}, nil, errors.New("marshal metrics ingest private key")
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certificatePEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, nil, errors.New("load metrics ingest certificate")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return tls.Certificate{}, nil, errors.New("parse metrics ingest certificate")
	}
	pair.Leaf = leaf
	return pair, certificatePEM, nil
}

// metricsIngestTLS serves one certificate for the process lifetime. It is
// regenerated only when the Agent restarts or the Secret is rotated while the
// process runs, which is what the refresh loop handles.
type metricsIngestTLS struct {
	certificate *tls.Certificate
}

func newMetricsIngestTLS(certificate tls.Certificate) *metricsIngestTLS {
	return &metricsIngestTLS{certificate: &certificate}
}

func (provider *metricsIngestTLS) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if provider == nil || provider.certificate == nil {
		return nil, errors.New("metrics ingest TLS certificate is not available")
	}
	return provider.certificate, nil
}

func metricsIngestTLSConfig(provider *metricsIngestTLS) *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: provider.GetCertificate,
	}
}

// metricsIngestHostnames is used by tests and by the collector installer to
// name the endpoint the certificate covers.
func metricsIngestHostnames(namespace, advertisedURL string) []string {
	names := []string{
		fmt.Sprintf("%s.%s.svc", observability.IngestServiceName, namespace),
		fmt.Sprintf("%s.%s.svc.cluster.local", observability.IngestServiceName, namespace),
	}
	if advertisedURL != "" {
		if parsed, err := url.Parse(advertisedURL); err == nil && parsed.Hostname() != "" {
			names = append(names, parsed.Hostname())
		}
	}
	return names
}
