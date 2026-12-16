package agent

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	agentv1 "yce/api/agent/v1"
	"yce/pkg/shared/observability"
)

// TestLiveMetricsCollectorConfigReload proves the mounted scrape configuration
// is re-read without a manual POST /-/reload and without deleting or rolling
// the collector Pod.
//
// It runs the locked real vmagent image with the arguments and volume mounts
// the Agent renders, in a unique temporary Namespace of an isolated local
// cluster. Only that Namespace is written; no ClusterRole, no real Secret and
// no external endpoint. The remote write target is a closed loopback port, so
// the black-holed batches never leave the Pod.
//
//	YCE_LIVE_KUBERNETES_E2E=1 go test ./pkg/agent -run LiveMetricsCollectorConfigReload -count=1 -v
//
// YCE_LIVE_KUBERNETES_CONTEXT selects the context (default orbstack). Set
// YCE_LIVE_METRICS_KEEP=1 to keep the Namespace for inspection.
func TestLiveMetricsCollectorConfigReload(t *testing.T) {
	if os.Getenv("YCE_LIVE_KUBERNETES_E2E") != "1" {
		t.Skip("set YCE_LIVE_KUBERNETES_E2E=1 to use the selected kube context")
	}
	contextName := os.Getenv("YCE_LIVE_KUBERNETES_CONTEXT")
	if contextName == "" {
		contextName = "orbstack"
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: contextName},
	).ClientConfig()
	if err != nil {
		t.Skipf("kube context %q is unavailable: %v", contextName, err)
	}
	config.Timeout = 30 * time.Second
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	namespace := "yce-collector-reload-e2e-" + strconv.FormatInt(time.Now().UTC().UnixNano(), 36)
	if _, err := client.CoreV1().Namespaces().Create(
		ctx,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}},
		metav1.CreateOptions{},
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if os.Getenv("YCE_LIVE_METRICS_KEEP") == "1" {
			t.Logf("namespace %s kept for inspection", namespace)
			return
		}
		cleanup, cancelCleanup := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancelCleanup()
		_ = client.CoreV1().Namespaces().Delete(cleanup, namespace, metav1.DeleteOptions{})
		for {
			_, err := client.CoreV1().Namespaces().Get(cleanup, namespace, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return
			}
			if cleanup.Err() != nil {
				t.Errorf("temporary namespace %s was not cleaned up: %v", namespace, err)
				return
			}
			time.Sleep(2 * time.Second)
		}
	})

	// Synthetic credential material for a closed loopback sink: a freshly
	// generated CA the collector is told to trust and a value shaped like a
	// token. Neither belongs to a real Agent.
	authority, err := newCollectorTLSAuthority(time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Secrets(namespace).Create(
		ctx,
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      observability.IngestSecretName,
				Namespace: namespace,
				Labels:    observability.CollectorLabels(),
			},
			Data: map[string][]byte{
				observability.IngestTokenKey: []byte(base64.RawURLEncoding.EncodeToString(tokenBytes)),
				observability.IngestTLSCAKey: authority.certificatePEM,
			},
		},
		metav1.CreateOptions{},
	); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().ServiceAccounts(namespace).Create(
		ctx,
		&corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      observability.CollectorName,
				Namespace: namespace,
				Labels:    observability.CollectorLabels(),
			},
		},
		metav1.CreateOptions{},
	); err != nil {
		t.Fatal(err)
	}

	baseline := `global:
  scrape_interval: 30s
scrape_configs:
  - job_name: baseline-self
    static_configs:
      - targets: ['127.0.0.1:8429']
`
	if _, err := client.CoreV1().ConfigMaps(namespace).Create(
		ctx, collectorReloadConfigMap(namespace, baseline), metav1.CreateOptions{},
	); err != nil {
		t.Fatal(err)
	}

	request := &agentv1.MetricsCollectorRequest{
		Action:             agentv1.MetricsCollectorAction_METRICS_COLLECTOR_ACTION_INSTALL,
		Image:              "victoriametrics/vmagent:v1.149.0",
		ImagePullPolicy:    "IfNotPresent",
		ScrapeInterval:     "30s",
		BufferSize:         "100Mi",
		KubeletMetricsPort: 10250,
	}
	// The real render path, so the Pod runs exactly the arguments and mounts a
	// production install ships. The documented order is kept: no manual
	// /-/reload, no Pod deletion.
	deployment, err := renderCollectorDeployment(
		namespace,
		"https://127.0.0.1:1/api/v1/write",
		observability.CollectorLabels(),
		request,
		collectorTLSMaterial{},
	)
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      observability.CollectorName,
			Namespace: namespace,
			Labels:    observability.CollectorLabels(),
		},
		Spec: deployment.Spec.Template.Spec,
	}
	if _, err := client.CoreV1().Pods(namespace).Create(
		ctx, pod, metav1.CreateOptions{},
	); err != nil {
		t.Fatal(err)
	}
	waitForLiveCollectorReady(ctx, t, client, namespace)

	uid := liveCollectorUID(ctx, t, client, namespace)
	started := liveCollectorStartedAt(ctx, t, client, namespace)
	initialReloads := liveCollectorMetric(t, ctx, client, namespace,
		"vm_promscrape_config_reloads_total")

	initial, err := liveCollectorEndpoint(ctx, client, namespace, "config")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(initial, "baseline-self") {
		t.Fatalf("collector did not start from the mounted config:\n%s", initial)
	}

	// Only the ConfigMap changes. The extra labels mirror the reported case:
	// the new job names the exporter's own Namespace and Pod.
	updated := `global:
  scrape_interval: 30s
scrape_configs:
  - job_name: dcgm-exporter
    static_configs:
      - targets: ['127.0.0.1:8429']
    relabel_configs:
      - target_label: exporter_namespace
        replacement: yce-system
      - target_label: exporter_pod
        replacement: dcgm-exporter-synthetic
`
	reloadStart := time.Now()
	if err := updateCollectorReloadConfigMap(ctx, client, namespace, updated); err != nil {
		t.Fatal(err)
	}
	reloaded := waitForCollectorConfig(ctx, t, client, namespace, func(body string) bool {
		return strings.Contains(body, "dcgm-exporter") &&
			strings.Contains(body, "exporter_namespace") &&
			strings.Contains(body, "exporter_pod")
	})
	reloadLatency := time.Since(reloadStart)
	if strings.Contains(reloaded, "baseline-self") {
		t.Fatal("the collector kept the replaced job alongside the new one")
	}
	if got := liveCollectorUID(ctx, t, client, namespace); got != uid {
		t.Fatalf("collector Pod was replaced: uid %s, want %s", got, uid)
	}
	if got := liveCollectorStartedAt(ctx, t, client, namespace); got != started {
		t.Fatalf("collector container restarted: startedAt %s, want %s", got, started)
	}
	afterReload := liveCollectorMetric(t, ctx, client, namespace,
		"vm_promscrape_config_reloads_total")
	initialCount := liveCollectorCount(t, initialReloads)
	afterCount := liveCollectorCount(t, afterReload)
	if afterCount <= initialCount {
		t.Fatalf("config reload counter did not increase: %s -> %s", initialReloads, afterReload)
	}
	if got := liveCollectorMetric(t, ctx, client, namespace,
		"vm_promscrape_config_last_reload_successful"); got != "1" {
		t.Fatalf("last reload successful = %q", got)
	}

	// A configuration that does not parse must leave the previous valid one
	// running rather than blanking collection.
	if err := updateCollectorReloadConfigMap(ctx, client, namespace,
		"global:\n  scrape_interval: 30s\nscrape_configs: [\n"); err != nil {
		t.Fatal(err)
	}
	invalidStart := time.Now()
	waitForCollectorMetric(ctx, t, client, namespace,
		"vm_promscrape_config_last_reload_successful", "0")
	invalidLatency := time.Since(invalidStart)
	kept, err := liveCollectorEndpoint(ctx, client, namespace, "config")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(kept, "dcgm-exporter") {
		t.Fatalf("invalid config replaced the valid one:\n%s", kept)
	}
	if got := liveCollectorUID(ctx, t, client, namespace); got != uid {
		t.Fatalf("invalid config replaced the Pod: uid %s, want %s", got, uid)
	}

	// Restoring the valid configuration recovers without another install.
	recoverStart := time.Now()
	if err := updateCollectorReloadConfigMap(ctx, client, namespace, updated); err != nil {
		t.Fatal(err)
	}
	waitForCollectorMetric(ctx, t, client, namespace,
		"vm_promscrape_config_last_reload_successful", "1")
	recovered, err := liveCollectorEndpoint(ctx, client, namespace, "config")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(recovered, "dcgm-exporter") {
		t.Fatalf("recovery did not restore the valid config:\n%s", recovered)
	}
	recoverLatency := time.Since(recoverStart)

	// An unchanged file is not a reason to reload, whatever the projected
	// volume does with it.
	settled := liveCollectorCount(t, liveCollectorMetric(
		t, ctx, client, namespace, "vm_promscrape_config_reloads_total",
	))
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-time.After(45 * time.Second):
	}
	unchanged := liveCollectorCount(t, liveCollectorMetric(
		t, ctx, client, namespace, "vm_promscrape_config_reloads_total",
	))
	if unchanged != settled {
		t.Fatalf("an unchanged config caused %d extra reloads", unchanged-settled)
	}
	if got := liveCollectorUID(ctx, t, client, namespace); got != uid {
		t.Fatalf("collector Pod changed during the observation: uid %s, want %s", got, uid)
	}

	summary := fmt.Sprintf(
		"namespace=%s pod_uid=%s started_at=%s initial_reloads=%d reload_latency=%s "+
			"invalid_detected_after=%s recovery_latency=%s reloads_after_recovery=%d "+
			"reloads_after_unchanged_window=%d",
		namespace, uid, started, initialCount, reloadLatency.Round(time.Second),
		invalidLatency.Round(time.Second), recoverLatency.Round(time.Second),
		afterCount, unchanged,
	)
	t.Log(summary)
	if path := os.Getenv("YCE_LIVE_METRICS_RELOAD_EVIDENCE"); path != "" {
		if err := os.WriteFile(path, []byte(summary+"\n"), 0o600); err != nil {
			t.Errorf("write evidence file: %v", err)
		}
	}
}

