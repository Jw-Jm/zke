package agent

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"yce/pkg/shared/observability"
)

// TLS material for the scrape links this Agent creates itself.
//
// Design §5 requires every new cross-node link to verify the peer: the scrape
// client trusts a CA it was configured with, and the certificate names the
// address the scrape actually dials. Both exporters YCE installs support the
// exporter-toolkit web configuration, so they serve HTTPS with a certificate
// this Agent issues and the collector trusts exactly that CA.
//
// The kubelet is not ours: its serving certificate is issued by the Cluster,
// often self-signed. The Agent therefore loads the trust material the Cluster
// operator placed in a ConfigMap and renders the kubelet jobs only when it can.
// A missing or malformed CA marks that source unavailable instead of silently
// turning verification off.
const (
	collectorTLSSecretName = "yce-metrics-collector-tls"

	collectorTLSWebConfigMapName = "yce-metrics-collector-tls-config"
	collectorTLSWebConfigKey     = "web-config.yaml"
	collectorTLSWebConfigMount   = "/etc/yce-metrics-tls-config"
	collectorTLSWebConfigPath    = collectorTLSWebConfigMount + "/" + collectorTLSWebConfigKey

	collectorTLSMountPath = "/etc/yce-metrics-tls"

	collectorTLSFingerprintAnnotation = "yce.io/metrics-collector-tls-fingerprint"

	collectorTLSSubjectKey  = "ca.crt"
	collectorTLSPrivKeyKey  = "ca.key"
	kubeStateCertificateKey = "kube-state-metrics.crt"
	kubeStatePrivateKeyKey  = "kube-state-metrics.key"
	nodeExporterCertKey     = "node-exporter.crt"
	nodeExporterPrivKeyKey  = "node-exporter.key"

	// The kubelet CA convention. It lives in the Agent Namespace because that
	// is the only place the Agent and its collector are guaranteed to share,
	// and it is a public trust bundle, never a private key. The operator
	// provisions it per Cluster; the Agent never edits it.
	kubeletTrustConfigMapName = "yce-kubelet-serving-ca"
	kubeletTrustCAKey         = "ca.crt"
	kubeletTrustFileName      = "kubelet-ca.crt"
	exporterTrustFileName     = "exporters-ca.crt"
	collectorTrustMountPath   = "/etc/yce-metrics-trust"

	kubeletTrustUnavailableReason = "KubeletTrustUnavailable"
	kubeletTrustInvalidReason     = "KubeletTrustInvalid"

	kubeletTrustUnavailableMessage = "kubelet metrics are not collected until a ConfigMap named " +
		kubeletTrustConfigMapName + " with a public CA certificate under key " + kubeletTrustCAKey +
		" is created in the Agent Namespace"
	kubeletTrustInvalidMessage = "the " + kubeletTrustConfigMapName + " ConfigMap does not contain " +
		"a PEM CA certificate under key " + kubeletTrustCAKey +
		"; kubelet metrics are not collected"

	collectorCertificateValidity   = 365 * 24 * time.Hour
	collectorCertificateRenewAfter = 30 * 24 * time.Hour
	collectorCAValidity            = 5 * 365 * 24 * time.Hour
	// How often the running Agent checks its own exporter certificates. The
	// check writes nothing until a certificate is inside the renewal window.
	metricsCollectorTLSRefreshInterval = 6 * time.Hour
)

// kubeletTrust is the Cluster's kubelet serving CA, or the reason there is none.
type kubeletTrust struct {
	Available bool
	Source    string
	Reason    string
	Message   string
}

// collectorTLSMaterial is what an install needs to know after the TLS objects
// are in place: whether the exporters serve HTTPS and which certificate each
// workload currently runs.
//
// Only fingerprints are kept. The private keys were written to the Secret the
// workloads mount and are not held any longer than the write.
type collectorTLSMaterial struct {
	ExportersEnabled        bool
	CollectorFingerprint    string
	KubeStateFingerprint    string
	NodeExporterFingerprint string
}

