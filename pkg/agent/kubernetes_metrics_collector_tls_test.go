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
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	agentv1 "yce/api/agent/v1"
	"yce/pkg/shared/observability"
	"yce/pkg/shared/tlsconf"
)

// Every link this install creates verifies its peer. The only jobs allowed to
// keep `insecure_skip_verify` are the platform component endpoints that already
// existed in the Cluster and that YCE does not deploy; they are checked
// separately below and named in docs/security/network-boundaries.md.
func TestManagedScrapeJobsVerifyTheirPeer(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset()
	if _, err := collectorHandler(client)(bundleRequest()); err != nil {
		t.Fatal(err)
	}
	configMap, err := client.CoreV1().ConfigMaps(collectorNamespace).Get(
		context.Background(), observability.CollectorConfigMapName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	config := configMap.Data[observability.CollectorConfigKey]
	if configMap.Annotations["yce.io/kubelet-metrics-unavailable-reason"] != "" {
		t.Fatalf("a trusted kubelet source is marked unavailable: %v", configMap.Annotations)
	}
	if configMap.Annotations["yce.io/kubelet-metrics-trust-source"] !=
		kubeletTrustConfigMapName+"/"+kubeletTrustCAKey {
		t.Fatalf("trust source is not recorded: %v", configMap.Annotations)
	}
	managed, platform, _ := strings.Cut(config, "  - job_name: coredns\n")
	if strings.Contains(managed, "insecure_skip_verify") {
		t.Fatalf("a YCE-managed scrape skips certificate verification:\n%s", managed)
	}
	for _, want := range []string{
		"ca_file: " + collectorTrustMountPath + "/" + kubeletTrustFileName,
		"ca_file: " + collectorTrustMountPath + "/" + exporterTrustFileName,
		"server_name: " + observability.NodeExporterName + "." + collectorNamespace + ".svc",
		"min_version: TLS12",
	} {
		if !strings.Contains(managed, want) {
			t.Fatalf("managed scrape configuration is missing %q:\n%s", want, managed)
		}
	}
	// The object exporter is reached over a Service DNS name that the issued
	// certificate covers, so it needs no server_name override.
	if !strings.Contains(managed, "job_name: kube-state-metrics\n    scheme: https") {
		t.Fatalf("kube-state-metrics is not scraped over HTTPS:\n%s", managed)
	}
	if !strings.Contains(managed, "job_name: node-exporter\n    scheme: https") {
		t.Fatalf("node-exporter is not scraped over HTTPS:\n%s", managed)
	}
	// The platform discovery jobs target components that already exist in the
	// Cluster; this task does not reconfigure them.
	if !strings.Contains(platform, "insecure_skip_verify: true") {
		t.Fatalf("platform discovery jobs changed unexpectedly:\n%s", platform)
	}
}

// Without the Cluster's kubelet CA there is nothing to verify the kubelet
// against. The source is left out and explained; it is never collected with
// verification off.
func TestKubeletScrapesAreSkippedWithoutClusterTrust(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset()
	handler := newKubernetesMetricsCollectorHandler(
		client,
		collectorPlacement{Namespace: collectorNamespace, InCluster: true},
		nil,
	)
	response, err := handler(context.Background(), bundleRequest())
	if err != nil {
		t.Fatal(err)
	}
	if response.GetResult() != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatalf("a missing kubelet CA failed the whole install: %+v", response)
	}
	configMap, err := client.CoreV1().ConfigMaps(collectorNamespace).Get(
		context.Background(), observability.CollectorConfigMapName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	config := configMap.Data[observability.CollectorConfigKey]
	for _, job := range []string{"kubelet-resource", "kubelet-cadvisor", "job_name: kubelet\n"} {
		if strings.Contains(config, job) {
			t.Fatalf("kubelet job %q is rendered without a CA to verify it:\n%s", job, config)
		}
	}
	if configMap.Annotations["yce.io/kubelet-metrics-unavailable-reason"] !=
		kubeletTrustUnavailableReason {
		t.Fatalf("the kubelet source is not marked unavailable: %v", configMap.Annotations)
	}
	// The rest of the pipeline still works and is still verified.
	if !strings.Contains(config, "job_name: kube-state-metrics\n    scheme: https") ||
		!strings.Contains(config, "job_name: node-exporter\n    scheme: https") {
		t.Fatalf("skipping the kubelet took the exports down with it:\n%s", config)
	}
	for _, component := range response.GetState().GetComponents() {
		if !component.GetInstalled() {
			t.Fatalf("%s was not installed: %+v", component.GetComponent(), component)
		}
	}
}

func TestInvalidKubeletTrustIsReportedAndNotUsed(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset()
	if _, err := client.CoreV1().ConfigMaps(collectorNamespace).Create(
		context.Background(),
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      kubeletTrustConfigMapName,
				Namespace: collectorNamespace,
			},
			Data: map[string]string{kubeletTrustCAKey: "not a certificate"},
		},
		metav1.CreateOptions{},
	); err != nil {
		t.Fatal(err)
	}
	handler := newKubernetesMetricsCollectorHandler(
		client,
		collectorPlacement{Namespace: collectorNamespace, InCluster: true},
		nil,
	)
	if response, err := handler(context.Background(), bundleRequest()); err != nil ||
		response.GetResult() != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatalf("install = %+v, %v", response, err)
	}
	configMap, err := client.CoreV1().ConfigMaps(collectorNamespace).Get(
		context.Background(), observability.CollectorConfigMapName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(configMap.Data[observability.CollectorConfigKey], "job_name: kubelet-resource") {
		t.Fatal("a malformed kubelet CA was used anyway")
	}
	if configMap.Annotations["yce.io/kubelet-metrics-unavailable-reason"] !=
		kubeletTrustInvalidReason {
		t.Fatalf("annotation = %v", configMap.Annotations)
	}
}

