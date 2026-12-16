package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "yce/api/agent/v1"
	"yce/pkg/server/agentconn"
	"yce/pkg/server/metricsingest"
)

// TestLiveMetricsReloadWindow runs the locked vmagent and VictoriaMetrics
// images on OrbStack Docker, scrapes synthetic targets through the Server
// metricsingest.Gateway, and changes scrape_interval 30s -> 25s -> 30s through
// the same file-check reload mechanism production uses. It runs the scenario
// once with the old behaviour (no scrape alignment, stale markers forwarded
// immediately) and once with the production path, so the false query window is
// demonstrated and then shown closed without hidden manual reloads or Pod
// restarts.
//
//	YCE_LIVE_METRICS_RELOAD_WINDOW_E2E=1 go test ./pkg/agent -run LiveMetricsReloadWindow -timeout 30m -v
//
// YCE_LIVE_METRICS_RELOAD_WINDOW_MODE selects after (default), before or both.
// YCE_LIVE_METRICS_RELOAD_EVIDENCE names a JSON evidence file.
func TestLiveMetricsReloadWindow(t *testing.T) {
	if os.Getenv("YCE_LIVE_METRICS_RELOAD_WINDOW_E2E") != "1" {
		t.Skip("set YCE_LIVE_METRICS_RELOAD_WINDOW_E2E=1 to use OrbStack Docker")
	}
	contextName := os.Getenv("YCE_LIVE_DOCKER_CONTEXT")
	if contextName == "" {
		contextName = "orbstack"
	}
	mode := os.Getenv("YCE_LIVE_METRICS_RELOAD_WINDOW_MODE")
	if mode == "" {
		mode = "after"
	}
	var modes []string
	switch mode {
	case "after":
		modes = []string{"after"}
	case "before":
		modes = []string{"before"}
	case "both":
		modes = []string{"before", "after"}
	default:
		t.Fatalf("unknown YCE_LIVE_METRICS_RELOAD_WINDOW_MODE=%q", mode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()
	runID, err := randomRunID()
	if err != nil {
		t.Fatal(err)
	}
	runner := dockerRunner{context: contextName}
	if out, err := runner.run(ctx, "version", "--format", "{{.Server.Version}}"); err != nil {
		t.Fatalf("docker context %q is unavailable: %v: %s", contextName, err, out)
	}
	var allEvidence []reloadModeEvidence
	var scenarioErrors []string
	for _, current := range modes {
		evidence, err := runReloadWindowScenario(ctx, t, runner, runID+"-"+current, current)
		allEvidence = append(allEvidence, evidence)
		if err != nil {
			scenarioErrors = append(scenarioErrors, fmt.Sprintf("mode %s: %v", current, err))
		}
	}
	payload, err := json.MarshalIndent(allEvidence, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if path := os.Getenv("YCE_LIVE_METRICS_RELOAD_EVIDENCE"); path != "" {
		if err := os.WriteFile(path, append(payload, '\n'), 0o600); err != nil {
			t.Fatalf("write evidence: %v", err)
		}
		t.Logf("evidence=%s", path)
	}
	for _, evidence := range allEvidence {
		t.Logf(
			"mode=%s reloads=%v instant_violations=%d range_missing=%d max_raw_gap_ms=%d stale_in_reload=%d cleanup=%v",
			evidence.Mode, evidence.IntervalSequence, len(evidence.Poll.Violations),
			evidence.RangeReplay.MissingPoints, evidence.Raw.MaxGapMS,
			evidence.Raw.StaleMarkersDuringReload, evidence.CleanupVerified,
		)
	}
	if len(scenarioErrors) > 0 {
		t.Fatal(strings.Join(scenarioErrors, "; "))
	}
}

type dockerRunner struct{ context string }

func (runner dockerRunner) run(ctx context.Context, args ...string) (string, error) {
	full := append([]string{"--context", runner.context}, args...)
	command := exec.CommandContext(ctx, "docker", full...)
	out, err := command.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func randomRunID() (string, error) {
	raw := make([]byte, 6)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

func freeReloadPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

type exporterState struct {
	fail     bool
	business bool
}

var explicitResourceContainers = []string{"app-0", "app-1", "app-2", "app-3"}
var explicitResourceMetrics = []string{
	"container_cpu_usage_seconds_total",
	"container_memory_working_set_bytes",
}

type syntheticExporter struct {
	mu             sync.Mutex
	states         map[string]exporterState
	values         map[string]float64
	resourceSeq    int
	resourceFail   bool
	resourceHidden map[int]bool
}

func newSyntheticExporter(targets []string) *syntheticExporter {
	exporter := &syntheticExporter{
		states:         map[string]exporterState{},
		values:         map[string]float64{},
		resourceHidden: map[int]bool{},
	}
	for index, target := range targets {
		exporter.states[target] = exporterState{business: true}
		exporter.values[target] = float64(7 + 4*index)
	}
	return exporter
}

func (exporter *syntheticExporter) set(target string, mutate func(*exporterState)) {
	exporter.mu.Lock()
	defer exporter.mu.Unlock()
	state := exporter.states[target]
	mutate(&state)
	exporter.states[target] = state
}

func (exporter *syntheticExporter) setResourceFail(fail bool) {
	exporter.mu.Lock()
	defer exporter.mu.Unlock()
	exporter.resourceFail = fail
}

func (exporter *syntheticExporter) setResourceHidden(index int, hidden bool) {
	exporter.mu.Lock()
	defer exporter.mu.Unlock()
	if hidden {
		exporter.resourceHidden[index] = true
	} else {
		delete(exporter.resourceHidden, index)
	}
}

func (exporter *syntheticExporter) serveResource(writer http.ResponseWriter) {
	exporter.mu.Lock()
	if exporter.resourceFail {
		exporter.mu.Unlock()
		http.Error(writer, "synthetic resource failure", http.StatusInternalServerError)
		return
	}
	exporter.resourceSeq++
	sequence := exporter.resourceSeq
	hidden := make(map[int]bool, len(exporter.resourceHidden))
	for index, value := range exporter.resourceHidden {
		hidden[index] = value
	}
	exporter.mu.Unlock()

	// Match kubelet /metrics/resource: explicit per-series timestamps during
	// the scrape and a body whose line order changes between scrapes. The
	// order change makes vmagent keep the latest scrape body for reload stale
	// markers, which is the real condition that stamps those markers with a
	// previous scrape's explicit timestamps.
	base := time.Now().UnixMilli()
	var lines []string
	for index, container := range explicitResourceContainers {
		if hidden[index] {
			continue
		}
		timestamp := base + int64(index)
		labels := fmt.Sprintf(
			`node="synthetic-node",pod="pod-%d",container="%s"`,
			index, container,
		)
		cpu := float64(sequence*100 + index)
		memory := float64(1024*1024*(sequence+index+1)) + float64(index)
		lines = append(lines,
			fmt.Sprintf("%s{%s} %g %d", explicitResourceMetrics[0], labels, cpu, timestamp),
			fmt.Sprintf("%s{%s} %g %d", explicitResourceMetrics[1], labels, memory, timestamp),
		)
	}
	if len(lines) > 0 {
		offset := sequence % len(lines)
		rotated := append(append([]string{}, lines[offset:]...), lines[:offset]...)
		lines = rotated
	}
	writer.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(writer, "# TYPE %s counter\n# TYPE %s gauge\n",
		explicitResourceMetrics[0], explicitResourceMetrics[1])
	for _, line := range lines {
		fmt.Fprintln(writer, line)
	}
}

func (exporter *syntheticExporter) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.URL.Path == "/metrics/resource" {
		exporter.serveResource(writer)
		return
	}
	target := strings.TrimPrefix(request.URL.Path, "/metrics/")
	exporter.mu.Lock()
	state, ok := exporter.states[target]
	value := exporter.values[target]
	exporter.mu.Unlock()
	if !ok {
		http.NotFound(writer, request)
		return
	}
	if state.fail {
		http.Error(writer, "synthetic failure", http.StatusInternalServerError)
		return
	}
	writer.Header().Set("Content-Type", "text/plain; version=0.0.4")
	if state.business {
		fmt.Fprintf(writer, "# TYPE yce_synthetic_business_value gauge\nyce_synthetic_business_value %g\n", value)
	} else {
		fmt.Fprint(writer, "# TYPE yce_synthetic_other_value gauge\nyce_synthetic_other_value 1\n")
	}
}

type ingestAdapter struct {
	gateway   *metricsingest.Gateway
	clusterID string
	mu        sync.Mutex
	accepted  int
	stale     int
	failed    int
}

func (adapter *ingestAdapter) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.URL.Path != "/api/v1/write" || request.Method != http.MethodPost {
		http.NotFound(writer, request)
		return
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, 32*1024*1024))
	if err != nil {
		http.Error(writer, "read failed", http.StatusBadRequest)
		return
	}
	outcome := adapter.gateway.IngestMetrics(
		request.Context(),
		agentconn.MetricsScope{
			TenantID:  "00000000-0000-0000-0000-000000000001",
			ProjectID: "00000000-0000-0000-0000-000000000002",
			ClusterID: adapter.clusterID,
		},
		bytes.NewReader(body),
		uint64(len(body)),
	)
	adapter.mu.Lock()
	switch outcome.Result {
	case agentv1.ResultCode_RESULT_CODE_OK:
		adapter.accepted++
	case agentv1.ResultCode_RESULT_CODE_RESOURCE_EXHAUSTED:
		adapter.failed++
		adapter.mu.Unlock()
		writer.WriteHeader(http.StatusTooManyRequests)
		return
	default:
		adapter.failed++
		adapter.mu.Unlock()
		http.Error(writer, outcome.Reason, http.StatusBadRequest)
		return
	}
	adapter.mu.Unlock()
	writer.WriteHeader(http.StatusNoContent)
}

func serveHostListener(t *testing.T, handler http.Handler) (int, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return listener.Addr().(*net.TCPAddr).Port, func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
	}
}

type syntheticResourceConfig struct {
	enabled         bool
	honorTimestamps bool
}

func kubeletResourceHonorTimestamps() bool {
	for _, job := range kubeletScrapeJobs {
		if job.name == "kubelet-resource" {
			return job.honorTimestamps
		}
	}
	panic("kubelet-resource scrape job is missing")
}

func syntheticScrapeConfig(
	port int,
	interval string,
	targets []string,
	aligned bool,
	include map[string]bool,
	resource syntheticResourceConfig,
) string {
	var builder strings.Builder
	if resource.enabled {
		fmt.Fprintf(&builder, `global:
  scrape_interval: %s
scrape_configs:
  - job_name: kubelet-resource
    scheme: http
    metrics_path: /metrics/resource
`, interval)
		if aligned {
			fmt.Fprintf(&builder, "    scrape_align_interval: %s\n", collectorScrapeAlignInterval)
		}
		fmt.Fprintf(&builder, `    honor_timestamps: %t
    static_configs:
      - targets: ['127.0.0.1:%d']
`, resource.honorTimestamps, port)
	} else {
		fmt.Fprintf(&builder, "global:\n  scrape_interval: %s\nscrape_configs:\n", interval)
	}
	for _, target := range targets {
		if include != nil && !include[target] {
			continue
		}
		fmt.Fprintf(&builder, `  - job_name: synthetic-%s
    scheme: http
    metrics_path: /metrics/%s
`, target, target)
		if aligned {
			fmt.Fprintf(&builder, "    scrape_align_interval: %s\n", collectorScrapeAlignInterval)
		}
		fmt.Fprintf(&builder, `    static_configs:
      - targets: ['127.0.0.1:%d']
        labels:
          target: %s
`, port, target)
	}
	return builder.String()
}

func writeConfigFile(path string, content string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func dockerContainerID(ctx context.Context, runner dockerRunner, name string) string {
	out, _ := runner.run(ctx, "inspect", "--format", "{{.Id}}|{{.State.StartedAt}}|{{.RestartCount}}", name)
	return out
}

type reloadModeEvidence struct {
	Mode               string                   `json:"mode"`
	ScrapeAlign        string                   `json:"scrape_align_interval"`
	StaleGrace         string                   `json:"stale_marker_grace"`
	StaleGraceMS       int64                    `json:"stale_marker_grace_ms"`
	IntervalSequence   []string                 `json:"interval_sequence"`
	Targets            []string                 `json:"targets"`
	Images             map[string]string        `json:"images"`
	Containers         map[string]string        `json:"containers"`
	ReloadObservations []reloadObservation      `json:"reload_observations"`
	Poll               pollEvidence             `json:"instant_poll"`
	RangeReplay        rangeReplayEvidence      `json:"range_replay"`
	Raw                rawEvidence              `json:"raw_samples"`
	Resource           explicitResourceEvidence `json:"explicit_resource"`
	Negatives          map[string]string        `json:"negative_checks,omitempty"`
	CleanupVerified    bool                     `json:"cleanup_verified"`
	Notes              []string                 `json:"notes"`
}

type explicitResourceEvidence struct {
	JobName                  string                       `json:"job_name"`
	HonorTimestamps          bool                         `json:"honor_timestamps"`
	MetricNames              []string                     `json:"metric_names"`
	Containers               []string                     `json:"containers"`
	Series                   []string                     `json:"series"`
	InstantPoll              pollEvidence                 `json:"instant_poll"`
	RangeReplay              rangeReplayEvidence          `json:"range_replay"`
	RawSamples               map[string]rawSeriesEvidence `json:"raw_samples"`
	StaleMarkersDuringReload int                          `json:"stale_markers_during_reload"`
}

type reloadObservation struct {
	Wall              time.Time `json:"wall"`
	ConfigInterval    string    `json:"config_interval"`
	Reloads           float64   `json:"reloads"`
	Errors            float64   `json:"reload_errors"`
	LastReloadSuccess float64   `json:"last_reload_success"`
	ContainerState    string    `json:"container_state"`
	TargetUpCount     int       `json:"targets_up"`
}

type pollEvidence struct {
	From       time.Time       `json:"from"`
	To         time.Time       `json:"to"`
	Samples    int             `json:"samples"`
	Violations []pollViolation `json:"violations"`
}

type pollViolation struct {
	Wall   time.Time `json:"wall"`
	Reason string    `json:"reason"`
}

type rangeReplayEvidence struct {
	Start             time.Time          `json:"start"`
	End               time.Time          `json:"end"`
	MissingPoints     int                `json:"missing_points"`
	PerSeries         map[string]int     `json:"missing_per_series"`
	MissingTimestamps map[string][]int64 `json:"missing_timestamps"`
}

type rawEvidence struct {
	Series                   map[string]rawSeriesEvidence `json:"series"`
	MaxGapMS                 int64                        `json:"max_gap_ms"`
	StaleMarkersDuringReload int                          `json:"stale_markers_during_reload"`
	StaleMarkersAll          int                          `json:"stale_markers_all"`
}

type rawSeriesEvidence struct {
	Samples          int     `json:"samples"`
	StaleMarkers     int     `json:"stale_markers"`
	MaxGapMS         int64   `json:"max_gap_ms"`
	FirstTimestampMS int64   `json:"first_timestamp_ms"`
	LastTimestampMS  int64   `json:"last_timestamp_ms"`
	MinValue         float64 `json:"min_value"`
	MaxValue         float64 `json:"max_value"`
}

type vmInstantSeries struct {
	Metric map[string]string `json:"metric"`
	Value  []json.RawMessage `json:"value"`
}

type vmMatrixSeries struct {
	Metric map[string]string   `json:"metric"`
	Values [][]json.RawMessage `json:"values"`
}

func vmForm(base string, path string, values url.Values) ([]byte, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	response, err := client.PostForm(base+path, values)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 16*1024*1024))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("VM %s status %d: %s", path, response.StatusCode, string(body))
	}
	return body, nil
}