func (material collectorTLSMaterial) enabled() bool {
	return material.ExportersEnabled
}

// ensureCollectorTLS creates or renews the CA and both leaf certificates.
//
// It runs on install and on the Agent's periodic maintenance tick. Leaf
// certificates are renewed independently of the CA, and the exporters read the
// mounted pair on every handshake, so a leaf rotation needs no restart; a CA
// rotation is followed by a workload roll through the fingerprint annotation.
func ensureCollectorTLS(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
) (collectorTLSMaterial, error) {
	now := time.Now().UTC()
	secret, err := client.CoreV1().Secrets(namespace).Get(
		ctx, collectorTLSSecretName, metav1.GetOptions{},
	)
	missing := apierrors.IsNotFound(err)
	if err != nil && !missing {
		return collectorTLSMaterial{}, err
	}
	if !missing && !managedByAgent(secret.Labels) {
		return collectorTLSMaterial{}, errors.New(
			"existing metrics collector TLS Secret is not managed by YCE",
		)
	}
	data := map[string][]byte{}
	if !missing {
		for key, value := range secret.Data {
			data[key] = value
		}
	}

	authority, err := loadCollectorTLSAuthority(data, now)
	if err != nil {
		return collectorTLSMaterial{}, err
	}
	kubeState, err := ensureCollectorLeaf(
		data,
		kubeStateCertificateKey,
		kubeStatePrivateKeyKey,
		authority,
		kubeStateCertificateNames(namespace),
		now,
	)
	if err != nil {
		return collectorTLSMaterial{}, err
	}
	nodeExporter, err := ensureCollectorLeaf(
		data,
		nodeExporterCertKey,
		nodeExporterPrivKeyKey,
		authority,
		nodeExporterCertificateNames(namespace),
		now,
	)
	if err != nil {
		return collectorTLSMaterial{}, err
	}

	data[collectorTLSSubjectKey] = authority.certificatePEM
	data[collectorTLSPrivKeyKey] = authority.privateKeyPEM
	data[kubeStateCertificateKey] = kubeState.certificatePEM
	data[kubeStatePrivateKeyKey] = kubeState.privateKeyPEM
	data[nodeExporterCertKey] = nodeExporter.certificatePEM
	data[nodeExporterPrivKeyKey] = nodeExporter.privateKeyPEM

	if err := writeCollectorTLSSecret(ctx, client, namespace, data, missing); err != nil {
		return collectorTLSMaterial{}, err
	}
	if err := applyCollectorTLSWebConfig(ctx, client, namespace); err != nil {
		return collectorTLSMaterial{}, err
	}
	return collectorTLSMaterial{
		ExportersEnabled:        true,
		CollectorFingerprint:    certificateFingerprint(authority.certificatePEM),
		KubeStateFingerprint:    certificateFingerprint(kubeState.certificatePEM),
		NodeExporterFingerprint: certificateFingerprint(nodeExporter.certificatePEM),
	}, nil
}

// loadKubeletTrust reads the operator-provided kubelet CA. An absent or
// unusable ConfigMap is a per-source condition, not an install failure: the
// rest of the pipeline has its own trust material.
func loadKubeletTrust(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
) kubeletTrust {
	configMap, err := client.CoreV1().ConfigMaps(namespace).Get(
		ctx, kubeletTrustConfigMapName, metav1.GetOptions{},
	)
	if apierrors.IsNotFound(err) {
		return kubeletTrust{
			Reason:  kubeletTrustUnavailableReason,
			Message: kubeletTrustUnavailableMessage,
		}
	}
	if err != nil {
		return kubeletTrust{
			Reason:  kubeletTrustUnavailableReason,
			Message: kubeletTrustUnavailableMessage,
		}
	}
	caPEM := configMap.Data[kubeletTrustCAKey]
	if len(caPEM) == 0 {
		caPEM = string(configMap.BinaryData[kubeletTrustCAKey])
	}
	if !validCertificateBundle([]byte(caPEM)) {
		return kubeletTrust{
			Reason:  kubeletTrustInvalidReason,
			Message: kubeletTrustInvalidMessage,
		}
	}
	return kubeletTrust{
		Available: true,
		Source:    kubeletTrustConfigMapName + "/" + kubeletTrustCAKey,
	}
}