func TestExportersServeHTTPSWithIssuedCertificates(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset()
	handler := collectorHandler(client)
	if _, err := handler(bundleRequest()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	secret, err := client.CoreV1().Secrets(collectorNamespace).Get(
		ctx, collectorTLSSecretName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := secret.Data[collectorTLSSubjectKey]
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("collector TLS Secret has no usable CA")
	}
	for name, testCase := range map[string]struct {
		certificateKey string
		privateKeyKey  string
		dnsName        string
		wrongName      string
	}{
		"kube-state-metrics": {
			certificateKey: kubeStateCertificateKey,
			privateKeyKey:  kubeStatePrivateKeyKey,
			dnsName:        observability.KubeStateName + "." + collectorNamespace + ".svc",
			wrongName:      observability.NodeExporterName + "." + collectorNamespace + ".svc",
		},
		"node-exporter": {
			certificateKey: nodeExporterCertKey,
			privateKeyKey:  nodeExporterPrivKeyKey,
			dnsName:        observability.NodeExporterName + "." + collectorNamespace + ".svc",
			wrongName:      observability.KubeStateName + "." + collectorNamespace + ".svc",
		},
	} {
		t.Run(name, func(t *testing.T) {
			pair, err := tls.X509KeyPair(
				secret.Data[testCase.certificateKey],
				secret.Data[testCase.privateKeyKey],
			)
			if err != nil {
				t.Fatal(err)
			}
			leaf, err := x509.ParseCertificate(pair.Certificate[0])
			if err != nil {
				t.Fatal(err)
			}
			if _, err := leaf.Verify(x509.VerifyOptions{
				DNSName: testCase.dnsName,
				Roots:   roots,
			}); err != nil {
				t.Fatalf("%s certificate rejected: %v", name, err)
			}
			if _, err := leaf.Verify(x509.VerifyOptions{
				DNSName: testCase.wrongName,
				Roots:   roots,
			}); err == nil {
				t.Fatalf("%s certificate accepts an unrelated name", name)
			}
		})
	}

	// Both workloads get the certificate pair and the exporter-toolkit web
	// configuration, and neither gets the CA private key.
	deployment, err := client.AppsV1().Deployments(collectorNamespace).Get(
		ctx, observability.KubeStateName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	assertExporterTLS(t, "kube-state-metrics", deployment.Spec.Template.Spec, kubeStateCertificateKey,
		"--tls-config="+collectorTLSWebConfigPath, "/healthz")
	daemonSet, err := client.AppsV1().DaemonSets(collectorNamespace).Get(
		ctx, observability.NodeExporterName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	assertExporterTLS(t, "node-exporter", daemonSet.Spec.Template.Spec, nodeExporterCertKey,
		"--web.config.file="+collectorTLSWebConfigPath, "/")
}

func assertExporterTLS(
	t *testing.T,
	name string,
	spec corev1.PodSpec,
	certificateKey string,
	wantArgument string,
	wantProbePath string,
) {
	t.Helper()
	container := spec.Containers[0]
	if !containsArgument(container.Args, wantArgument) {
		t.Fatalf("%s args do not enable TLS: %v", name, container.Args)
	}
	if container.ReadinessProbe == nil || container.LivenessProbe == nil ||
		container.ReadinessProbe.HTTPGet == nil ||
		container.ReadinessProbe.HTTPGet.Scheme != corev1.URISchemeHTTPS ||
		container.ReadinessProbe.HTTPGet.Path != wantProbePath {
		t.Fatalf("%s probes do not check the HTTPS listener: %+v", name, container.ReadinessProbe)
	}
	var certificateVolume *corev1.Volume
	for index := range spec.Volumes {
		volume := &spec.Volumes[index]
		if volume.Name != "tls" {
			continue
		}
		certificateVolume = volume
	}
	if certificateVolume == nil || certificateVolume.Secret == nil {
		t.Fatalf("%s does not mount its certificate", name)
	}
	keys := map[string]bool{}
	for _, item := range certificateVolume.Secret.Items {
		keys[item.Key] = true
	}
	if !keys[certificateKey] || keys[collectorTLSPrivKeyKey] {
		t.Fatalf("%s mounts the wrong Secret keys: %v", name, keys)
	}
}

// The web configuration is the contract with both exporters: TLS 1.2 is the
// floor and the files are read from the mounted Secret.
func TestExporterWebConfigRequiresTLS12(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset()
	if _, err := collectorHandler(client)(bundleRequest()); err != nil {
		t.Fatal(err)
	}
	configMap, err := client.CoreV1().ConfigMaps(collectorNamespace).Get(
		context.Background(), collectorTLSWebConfigMapName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	config := configMap.Data[collectorTLSWebConfigKey]
	for _, want := range []string{
		"tls_server_config:",
		"cert_file: " + collectorTLSMountPath + "/tls.crt",
		"key_file: " + collectorTLSMountPath + "/tls.key",
		"min_version: TLS12",
	} {
		if !strings.Contains(config, want) {
			t.Fatalf("web configuration is missing %q:\n%s", want, config)
		}
	}
}

// Near expiry, installation reissues the leaf under the same CA. Exporters read
// the mounted files on every handshake, so the new certificate takes effect
// without a restart, and the collector keeps trusting the unchanged CA.
func TestExpiringExporterCertificateIsRenewedUnderTheSameCA(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := fake.NewClientset()
	handler := collectorHandler(client)
	if _, err := handler(bundleRequest()); err != nil {
		t.Fatal(err)
	}
	before, err := client.CoreV1().Secrets(collectorNamespace).Get(
		ctx, collectorTLSSecretName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := append([]byte(nil), before.Data[collectorTLSSubjectKey]...)
	caKeyPEM := append([]byte(nil), before.Data[collectorTLSPrivKeyKey]...)
	oldLeaf := append([]byte(nil), before.Data[kubeStateCertificateKey]...)

	// Simulate a certificate that aged past the renewal window while the CA
	// stays valid.
	certificatePEM, privateKeyPEM := testIssuedLeaf(
		t, caPEM, caKeyPEM,
		kubeStateCertificateNames(collectorNamespace),
		time.Now().UTC().Add(10*24*time.Hour),
	)
	before.Data[kubeStateCertificateKey] = certificatePEM
	before.Data[kubeStatePrivateKeyKey] = privateKeyPEM
	if _, err := client.CoreV1().Secrets(collectorNamespace).Update(
		ctx, before, metav1.UpdateOptions{},
	); err != nil {
		t.Fatal(err)
	}
	deploymentBefore, err := client.AppsV1().Deployments(collectorNamespace).Get(
		ctx, observability.KubeStateName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	fingerprintBefore := deploymentBefore.Spec.Template.Annotations[collectorTLSFingerprintAnnotation]

	if _, err := handler(bundleRequest()); err != nil {
		t.Fatal(err)
	}
	after, err := client.CoreV1().Secrets(collectorNamespace).Get(
		ctx, collectorTLSSecretName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if string(after.Data[collectorTLSSubjectKey]) != string(caPEM) {
		t.Fatal("renewal replaced the CA the collector trusts")
	}
	if string(after.Data[kubeStateCertificateKey]) == string(oldLeaf) ||
		string(after.Data[kubeStateCertificateKey]) == string(certificatePEM) {
		t.Fatal("an expiring leaf certificate was not renewed")
	}
	renewed, err := parseCertificate(after.Data[kubeStateCertificateKey])
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := parseCertificate(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	if renewed.CheckSignatureFrom(issuer) != nil {
		t.Fatal("the renewed certificate was not issued by the same CA")
	}
	if err := renewed.VerifyHostname(
		observability.KubeStateName + "." + collectorNamespace + ".svc",
	); err != nil {
		t.Fatalf("renewed certificate lost its service name: %v", err)
	}
	deploymentAfter, err := client.AppsV1().Deployments(collectorNamespace).Get(
		ctx, observability.KubeStateName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	fingerprintAfter := deploymentAfter.Spec.Template.Annotations[collectorTLSFingerprintAnnotation]
	if fingerprintAfter == "" || fingerprintAfter == fingerprintBefore {
		t.Fatalf("the workload was not rolled after rotation: %q -> %q",
			fingerprintBefore, fingerprintAfter)
	}
}

// The rendered material has to work in a real handshake: trusted CA, the name
// the scrape dials, TLS 1.2 as the floor, and no acceptance of an expired
// certificate or an unrelated CA.
func TestIssuedExporterCertificateInRealHandshake(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := fake.NewClientset()
	if _, err := collectorHandler(client)(bundleRequest()); err != nil {
		t.Fatal(err)
	}
	secret, err := client.CoreV1().Secrets(collectorNamespace).Get(
		ctx, collectorTLSSecretName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	serviceName := observability.KubeStateName + "." + collectorNamespace + ".svc"
	pair, err := tls.X509KeyPair(
		secret.Data[kubeStateCertificateKey], secret.Data[kubeStatePrivateKeyKey],
	)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(
		func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusOK) },
	))
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{pair},
		MinVersion:   tls.VersionTLS12,
	}
	server.StartTLS()
	defer server.Close()

	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, secret.Data[collectorTLSSubjectKey], 0o600); err != nil {
		t.Fatal(err)
	}
	clientTLS, err := tlsconf.ClientTLSConfig(caFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	clientTLS.ServerName = serviceName
	trusted := &http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS}}
	response, err := trusted.Get(server.URL)
	if err != nil {
		t.Fatalf("trusted handshake failed: %v", err)
	}
	response.Body.Close()

	wrongName := clientTLS.Clone()
	wrongName.ServerName = observability.NodeExporterName + "." + collectorNamespace + ".svc"
	untrustedName := &http.Client{Transport: &http.Transport{TLSClientConfig: wrongName}}
	if _, err := untrustedName.Get(server.URL); err == nil {
		t.Fatal("handshake accepted a certificate for another service")
	}

	// No CA configured: the system roots do not include the per-Cluster CA.
	systemOnly, err := tlsconf.ClientTLSConfig("", nil)
	if err != nil {
		t.Fatal(err)
	}
	systemOnly.ServerName = serviceName
	untrustedCA := &http.Client{Transport: &http.Transport{TLSClientConfig: systemOnly}}
	if _, err := untrustedCA.Get(server.URL); err == nil {
		t.Fatal("handshake accepted a certificate from an unrelated CA")
	}

	// TLS below 1.2 is refused by the listener.
	downgraded := &tls.Config{
		InsecureSkipVerify: true, //nolint:gosec // only to reach the version check
		MaxVersion:         tls.VersionTLS11,
	}
	downgradedClient := &http.Client{Transport: &http.Transport{TLSClientConfig: downgraded}}
	if _, err := downgradedClient.Get(server.URL); err == nil {
		t.Fatal("the listener accepted TLS 1.1")
	}

	// An expired certificate is refused even with the right CA and name.
	expiredPEM, expiredKeyPEM := testIssuedLeafAt(
		t,
		secret.Data[collectorTLSSubjectKey],
		secret.Data[collectorTLSPrivKeyKey],
		[]string{serviceName},
		time.Now().UTC().Add(-2*time.Hour),
		time.Now().UTC().Add(-time.Hour),
	)
	expiredPair, err := tls.X509KeyPair(expiredPEM, expiredKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	expiredServer := httptest.NewUnstartedServer(http.HandlerFunc(
		func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusOK) },
	))
	expiredServer.TLS = &tls.Config{
		Certificates: []tls.Certificate{expiredPair},
		MinVersion:   tls.VersionTLS12,
	}
	expiredServer.StartTLS()
	defer expiredServer.Close()
	if _, err := trusted.Get(expiredServer.URL); err == nil {
		t.Fatal("an expired certificate was accepted")
	}
}

func TestCollectorDetailsReportsVerifiedSchemes(t *testing.T) {
	t.Parallel()

	client := fake.NewClientset()
	handler := collectorHandler(client)
	if _, err := handler(bundleRequest()); err != nil {
		t.Fatal(err)
	}
	response, err := handler(&agentv1.MetricsCollectorRequest{
		Action: agentv1.MetricsCollectorAction_METRICS_COLLECTOR_ACTION_DETAILS,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"kubelet-resource", "kubelet-cadvisor", "kubelet",
		"kube-state-metrics", "node-exporter"} {
		var found *agentv1.MetricsScrapeJob
		for _, job := range response.GetState().GetScrapeJobs() {
			if job.GetJobName() == name {
				found = job
			}
		}
		if found == nil {
			t.Fatalf("%s is missing from collector details", name)
		}
		if found.GetScheme() != "https" {
			t.Fatalf("%s is reported as %s", name, found.GetScheme())
		}
		if found.GetInsecureSkipVerify() {
			t.Fatalf("%s is reported as skipping verification", name)
		}
	}
}

// The running Agent renews on its own cadence; the Console does not have to be
// open and no install is needed.
func TestBackgroundReconcileRenewsExpiringCertificate(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	client := fake.NewClientset()
	if _, err := collectorHandler(client)(bundleRequest()); err != nil {
		t.Fatal(err)
	}
	secret, err := client.CoreV1().Secrets(collectorNamespace).Get(
		ctx, collectorTLSSecretName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	certificatePEM, privateKeyPEM := testIssuedLeaf(
		t,
		secret.Data[collectorTLSSubjectKey],
		secret.Data[collectorTLSPrivKeyKey],
		nodeExporterCertificateNames(collectorNamespace),
		time.Now().UTC().Add(24*time.Hour),
	)
	secret.Data[nodeExporterCertKey] = certificatePEM
	secret.Data[nodeExporterPrivKeyKey] = privateKeyPEM
	if _, err := client.CoreV1().Secrets(collectorNamespace).Update(
		ctx, secret, metav1.UpdateOptions{},
	); err != nil {
		t.Fatal(err)
	}
	if err := reconcileMetricsCollectorTLS(
		ctx, client, collectorNamespace, slog.New(slog.DiscardHandler),
	); err != nil {
		t.Fatal(err)
	}
	after, err := client.CoreV1().Secrets(collectorNamespace).Get(
		ctx, collectorTLSSecretName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if string(after.Data[nodeExporterCertKey]) == string(certificatePEM) {
		t.Fatal("the background check left an expiring certificate in place")
	}
	daemonSet, err := client.AppsV1().DaemonSets(collectorNamespace).Get(
		ctx, observability.NodeExporterName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if daemonSet.Spec.Template.Annotations[collectorTLSFingerprintAnnotation] == "" {
		t.Fatal("the rotated certificate is not recorded on the DaemonSet")
	}
}

func testIssuedLeaf(
	t *testing.T,
	caPEM []byte,
	caKeyPEM []byte,
	names []string,
	notAfter time.Time,
) ([]byte, []byte) {
	t.Helper()
	return testIssuedLeafAt(t, caPEM, caKeyPEM, names,
		time.Now().UTC().Add(-time.Minute), notAfter)
}

func testIssuedLeafAt(
	t *testing.T,
	caPEM []byte,
	caKeyPEM []byte,
	names []string,
	notBefore time.Time,
	notAfter time.Time,
) ([]byte, []byte) {
	t.Helper()
	issuer, err := parseCertificate(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	issuerKey, err := parsePrivateKey(caKeyPEM)
	if err != nil {
		t.Fatal(err)
	}
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: names[0]},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     names,
	}
	der, err := x509.CreateCertificate(
		rand.Reader, template, issuer, &privateKey.PublicKey, issuerKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := encodePrivateKey(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), keyPEM
}