func vmInstant(base string, expr string, latencyOffset string) ([]vmInstantSeries, error) {
	values := url.Values{"query": {expr}}
	if latencyOffset != "" {
		values.Set("latency_offset", latencyOffset)
	}
	body, err := vmForm(base, "/api/v1/query", values)
	if err != nil {
		return nil, err
	}
	var decoded struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, err
	}
	if decoded.Status != "success" {
		return nil, fmt.Errorf("VM query failed: %s", string(body))
	}
	var data struct {
		Result []vmInstantSeries `json:"result"`
	}
	if err := json.Unmarshal(decoded.Data, &data); err != nil {
		return nil, err
	}
	return data.Result, nil
}

func vmRange(base string, expr string, start, end time.Time, step int, latencyOffset string) ([]vmMatrixSeries, error) {
	values := url.Values{
		"query": {expr},
		"start": {strconv.FormatInt(start.Unix(), 10)},
		"end":   {strconv.FormatInt(end.Unix(), 10)},
		"step":  {strconv.Itoa(step)},
	}
	if latencyOffset != "" {
		values.Set("latency_offset", latencyOffset)
	}
	body, err := vmForm(base, "/api/v1/query_range", values)
	if err != nil {
		return nil, err
	}
	var decoded struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, err
	}
	if decoded.Status != "success" {
		return nil, fmt.Errorf("VM range query failed: %s", string(body))
	}
	var data struct {
		Result []vmMatrixSeries `json:"result"`
	}
	if err := json.Unmarshal(decoded.Data, &data); err != nil {
		return nil, err
	}
	return data.Result, nil
}