func validCertificateBundle(caPEM []byte) bool {
	if len(caPEM) == 0 {
		return false
	}
	return x509.NewCertPool().AppendCertsFromPEM(caPEM)
}

func kubeletUnavailableAnnotations(reason string, message string) map[string]string {
	if reason == "" {
		return nil
	}
	return map[string]string{
		"yce.io/kubelet-metrics-unavailable-reason":  reason,
		"yce.io/kubelet-metrics-unavailable-message": message,
	}
}

func kubeStateCertificateNames(namespace string) []string {
	return []string{
		fmt.Sprintf("%s.%s.svc", observability.KubeStateName, namespace),
		fmt.Sprintf("%s.%s.svc.cluster.local", observability.KubeStateName, namespace),
	}
}

// nodeExporterCertificateNames names a stable identity rather than the Node
// addresses: the exporter runs on every Node under host networking, and both
// the Node set and each Node's address change while the Deployment-less
// DaemonSet keeps running. The scrape configuration sets this name as
// server_name, so verification succeeds for whichever Node answered.
func nodeExporterCertificateNames(namespace string) []string {
	return []string{
		fmt.Sprintf("%s.%s.svc", observability.NodeExporterName, namespace),
		fmt.Sprintf("%s.%s.svc.cluster.local", observability.NodeExporterName, namespace),
	}
}

func certificateFingerprint(certificatePEM []byte) string {
	sum := sha256.Sum256(certificatePEM)
	return hex.EncodeToString(sum[:16])
}

func writeCollectorTLSSecret(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	data map[string][]byte,
	missing bool,
) error {
	if missing {
		_, err := client.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      collectorTLSSecretName,
				Namespace: namespace,
				Labels:    observability.CollectorLabels(),
			},
			Type: corev1.SecretTypeOpaque,
			Data: data,
		}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			// Another install won the race; its material is as valid as ours.
			return nil
		}
		return err
	}
	existing, err := client.CoreV1().Secrets(namespace).Get(
		ctx, collectorTLSSecretName, metav1.GetOptions{},
	)
	if err != nil {
		return err
	}
	if !managedByAgent(existing.Labels) {
		return errors.New("existing metrics collector TLS Secret is not managed by YCE")
	}
	if sameByteMap(existing.Data, data) {
		return nil
	}
	existing.Data = data
	_, err = client.CoreV1().Secrets(namespace).Update(ctx, existing, metav1.UpdateOptions{})
	return err
}

func sameByteMap(left map[string][]byte, right map[string][]byte) bool {
	if len(left) != len(right) {
		return false
	}
	return maps.EqualFunc(left, right, bytes.Equal)
}