func collectorReloadConfigMap(namespace string, scrapeConfig string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      observability.CollectorConfigMapName,
			Namespace: namespace,
			Labels:    observability.CollectorLabels(),
		},
		Data: map[string]string{observability.CollectorConfigKey: scrapeConfig},
	}
}

func updateCollectorReloadConfigMap(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	scrapeConfig string,
) error {
	configMap, err := client.CoreV1().ConfigMaps(namespace).Get(
		ctx, observability.CollectorConfigMapName, metav1.GetOptions{},
	)
	if err != nil {
		return err
	}
	configMap.Data[observability.CollectorConfigKey] = scrapeConfig
	_, err = client.CoreV1().ConfigMaps(namespace).Update(ctx, configMap, metav1.UpdateOptions{})
	return err
}

func waitForLiveCollectorReady(
	ctx context.Context,
	t *testing.T,
	client kubernetes.Interface,
	namespace string,
) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		pod, err := client.CoreV1().Pods(namespace).Get(
			ctx, observability.CollectorName, metav1.GetOptions{},
		)
		if err == nil && pod.Status.Phase == corev1.PodRunning {
			for _, status := range pod.Status.ContainerStatuses {
				if status.Ready {
					return
				}
			}
		}
		if time.Now().After(deadline) {
			details := ""
			if pod != nil {
				details = fmt.Sprintf(" phase=%s", pod.Status.Phase)
			}
			t.Fatalf("collector Pod never became ready:%s err=%v", details, err)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

func liveCollectorUID(
	ctx context.Context,
	t *testing.T,
	client kubernetes.Interface,
	namespace string,
) string {
	t.Helper()
	pod, err := client.CoreV1().Pods(namespace).Get(
		ctx, observability.CollectorName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	return string(pod.UID)
}

func liveCollectorStartedAt(
	ctx context.Context,
	t *testing.T,
	client kubernetes.Interface,
	namespace string,
) string {
	t.Helper()
	pod, err := client.CoreV1().Pods(namespace).Get(
		ctx, observability.CollectorName, metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == observability.CollectorContainerName &&
			status.State.Running != nil {
			return status.State.Running.StartedAt.UTC().Format(time.RFC3339)
		}
	}
	t.Fatal("collector container is not running")
	return ""
}

// liveCollectorEndpoint reads the collector's own HTTP endpoint through the
// API server pod proxy. Nothing else in the Namespace is exposed, and the Pod
// has no Service.
func liveCollectorEndpoint(
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	path string,
) (string, error) {
	raw, err := client.CoreV1().RESTClient().Get().
		Namespace(namespace).
		Resource("pods").
		Name(observability.CollectorName + ":8429").
		SubResource("proxy").
		Suffix(path).
		DoRaw(ctx)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func liveCollectorMetric(
	t *testing.T,
	ctx context.Context,
	client kubernetes.Interface,
	namespace string,
	name string,
) string {
	t.Helper()
	body, err := liveCollectorEndpoint(ctx, client, namespace, "metrics")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(body, "\n") {
		if value, ok := strings.CutPrefix(line, name+" "); ok {
			return strings.TrimSpace(value)
		}
	}
	t.Fatalf("%s is not exported by the collector", name)
	return ""
}

func liveCollectorCount(t *testing.T, value string) int {
	t.Helper()
	count, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		t.Fatalf("reload counter %q: %v", value, err)
	}
	return count
}

func waitForCollectorConfig(
	ctx context.Context,
	t *testing.T,
	client kubernetes.Interface,
	namespace string,
	want func(string) bool,
) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	var last string
	for {
		body, err := liveCollectorEndpoint(ctx, client, namespace, "config")
		if err == nil {
			last = body
			if want(body) {
				return body
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("collector did not load the new config within 3m (err=%v):\n%s", err, last)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}

func waitForCollectorMetric(
	ctx context.Context,
	t *testing.T,
	client kubernetes.Interface,
	namespace string,
	name string,
	want string,
) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	last := ""
	for {
		value := liveCollectorMetric(t, ctx, client, namespace, name)
		if value == want {
			return
		}
		last = value
		if time.Now().After(deadline) {
			t.Fatalf("%s = %q, want %q within 3m", name, last, want)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(2 * time.Second):
		}
	}
}
