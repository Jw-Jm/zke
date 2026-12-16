package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	agentv1 "yce/api/agent/v1"
	"yce/pkg/shared/observability"
)

// TestLiveKubeletTLSVerification observes the collector actually scraping the
// Cluster's kubelet over verified TLS. Unit tests prove the handshake rules
// against a local server; only a real kubelet proves the rendered job reaches
// the Node and that a certificate the Cluster did not issue leaves just this
// source down.
//
// It needs a Cluster whose kubelet serving certificate is signed by the CA in
// YCE_LIVE_KUBELET_TLS_CA_FILE. YCE_LIVE_KUBELET_TLS_EXPECT selects the case:
// "up" (trusted CA, matching SAN), "down-san" (same CA, certificate for another
// name), "down-ca" (unrelated CA) or "unavailable" (no CA ConfigMap at all).
// In the failure cases a managed exporter is installed too, and must stay up:
// the failure may not take the pipeline with it.
//
//	KUBECONFIG=/tmp/kind/kubeconfig YCE_LIVE_KUBELET_TLS_E2E=1 \
//	YCE_LIVE_KUBELET_TLS_CA_FILE=/tmp/kind/ca.crt \
//	YCE_LIVE_KUBELET_TLS_EXPECT=up go test ./pkg/agent -run LiveKubeletTLS
func TestLiveKubeletTLSVerification(t *testing.T) {
	if os.Getenv("YCE_LIVE_KUBELET_TLS_E2E") != "1" {
		t.Skip("set YCE_LIVE_KUBELET_TLS_E2E=1 with an explicit KUBECONFIG")
	}
	caFile := os.Getenv("YCE_LIVE_KUBELET_TLS_CA_FILE")
	expect := os.Getenv("YCE_LIVE_KUBELET_TLS_EXPECT")
	if expect == "" {
		expect = "up"
	}
	if expect != "up" && expect != "down-san" && expect != "down-ca" && expect != "unavailable" {
		t.Fatalf("unknown YCE_LIVE_KUBELET_TLS_EXPECT %q", expect)
	}
	var caPEM []byte
	if expect != "unavailable" {
		var err error
		caPEM, err = os.ReadFile(caFile)
		if err != nil {
			t.Fatalf("read kubelet CA: %v", err)
		}
	}

	config, err := loadKubernetesConfig("")
	if err != nil {
		t.Fatal(err)
	}
	config.Timeout = 30 * time.Second
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	for _, name := range []string{observability.CollectorName, observability.KubeStateName} {
		if _, err := client.RbacV1().ClusterRoles().Get(ctx, name, metav1.GetOptions{}); err == nil {
			t.Skip("a metrics collector is already installed in this cluster")
		} else if !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
	}

	namespace := "yce-kubelet-tls-e2e-" + strconv.FormatInt(time.Now().UTC().UnixNano(), 36)
	if _, err := client.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: namespace},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancelCleanup := context.WithTimeout(context.Background(), time.Minute)
		defer cancelCleanup()
		_ = client.CoreV1().Namespaces().Delete(cleanup, namespace, metav1.DeleteOptions{})
		for _, name := range []string{observability.CollectorName, observability.KubeStateName} {
			_ = client.RbacV1().ClusterRoleBindings().Delete(cleanup, name, metav1.DeleteOptions{})
			_ = client.RbacV1().ClusterRoles().Delete(cleanup, name, metav1.DeleteOptions{})
		}
	})
	if _, _, err := ensureMetricsIngestCertificate(ctx, client, namespace, ""); err != nil {
		t.Fatal(err)
	}
	if expect != "unavailable" {
		if _, err := client.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: kubeletTrustConfigMapName, Namespace: namespace},
			Data:       map[string]string{kubeletTrustCAKey: string(caPEM)},
		}, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	handler := newKubernetesMetricsCollectorHandler(client, collectorPlacement{
		Namespace:     namespace,
		AdvertisedURL: "https://host.docker.internal:8429",
	}, newMetricsIngestTokens(client, namespace))
	response, err := handler(ctx, &agentv1.MetricsCollectorRequest{
		Action:             agentv1.MetricsCollectorAction_METRICS_COLLECTOR_ACTION_INSTALL,
		Image:              "victoriametrics/vmagent:v1.149.0",
		ImagePullPolicy:    "IfNotPresent",
		ScrapeInterval:     "5s",
		BufferSize:         "512Mi",
		KubeletMetricsPort: 10250,
		// One managed exporter stays in the install so a kubelet failure is
		// shown to be scoped to that source.
		KubeStateMetrics: &agentv1.MetricsCollectorComponent{
			Image:           "registry.k8s.io/kube-state-metrics/kube-state-metrics:v2.19.1",
			ImagePullPolicy: "IfNotPresent",
			CpuRequest:      "20m",
			MemoryRequest:   "128Mi",
		},
	})
	if err != nil || response.GetResult() != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatalf("install = %+v, %v", response, err)
	}
	if err := waitForReady(ctx, t, "collector", func() (int32, int32, error) {
		deployment, err := client.AppsV1().Deployments(namespace).Get(
			ctx, observability.CollectorName, metav1.GetOptions{})
		if err != nil {
			return 0, 0, err
		}
		return deployment.Status.ReadyReplicas, deployment.Status.Replicas, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := waitForReady(ctx, t, "kube-state-metrics", func() (int32, int32, error) {
		deployment, err := client.AppsV1().Deployments(namespace).Get(
			ctx, observability.KubeStateName, metav1.GetOptions{})
		if err != nil {
			return 0, 0, err
		}
		return deployment.Status.ReadyReplicas, deployment.Status.Replicas, nil
	}); err != nil {
		t.Fatal(err)
	}

	if expect == "unavailable" {
		configMap, err := client.CoreV1().ConfigMaps(namespace).Get(
			ctx, observability.CollectorConfigMapName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		scrapeConfig := configMap.Data[observability.CollectorConfigKey]
		if strings.Contains(scrapeConfig, "job_name: kubelet") {
			t.Fatalf("kubelet jobs were rendered without trust material:\n%s", scrapeConfig)
		}
		if configMap.Annotations["yce.io/kubelet-metrics-unavailable-reason"] !=
			kubeletTrustUnavailableReason {
			t.Fatalf("kubelet source is not marked unavailable: %v", configMap.Annotations)
		}
		deadline := time.Now().Add(2 * time.Minute)
		for {
			targets, err := readCollectorTargets(ctx, config, client, namespace)
			if err != nil {
				t.Fatal(err)
			}
			for _, target := range targets {
				if target.Labels["job"] == "kube-state-metrics" && target.Health == "up" {
					t.Log("unavailable: kubelet jobs absent, managed exporter up")
					return
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("the managed exporter did not stay up while the kubelet source was unavailable")
			}
			time.Sleep(3 * time.Second)
		}
	}

	labels := make([]string, 0, len(kubeletScrapeJobs))
	for _, job := range kubeletScrapeJobs {
		labels = append(labels, job.name)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for {
		targets, err := readCollectorTargets(ctx, config, client, namespace)
		if err != nil {
			t.Fatal(err)
		}
		state := map[string]collectorTarget{}
		for _, target := range targets {
			state[target.Labels["job"]] = target
		}
		done, detail := targetsMatchExpectation(state, labels, expect)
		if done {
			t.Logf("%s: %s", expect, detail)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s not reached: %s", expect, detail)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(3 * time.Second):
		}
	}
}

type collectorTarget struct {
	Labels             map[string]string `json:"labels"`
	Health             string            `json:"health"`
	LastError          string            `json:"lastError"`
	LastSamplesScraped int               `json:"lastSamplesScraped"`
}

// targetsMatchExpectation reports whether every target has converged. The
// kubelet jobs must agree; the managed exporter must be up in every case.
func targetsMatchExpectation(
	state map[string]collectorTarget,
	kubeletJobs []string,
	expect string,
) (bool, string) {
	var details []string
	for _, job := range kubeletJobs {
		target, ok := state[job]
		if !ok {
			return false, "kubelet job " + job + " has no target"
		}
		details = append(details, job+"="+target.Health+":"+target.LastError)
		switch expect {
		case "up":
			if target.Health != "up" || target.LastSamplesScraped == 0 {
				return false, strings.Join(details, "; ")
			}
		case "down-san", "down-ca":
			if target.Health != "down" || target.LastError == "" {
				return false, strings.Join(details, "; ")
			}
			if !strings.Contains(target.LastError, "x509") &&
				!strings.Contains(target.LastError, "certificate") {
				return false, "the scrape failed for an unexpected reason: " + target.LastError
			}
		}
	}
	exporter, ok := state["kube-state-metrics"]
	if !ok {
		return false, "the managed exporter has no target"
	}
	if exporter.Health != "up" {
		return false, "the managed exporter is down: " + exporter.LastError
	}
	return true, strings.Join(details, "; ")
}

func readCollectorTargets(
	ctx context.Context,
	config *rest.Config,
	client kubernetes.Interface,
	namespace string,
) ([]collectorTarget, error) {
	pods, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "app.kubernetes.io/name=" + observability.CollectorName,
	})
	if err != nil {
		return nil, err
	}
	if len(pods.Items) == 0 {
		return nil, nil
	}
	request := client.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(pods.Items[0].Name).
		Namespace(namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Command: []string{"wget", "-qO-", "http://127.0.0.1:8429/api/v1/targets"},
			Stdout:  true,
			Stderr:  true,
		}, scheme.ParameterCodec)
	executor, err := remotecommand.NewSPDYExecutor(config, "POST", request.URL())
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	if err := executor.StreamWithContext(ctx, remotecommand.StreamOptions{
		Stdout: &stdout,
		Stderr: &stderr,
	}); err != nil {
		return nil, err
	}
	var response struct {
		Data struct {
			ActiveTargets []collectorTarget `json:"activeTargets"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
		return nil, err
	}
	return response.Data.ActiveTargets, nil
}