type exportedSeries struct {
	Metric     map[string]string `json:"metric"`
	Values     []json.RawMessage `json:"values"`
	Timestamps []int64           `json:"timestamps"`
}

func vmExport(base string, match string, start, end time.Time) ([]exportedSeries, error) {
	query := url.Values{
		"match[]": {match},
		"start":   {strconv.FormatInt(start.Unix(), 10)},
		"end":     {strconv.FormatInt(end.Unix(), 10)},
	}
	client := &http.Client{Timeout: 15 * time.Second}
	response, err := client.Get(base + "/api/v1/export?" + query.Encode())
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 16*1024*1024))
	if err != nil {
		return nil, err
	}
	var result []exportedSeries
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var series exportedSeries
		if err := json.Unmarshal([]byte(line), &series); err != nil {
			return nil, err
		}
		result = append(result, series)
	}
	return result, nil
}

func valueFromRaw(raw json.RawMessage) (float64, bool) {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		var number float64
		if err := json.Unmarshal(raw, &number); err != nil {
			return 0, false
		}
		return number, true
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}

func metricMap(result []vmInstantSeries) map[string]float64 {
	values := map[string]float64{}
	for _, series := range result {
		target := series.Metric["target"]
		if target == "" || len(series.Value) != 2 {
			continue
		}
		if value, ok := valueFromRaw(series.Value[1]); ok {
			values[target] = value
		}
	}
	return values
}

func containerMetricMap(result []vmInstantSeries) map[string]float64 {
	values := map[string]float64{}
	for _, series := range result {
		container := series.Metric["container"]
		if container == "" || len(series.Value) != 2 {
			continue
		}
		if value, ok := valueFromRaw(series.Value[1]); ok {
			values[container] = value
		}
	}
	return values
}

func singleInstantValue(result []vmInstantSeries) (float64, bool) {
	if len(result) != 1 || len(result[0].Value) != 2 {
		return 0, false
	}
	return valueFromRaw(result[0].Value[1])
}

func resourceSeriesKey(metric, container string) string {
	return metric + "/container=" + container
}

func waitFor(ctx context.Context, timeout time.Duration, description string, condition func() (bool, error)) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		ok, err := condition()
		if err == nil && ok {
			return nil
		}
		if err != nil {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for %s: last error %v", description, lastErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

type vmAgentMetrics struct {
	reloads   float64
	errors    float64
	success   float64
	upTargets int
}

func readVMReloadMetrics(base string) (reloadObservation, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Get(base + "/metrics")
	if err != nil {
		return reloadObservation{}, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8*1024*1024))
	if err != nil {
		return reloadObservation{}, err
	}
	observation := reloadObservation{Wall: time.Now().UTC()}
	upTargets := map[string]bool{}
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := fields[0]
		value, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			continue
		}
		switch {
		case name == "vm_promscrape_config_reloads_total":
			observation.Reloads = value
		case name == "vm_promscrape_config_reloads_errors_total":
			observation.Errors = value
		case name == "vm_promscrape_config_last_reload_successful":
			observation.LastReloadSuccess = value
		case strings.HasPrefix(name, "up{") && value == 1:
			if strings.Contains(name, `job="synthetic-`) {
				upTargets[name] = true
			}
		}
	}
	observation.TargetUpCount = len(upTargets)
	return observation, nil
}

