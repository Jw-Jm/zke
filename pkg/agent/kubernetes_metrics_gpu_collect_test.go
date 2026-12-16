package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestGPUCollectorRelabelAgainstVMagent runs the GPU scrape job the Agent
// really renders through vmagent and a synthetic exporter. Nothing here is
// injected after relabelling: vmagent discovers the target, applies the job's
// own relabel rules, scrapes the synthetic /metrics and writes what survives to
// a disposable VictoriaMetrics.
//
// It exists because the storage fixtures can only prove the queries read the
// labels the fixture wrote. They cannot prove the scrape keeps the workload's
// own namespace/pod labels rather than the exporter target's, nor that two
// Pods sharing a name in different Namespaces stay apart. That is a property of
// the rendered relabel configuration, so the configuration is what this test
// runs.
//
// No real GPU or Cluster is involved. YCE_TEST_METRICS_STORAGE_URL must point
// at a disposable VictoriaMetrics; YCE_TEST_DOCKER_CONTEXT optionally names the
// Docker context that carries the repository's pinned vmagent image.
func TestGPUCollectorRelabelAgainstVMagent(t *testing.T) {
	base := strings.TrimRight(os.Getenv("YCE_TEST_METRICS_STORAGE_URL"), "/")
	if base == "" {
		if os.Getenv("YCE_REQUIRE_METRICS_STORAGE") == "1" {
			t.Fatal("YCE_TEST_METRICS_STORAGE_URL is required by the metrics catalogue gate")
		}
		t.Skip("YCE_TEST_METRICS_STORAGE_URL is not configured")
	}
	if err := ensureLoopback(base); err != nil {
		t.Fatal(err)
	}

	exporter := httptestMetrics(t, `
DCGM_FI_DEV_GPU_UTIL{namespace="tenant-a",pod="probe-pod",gpu="0"} 50
DCGM_FI_DEV_GPU_UTIL{namespace="tenant-b",pod="probe-pod",gpu="1"} 75
DCGM_FI_DEV_GPU_UTIL{gpu="2"} 90
DCGM_FI_DEV_FB_USED{namespace="tenant-a",pod="probe-pod",gpu="0"} 4096
`)
	port := exporter.Addr().(*net.TCPAddr).Port
	probe := fmt.Sprintf("gate-%d", time.Now().UnixNano())
	scrapeConfig := gpuScrapeConfigForTest(t, port, probe)

	// The outer gate passes a unique run ID so it can remove this test's
	// vmagent and temporary directory even when an interrupt skips Go cleanup.
	runID := strings.TrimSpace(os.Getenv("YCE_METRICS_GATE_RUN_ID"))
	validRunID := regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	if runID != "" && !validRunID.MatchString(runID) {
		t.Fatalf("invalid YCE_METRICS_GATE_RUN_ID %q", runID)
	}
	var directory string
	if runID != "" {
		directory = filepath.Join(os.TempDir(), "yce-metrics-gate-vmagent-"+runID)
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatalf("create gate-scoped temporary directory: %v", err)
		}
		t.Cleanup(func() {
			_ = os.RemoveAll(directory)
		})
	} else {
		directory = t.TempDir()
	}
	configPath := filepath.Join(directory, "scrape.yaml")
	if err := os.WriteFile(configPath, []byte(scrapeConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	vmagentPort := freePort(t)
	name := fmt.Sprintf("yce-gpu-relabel-%d-%d", os.Getpid(), time.Now().UnixNano())
	if runID != "" {
		name = "yce-gpu-relabel-" + runID
	}
	docker := dockerCommand()
	runArgs := append([]string{}, docker[1:]...)
	runArgs = append(runArgs, "run", "-d", "--name", name, "--network", "host")
	if runID != "" {
		runArgs = append(runArgs, "--label", "yce.metrics.gate.run-id="+runID)
	}
	runArgs = append(runArgs,
		"-v", configPath+":/etc/yce/scrape.yaml:ro",
		"victoriametrics/vmagent:v1.149.0",
		"-promscrape.config=/etc/yce/scrape.yaml",
		"-remoteWrite.url="+base+"/api/v1/write",
		fmt.Sprintf("-httpListenAddr=127.0.0.1:%d", vmagentPort),
	)
	run := exec.Command(docker[0], runArgs...)
	if output, err := run.CombinedOutput(); err != nil {
		t.Fatalf("start vmagent: %v\n%s", err, output)
	}
	t.Cleanup(func() {
		_ = exec.Command(docker[0], append(docker[1:], "rm", "-f", name)...).Run()
	})

	query := func(expression string) []gpuSeries {
		t.Helper()
		deadline := time.Now().Add(90 * time.Second)
		for {
			series, err := queryStorage(base, expression)
			if err == nil && len(series) > 0 {
				return series
			}
			if time.Now().After(deadline) {
				logs, _ := exec.Command(docker[0], append(docker[1:], "logs", name)...).CombinedOutput()
				t.Fatalf("query %q never returned data: %v\nvmagent log:\n%s",
					expression, err, logs)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}

	// The exporter's own target labels must not become the workload identity,
	// and the same Pod name in two Namespaces must stay two series.
	devices := query(fmt.Sprintf(`DCGM_FI_DEV_GPU_UTIL{job="dcgm-exporter",gate_probe=%q}`, probe))
	if len(devices) != 3 {
		t.Fatalf("stored %d GPU series, want the three devices: %+v", len(devices), devices)
	}
	seen := map[string]string{}
	for _, series := range devices {
		if series.Metric["exporter_namespace"] != "gpu-operator" ||
			series.Metric["exporter_pod"] != "dcgm-exporter-1" {
			t.Errorf("device %s lost the exporter identity: %+v",
				series.Metric["gpu"], series.Metric)
		}
		if _, present := series.Metric["exported_namespace"]; present {
			t.Errorf("device %s has exported_namespace: %+v", series.Metric["gpu"], series.Metric)
		}
		if _, present := series.Metric["exported_pod"]; present {
			t.Errorf("device %s has exported_pod: %+v", series.Metric["gpu"], series.Metric)
		}
		switch series.Metric["gpu"] {
		case "0", "1":
			if series.Metric["pod"] != "probe-pod" || series.Metric["namespace"] == "" {
				t.Errorf("device %s lost the workload identity: %+v",
					series.Metric["gpu"], series.Metric)
				continue
			}
			seen[series.Metric["namespace"]] = series.Metric["gpu"]
		case "2":
			if series.Metric["pod"] != "" || series.Metric["namespace"] != "" {
				t.Errorf("unbound device was assigned a workload: %+v", series.Metric)
			}
		default:
			t.Errorf("unexpected device %q: %+v", series.Metric["gpu"], series.Metric)
		}
	}
	if seen["tenant-a"] != "0" || seen["tenant-b"] != "1" {
		t.Fatalf("the same Pod name in two Namespaces was not kept apart: %v", seen)
	}

	// A target whose discovery label does not match the job's keep rule must
	// not be scraped at all. One up series is the surviving target; two would
	// mean the keep rule was bypassed when the config was rendered.
	targets := query(fmt.Sprintf(`up{job="dcgm-exporter",gate_probe=%q}`, probe))
	if len(targets) != 1 {
		t.Fatalf("dcgm-exporter has %d scrape targets, want only the matching Pod: %+v",
			len(targets), targets)
	}
}

// gpuScrapeConfigForTest takes the dcgm-exporter job from the production
// renderer and replaces only its Kubernetes service discovery with two static
// targets. Every relabel rule, port rewrite and label mapping stays exactly as
// the Agent ships it; the synthetic exporter cannot be a real Pod, so its
// discovery metadata is supplied through file-style target labels instead.
func gpuScrapeConfigForTest(t *testing.T, port int, probe string) string {
	t.Helper()
	platform := renderPlatformScrapeJobs()
	start := strings.Index(platform, "  - job_name: dcgm-exporter\n")
	if start < 0 {
		t.Fatal("the rendered platform jobs have no dcgm-exporter job")
	}
	job := platform[start:]
	discovery := "    kubernetes_sd_configs:\n      - role: pod\n"
	if !strings.Contains(job, discovery) {
		t.Fatal("the dcgm-exporter job no longer uses pod discovery")
	}
	targets := fmt.Sprintf(`    static_configs:
      - targets: ['127.0.0.1:%d']
        labels:
          __meta_kubernetes_namespace: "gpu-operator"
          __meta_kubernetes_pod_name: "dcgm-exporter-1"
          __meta_kubernetes_pod_ip: "127.0.0.1"
          __meta_kubernetes_pod_node_name: "probe-node"
          __meta_kubernetes_pod_label_app: "nvidia-dcgm-exporter"
          gate_probe: "%s"
      - targets: ['127.0.0.1:%d']
        labels:
          __meta_kubernetes_namespace: "gpu-operator"
          __meta_kubernetes_pod_name: "other-pod"
          __meta_kubernetes_pod_ip: "127.0.0.1"
          __meta_kubernetes_pod_node_name: "probe-node"
          __meta_kubernetes_pod_label_app: "not-a-dcgm-exporter"
          gate_probe: "%s"
`, port, probe, port, probe)
	job = strings.Replace(job, discovery, targets, 1)
	// The exporter listens on 9400 in a Cluster; the synthetic one listens on
	// the test's port.
	job = strings.Replace(job, "replacement: $1:9400", fmt.Sprintf("replacement: $1:%d", port), 1)
	if !strings.Contains(job, "target_label: exporter_namespace") ||
		!strings.Contains(job, "target_label: exporter_pod") {
		t.Fatal("the dcgm-exporter job no longer keeps the exporter identity separate")
	}
	if strings.Contains(job, "target_label: namespace\n") ||
		strings.Contains(job, "target_label: pod\n") {
		t.Fatal("the dcgm-exporter job overwrites the workload namespace/pod labels")
	}
	return "global:\n  scrape_interval: 2s\nscrape_configs:\n" + job
}

func httptestMetrics(t *testing.T, body string) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.Header().Set("Content-Type", "text/plain; version=0.0.4")
			_, _ = io.WriteString(writer, strings.TrimSpace(body)+"\n")
		}),
	}
	go func() {
		_ = server.Serve(listener)
	}()
	t.Cleanup(func() {
		_ = server.Close()
	})
	return listener
}

func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	return port
}

func ensureLoopback(base string) error {
	parsed, err := url.Parse(base)
	if err != nil {
		return err
	}
	switch parsed.Hostname() {
	case "127.0.0.1", "localhost", "::1":
		return nil
	default:
		return fmt.Errorf("YCE_TEST_METRICS_STORAGE_URL must be a loopback disposable store, got %q", parsed.Hostname())
	}
}

func dockerCommand() []string {
	if context := strings.TrimSpace(os.Getenv("YCE_TEST_DOCKER_CONTEXT")); context != "" {
		return []string{"docker", "--context", context}
	}
	return []string{"docker"}
}

type gpuSeries struct {
	Metric map[string]string `json:"metric"`
	Value  []json.RawMessage `json:"value"`
}

func queryStorage(base, expression string) ([]gpuSeries, error) {
	endpoint := base + "/prometheus/api/v1/query?query=" + url.QueryEscape(expression)
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Get(endpoint)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("query status %d", response.StatusCode)
	}
	var payload struct {
		Status string `json:"status"`
		Data   struct {
			Result []gpuSeries `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return nil, err
	}
	if payload.Status != "success" {
		return nil, fmt.Errorf("query status %q", payload.Status)
	}
	return payload.Data.Result, nil
}