// applyCollectorTLSWebConfig writes the exporter-toolkit configuration both
// exporters read. TLS 1.2 is the floor §5 sets; certificate and key are read
// on every new connection by exporter-toolkit, so replacing the mounted files
// rotates without restarting the exporter.
func applyCollectorTLSWebConfig(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
) error {
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      collectorTLSWebConfigMapName,
			Namespace: namespace,
			Labels:    observability.CollectorLabels(),
		},
		Data: map[string]string{
			collectorTLSWebConfigKey: fmt.Sprintf(`tls_server_config:
  cert_file: %s/tls.crt
  key_file: %s/tls.key
  min_version: TLS12
`, collectorTLSMountPath, collectorTLSMountPath),
		},
	}
	return applyCollectorObject(
		ctx,
		"metrics collector TLS ConfigMap",
		func() (map[string]string, error) {
			existing, err := client.CoreV1().ConfigMaps(namespace).Get(
				ctx, configMap.Name, metav1.GetOptions{},
			)
			if err != nil {
				return nil, err
			}
			return existing.Labels, nil
		},
		func() error {
			_, err := client.CoreV1().ConfigMaps(namespace).Create(
				ctx, configMap, metav1.CreateOptions{},
			)
			return err
		},
		func() error {
			existing, err := client.CoreV1().ConfigMaps(namespace).Get(
				ctx, configMap.Name, metav1.GetOptions{},
			)
			if err != nil {
				return err
			}
			if maps.Equal(existing.Data, configMap.Data) {
				return nil
			}
			existing.Labels = configMap.Labels
			existing.Data = configMap.Data
			_, err = client.CoreV1().ConfigMaps(namespace).Update(
				ctx, existing, metav1.UpdateOptions{},
			)
			return err
		},
	)
}

// collectorTLSAuthority is a loaded or freshly generated CA.
type collectorTLSAuthority struct {
	certificate    *x509.Certificate
	privateKey     *ecdsa.PrivateKey
	certificatePEM []byte
	privateKeyPEM  []byte
}

func loadCollectorTLSAuthority(
	data map[string][]byte,
	now time.Time,
) (*collectorTLSAuthority, error) {
	certificatePEM := data[collectorTLSSubjectKey]
	privateKeyPEM := data[collectorTLSPrivKeyKey]
	if len(certificatePEM) > 0 && len(privateKeyPEM) > 0 {
		certificate, err := parseCertificate(certificatePEM)
		if err == nil {
			privateKey, keyErr := parsePrivateKey(privateKeyPEM)
			if keyErr == nil && certificate.IsCA &&
				certificate.KeyUsage&x509.KeyUsageCertSign != 0 &&
				publicKeysEqual(certificate.PublicKey, &privateKey.PublicKey) &&
				now.Add(collectorCertificateRenewAfter).Before(certificate.NotAfter) &&
				now.After(certificate.NotBefore) {
				return &collectorTLSAuthority{
					certificate:    certificate,
					privateKey:     privateKey,
					certificatePEM: certificatePEM,
					privateKeyPEM:  privateKeyPEM,
				}, nil
			}
		}
	}
	return newCollectorTLSAuthority(now)
}

func newCollectorTLSAuthority(now time.Time) (*collectorTLSAuthority, error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, errors.New("generate metrics collector CA private key")
	}
	serial, err := certificateSerial()
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: "yce-metrics-collector-ca",
		},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(collectorCAValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(
		rand.Reader, template, template, &privateKey.PublicKey, privateKey,
	)
	if err != nil {
		return nil, errors.New("sign metrics collector CA certificate")
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, errors.New("parse metrics collector CA certificate")
	}
	privateKeyPEM, err := encodePrivateKey(privateKey)
	if err != nil {
		return nil, err
	}
	return &collectorTLSAuthority{
		certificate:    certificate,
		privateKey:     privateKey,
		certificatePEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		privateKeyPEM:  privateKeyPEM,
	}, nil
}

// collectorLeaf is a loaded or freshly issued server certificate.
type collectorLeaf struct {
	certificatePEM []byte
	privateKeyPEM  []byte
}

func ensureCollectorLeaf(
	data map[string][]byte,
	certificateKey string,
	privateKeyKey string,
	authority *collectorTLSAuthority,
	names []string,
	now time.Time,
) (*collectorLeaf, error) {
	certificatePEM := data[certificateKey]
	privateKeyPEM := data[privateKeyKey]
	if len(certificatePEM) > 0 && len(privateKeyPEM) > 0 {
		certificate, err := parseCertificate(certificatePEM)
		if err == nil && usableLeaf(certificate, authority.certificate, names, now) {
			if privateKey, keyErr := parsePrivateKey(privateKeyPEM); keyErr == nil &&
				publicKeysEqual(certificate.PublicKey, &privateKey.PublicKey) {
				return &collectorLeaf{
					certificatePEM: certificatePEM,
					privateKeyPEM:  privateKeyPEM,
				}, nil
			}
		}
	}
	return issueCollectorLeaf(authority, names, now)
}