func readVMConfig(base string) (string, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Get(base + "/config")
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func runReloadWindowScenario(
	ctx context.Context,
	t *testing.T,
	runner dockerRunner,
	runID string,
	mode string,
) (evidence reloadModeEvidence, err error) {
	t.Helper()
	targets := []string{"alpha", "beta", "gamma", "delta", "epsilon"}
	clusterID := "00000000-0000-4000-8000-0000000000e1"
	resourceHonorTimestamps := true
	grace := 14 * time.Second
	if mode == "after" {
		resourceHonorTimestamps = kubeletResourceHonorTimestamps()
		grace = 15 * time.Second
	}
	resource := syntheticResourceConfig{enabled: true, honorTimestamps: resourceHonorTimestamps}
	evidence = reloadModeEvidence{
		Mode:        mode,
		ScrapeAlign: collectorScrapeAlignInterval,
		Targets:     targets,
		Images:      map[string]string{"vmagent": "victoriametrics/vmagent:v1.149.0", "victoria_metrics": "victoriametrics/victoria-metrics:v1.149.0"},
		Negatives:   map[string]string{},
		Resource: explicitResourceEvidence{
			JobName:         "kubelet-resource",
			HonorTimestamps: resourceHonorTimestamps,
			MetricNames:     append([]string{}, explicitResourceMetrics...),
			Containers:      append([]string{}, explicitResourceContainers...),
			RawSamples:      map[string]rawSeriesEvidence{},
		},
	}
	evidence.StaleGrace = grace.String()
	evidence.StaleGraceMS = grace.Milliseconds()
	aligned := true
	if mode == "before" {
		evidence.Notes = append(evidence.Notes,
			"before reproduces the pre-fix kubelet-resource honor_timestamps=true with the same 250ms scrape alignment; StaleMarkerGrace is 14s instead of production 15s only so the roughly 30s-old explicit reload marker deterministically exceeds the 28s recent-coverage TTL on loopback without depending on queue jitter",
		)
	} else {
		evidence.Notes = append(evidence.Notes,
			"after uses the rendered product kubelet-resource honor_timestamps value and the production 15s StaleMarkerGrace",
		)
	}
	for _, metric := range explicitResourceMetrics {
		for _, container := range explicitResourceContainers {
			evidence.Resource.Series = append(
				evidence.Resource.Series,
				resourceSeriesKey(metric, container),
			)
		}
	}
	evidence.Notes = append(evidence.Notes,
		"vmagent, VictoriaMetrics, the synthetic exporter and the ingest listener all bind loopback on OrbStack --network host; no test port is exposed off-host",
	)
	prefix := "yce-reload-" + runID
	vmName := prefix + "-vm"
	agentName := prefix + "-vmagent"
	label := "yce.live.reload.run-id=" + runID
	cleanup := func() error {
		cleanupContext, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var problems []string
		for _, name := range []string{agentName, vmName} {
			if out, err := runner.run(cleanupContext, "rm", "-f", name); err != nil &&
				!strings.Contains(strings.ToLower(out), "no such container") {
				problems = append(problems, fmt.Sprintf("rm %s: %v: %s", name, err, out))
			}
		}
		// Verify only this run's labeled resources are gone; never remove
		// others. A failed listing is a cleanup failure, not an empty result.
		containers, err := runner.run(cleanupContext, "ps", "-aq", "--filter", "label="+label)
		if err != nil {
			problems = append(problems, fmt.Sprintf("ps: %v: %s", err, containers))
		} else if strings.TrimSpace(containers) != "" {
			problems = append(problems, "containers remain: "+containers)
		}
		networks, err := runner.run(cleanupContext, "network", "ls", "-q", "--filter", "label="+label)
		if err != nil {
			problems = append(problems, fmt.Sprintf("network ls: %v: %s", err, networks))
		} else if strings.TrimSpace(networks) != "" {
			problems = append(problems, "networks remain: "+networks)
		}
		if len(problems) > 0 {
			return fmt.Errorf("temporary resources were not cleaned: %s", strings.Join(problems, "; "))
		}
		evidence.CleanupVerified = true
		return nil
	}
	defer func() {
		if err := cleanup(); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	}()

	dir, err := os.MkdirTemp("", "yce-reload-window-"+runID+"-")
	if err != nil {
		return evidence, err
	}
	defer os.RemoveAll(dir)
	configDir := filepath.Join(dir, "config")
	bufferDir := filepath.Join(dir, "buffer")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return evidence, err
	}
	if err := os.MkdirAll(bufferDir, 0o755); err != nil {
		return evidence, err
	}
	configPath := filepath.Join(configDir, "scrape.yaml")

	exporter := newSyntheticExporter(targets)
	exporterPort, stopExporter := serveHostListener(t, exporter)
	defer stopExporter()

	vmPort := freeReloadPort(t)
	agentPort := freeReloadPort(t)
	ingestPort := freeReloadPort(t)
	vmBase := fmt.Sprintf("http://127.0.0.1:%d", vmPort)
	agentBase := fmt.Sprintf("http://127.0.0.1:%d", agentPort)

	if err := writeConfigFile(configPath, syntheticScrapeConfig(exporterPort, "30s", targets, aligned, nil, resource)); err != nil {
		return evidence, err
	}
	vmArgs := []string{
		"run", "-d", "--name", vmName, "--label", label, "--network", "host",
		"victoriametrics/victoria-metrics:v1.149.0",
		"-storageDataPath=/victoria-metrics-data",
		"-httpListenAddr=127.0.0.1:" + strconv.Itoa(vmPort),
		"-retentionPeriod=1",
	}
	if out, err := runner.run(ctx, vmArgs...); err != nil {
		return evidence, fmt.Errorf("start VM: %v: %s", err, out)
	}
	gateway, err := metricsingest.New(
		metricsingest.Config{
			WriteURL:         vmBase + "/api/v1/write",
			WriteTimeout:     10 * time.Second,
			StaleMarkerGrace: grace,
		},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		return evidence, err
	}
	defer gateway.Close()
	adapter := &ingestAdapter{gateway: gateway, clusterID: clusterID}
	ingestServer := &http.Server{Handler: adapter, ReadHeaderTimeout: 5 * time.Second}
	ingestListener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", ingestPort))
	if err != nil {
		return evidence, err
	}
	go func() { _ = ingestServer.Serve(ingestListener) }()
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = ingestServer.Shutdown(shutdown)
	}()

	agentArgs := []string{
		"run", "-d", "--name", agentName, "--label", label, "--network", "host",
		"-v", configDir + ":/etc/yce-metrics:ro",
		"-v", bufferDir + ":/buffer",
		"victoriametrics/vmagent:v1.149.0",
		"-httpListenAddr=127.0.0.1:" + strconv.Itoa(agentPort),
		"-promscrape.config=/etc/yce-metrics/scrape.yaml",
		"-promscrape.configCheckInterval=" + collectorConfigCheckInterval,
		"-remoteWrite.url=http://127.0.0.1:" + strconv.Itoa(ingestPort) + "/api/v1/write",
		"-remoteWrite.tmpDataPath=/buffer",
		"-remoteWrite.maxDiskUsagePerURL=1073741824",
	}
	if out, err := runner.run(ctx, agentArgs...); err != nil {
		return evidence, fmt.Errorf("start vmagent: %v: %s", err, out)
	}
	for name, want := range map[string]string{
		vmName:    "victoriametrics/victoria-metrics:v1.149.0",
		agentName: "victoriametrics/vmagent:v1.149.0",
	} {
		out, err := runner.run(ctx, "inspect", "--format", "{{.Config.Image}}", name)
		if err != nil || strings.TrimSpace(out) != want {
			return evidence, fmt.Errorf("container %s image = %q (%v), want locked %q", name, out, err, want)
		}
	}
	evidence.Containers = map[string]string{
		"vm":      dockerContainerID(ctx, runner, vmName),
		"vmagent": dockerContainerID(ctx, runner, agentName),
	}
	initialAgentState := evidence.Containers["vmagent"]

	if err := waitFor(ctx, 45*time.Second, "VictoriaMetrics health", func() (bool, error) {
		response, err := http.Get(vmBase + "/health")
		if err != nil {
			return false, err
		}
		defer response.Body.Close()
		return response.StatusCode == http.StatusOK, nil
	}); err != nil {
		return evidence, err
	}
	if err := waitFor(ctx, 45*time.Second, "vmagent config", func() (bool, error) {
		_, err := readVMConfig(agentBase)
		return err == nil, err
	}); err != nil {
		return evidence, err
	}

	// Wait for the first baseline sample from every synthetic series through the
	// real vmagent -> Gateway -> VictoriaMetrics path.
	if err := waitFor(ctx, 90*time.Second, "baseline samples", func() (bool, error) {
		ups, err := vmInstant(vmBase, `up{target=~"alpha|beta|gamma|delta|epsilon"}`, "1ms")
		if err != nil {
			return false, err
		}
		cpu, err := vmInstant(vmBase, `container_cpu_usage_seconds_total{job="kubelet-resource"}`, "1ms")
		if err != nil {
			return false, err
		}
		memory, err := vmInstant(vmBase, `container_memory_working_set_bytes{job="kubelet-resource"}`, "1ms")
		if err != nil {
			return false, err
		}
		return len(metricMap(ups)) == len(targets) &&
			len(containerMetricMap(cpu)) == len(explicitResourceContainers) &&
			len(containerMetricMap(memory)) == len(explicitResourceContainers), nil
	}); err != nil {
		return evidence, err
	}
	baselineStart := time.Now().UTC()
	// Collect at least one more 30s interval so the baseline cadence is real.
	if err := waitFor(ctx, 70*time.Second, "second baseline sample", func() (bool, error) {
		series, err := vmExport(vmBase, `up{job="synthetic-alpha"}`, baselineStart.Add(-5*time.Second), time.Now().UTC())
		if err != nil {
			return false, err
		}
		if len(series) == 0 || len(series[0].Timestamps) < 2 {
			return false, nil
		}
		if series[0].Timestamps[len(series[0].Timestamps)-1] <= series[0].Timestamps[0] {
			return false, nil
		}
		resourceSeries, err := vmExport(
			vmBase,
			`container_cpu_usage_seconds_total{job="kubelet-resource",container="app-0"}`,
			baselineStart.Add(-5*time.Second),
			time.Now().UTC(),
		)
		if err != nil {
			return false, err
		}
		if len(resourceSeries) == 0 || len(resourceSeries[0].Timestamps) < 2 {
			return false, nil
		}
		return resourceSeries[0].Timestamps[len(resourceSeries[0].Timestamps)-1] >
			resourceSeries[0].Timestamps[0], nil
	}); err != nil {
		return evidence, err
	}

	// Start the per-second production instant poll. Default latency_offset is
	// deliberately not overridden here: this is what Console sees.
	var pollMu sync.Mutex
	var pollStopped atomic.Bool
	healthyAssertion := atomic.Bool{}
	var pollTo time.Time
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		pollFrom := time.Now().UTC()
		evidence.Poll.From = pollFrom
		evidence.Resource.InstantPoll.From = pollFrom
		for !pollStopped.Load() {
			now := time.Now().UTC()
			pollMu.Lock()
			evidence.Poll.Samples++
			evidence.Resource.InstantPoll.Samples++
			pollMu.Unlock()
			if healthyAssertion.Load() {
				upsRaw, upsErr := vmInstant(vmBase, `up{target=~"alpha|beta|gamma|delta|epsilon"}`, "")
				bizRaw, bizErr := vmInstant(vmBase, `yce_synthetic_business_value{target=~"alpha|beta|gamma|delta|epsilon"}`, "")
				cpuRaw, cpuErr := vmInstant(vmBase, `container_cpu_usage_seconds_total{job="kubelet-resource"}`, "")
				memoryRaw, memoryErr := vmInstant(vmBase, `container_memory_working_set_bytes{job="kubelet-resource"}`, "")
				resourceUpRaw, resourceUpErr := vmInstant(vmBase, `up{job="kubelet-resource"}`, "")
				if upsErr != nil || bizErr != nil || cpuErr != nil || memoryErr != nil || resourceUpErr != nil {
					reason := fmt.Sprintf(
						"query error ups=%v biz=%v cpu=%v memory=%v resource_up=%v",
						upsErr, bizErr, cpuErr, memoryErr, resourceUpErr,
					)
					pollMu.Lock()
					violation := pollViolation{Wall: now, Reason: reason}
					evidence.Poll.Violations = append(evidence.Poll.Violations, violation)
					evidence.Resource.InstantPoll.Violations = append(
						evidence.Resource.InstantPoll.Violations, violation,
					)
					pollMu.Unlock()
				} else {
					ups := metricMap(upsRaw)
					biz := metricMap(bizRaw)
					reason := ""
					resourceReason := ""
					for _, target := range targets {
						if value, ok := ups[target]; !ok || value != 1 {
							reason += fmt.Sprintf(" up[%s]=%v/%v", target, value, ok)
						}
						if _, ok := biz[target]; !ok {
							reason += fmt.Sprintf(" business[%s]=missing", target)
						}
					}
					if value, ok := singleInstantValue(resourceUpRaw); !ok || value != 1 {
						resourceReason += fmt.Sprintf(" resource_up=%v/%v", value, ok)
					}
					cpu := containerMetricMap(cpuRaw)
					memory := containerMetricMap(memoryRaw)
					for _, container := range explicitResourceContainers {
						if _, ok := cpu[container]; !ok {
							resourceReason += fmt.Sprintf(" cpu[%s]=missing", container)
						}
						if _, ok := memory[container]; !ok {
							resourceReason += fmt.Sprintf(" memory[%s]=missing", container)
						}
					}
					if reason != "" || resourceReason != "" {
						pollMu.Lock()
						evidence.Poll.Violations = append(evidence.Poll.Violations, pollViolation{
							Wall: now, Reason: reason + resourceReason,
						})
						if resourceReason != "" {
							evidence.Resource.InstantPoll.Violations = append(
								evidence.Resource.InstantPoll.Violations,
								pollViolation{Wall: now, Reason: resourceReason},
							)
						}
						pollMu.Unlock()
					}
				}
			}
			select {
			case <-ctx.Done():
				pollMu.Lock()
				evidence.Poll.To = time.Now().UTC()
				evidence.Resource.InstantPoll.To = evidence.Poll.To
				pollMu.Unlock()
				return
			case <-time.After(time.Second):
			}
		}
		pollMu.Lock()
		evidence.Poll.To = pollTo
		evidence.Resource.InstantPoll.To = pollTo
		pollMu.Unlock()
	}()
	stopPoll := func() {
		pollMu.Lock()
		pollTo = time.Now().UTC()
		pollMu.Unlock()
		pollStopped.Store(true)
		<-pollDone
	}
	defer func() {
		if !pollStopped.Load() {
			stopPoll()
		}
	}()

	waitReload := func(previous reloadObservation, wantInterval string) (reloadObservation, error) {
		var observation reloadObservation
		err := waitFor(ctx, 2*time.Minute, "vmagent reload to "+wantInterval, func() (bool, error) {
			metrics, err := readVMReloadMetrics(agentBase)
			if err != nil {
				return false, err
			}
			config, err := readVMConfig(agentBase)
			if err != nil {
				return false, err
			}
			if metrics.Reloads > previous.Reloads && metrics.LastReloadSuccess == 1 &&
				strings.Contains(config, "scrape_interval: "+wantInterval) {
				observation = metrics
				observation.ConfigInterval = wantInterval
				ups, err := vmInstant(vmBase, `up{target=~"alpha|beta|gamma|delta|epsilon"}`, "1ms")
				if err == nil {
					observation.TargetUpCount = len(metricMap(ups))
				}
				return true, nil
			}
			return false, nil
		})
		return observation, err
	}
	initialReload, err := readVMReloadMetrics(agentBase)
	if err != nil {
		return evidence, err
	}
	initialReload.ConfigInterval = "30s"
	evidence.ReloadObservations = append(evidence.ReloadObservations, initialReload)
	evidence.IntervalSequence = []string{"30s"}

	healthyAssertion.Store(true)
	reloadTimeWalls := []time.Time{baselineStart}

	// 30s -> 25s
	beforeFirst := time.Now().UTC()
	if err := writeConfigFile(configPath, syntheticScrapeConfig(exporterPort, "25s", targets, aligned, nil, resource)); err != nil {
		return evidence, err
	}
	reload25, err := waitReload(initialReload, "25s")
	if err != nil {
		return evidence, err
	}
	reload25.ContainerState = dockerContainerID(ctx, runner, agentName)
	evidence.ReloadObservations = append(evidence.ReloadObservations, reload25)
	evidence.IntervalSequence = append(evidence.IntervalSequence, "25s")
	reloadTimeWalls = append(reloadTimeWalls, time.Now().UTC())
	if err := waitFor(ctx, 70*time.Second, "two samples at 25s", func() (bool, error) {
		series, err := vmExport(vmBase, `up{job="synthetic-alpha"}`, beforeFirst.Add(-2*time.Second), time.Now().UTC())
		if err != nil {
			return false, err
		}
		if len(series) == 0 {
			return false, nil
		}
		cutoff := reload25.Wall.UnixMilli()
		after := 0
		for _, timestamp := range series[0].Timestamps {
			if timestamp > cutoff {
				after++
			}
		}
		return after >= 2, nil
	}); err != nil {
		return evidence, err
	}

	// 25s -> 30s
	beforeSecond := time.Now().UTC()
	if err := writeConfigFile(configPath, syntheticScrapeConfig(exporterPort, "30s", targets, aligned, nil, resource)); err != nil {
		return evidence, err
	}
	reload30, err := waitReload(reload25, "30s")
	if err != nil {
		return evidence, err
	}
	reload30.ContainerState = dockerContainerID(ctx, runner, agentName)
	evidence.ReloadObservations = append(evidence.ReloadObservations, reload30)
	evidence.IntervalSequence = append(evidence.IntervalSequence, "30s")
	reloadTimeWalls = append(reloadTimeWalls, time.Now().UTC())
	if err := waitFor(ctx, 80*time.Second, "two samples at 30s", func() (bool, error) {
		series, err := vmExport(vmBase, `up{job="synthetic-alpha"}`, beforeSecond.Add(-2*time.Second), time.Now().UTC())
		if err != nil {
			return false, err
		}
		if len(series) == 0 {
			return false, nil
		}
		cutoff := reload30.Wall.UnixMilli()
		after := 0
		for _, timestamp := range series[0].Timestamps {
			if timestamp > cutoff {
				after++
			}
		}
		return after >= 2, nil
	}); err != nil {
		return evidence, err
	}
	reloadWindowEnd := time.Now().UTC()
	// Let the default 30s VictoriaMetrics latency offset pass before stopping
	// the production instant-query poll.
	time.Sleep(32 * time.Second)
	healthyAssertion.Store(false)
	stopPoll()

	rawStart := baselineStart.Add(-10 * time.Second)
	rawEnd := time.Now().UTC()
	exported, err := vmExport(vmBase, `up{target=~"alpha|beta|gamma|delta|epsilon"}`, rawStart, rawEnd)
	if err != nil {
		return evidence, err
	}
	evidence.Raw.Series = map[string]rawSeriesEvidence{}
	evidence.Resource.RawSamples = map[string]rawSeriesEvidence{}
	reloadStaleWindowStart := reloadTimeWalls[0].Add(-2 * time.Second).UnixMilli()
	reloadStaleWindowEnd := reloadWindowEnd.UnixMilli()
	recordRawSeries := func(
		series exportedSeries,
		record *rawSeriesEvidence,
		staleAll *int,
		staleDuringReload *int,
	) {
		record.FirstTimestampMS = math.MaxInt64
		var previous int64
		for index, timestamp := range series.Timestamps {
			record.Samples++
			record.LastTimestampMS = timestamp
			if timestamp < record.FirstTimestampMS {
				record.FirstTimestampMS = timestamp
			}
			if index < len(series.Values) {
				raw := series.Values[index]
				stale := strings.TrimSpace(string(raw)) == "null"
				if stale {
					record.StaleMarkers++
					*staleAll = *staleAll + 1
					if timestamp >= reloadStaleWindowStart && timestamp <= reloadStaleWindowEnd {
						*staleDuringReload = *staleDuringReload + 1
					}
					continue
				}
				if value, ok := valueFromRaw(raw); ok {
					if value < record.MinValue || record.Samples == 1 {
						record.MinValue = value
					}
					if value > record.MaxValue {
						record.MaxValue = value
					}
				}
			}
			if previous != 0 {
				gap := timestamp - previous
				if gap > record.MaxGapMS {
					record.MaxGapMS = gap
				}
				if gap > evidence.Raw.MaxGapMS {
					evidence.Raw.MaxGapMS = gap
				}
			}
			previous = timestamp
		}
		if record.Samples == 0 {
			record.FirstTimestampMS = 0
		}
	}
	for _, series := range exported {
		record := rawSeriesEvidence{}
		recordRawSeries(
			series,
			&record,
			&evidence.Raw.StaleMarkersAll,
			&evidence.Raw.StaleMarkersDuringReload,
		)
		evidence.Raw.Series[series.Metric["target"]] = record
	}
	for _, metric := range explicitResourceMetrics {
		exportedResource, err := vmExport(
			vmBase,
			metric+`{job="kubelet-resource"}`,
			rawStart,
			rawEnd,
		)
		if err != nil {
			return evidence, err
		}
		for _, series := range exportedResource {
			container := series.Metric["container"]
			if container == "" {
				continue
			}
			record := rawSeriesEvidence{}
			recordRawSeries(
				series,
				&record,
				&evidence.Raw.StaleMarkersAll,
				&evidence.Resource.StaleMarkersDuringReload,
			)
			evidence.Resource.RawSamples[resourceSeriesKey(metric, container)] = record
		}
	}
	evidence.Raw.StaleMarkersDuringReload += evidence.Resource.StaleMarkersDuringReload

	// Replay the transition window at 1-second step with latency_offset=0,
	// matching what Server's alignToGrid turns into nulls on the charts.
	var rangeStart time.Time
	var latestFirst int64
	for _, record := range evidence.Raw.Series {
		if record.FirstTimestampMS > latestFirst {
			latestFirst = record.FirstTimestampMS
		}
	}
	if latestFirst > 0 {
		rangeStart = time.UnixMilli((latestFirst + 999) / 1000 * 1000).UTC()
	} else {
		rangeStart = reloadTimeWalls[0].UTC().Truncate(time.Second)
	}
	rangeEnd := time.Unix(reloadWindowEnd.Add(2*time.Second).Unix(), 0).UTC()
	evidence.RangeReplay.Start = rangeStart
	evidence.RangeReplay.End = rangeEnd
	evidence.RangeReplay.PerSeries = map[string]int{}
	evidence.RangeReplay.MissingTimestamps = map[string][]int64{}
	expectedPoints := int(rangeEnd.Sub(rangeStart)/time.Second) + 1
	for _, expr := range []string{
		`up{target=~"alpha|beta|gamma|delta|epsilon"}`,
		`yce_synthetic_business_value{target=~"alpha|beta|gamma|delta|epsilon"}`,
	} {
		seriesList, err := vmRange(vmBase, expr, rangeStart, rangeEnd, 1, "1ms")
		if err != nil {
			return evidence, err
		}
		seen := map[string]map[int64]bool{}
		for _, series := range seriesList {
			target := series.Metric["target"]
			if seen[target] == nil {
				seen[target] = map[int64]bool{}
			}
			for _, point := range series.Values {
				if len(point) != 2 {
					continue
				}
				var timestamp float64
				if err := json.Unmarshal(point[0], &timestamp); err != nil {
					continue
				}
				if _, ok := valueFromRaw(point[1]); ok {
					seen[target][int64(timestamp)] = true
				}
			}
		}
		for _, target := range targets {
			key := expr + "/" + target
			missing := 0
			for timestamp := rangeStart.Unix(); timestamp <= rangeEnd.Unix(); timestamp++ {
				if !seen[target][timestamp] {
					missing++
					if len(evidence.RangeReplay.MissingTimestamps[key]) < 20 {
						evidence.RangeReplay.MissingTimestamps[key] = append(evidence.RangeReplay.MissingTimestamps[key], timestamp)
					}
				}
			}
			evidence.RangeReplay.PerSeries[key] = missing
			evidence.RangeReplay.MissingPoints += missing
		}
	}
	_ = expectedPoints

	var resourceRangeStart time.Time
	var latestResourceFirst int64
	for _, record := range evidence.Resource.RawSamples {
		if record.FirstTimestampMS > latestResourceFirst {
			latestResourceFirst = record.FirstTimestampMS
		}
	}
	if latestResourceFirst > 0 {
		resourceRangeStart = time.UnixMilli((latestResourceFirst + 999) / 1000 * 1000).UTC()
	} else {
		resourceRangeStart = rangeStart
	}
	evidence.Resource.RangeReplay.Start = resourceRangeStart
	evidence.Resource.RangeReplay.End = rangeEnd
	evidence.Resource.RangeReplay.PerSeries = map[string]int{}
	evidence.Resource.RangeReplay.MissingTimestamps = map[string][]int64{}
	for _, metric := range explicitResourceMetrics {
		expr := metric + `{job="kubelet-resource"}`
		seriesList, err := vmRange(vmBase, expr, resourceRangeStart, rangeEnd, 1, "1ms")
		if err != nil {
			return evidence, err
		}
		seen := map[string]map[int64]bool{}
		for _, series := range seriesList {
			container := series.Metric["container"]
			if container == "" {
				continue
			}
			if seen[container] == nil {
				seen[container] = map[int64]bool{}
			}
			for _, point := range series.Values {
				if len(point) != 2 {
					continue
				}
				var timestamp float64
				if err := json.Unmarshal(point[0], &timestamp); err != nil {
					continue
				}
				if _, ok := valueFromRaw(point[1]); ok {
					seen[container][int64(timestamp)] = true
				}
			}
		}
		for _, container := range explicitResourceContainers {
			key := resourceSeriesKey(metric, container)
			missing := 0
			for timestamp := resourceRangeStart.Unix(); timestamp <= rangeEnd.Unix(); timestamp++ {
				if !seen[container][timestamp] {
					missing++
					if len(evidence.Resource.RangeReplay.MissingTimestamps[key]) < 20 {
						evidence.Resource.RangeReplay.MissingTimestamps[key] = append(
							evidence.Resource.RangeReplay.MissingTimestamps[key], timestamp,
						)
					}
				}
			}
			evidence.Resource.RangeReplay.PerSeries[key] = missing
			evidence.Resource.RangeReplay.MissingPoints += missing
		}
	}

	// Negative checks only need to run once on the fixed path.
	if mode == "after" && os.Getenv("YCE_LIVE_METRICS_RELOAD_SKIP_NEGATIVES") != "1" {
		// Invalid configuration leaves the previous valid collection running and
		// recovers on its own.
		invalidStart := time.Now().UTC()
		if err := writeConfigFile(configPath, "global:\n  scrape_interval: 30s\nscrape_configs: [\n"); err != nil {
			return evidence, err
		}
		if err := waitFor(ctx, 90*time.Second, "invalid config detected", func() (bool, error) {
			metrics, err := readVMReloadMetrics(agentBase)
			if err != nil {
				return false, err
			}
			return metrics.LastReloadSuccess == 0 && metrics.Errors > reload30.Errors, nil
		}); err != nil {
			evidence.Negatives["invalid_config"] = err.Error()
			return evidence, err
		}
		time.Sleep(5 * time.Second)
		ups, err := vmInstant(vmBase, `up{target=~"alpha|beta|gamma|delta|epsilon"}`, "1ms")
		if err != nil {
			return evidence, err
		}
		if len(metricMap(ups)) != len(targets) {
			return evidence, fmt.Errorf("collection stopped during invalid config: %d/%d up", len(metricMap(ups)), len(targets))
		}
		resourceCPU, err := vmInstant(vmBase, `container_cpu_usage_seconds_total{job="kubelet-resource"}`, "1ms")
		if err != nil {
			return evidence, err
		}
		resourceMemory, err := vmInstant(vmBase, `container_memory_working_set_bytes{job="kubelet-resource"}`, "1ms")
		if err != nil {
			return evidence, err
		}
		if len(containerMetricMap(resourceCPU)) != len(explicitResourceContainers) ||
			len(containerMetricMap(resourceMemory)) != len(explicitResourceContainers) {
			return evidence, fmt.Errorf("resource collection stopped during invalid config")
		}
		evidence.Negatives["invalid_config"] = "previous valid config kept collecting"
		evidence.Negatives["invalid_config_resource_kept"] = "kubelet-resource CPU and memory kept collecting"
		if err := writeConfigFile(configPath, syntheticScrapeConfig(exporterPort, "30s", targets, aligned, nil, resource)); err != nil {
			return evidence, err
		}
		if err := waitFor(ctx, 90*time.Second, "invalid config recovery", func() (bool, error) {
			metrics, err := readVMReloadMetrics(agentBase)
			if err != nil {
				return false, err
			}
			_ = invalidStart
			return metrics.LastReloadSuccess == 1 && metrics.Errors > 0, nil
		}); err != nil {
			evidence.Negatives["invalid_config_recovery"] = err.Error()
			return evidence, err
		}
		evidence.Negatives["invalid_config_recovery"] = "restored and last_reload_successful=1"

		// Real scrape failure still reports up=0 within one scrape interval.
		exporter.set("alpha", func(state *exporterState) { state.fail = true })
		exporter.setResourceFail(true)
		if err := waitFor(ctx, 75*time.Second, "up=0 on scrape failure", func() (bool, error) {
			series, err := vmInstant(vmBase, `up{target="alpha"}`, "1ms")
			if err != nil {
				return false, err
			}
			resourceUp, err := vmInstant(vmBase, `up{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			resourceValue, resourceOK := singleInstantValue(resourceUp)
			return metricMap(series)["alpha"] == 0 && resourceOK && resourceValue == 0, nil
		}); err != nil {
			evidence.Negatives["scrape_failure_up_zero"] = err.Error()
			evidence.Negatives["resource_scrape_failure_up_zero"] = err.Error()
			return evidence, err
		}
		evidence.Negatives["scrape_failure_up_zero"] = "up=0 observed"
		evidence.Negatives["resource_scrape_failure_up_zero"] = "kubelet-resource up=0 observed"
		if err := waitFor(ctx, 90*time.Second, "resource business absent on scrape failure", func() (bool, error) {
			cpu, err := vmInstant(vmBase, `container_cpu_usage_seconds_total{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			memory, err := vmInstant(vmBase, `container_memory_working_set_bytes{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			return len(containerMetricMap(cpu)) == 0 && len(containerMetricMap(memory)) == 0, nil
		}); err != nil {
			evidence.Negatives["resource_scrape_failure_business_absent"] = err.Error()
			return evidence, err
		}
		evidence.Negatives["resource_scrape_failure_business_absent"] = "kubelet-resource CPU and memory absent while up=0"
		exporter.set("alpha", func(state *exporterState) { state.fail = false })
		exporter.setResourceFail(false)
		if err := waitFor(ctx, 75*time.Second, "up=1 after failure cleared", func() (bool, error) {
			series, err := vmInstant(vmBase, `up{target="alpha"}`, "1ms")
			if err != nil {
				return false, err
			}
			resourceUp, err := vmInstant(vmBase, `up{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			resourceValue, resourceOK := singleInstantValue(resourceUp)
			return metricMap(series)["alpha"] == 1 && resourceOK && resourceValue == 1, nil
		}); err != nil {
			evidence.Negatives["scrape_failure_recovery"] = err.Error()
			evidence.Negatives["resource_scrape_failure_recovery"] = err.Error()
			return evidence, err
		}
		evidence.Negatives["scrape_failure_recovery"] = "up=1 restored"
		if err := waitFor(ctx, 75*time.Second, "resource business recovered after scrape failure", func() (bool, error) {
			cpu, err := vmInstant(vmBase, `container_cpu_usage_seconds_total{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			memory, err := vmInstant(vmBase, `container_memory_working_set_bytes{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			return len(containerMetricMap(cpu)) == len(explicitResourceContainers) &&
				len(containerMetricMap(memory)) == len(explicitResourceContainers), nil
		}); err != nil {
			evidence.Negatives["resource_scrape_failure_recovery"] = err.Error()
			return evidence, err
		}
		evidence.Negatives["resource_scrape_failure_recovery"] = "kubelet-resource CPU and memory restored"

		// A single business series disappearing from a healthy target becomes
		// absent after the bounded deferral, while up stays 1.
		exporter.set("beta", func(state *exporterState) { state.business = false })
		exporter.setResourceHidden(1, true)
		if err := waitFor(ctx, 110*time.Second, "single business series disappearance", func() (bool, error) {
			series, err := vmInstant(vmBase, `yce_synthetic_business_value{target="beta"}`, "1ms")
			if err != nil {
				return false, err
			}
			if len(metricMap(series)) != 0 {
				return false, nil
			}
			upSeries, err := vmInstant(vmBase, `up{target="beta"}`, "1ms")
			if err != nil {
				return false, err
			}
			if metricMap(upSeries)["beta"] != 1 {
				return false, nil
			}
			cpu, err := vmInstant(vmBase, `container_cpu_usage_seconds_total{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			memory, err := vmInstant(vmBase, `container_memory_working_set_bytes{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			cpuValues := containerMetricMap(cpu)
			memoryValues := containerMetricMap(memory)
			if _, ok := cpuValues[explicitResourceContainers[1]]; ok {
				return false, nil
			}
			if _, ok := memoryValues[explicitResourceContainers[1]]; ok {
				return false, nil
			}
			resourceUp, err := vmInstant(vmBase, `up{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			resourceValue, resourceOK := singleInstantValue(resourceUp)
			return resourceOK && resourceValue == 1 &&
				len(cpuValues) == len(explicitResourceContainers)-1 &&
				len(memoryValues) == len(explicitResourceContainers)-1, nil
		}); err != nil {
			evidence.Negatives["single_business_series_disappearance"] = err.Error()
			evidence.Negatives["single_resource_series_disappearance"] = err.Error()
			return evidence, err
		}
		evidence.Negatives["single_business_series_disappearance"] = "business series absent while up=1"
		evidence.Negatives["single_resource_series_disappearance"] = "kubelet-resource app-1 CPU and memory absent while only one container hidden and up=1"
		exporter.set("beta", func(state *exporterState) { state.business = true })
		exporter.setResourceHidden(1, false)
		if err := waitFor(ctx, 75*time.Second, "business series recovery", func() (bool, error) {
			series, err := vmInstant(vmBase, `yce_synthetic_business_value{target="beta"}`, "1ms")
			if err != nil {
				return false, err
			}
			if _, ok := metricMap(series)["beta"]; !ok {
				return false, nil
			}
			cpu, err := vmInstant(vmBase, `container_cpu_usage_seconds_total{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			memory, err := vmInstant(vmBase, `container_memory_working_set_bytes{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			cpuValues := containerMetricMap(cpu)
			memoryValues := containerMetricMap(memory)
			_, cpuOK := cpuValues[explicitResourceContainers[1]]
			_, memoryOK := memoryValues[explicitResourceContainers[1]]
			return cpuOK && memoryOK &&
				len(cpuValues) == len(explicitResourceContainers) &&
				len(memoryValues) == len(explicitResourceContainers), nil
		}); err != nil {
			evidence.Negatives["single_business_series_recovery"] = err.Error()
			evidence.Negatives["single_resource_series_recovery"] = err.Error()
			return evidence, err
		}
		evidence.Negatives["single_business_series_recovery"] = "business series restored"
		evidence.Negatives["single_resource_series_recovery"] = "kubelet-resource app-1 CPU and memory restored"

		// Real target deletion: remove gamma and the kubelet-resource job from
		// the scrape config. Their up and business series must disappear after
		// the bounded deferral while the other targets remain healthy.
		include := map[string]bool{}
		for _, target := range targets {
			include[target] = target != "gamma"
		}
		deletedResource := syntheticResourceConfig{
			enabled:         false,
			honorTimestamps: resource.honorTimestamps,
		}
		if err := writeConfigFile(configPath, syntheticScrapeConfig(exporterPort, "30s", targets, aligned, include, deletedResource)); err != nil {
			return evidence, err
		}
		if err := waitFor(ctx, 110*time.Second, "deleted target disappears", func() (bool, error) {
			series, err := vmInstant(vmBase, `up{target="gamma"}`, "1ms")
			if err != nil {
				return false, err
			}
			if len(metricMap(series)) != 0 {
				return false, nil
			}
			others, err := vmInstant(vmBase, `up{target=~"alpha|beta|delta|epsilon"}`, "1ms")
			if err != nil {
				return false, err
			}
			values := metricMap(others)
			for _, target := range []string{"alpha", "beta", "delta", "epsilon"} {
				if values[target] != 1 {
					return false, nil
				}
			}
			resourceUp, err := vmInstant(vmBase, `up{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			if len(resourceUp) != 0 {
				return false, nil
			}
			cpu, err := vmInstant(vmBase, `container_cpu_usage_seconds_total{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			memory, err := vmInstant(vmBase, `container_memory_working_set_bytes{job="kubelet-resource"}`, "1ms")
			if err != nil {
				return false, err
			}
			return len(containerMetricMap(cpu)) == 0 && len(containerMetricMap(memory)) == 0, nil
		}); err != nil {
			evidence.Negatives["target_deletion"] = err.Error()
			evidence.Negatives["resource_target_deletion"] = err.Error()
			return evidence, err
		}
		evidence.Negatives["target_deletion"] = "gamma up absent; alpha/beta/delta/epsilon up=1"
		evidence.Negatives["resource_target_deletion"] = "kubelet-resource up, CPU and memory absent after target deletion"
	}

	// Verify the vmagent container never restarted and its config reloads were
	// all successful.
	if got := dockerContainerID(ctx, runner, agentName); got != initialAgentState {
		return evidence, fmt.Errorf("vmagent container changed during test: %q -> %q", initialAgentState, got)
	}
	if evidence.Raw.MaxGapMS == 0 {
		return evidence, fmt.Errorf("no raw samples exported")
	}
	if mode == "after" {
		if evidence.Resource.HonorTimestamps {
			return evidence, fmt.Errorf("after mode explicit resource job must not honor endpoint timestamps")
		}
		if len(evidence.Poll.Violations) != 0 {
			return evidence, fmt.Errorf("after mode saw %d instant query violations, first: %+v", len(evidence.Poll.Violations), evidence.Poll.Violations[0])
		}
		if len(evidence.Resource.InstantPoll.Violations) != 0 {
			return evidence, fmt.Errorf("after mode saw %d explicit resource instant violations", len(evidence.Resource.InstantPoll.Violations))
		}
		if evidence.RangeReplay.MissingPoints != 0 {
			return evidence, fmt.Errorf("after mode had %d missing generic range points: %v", evidence.RangeReplay.MissingPoints, evidence.RangeReplay.PerSeries)
		}
		if evidence.Resource.RangeReplay.MissingPoints != 0 {
			return evidence, fmt.Errorf("after mode had %d missing explicit resource range points: %v", evidence.Resource.RangeReplay.MissingPoints, evidence.Resource.RangeReplay.PerSeries)
		}
		if evidence.Raw.StaleMarkersDuringReload != 0 || evidence.Resource.StaleMarkersDuringReload != 0 {
			return evidence, fmt.Errorf(
				"after mode stored %d generic / %d explicit resource stale markers during reload",
				evidence.Raw.StaleMarkersDuringReload,
				evidence.Resource.StaleMarkersDuringReload,
			)
		}
		if evidence.Raw.MaxGapMS > 35000 {
			return evidence, fmt.Errorf("after mode raw max gap = %dms, want <=35000ms", evidence.Raw.MaxGapMS)
		}
		for _, key := range evidence.Resource.Series {
			record, ok := evidence.Resource.RawSamples[key]
			if !ok || record.Samples == 0 {
				return evidence, fmt.Errorf("after mode lacks raw samples for explicit resource series %s", key)
			}
			if record.StaleMarkers != 0 {
				return evidence, fmt.Errorf("after mode explicit resource series %s stored %d stale markers", key, record.StaleMarkers)
			}
			if record.MaxGapMS > 35000 {
				return evidence, fmt.Errorf("after mode explicit resource series %s raw max gap = %dms, want <=35000ms", key, record.MaxGapMS)
			}
		}
	} else {
		if !evidence.Resource.HonorTimestamps {
			return evidence, fmt.Errorf("before mode must run with the pre-fix honor_timestamps:true resource configuration")
		}
		if evidence.Resource.StaleMarkersDuringReload == 0 {
			return evidence, fmt.Errorf("before mode did not store an explicit resource stale marker during reload")
		}
		if len(evidence.Resource.InstantPoll.Violations) == 0 &&
			evidence.Resource.RangeReplay.MissingPoints == 0 {
			return evidence, fmt.Errorf("before mode did not reproduce an explicit resource query window")
		}
	}
	return evidence, nil
}