func usableLeaf(
	certificate *x509.Certificate,
	issuer *x509.Certificate,
	names []string,
	now time.Time,
) bool {
	if now.Before(certificate.NotBefore) ||
		!now.Add(collectorCertificateRenewAfter).Before(certificate.NotAfter) {
		return false
	}
	if certificate.CheckSignatureFrom(issuer) != nil {
		return false
	}
	serverAuth := false
	for _, usage := range certificate.ExtKeyUsage {
		if usage == x509.ExtKeyUsageServerAuth || usage == x509.ExtKeyUsageAny {
			serverAuth = true
		}
	}
	if !serverAuth {
		return false
	}
	for _, name := range names {
		if certificate.VerifyHostname(name) != nil {
			return false
		}
	}
	return true
}

func issueCollectorLeaf(
	authority *collectorTLSAuthority,
	names []string,
	now time.Time,
) (*collectorLeaf, error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, errors.New("generate metrics exporter private key")
	}
	serial, err := certificateSerial()
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: names[0],
		},
		NotBefore:             now.Add(-time.Minute),
		NotAfter:              now.Add(collectorCertificateValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              names,
	}
	der, err := x509.CreateCertificate(
		rand.Reader, template, authority.certificate, &privateKey.PublicKey, authority.privateKey,
	)
	if err != nil {
		return nil, errors.New("sign metrics exporter certificate")
	}
	privateKeyPEM, err := encodePrivateKey(privateKey)
	if err != nil {
		return nil, err
	}
	return &collectorLeaf{
		certificatePEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		privateKeyPEM:  privateKeyPEM,
	}, nil
}

func certificateSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, errors.New("generate metrics collector certificate serial")
	}
	return serial, nil
}

func parseCertificate(certificatePEM []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(certificatePEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("certificate is not PEM encoded")
	}
	return x509.ParseCertificate(block.Bytes)
}

func parsePrivateKey(privateKeyPEM []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(privateKeyPEM)
	if block == nil {
		return nil, errors.New("private key is not PEM encoded")
	}
	return x509.ParseECPrivateKey(block.Bytes)
}

func encodePrivateKey(privateKey *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(privateKey)
	if err != nil {
		return nil, errors.New("marshal metrics collector private key")
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

func publicKeysEqual(left any, right *ecdsa.PublicKey) bool {
	public, ok := left.(*ecdsa.PublicKey)
	if !ok {
		return false
	}
	return public.Equal(right)
}

// reconcileMetricsCollectorTLS renews exporter certificates for a running
// install. Exporters re-read the mounted pair on each handshake, so a leaf
// rotation needs no restart; a CA rotation does, and the collector is rolled by
// the annotation change below.
func reconcileMetricsCollectorTLS(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	logger *slog.Logger,
) error {
	if client == nil {
		return nil
	}
	deployment, err := client.AppsV1().Deployments(namespace).Get(
		ctx, observability.CollectorName, metav1.GetOptions{},
	)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !managedByAgent(deployment.Labels) {
		return nil
	}
	// A collector-only install has no exporter certificates to maintain. Do not
	// create material for workloads nobody asked for.
	if _, err := client.CoreV1().Secrets(namespace).Get(
		ctx, collectorTLSSecretName, metav1.GetOptions{},
	); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	material, err := ensureCollectorTLS(ctx, client, namespace)
	if err != nil {
		return err
	}
	if err := annotateDeploymentTLS(
		ctx, client, deployment, material.CollectorFingerprint,
	); err != nil {
		return err
	}
	if component, err := client.AppsV1().Deployments(namespace).Get(
		ctx, observability.KubeStateName, metav1.GetOptions{},
	); err == nil && managedByAgent(component.Labels) {
		if err := annotateDeploymentTLS(
			ctx, client, component, material.KubeStateFingerprint,
		); err != nil {
			return err
		}
	}
	if component, err := client.AppsV1().DaemonSets(namespace).Get(
		ctx, observability.NodeExporterName, metav1.GetOptions{},
	); err == nil && managedByAgent(component.Labels) {
		if err := annotateDaemonSetTLS(
			ctx, client, component, material.NodeExporterFingerprint,
		); err != nil {
			return err
		}
	}
	logger.Debug(
		"metrics collector TLS material checked",
		slog.String("namespace", namespace),
	)
	return nil
}

func annotateDeploymentTLS(
	ctx context.Context,
	client kubernetes.Interface,
	deployment *appsv1.Deployment,
	fingerprint string,
) error {
	if deployment.Spec.Template.Annotations[collectorTLSFingerprintAnnotation] == fingerprint {
		return nil
	}
	if deployment.Spec.Template.Annotations == nil {
		deployment.Spec.Template.Annotations = map[string]string{}
	}
	deployment.Spec.Template.Annotations[collectorTLSFingerprintAnnotation] = fingerprint
	_, err := client.AppsV1().Deployments(deployment.Namespace).Update(
		ctx, deployment, metav1.UpdateOptions{},
	)
	return err
}

func annotateDaemonSetTLS(
	ctx context.Context,
	client kubernetes.Interface,
	daemonSet *appsv1.DaemonSet,
	fingerprint string,
) error {
	if daemonSet.Spec.Template.Annotations[collectorTLSFingerprintAnnotation] == fingerprint {
		return nil
	}
	if daemonSet.Spec.Template.Annotations == nil {
		daemonSet.Spec.Template.Annotations = map[string]string{}
	}
	daemonSet.Spec.Template.Annotations[collectorTLSFingerprintAnnotation] = fingerprint
	_, err := client.AppsV1().DaemonSets(daemonSet.Namespace).Update(
		ctx, daemonSet, metav1.UpdateOptions{},
	)
	return err
}

// exporterTLSVolume projects one exporter's certificate pair. Only that pair
// is mounted: the CA private key stays out of both workload Pods.
func exporterTLSVolume(certificateKey string, privateKeyKey string) corev1.Volume {
	return corev1.Volume{
		Name: "tls",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: collectorTLSSecretName,
				Items: []corev1.KeyToPath{
					{Key: certificateKey, Path: "tls.crt"},
					{Key: privateKeyKey, Path: "tls.key"},
				},
			},
		},
	}
}

func exporterWebConfigVolume() corev1.Volume {
	return corev1.Volume{
		Name: "tls-config",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: collectorTLSWebConfigMapName,
				},
			},
		},
	}
}

func exporterTLSVolumeMounts() []corev1.VolumeMount {
	return []corev1.VolumeMount{
		{Name: "tls", MountPath: collectorTLSMountPath, ReadOnly: true},
		{Name: "tls-config", MountPath: collectorTLSWebConfigMount, ReadOnly: true},
	}
}

// exporterProbes probe the HTTPS listener. A probe proves the process answers;
// it does not verify the certificate chain, which is why the collector's own
// TLS-verifying scrape remains the link acceptance.
func exporterProbes(readinessPath string, livenessPath string) (*corev1.Probe, *corev1.Probe) {
	probe := func(path string) *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Path:   path,
					Port:   intstr.FromString("metrics"),
					Scheme: corev1.URISchemeHTTPS,
				},
			},
			InitialDelaySeconds: 5,
			PeriodSeconds:       30,
		}
	}
	return probe(readinessPath), probe(livenessPath)
}
