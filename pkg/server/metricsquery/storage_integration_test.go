package metricsquery

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang/snappy"
	"google.golang.org/protobuf/encoding/protowire"
	"yce/pkg/server/metricsingest"
	"yce/pkg/server/store"
)

// The catalogue's expressions are only really checked by a real backend: a
// template that a test double never evaluates can still be a PromQL error, and
// the metric names come from the kubelet rather than from anything this
// repository controls.
//
// Point YCE_TEST_METRICS_STORAGE_URL at a disposable instance, for example
//
//	docker run -d -p 8428:8428 victoriametrics/victoria-metrics:v1.149.0
//	YCE_TEST_METRICS_STORAGE_URL=http://127.0.0.1:8428 go test ./pkg/server/metricsquery/
func TestCatalogueQueriesRunAgainstRealStorage(t *testing.T) {
	base := metricsStorageBase(t)
	clusterID := "00000000-0000-4000-8000-0000000000c1"
	// A second, empty Cluster proves an absent optional source answers "no
	// data" instead of a fabricated zero.
	emptyClusterID := "00000000-0000-4000-8000-0000000000c2"
	seedKubeletSamples(t, base, clusterID)
	coverage := loadCoverage(t)

	service, err := NewService(
		Config{QueryURL: base + "/prometheus", MinStep: 15 * time.Second},
		stubVisibility{visibility: Visibility{Global: true}},
		stubClusters{scopes: []store.ClusterScope{
			{ClusterID: clusterID, ClusterName: "probe", Status: "active"},
			{ClusterID: emptyClusterID, ClusterName: "empty", Status: "active"},
		}},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatal(err)
	}

	end := time.Now().UTC().Truncate(time.Minute)
	// VictoriaMetrics accepts a write before it is queryable, so the seed is
	// waited for once here rather than in every subtest below. Everything after
	// this point may treat an empty answer as the query's fault.
	memory := waitForSeed(t, service, clusterID, end)

	// The whole catalogue, read from the catalogue itself rather than listed
	// here: a query added without a line in this test would otherwise ship
	// unevaluated, which is the one thing this test exists to prevent. `top` is
	// supplied wherever the definition allows it; a query that does not is asked
	// unbounded, which is how the Console asks for Cluster totals.
	catalogueQueries := 0
	for _, definition := range Catalog() {
		definition := definition
		catalogueQueries++
		t.Run(definition.Name, func(t *testing.T) {
			input := Input{UserID: userID, Name: definition.Name, ClusterID: clusterID}
			if definition.SupportsTop {
				input.Top = 10
			}
			if definition.Kind == KindRange {
				input.Start = end.Add(-10 * time.Minute)
				input.End = end
				input.Step = time.Minute
			}
			result, err := service.Query(context.Background(), input)
			if err != nil {
				t.Fatalf("%s failed against storage: %v", definition.Name, err)
			}
			// A template that parses is not a template that reads anything. The
			// metric names, their labels and the joins between them come from
			// the kubelet and the two exporters rather than from this
			// repository, and a query naming a family nobody scrapes, or joining
			// on a label one side does not carry, answers nothing without ever
			// failing. In the Console that is an empty chart on a Cluster whose
			// collection is healthy — the one outcome no error path reports. The
			// fixture therefore seeds every family the catalogue reads, and the
			// expected series and values are declared per query rather than
			// read back from the answer.
			expectation, found := coverage.Queries[definition.Name]
			if !found {
				t.Fatalf("%s has no declared expectation", definition.Name)
			}
			assertCoverageResult(t, definition, expectation, result)
			if definition.Kind != KindRange {
				return
			}
			// The grid is produced by this Server, so it must be complete even
			// where storage returned nothing.
			for _, series := range result.Series {
				if len(series.Points) != 11 {
					t.Fatalf(
						"%s returned %d points, want the full grid",
						definition.Name,
						len(series.Points),
					)
				}
			}
		})
	}

	// A Namespace filter changes the expression rather than the parameters, so
	// every query that accepts one is evaluated a second time with it set.
	namespaceQueries := 0
	for _, definition := range Catalog() {
		if !definition.SupportsNamespace {
			continue
		}
		definition := definition
		namespaceQueries++
		t.Run(definition.Name+"/namespace", func(t *testing.T) {
			input := Input{
				UserID:    userID,
				Name:      definition.Name,
				ClusterID: clusterID,
				Namespace: "kube-system",
				Start:     end.Add(-10 * time.Minute),
				End:       end,
				Step:      time.Minute,
			}
			if definition.SupportsTop {
				input.Top = 10
			}
			result, err := service.Query(context.Background(), input)
			if err != nil {
				t.Fatalf("%s with a Namespace failed: %v", definition.Name, err)
			}
			// Every seeded object is in kube-system, so the filtered expression
			// has to select what the unfiltered one did. An injection that lands
			// in the wrong selector still parses and still returns nothing.
			if len(result.Series) == 0 {
				t.Fatalf(
					"%s selected nothing once filtered to the seeded Namespace",
					definition.Name,
				)
			}
		})
	}

	// The loops above are the directory contract, not a hand-picked sample. If
	// an entry stops being executed the gate must fail even though every test
	// that did run passed.
	if catalogueQueries != len(Catalog()) {
		t.Fatalf("executed %d of %d catalogue queries", catalogueQueries, len(Catalog()))
	}
	expectedNamespace := 0
	for _, definition := range Catalog() {
		if definition.SupportsNamespace {
			expectedNamespace++
		}
	}
	if namespaceQueries != expectedNamespace {
		t.Fatalf("executed %d of %d Namespace branches", namespaceQueries, expectedNamespace)
	}

	if len(memory.Series) != 1 {
		t.Fatalf("cluster_memory_usage returned %d series, want the seeded Cluster", len(memory.Series))
	}
	if memory.Series[0].ClusterID != clusterID {
		t.Fatalf("series Cluster = %q", memory.Series[0].ClusterID)
	}
	if memory.Series[0].ClusterName != "probe" {
		t.Fatalf("series Cluster name = %q", memory.Series[0].ClusterName)
	}

	// The rollup has to name the Deployment. Reporting the ReplicaSet would make
	// the same workload look like a different one after every rollout, and a
	// template that compiles cannot tell anyone whether the two-level join
	// actually resolved.
	workload, err := service.Query(context.Background(), Input{
		UserID:    userID,
		ClusterID: clusterID,
		Name:      "workload_memory_usage",
		Start:     end.Add(-10 * time.Minute),
		End:       end,
		Step:      time.Minute,
		Top:       10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(workload.Series) != 4 {
		t.Fatalf(
			"workload_memory_usage returned %d series, want the two Deployments, "+
				"the StatefulSet and the DaemonSet",
			len(workload.Series),
		)
	}
	workloadLabels := map[string]map[string]string{}
	for _, item := range workload.Series {
		labels := item.Labels
		workloadLabels[labels["namespace"]+"/"+labels["workload_kind"]+"/"+labels["workload"]] = labels
	}
	for _, key := range []string{
		"kube-system/Deployment/probe-app",
		"probe-other/Deployment/probe-app",
		"kube-system/StatefulSet/probe-set",
		"kube-system/DaemonSet/probe-agent",
	} {
		if _, present := workloadLabels[key]; !present {
			t.Fatalf("workload_memory_usage missing %s: %v", key, workloadLabels)
		}
	}
	labels := workloadLabels["kube-system/Deployment/probe-app"]
	if labels["workload"] != "probe-app" || labels["workload_kind"] != "Deployment" {
		t.Fatalf("workload labels = %v, want the Deployment behind the ReplicaSet", labels)
	}
	if labels["namespace"] != "kube-system" {
		t.Fatalf("workload namespace = %q", labels["namespace"])
	}

	// The same Deployment, ReplicaSet and Pod names exist in two Namespaces. A
	// filter that leaked outside its Namespace would either return both or
	// attribute the second one to the first.
	filteredWorkload, err := service.Query(context.Background(), Input{
		UserID:    userID,
		ClusterID: clusterID,
		Name:      "workload_memory_usage",
		Namespace: "probe-other",
		Start:     end.Add(-10 * time.Minute),
		End:       end,
		Step:      time.Minute,
		Top:       10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(filteredWorkload.Series) != 1 {
		t.Fatalf("workload_memory_usage in probe-other returned %d series, want its Deployment",
			len(filteredWorkload.Series))
	}
	if got := filteredWorkload.Series[0].Labels["namespace"]; got != "probe-other" {
		t.Fatalf("filtered workload namespace = %q, want probe-other", got)
	}

	// The kind-specific views are the shared rollup plus a filter. Reading one
	// of each proves the StatefulSet and DaemonSet ownership rows resolve to a
	// workload name rather than disappearing behind the Deployment-only join.
	for _, expected := range []struct {
		name, workload, kind string
	}{
		{"statefulset_cpu_usage", "probe-set", "StatefulSet"},
		{"daemonset_cpu_usage", "probe-agent", "DaemonSet"},
	} {
		result, err := service.Query(context.Background(), Input{
			UserID:    userID,
			ClusterID: clusterID,
			Name:      expected.name,
			Start:     end.Add(-10 * time.Minute),
			End:       end,
			Step:      time.Minute,
			Top:       10,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Series) != 1 {
			t.Fatalf("%s returned %d series, want one workload", expected.name, len(result.Series))
		}
		labels := result.Series[0].Labels
		if labels["workload"] != expected.workload || labels["workload_kind"] != expected.kind {
			t.Fatalf("%s labels = %v, want %s/%s",
				expected.name, labels, expected.kind, expected.workload)
		}
		if labels["namespace"] != "kube-system" {
			t.Fatalf("%s namespace = %q", expected.name, labels["namespace"])
		}
	}

	// Utilisation needs both sides of the division to survive the join.
	utilization, err := service.Query(context.Background(), Input{
		UserID:    userID,
		ClusterID: clusterID,
		Name:      "node_memory_utilization",
		Start:     end.Add(-10 * time.Minute),
		End:       end,
		Step:      time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(utilization.Series) != 1 {
		t.Fatalf("node_memory_utilization returned %d series, want the seeded Node", len(utilization.Series))
	}
	last := utilization.Series[0].Points[len(utilization.Series[0].Points)-1]
	// 1 GiB working set against 8 GiB allocatable.
	if last.Value == nil || math.Abs(*last.Value-0.125) > 0.001 {
		t.Fatalf("node_memory_utilization last point = %+v, want 0.125", last)
	}

	// The headline row is one query carrying several numbers under a label it
	// writes itself. A union whose branches collide would return fewer series
	// than it has branches, and the row would silently lose a tile.
	inventory, err := service.Query(context.Background(), Input{
		UserID:    userID,
		ClusterID: clusterID,
		Name:      "cluster_inventory",
	})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]float64{}
	for _, item := range inventory.Series {
		if len(item.Points) == 1 && item.Points[0].Value != nil {
			counts[item.Labels["resource"]] = *item.Points[0].Value
		}
	}
	for resource, want := range map[string]float64{
		"node": 1, "node_ready": 1, "pod_running": 4, "pod_pending": 0,
		"deployment": 2, "statefulset": 1, "daemonset": 1,
	} {
		if got, present := counts[resource]; !present || got != want {
			t.Fatalf("cluster_inventory %s = %v (present %t), want %v",
				resource, got, present, want)
		}
	}

	// The shortfall subtracts two unions that name their objects with different
	// labels. If the normalisation on either side is wrong the subtraction finds
	// no match and answers nothing at all, which looks exactly like a healthy
	// Cluster.
	shortfall, err := service.Query(context.Background(), Input{
		UserID:    userID,
		ClusterID: clusterID,
		Name:      "workload_replicas_unavailable",
		Start:     end.Add(-10 * time.Minute),
		End:       end,
		Step:      time.Minute,
		Top:       10,
	})
	if err != nil {
		t.Fatal(err)
	}
	missing := map[string]float64{}
	for _, item := range shortfall.Series {
		point := item.Points[len(item.Points)-1]
		if point.Value != nil {
			missing[item.Labels["namespace"]+"/"+item.Labels["workload_kind"]+"/"+item.Labels["workload"]] = *point.Value
		}
	}
	// 3 desired against 1 available, beside StatefulSets and DaemonSets that are
	// fully ready and must therefore report zero rather than disappear, and a
	// second Namespace whose Deployment is complete.
	if missing["kube-system/Deployment/probe-app"] != 2 {
		t.Fatalf("workload_replicas_unavailable = %v, want kube-system Deployment at 2", missing)
	}
	if missing["probe-other/Deployment/probe-app"] != 0 {
		t.Fatalf("workload_replicas_unavailable = %v, want probe-other Deployment at 0", missing)
	}
	if _, present := missing["kube-system/DaemonSet/probe-agent"]; !present {
		t.Fatalf("workload_replicas_unavailable dropped the ready DaemonSet: %v", missing)
	}

	// Pod density joins two families on the Node label. The Pod count comes from
	// one and the capacity from another, so a join that fails answers nothing.
	density, err := service.Query(context.Background(), Input{
		UserID:    userID,
		ClusterID: clusterID,
		Name:      "node_pod_utilization",
		Start:     end.Add(-10 * time.Minute),
		End:       end,
		Step:      time.Minute,
		Top:       10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(density.Series) != 1 {
		t.Fatalf("node_pod_utilization returned %d series, want the seeded Node", len(density.Series))
	}
	densityLast := density.Series[0].Points[len(density.Series[0].Points)-1]
	// Four Pods on the Node against 110 Pod slots.
	if densityLast.Value == nil || math.Abs(*densityLast.Value-4.0/110.0) > 0.0001 {
		t.Fatalf("node_pod_utilization last point = %+v, want 4/110", densityLast)
	}

	// The ratios whose denominator is guarded with `> 0`. A guard on the wrong
	// side of the join, or a join on a label only one side carries, removes the
	// series instead of answering wrongly — which the emptiness check above
	// already catches. What it cannot catch is a ratio that resolves to the
	// wrong pair, so each one is read for its value.
	//
	// 60 throttled periods per minute out of 600, a quarter of the quota's CPU
	// in use, and 4 GiB of a 10 GiB claim.
	for _, expected := range []struct {
		name  string
		value float64
	}{
		{"container_cpu_throttling", 0.1},
		{"namespace_quota_utilization", 0.25},
		{"pvc_utilization", 0.4},
		// Half of the seeded swap in use, ten and twenty milliseconds of device
		// time per operation, and a relist loop averaging a tenth of a second.
		// Each divides two families that a wrong join would silently pair with
		// the wrong partner.
		{"node_memory_swap_utilization", 0.5},
		{"node_disk_read_latency", 0.01},
		{"node_disk_write_latency", 0.02},
		{"node_kubelet_pleg_latency", 0.1},
	} {
		result, err := service.Query(context.Background(), Input{
			UserID:    userID,
			ClusterID: clusterID,
			Name:      expected.name,
			Start:     end.Add(-10 * time.Minute),
			End:       end,
			Step:      time.Minute,
			Top:       10,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Series) != 1 {
			t.Fatalf("%s returned %d series, want one", expected.name, len(result.Series))
		}
		points := result.Series[0].Points
		point := points[len(points)-1]
		if point.Value == nil || math.Abs(*point.Value-expected.value) > 0.001 {
			t.Fatalf("%s last point = %+v, want %v", expected.name, point, expected.value)
		}
	}

	// The GPU exporter reports framebuffer and BAR1 in MiB while the catalogue
	// declares bytes. Both the device-level and the rollup queries have to
	// convert, or a 4 GiB card reads as 4096 bytes in every GPU view.
	gpuMemory := int64(4_096) * 1024 * 1024
	for _, expected := range []struct {
		name      string
		namespace string
		value     float64
	}{
		{"gpu_memory_used", "", float64(gpuMemory)},
		{"gpu_cluster_memory_used", "", float64(gpuMemory)},
		{"gpu_bar1_total", "", float64(int64(1_024) * 1024 * 1024)},
		{"gpu_utilization", "", 0.5},
		{"gpu_pod_memory_used", "kube-system", float64(gpuMemory)},
	} {
		input := Input{
			UserID:    userID,
			ClusterID: clusterID,
			Name:      expected.name,
			Namespace: expected.namespace,
			Start:     end.Add(-10 * time.Minute),
			End:       end,
			Step:      time.Minute,
		}
		if definition, ok := lookup(expected.name); ok && definition.SupportsTop {
			input.Top = 10
		}
		result, err := service.Query(context.Background(), input)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Series) != 1 {
			t.Fatalf("%s returned %d series, want one GPU", expected.name, len(result.Series))
		}
		points := result.Series[0].Points
		point := points[len(points)-1]
		if point.Value == nil || math.Abs(*point.Value-expected.value) > 0.001 {
			t.Fatalf("%s last point = %+v, want %v", expected.name, point, expected.value)
		}
	}

	// The optional targets have to report under the job the catalogue selects.
	// A component chart that only parses is still empty on a healthy Cluster if
	// the job name and the exporter's family drifted apart.
	apiserver, err := service.Query(context.Background(), Input{
		UserID:    userID,
		ClusterID: clusterID,
		Name:      "apiserver_up",
		Start:     end.Add(-10 * time.Minute),
		End:       end,
		Step:      time.Minute,
		Top:       10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(apiserver.Series) != 1 {
		t.Fatalf("apiserver_up returned %d series, want one target", len(apiserver.Series))
	}
	apiserverPoint := apiserver.Series[0].Points[len(apiserver.Series[0].Points)-1]
	if apiserverPoint.Value == nil || *apiserverPoint.Value != 1 {
		t.Fatalf("apiserver_up = %+v, want 1", apiserverPoint)
	}

	// 9,000 NOERROR responses out of 9,500 total per minute.
	coredns, err := service.Query(context.Background(), Input{
		UserID:    userID,
		ClusterID: clusterID,
		Name:      "coredns_success_rate",
		Start:     end.Add(-10 * time.Minute),
		End:       end,
		Step:      time.Minute,
		Top:       10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(coredns.Series) != 1 {
		t.Fatalf("coredns_success_rate returned %d series, want one target", len(coredns.Series))
	}
	corednsPoint := coredns.Series[0].Points[len(coredns.Series[0].Points)-1]
	if corednsPoint.Value == nil || math.Abs(*corednsPoint.Value-9000.0/9500.0) > 0.001 {
		t.Fatalf("coredns_success_rate = %+v, want 9000/9500", corednsPoint)
	}

	// Pod-level GPU views keep the Namespace and Pod identity the device
	// mapping gives them.
	gpuPod, err := service.Query(context.Background(), Input{
		UserID:    userID,
		ClusterID: clusterID,
		Name:      "gpu_pod_utilization",
		Namespace: "kube-system",
		Start:     end.Add(-10 * time.Minute),
		End:       end,
		Step:      time.Minute,
		Top:       10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(gpuPod.Series) != 1 {
		t.Fatalf("gpu_pod_utilization returned %d series, want one Pod", len(gpuPod.Series))
	}
	gpuLabels := gpuPod.Series[0].Labels
	if gpuLabels["namespace"] != "kube-system" || gpuLabels["pod"] != "probe-pod" {
		t.Fatalf("gpu_pod_utilization labels = %v", gpuLabels)
	}
	gpuPoint := gpuPod.Series[0].Points[len(gpuPod.Series[0].Points)-1]
	if gpuPoint.Value == nil || math.Abs(*gpuPoint.Value-0.5) > 0.001 {
		t.Fatalf("gpu_pod_utilization = %+v, want 0.5", gpuPoint)
	}

	// A Cluster with no GPU exporter or no CoreDNS endpoint has no series for
	// those views. Answering zero would invent a healthy GPU fleet or a silent
	// DNS server, which is worse than the empty chart the client already knows
	// how to render.
	for _, name := range []string{"gpu_utilization", "coredns_requests"} {
		input := Input{
			UserID:    userID,
			ClusterID: emptyClusterID,
			Name:      name,
			Start:     end.Add(-10 * time.Minute),
			End:       end,
			Step:      time.Minute,
		}
		if definition, ok := lookup(name); ok && definition.SupportsTop {
			input.Top = 10
		}
		result, err := service.Query(context.Background(), input)
		if err != nil {
			t.Fatalf("%s on an empty Cluster failed: %v", name, err)
		}
		if len(result.Series) != 0 {
			t.Fatalf("%s on an empty Cluster returned %d series, want none",
				name, len(result.Series))
		}
	}

	// Collection health averages the collector's own scrape results. The fixture
	// has eleven scrape targets, one of which is down, so a Cluster that reports
	// 1 here is one whose failing target is being averaged away rather than
	// counted.
	health, err := service.Query(context.Background(), Input{
		UserID:    userID,
		ClusterID: clusterID,
		Name:      "collection_health",
	})
	if err != nil {
		t.Fatal(err)
	}
	const upTargets, failingTargets = 11, 1
	if len(health.Series) != 1 || health.Series[0].Points[0].Value == nil ||
		math.Abs(*health.Series[0].Points[0].Value-
			float64(upTargets-failingTargets)/float64(upTargets)) > 0.0001 {
		t.Fatalf("collection_health = %+v, want one series at 10/11", health.Series)
	}

	// The container state charts read a reason the Agent's scrape filter keeps.
	// The two lists are shared, and a selector that drifted from the filter is
	// an empty chart for the fault an operator is most likely to be looking for.
	terminated, err := service.Query(context.Background(), Input{
		UserID:    userID,
		ClusterID: clusterID,
		Name:      "pod_container_terminated",
		Start:     end.Add(-10 * time.Minute),
		End:       end,
		Step:      time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(terminated.Series) != 1 || terminated.Series[0].Labels["reason"] != "OOMKilled" {
		t.Fatalf("pod_container_terminated = %+v, want the seeded OOMKilled series", terminated.Series)
	}
}

// TestGPUPodOwnershipAgainstRealStorage runs the GPU Pod queries against a
// disposable backend. The fixture carries the shapes a scrape can produce: one
// Pod name in two Namespaces, and a device with no workload binding. The
// exporter's own target labels must never be what these queries read.
func TestGPUPodOwnershipAgainstRealStorage(t *testing.T) {
	base := metricsStorageBase(t)
	clusterID := "00000000-0000-4000-8000-0000000000f1"
	end := time.Now().UTC().Truncate(time.Minute)
	response, err := http.Post(
		base+"/api/v1/write",
		"application/x-protobuf",
		bytes.NewReader(snappy.Encode(nil, seedGPUPodOwnershipSamples(clusterID, end.UnixMilli()))),
	)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode >= 300 {
		t.Fatalf("seed write status %d", response.StatusCode)
	}

	service, err := NewService(
		Config{QueryURL: base + "/prometheus", MinStep: 15 * time.Second},
		stubVisibility{visibility: Visibility{Global: true}},
		stubClusters{scopes: []store.ClusterScope{
			{ClusterID: clusterID, ClusterName: "gpu", Status: "active"},
		}},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatal(err)
	}

	query := func(name, namespace string, top int) Result {
		t.Helper()
		result, err := service.Query(context.Background(), Input{
			UserID:    userID,
			ClusterID: clusterID,
			Name:      name,
			Namespace: namespace,
			Start:     end.Add(-10 * time.Minute),
			End:       end,
			Step:      time.Minute,
			Top:       top,
		})
		if err != nil {
			t.Fatalf("%s failed against storage: %v", name, err)
		}
		return result
	}
	lastValue := func(result Result) float64 {
		t.Helper()
		if len(result.Series) != 1 {
			t.Fatalf("query returned %d series, want one", len(result.Series))
		}
		points := result.Series[0].Points
		point := points[len(points)-1]
		if point.Value == nil {
			t.Fatalf("query returned an empty last point")
		}
		return *point.Value
	}

	deadline := time.Now().Add(30 * time.Second)
	for len(query("gpu_cluster_count", "", 0).Series) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the GPU seed never became queryable")
		}
		time.Sleep(time.Second)
	}

	// The unbound device still counts towards the Cluster and Node rollups.
	if value := lastValue(query("gpu_cluster_count", "", 0)); value != 3 {
		t.Fatalf("gpu_cluster_count = %v, want 3 devices", value)
	}
	if value := lastValue(query("gpu_cluster_utilization", "", 0)); math.Abs(value-0.45) > 0.001 {
		t.Fatalf("gpu_cluster_utilization = %v, want the mean of all devices", value)
	}
	if value := lastValue(query("gpu_cluster_memory_used", "", 0)); math.Abs(value-6_656*1024*1024) > 1 {
		t.Fatalf("gpu_cluster_memory_used = %v, want every device in bytes", value)
	}

	// The Pod rollup keeps the two same-named Pods apart and drops the device
	// that has no workload binding instead of grouping it into an empty Pod.
	pods := query("gpu_pod_utilization", "", 10)
	if len(pods.Series) != 2 {
		t.Fatalf("gpu_pod_utilization returned %d series, want the two bound Pods", len(pods.Series))
	}
	utilization := map[string]float64{}
	for _, series := range pods.Series {
		if series.Labels["pod"] == "" || series.Labels["pod"] == "dcgm-exporter-1" {
			t.Fatalf("gpu_pod_utilization returned a non-workload Pod: %v", series.Labels)
		}
		points := series.Points
		point := points[len(points)-1]
		if point.Value == nil {
			t.Fatalf("gpu_pod_utilization returned an empty last point")
		}
		utilization[series.Labels["namespace"]] = *point.Value
	}
	if math.Abs(utilization["tenant-a"]-0.5) > 0.001 ||
		math.Abs(utilization["tenant-b"]-0.75) > 0.001 {
		t.Fatalf("gpu_pod_utilization = %v, want each Namespace's own Pod", utilization)
	}
	for namespace, want := range map[string]float64{
		"tenant-a": 4_096 * 1024 * 1024,
		"tenant-b": 2_048 * 1024 * 1024,
	} {
		if value := lastValue(query("gpu_pod_memory_used", namespace, 10)); math.Abs(value-want) > 1 {
			t.Fatalf("gpu_pod_memory_used in %s = %v, want %v", namespace, value, want)
		}
	}

	// The device view keeps the unbound GPU, with no Pod invented for it.
	devices := query("gpu_utilization", "", 10)
	if len(devices.Series) != 3 {
		t.Fatalf("gpu_utilization returned %d series, want all three devices", len(devices.Series))
	}
	unbound := false
	for _, series := range devices.Series {
		if series.Labels["gpu"] == "2" {
			unbound = series.Labels["pod"] == "" && series.Labels["namespace"] == ""
		}
	}
	if !unbound {
		t.Fatalf("the unbound device is missing or was assigned a Pod: %+v", devices.Series)
	}
}

// waitForSeed polls one query until the seeded samples are queryable, and
// returns its answer so the caller can assert on it rather than ask twice.
//
// Polled rather than read once: VictoriaMetrics acknowledges a write before it
// serves it, and failing on the first miss would make every assertion below
// flaky for a reason that has nothing to do with YCE. The Cluster memory gauge
// is the probe because it is written directly, without a join or a rate.
//
// The wait is for the newest point of the grid, not merely for the series to
// exist. The two are not the same moment: the older samples of a batch become
// queryable before the newest one, and a gate that stops at "something is
// there" lets the assertions below run against a grid whose last step is still
// empty — which they then report as a broken join rather than as a slow write.
func waitForSeed(t *testing.T, service *Service, clusterID string, end time.Time) Result {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		result, err := service.Query(context.Background(), Input{
			UserID:    userID,
			ClusterID: clusterID,
			Name:      "cluster_memory_usage",
			Start:     end.Add(-10 * time.Minute),
			End:       end,
			Step:      time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		if seedIsQueryable(result) || time.Now().After(deadline) {
			return result
		}
		time.Sleep(time.Second)
	}
}

func seedIsQueryable(result Result) bool {
	if len(result.Series) == 0 {
		return false
	}
	points := result.Series[0].Points
	return len(points) > 0 && points[len(points)-1].Value != nil
}

// seedKubeletSamples writes the metrics the generated scrape configuration
// collects, under the scope label the ingest gateway applies.
func seedKubeletSamples(t *testing.T, base string, clusterID string) {
	t.Helper()
	now := time.Now()
	var body []byte
	for offset := 10; offset >= 0; offset-- {
		at := now.Add(-time.Duration(offset) * time.Minute).UnixMilli()
		body = append(body, series(map[string]string{
			"__name__":                 "node_cpu_usage_seconds_total",
			"node":                     "probe-node",
			metricsingest.ClusterLabel: clusterID,
		}, float64(100-offset), at)...)
		body = append(body, series(map[string]string{
			"__name__":                 "node_memory_working_set_bytes",
			"node":                     "probe-node",
			metricsingest.ClusterLabel: clusterID,
		}, 1<<30, at)...)
		body = append(body, series(map[string]string{
			"__name__":                 "pod_cpu_usage_seconds_total",
			"namespace":                "kube-system",
			"pod":                      "probe-pod",
			metricsingest.ClusterLabel: clusterID,
		}, float64(50-offset), at)...)
		body = append(body, series(map[string]string{
			"__name__":                 "pod_memory_working_set_bytes",
			"namespace":                "kube-system",
			"pod":                      "probe-pod",
			metricsingest.ClusterLabel: clusterID,
		}, 1<<28, at)...)
		// The same endpoint reports the containers inside the Pod. A Pod is a
		// group of processes, and the container level is the only one that says
		// which of them is the one consuming.
		body = append(body, series(map[string]string{
			"__name__":                 "container_cpu_usage_seconds_total",
			"namespace":                "kube-system",
			"pod":                      "probe-pod",
			"container":                "app",
			metricsingest.ClusterLabel: clusterID,
		}, float64(40-offset), at)...)
		body = append(body, series(map[string]string{
			"__name__":                 "container_memory_working_set_bytes",
			"namespace":                "kube-system",
			"pod":                      "probe-pod",
			"container":                "app",
			metricsingest.ClusterLabel: clusterID,
		}, 1<<27, at)...)
		// The collector's own view of its targets. Two of them, one answering
		// and one not, because a Cluster where everything is up cannot tell a
		// working average from a constant.
		body = append(body, series(map[string]string{
			"__name__":                 "up",
			"job":                      "kubelet-resource",
			"node":                     "probe-node",
			metricsingest.ClusterLabel: clusterID,
		}, 1, at)...)
		body = append(body, series(map[string]string{
			"__name__":                 "up",
			"job":                      "node-exporter",
			"node":                     "probe-node",
			metricsingest.ClusterLabel: clusterID,
		}, 0, at)...)
		// The rest of what the collector writes about its own scrapes. They
		// have been in storage since the first install and were never read;
		// the collection quality view is what reads them.
		for _, meta := range []struct {
			name  string
			value float64
		}{
			{"scrape_duration_seconds", 0.4},
			{"scrape_samples_post_metric_relabeling", 1_200},
			{"scrape_series_added", 3},
		} {
			body = append(body, series(map[string]string{
				"__name__":                 meta.name,
				"job":                      "kubelet-resource",
				"node":                     "probe-node",
				metricsingest.ClusterLabel: clusterID,
			}, meta.value, at)...)
		}
		// The node exporter's report on its own collectors. One of them is
		// failing, which is what separates "nothing to report" from "this
		// collector cannot run on this Node".
		body = append(body, series(map[string]string{
			"__name__":                 "node_scrape_collector_success",
			"collector":                "pressure",
			"node":                     "probe-node",
			metricsingest.ClusterLabel: clusterID,
		}, 0, at)...)
		body = append(body, seedObjectSamples(clusterID, at)...)
		body = append(body, seedObjectDetailSamples(clusterID, at)...)
		body = append(body, seedNodeSamples(clusterID, at, offset)...)
		body = append(body, seedCadvisorSamples(clusterID, at, offset)...)
		body = append(body, seedContainerDetailSamples(clusterID, at, offset)...)
		body = append(body, seedWorkloadPodSamples(clusterID, at, offset)...)
		body = append(body, seedVolumeStatsSamples(clusterID, at)...)
		body = append(body, seedKubeletHealthSamples(clusterID, at, offset)...)
		body = append(body, seedKubeletComponentSamples(clusterID, at, offset)...)
		body = append(body, seedControlPlaneSamples(clusterID, at, offset)...)
		body = append(body, seedCoreDNSSamples(clusterID, at, offset)...)
		body = append(body, seedGPUSamples(clusterID, at)...)
	}
	response, err := http.Post(
		base+"/api/v1/write",
		"application/x-protobuf",
		bytes.NewReader(snappy.Encode(nil, body)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 300 {
		t.Fatalf("seed write status %d", response.StatusCode)
	}
}

// seedObjectSamples writes the kube-state-metrics families the utilisation,
// request and workload queries read.
//
// The Pod is owned by a ReplicaSet which is owned by a Deployment, because that
// is the two-level case the workload rollup exists for: a template that only
// handled the direct owner would pass a one-level fixture and report the
// ReplicaSet's generated name to every operator in production.
func seedObjectSamples(clusterID string, at int64) []byte {
	var body []byte
	for _, sample := range []struct {
		labels map[string]string
		value  float64
	}{
		{map[string]string{
			"__name__": "kube_node_status_allocatable",
			"node":     "probe-node", "resource": "cpu", "unit": "core",
		}, 4},
		{map[string]string{
			"__name__": "kube_node_status_allocatable",
			"node":     "probe-node", "resource": "memory", "unit": "byte",
		}, 8 << 30},
		{map[string]string{
			"__name__":  "kube_pod_container_resource_requests",
			"namespace": "kube-system", "pod": "probe-pod", "container": "app",
			"node": "probe-node", "resource": "cpu", "unit": "core",
		}, 0.5},
		{map[string]string{
			"__name__":  "kube_pod_container_resource_requests",
			"namespace": "kube-system", "pod": "probe-pod", "container": "app",
			"node": "probe-node", "resource": "memory", "unit": "byte",
		}, 512 << 20},
		{map[string]string{
			"__name__":  "kube_pod_container_resource_limits",
			"namespace": "kube-system", "pod": "probe-pod", "container": "app",
			"node": "probe-node", "resource": "cpu", "unit": "core",
		}, 1},
		{map[string]string{
			"__name__":  "kube_pod_container_resource_limits",
			"namespace": "kube-system", "pod": "probe-pod", "container": "app",
			"node": "probe-node", "resource": "memory", "unit": "byte",
		}, 1 << 30},
		{map[string]string{
			"__name__": "kube_pod_owner", "namespace": "kube-system",
			"pod": "probe-pod", "owner_kind": "ReplicaSet", "owner_name": "probe-rs",
		}, 1},
		{map[string]string{
			"__name__": "kube_replicaset_owner", "namespace": "kube-system",
			"replicaset": "probe-rs", "owner_kind": "Deployment", "owner_name": "probe-app",
		}, 1},
		{map[string]string{
			"__name__":  "kube_pod_container_status_restarts_total",
			"namespace": "kube-system", "pod": "probe-pod", "container": "app",
		}, 3},
		{map[string]string{
			"__name__": "kube_node_status_capacity",
			"node":     "probe-node", "resource": "pods", "unit": "integer",
		}, 110},
		{map[string]string{
			"__name__": "kube_pod_info", "namespace": "kube-system",
			"pod": "probe-pod", "node": "probe-node",
		}, 1},
		{map[string]string{
			"__name__": "kube_node_status_condition",
			"node":     "probe-node", "condition": "Ready", "status": "true",
		}, 1},
		{map[string]string{
			"__name__": "kube_node_status_condition",
			"node":     "probe-node", "condition": "MemoryPressure", "status": "true",
		}, 0},
		{map[string]string{
			"__name__": "kube_pod_status_phase", "namespace": "kube-system",
			"pod": "probe-pod", "phase": "Running",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_status_phase", "namespace": "kube-system",
			"pod": "probe-pod", "phase": "Pending",
		}, 0},
		{map[string]string{
			"__name__":  "kube_deployment_status_replicas",
			"namespace": "kube-system", "deployment": "probe-app",
		}, 3},
		{map[string]string{
			"__name__":  "kube_deployment_status_replicas_available",
			"namespace": "kube-system", "deployment": "probe-app",
		}, 1},
		{map[string]string{
			"__name__":  "kube_statefulset_status_replicas",
			"namespace": "kube-system", "statefulset": "probe-set",
		}, 2},
		{map[string]string{
			"__name__":  "kube_statefulset_status_replicas_ready",
			"namespace": "kube-system", "statefulset": "probe-set",
		}, 2},
		{map[string]string{
			"__name__":  "kube_daemonset_status_desired_number_scheduled",
			"namespace": "kube-system", "daemonset": "probe-agent",
		}, 1},
		{map[string]string{
			"__name__":  "kube_daemonset_status_number_ready",
			"namespace": "kube-system", "daemonset": "probe-agent",
		}, 1},
		// A quota with room left, so the ratio has a denominator to divide by.
		// The `hard` side is guarded with `> 0` in the template, and a fixture
		// without it would drop the whole series rather than answer wrongly.
		{map[string]string{
			"__name__": "kube_resourcequota", "namespace": "kube-system",
			"resourcequota": "probe-quota", "resource": "requests.cpu", "type": "hard",
		}, 8},
		{map[string]string{
			"__name__": "kube_resourcequota", "namespace": "kube-system",
			"resourcequota": "probe-quota", "resource": "requests.cpu", "type": "used",
		}, 2},
		// The container state families. Both are filtered by reason at the
		// scrape, so the fixture uses reasons from that same shared list: one
		// the Agent keeps proves the selector and the filter still agree.
		{map[string]string{
			"__name__":  "kube_pod_container_status_waiting_reason",
			"namespace": "kube-system", "pod": "probe-pod", "container": "app",
			"reason": "CrashLoopBackOff",
		}, 1},
		{map[string]string{
			"__name__":  "kube_pod_container_status_last_terminated_reason",
			"namespace": "kube-system", "pod": "probe-pod", "container": "app",
			"reason": "OOMKilled",
		}, 1},
		// A Node that is schedulable and a Pod that is ready and placed. Both
		// families report the healthy case as a number rather than as an absent
		// series, which is what the queries reading them count on.
		{map[string]string{
			"__name__": "kube_node_spec_unschedulable", "node": "probe-node",
		}, 0},
		{map[string]string{
			"__name__": "kube_pod_status_ready", "namespace": "kube-system",
			"pod": "probe-pod", "condition": "true",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_status_unschedulable", "namespace": "kube-system",
			"pod": "probe-pod",
		}, 0},
		// Batch work, which the replica families deliberately exclude.
		{map[string]string{
			"__name__": "kube_job_status_active", "namespace": "kube-system",
			"job_name": "probe-job",
		}, 1},
		{map[string]string{
			"__name__": "kube_job_status_failed", "namespace": "kube-system",
			"job_name": "probe-job",
		}, 2},
		// The storage objects the kubelet's volume statistics cannot report: it
		// measures what it has mounted, and a claim nothing could bind is
		// precisely what is missing from that view.
		{map[string]string{
			"__name__":  "kube_persistentvolumeclaim_status_phase",
			"namespace": "kube-system", "persistentvolumeclaim": "probe-claim",
			"phase": "Bound",
		}, 1},
		{map[string]string{
			"__name__":         "kube_persistentvolume_status_phase",
			"persistentvolume": "probe-volume", "phase": "Bound",
		}, 1},
	} {
		sample.labels[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(sample.labels, sample.value, at)...)
	}
	return body
}

// seedNodeSamples writes the node-exporter families the disk, network and
// saturation queries read.
//
// The offset is the sample's position in the seeded window. The counters the
// saturation queries read are rated against a guarded denominator, and a
// counter that never moves makes that guard drop the series entirely — the
// query then answers nothing while looking exactly like a healthy Node.
func seedNodeSamples(clusterID string, at int64, offset int) []byte {
	var body []byte
	for _, sample := range []struct {
		labels map[string]string
		value  float64
	}{
		{map[string]string{
			"__name__": "node_filesystem_avail_bytes",
			"node":     "probe-node", "mountpoint": "/", "device": "/dev/sda1",
		}, 40 << 30},
		{map[string]string{
			"__name__": "node_filesystem_size_bytes",
			"node":     "probe-node", "mountpoint": "/", "device": "/dev/sda1",
		}, 100 << 30},
		{map[string]string{
			"__name__": "node_network_receive_bytes_total",
			"node":     "probe-node", "device": "eth0",
		}, 1_000_000},
		{map[string]string{
			"__name__": "node_network_transmit_bytes_total",
			"node":     "probe-node", "device": "eth0",
		}, 2_000_000},
		{map[string]string{
			"__name__": "node_disk_read_bytes_total",
			"node":     "probe-node", "device": "sda",
		}, 3_000_000},
		{map[string]string{
			"__name__": "node_disk_written_bytes_total",
			"node":     "probe-node", "device": "sda",
		}, 4_000_000},
		{map[string]string{
			"__name__": "node_filesystem_files",
			"node":     "probe-node", "mountpoint": "/", "device": "/dev/sda1",
		}, 1_000_000},
		{map[string]string{
			"__name__": "node_filesystem_files_free",
			"node":     "probe-node", "mountpoint": "/", "device": "/dev/sda1",
		}, 900_000},
		{map[string]string{
			"__name__": "node_cpu_seconds_total",
			"node":     "probe-node", "cpu": "0", "mode": "idle",
		}, 900_000},
		{map[string]string{
			"__name__": "node_cpu_seconds_total",
			"node":     "probe-node", "cpu": "0", "mode": "iowait",
		}, 1_000},
		// A virtualised Node's fourth mode. The mode breakdown reads every mode
		// that is not idle, and steal is the one an operator cannot act on from
		// inside the Cluster.
		{map[string]string{
			"__name__": "node_cpu_seconds_total",
			"node":     "probe-node", "cpu": "0", "mode": "steal",
		}, 500},
		{map[string]string{
			"__name__": "node_cpu_seconds_total",
			"node":     "probe-node", "cpu": "0", "mode": "system",
		}, 20_000},
		{map[string]string{
			"__name__": "node_memory_MemAvailable_bytes", "node": "probe-node",
		}, 6 << 30},
		{map[string]string{"__name__": "node_load1", "node": "probe-node"}, 1.5},
		{map[string]string{"__name__": "node_load5", "node": "probe-node"}, 1.2},
		{map[string]string{"__name__": "node_load15", "node": "probe-node"}, 0.9},
		{map[string]string{
			"__name__": "node_disk_io_time_seconds_total",
			"node":     "probe-node", "device": "sda",
		}, 500},
		// The memory the kernel keeps for itself, none of which is in any
		// container's working set.
		{map[string]string{
			"__name__": "node_memory_Slab_bytes", "node": "probe-node",
		}, 1 << 29},
		{map[string]string{
			"__name__": "node_memory_PageTables_bytes", "node": "probe-node",
		}, 1 << 26},
		{map[string]string{
			"__name__": "node_memory_KernelStack_bytes", "node": "probe-node",
		}, 1 << 24},
		{map[string]string{
			"__name__": "node_memory_Committed_AS_bytes", "node": "probe-node",
		}, 6 << 30},
		{map[string]string{
			"__name__": "node_memory_CommitLimit_bytes", "node": "probe-node",
		}, 12 << 30},
		// Swap, which a Kubernetes Node usually has none of: the ratio guards
		// its denominator, so a Node reporting a total of zero is dropped rather
		// than divided by nothing. The fixture gives it swap so the guard itself
		// is exercised.
		{map[string]string{
			"__name__": "node_memory_SwapTotal_bytes", "node": "probe-node",
		}, 2 << 30},
		{map[string]string{
			"__name__": "node_memory_SwapFree_bytes", "node": "probe-node",
		}, 1 << 30},
		{map[string]string{
			"__name__": "node_procs_running", "node": "probe-node",
		}, 3},
		{map[string]string{
			"__name__": "node_procs_blocked", "node": "probe-node",
		}, 1},
		{map[string]string{
			"__name__": "node_filefd_allocated", "node": "probe-node",
		}, 8_192},
		{map[string]string{
			"__name__": "node_filefd_maximum", "node": "probe-node",
		}, 1_048_576},
		// Booted a day ago, so uptime is a positive number rather than a clock
		// difference that happens to land near zero.
		{map[string]string{
			"__name__": "node_boot_time_seconds", "node": "probe-node",
		}, float64(time.Now().Add(-24 * time.Hour).Unix())},
		// A clock a little behind, and disciplined. The offset is read as a
		// magnitude, so the negative value here proves the query does not rank
		// a Node that is behind below one that is exactly right.
		{map[string]string{
			"__name__": "node_timex_offset_seconds", "node": "probe-node",
		}, -0.002},
		{map[string]string{
			"__name__": "node_timex_sync_status", "node": "probe-node",
		}, 1},
		// The filesystem fault flags, both clear: a Cluster with none is the
		// normal case, and the queries still have to answer with a series.
		{map[string]string{
			"__name__": "node_filesystem_readonly",
			"node":     "probe-node", "mountpoint": "/", "device": "/dev/sda1",
		}, 0},
		{map[string]string{
			"__name__": "node_filesystem_device_error",
			"node":     "probe-node", "mountpoint": "/", "device": "/dev/sda1",
		}, 0},
		{map[string]string{
			"__name__": "node_netstat_Tcp_CurrEstab", "node": "probe-node",
		}, 420},
		{map[string]string{
			"__name__": "node_sockstat_TCP_tw", "node": "probe-node",
		}, 1_200},
		{map[string]string{
			"__name__": "node_sockstat_TCP_mem_bytes", "node": "probe-node",
		}, 4 << 20},
		{map[string]string{
			"__name__": "node_sockstat_UDP_mem_bytes", "node": "probe-node",
		}, 1 << 20},
		{map[string]string{
			"__name__": "node_network_receive_errs_total",
			"node":     "probe-node", "device": "eth0",
		}, 1},
		{map[string]string{
			"__name__": "node_network_transmit_errs_total",
			"node":     "probe-node", "device": "eth0",
		}, 2},
		{map[string]string{
			"__name__": "node_network_receive_drop_total",
			"node":     "probe-node", "device": "eth0",
		}, 3},
		{map[string]string{
			"__name__": "node_network_transmit_drop_total",
			"node":     "probe-node", "device": "eth0",
		}, 4},
		// Conntrack is a pair of gauges rather than a counter: the table's
		// occupancy against the table's size.
		{map[string]string{
			"__name__": "node_nf_conntrack_entries", "node": "probe-node",
		}, 16_384},
		{map[string]string{
			"__name__": "node_nf_conntrack_entries_limit", "node": "probe-node",
		}, 131_072},
	} {
		sample.labels[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(sample.labels, sample.value, at)...)
	}
	// The counters, which have to advance across the window to survive their
	// own rate. The netstat names are the four the exporter is configured to
	// expose; the pressure names need a kernel with /proc/pressure, which is
	// the one family a real Node may legitimately answer nothing for.
	for _, sample := range []struct {
		labels map[string]string
		base   float64
		step   float64
	}{
		{map[string]string{
			"__name__": "node_netstat_Tcp_OutSegs", "node": "probe-node",
		}, 1_000_000, 10_000},
		{map[string]string{
			"__name__": "node_netstat_Tcp_RetransSegs", "node": "probe-node",
		}, 10_000, 100},
		{map[string]string{
			"__name__": "node_netstat_TcpExt_ListenDrops", "node": "probe-node",
		}, 100, 6},
		{map[string]string{
			"__name__": "node_netstat_TcpExt_ListenOverflows", "node": "probe-node",
		}, 50, 6},
		{map[string]string{
			"__name__": "node_pressure_cpu_waiting_seconds_total", "node": "probe-node",
		}, 100, 3},
		{map[string]string{
			"__name__": "node_pressure_memory_waiting_seconds_total", "node": "probe-node",
		}, 50, 1.5},
		{map[string]string{
			"__name__": "node_pressure_io_waiting_seconds_total", "node": "probe-node",
		}, 20, 0.6},
		// The four UDP counters cluster DNS fails behind.
		{map[string]string{
			"__name__": "node_netstat_Udp_InErrors", "node": "probe-node",
		}, 10, 1},
		{map[string]string{
			"__name__": "node_netstat_Udp_RcvbufErrors", "node": "probe-node",
		}, 5, 1},
		{map[string]string{
			"__name__": "node_netstat_Udp_SndbufErrors", "node": "probe-node",
		}, 2, 1},
		{map[string]string{
			"__name__": "node_netstat_Udp_NoPorts", "node": "probe-node",
		}, 7, 1},
		// Packets beside the bytes already seeded: a link is rated for both, and
		// the packet ceiling is the one small requests reach first.
		{map[string]string{
			"__name__": "node_network_receive_packets_total",
			"node":     "probe-node", "device": "eth0",
		}, 100_000, 6_000},
		{map[string]string{
			"__name__": "node_network_transmit_packets_total",
			"node":     "probe-node", "device": "eth0",
		}, 90_000, 4_800},
		// Pages still moving between memory and disk, which is the state the
		// swap ratio alone cannot distinguish from swap that was filled once.
		{map[string]string{
			"__name__": "node_vmstat_pswpin", "node": "probe-node",
		}, 500, 30},
		{map[string]string{
			"__name__": "node_vmstat_pswpout", "node": "probe-node",
		}, 400, 24},
		{map[string]string{
			"__name__": "node_context_switches_total", "node": "probe-node",
		}, 1_000_000, 60_000},
		{map[string]string{
			"__name__": "node_intr_total", "node": "probe-node",
		}, 2_000_000, 120_000},
		{map[string]string{
			"__name__": "node_vmstat_pgmajfault", "node": "probe-node",
		}, 1_000, 60},
		{map[string]string{
			"__name__": "node_vmstat_oom_kill", "node": "probe-node",
		}, 2, 1},
		// Disk service time. The completion counters advance because the
		// latency queries divide by their rate under a `> 0` guard: a device
		// that completed nothing has no average service time, and the guard
		// drops it rather than reporting one.
		//
		// Ten reads a second taking 100 ms of device time in total, and twenty
		// writes a second taking 400 ms: 10 ms and 20 ms per operation.
		{map[string]string{
			"__name__": "node_disk_reads_completed_total",
			"node":     "probe-node", "device": "sda",
		}, 10_000, 600},
		{map[string]string{
			"__name__": "node_disk_writes_completed_total",
			"node":     "probe-node", "device": "sda",
		}, 20_000, 1_200},
		{map[string]string{
			"__name__": "node_disk_read_time_seconds_total",
			"node":     "probe-node", "device": "sda",
		}, 100, 6},
		{map[string]string{
			"__name__": "node_disk_write_time_seconds_total",
			"node":     "probe-node", "device": "sda",
		}, 200, 24},
		{map[string]string{
			"__name__": "node_disk_io_time_weighted_seconds_total",
			"node":     "probe-node", "device": "sda",
		}, 1_000, 30},
	} {
		sample.labels[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(
			sample.labels,
			sample.base+sample.step*float64(10-offset),
			at,
		)...)
	}
	return body
}

// seedCadvisorSamples writes the families the kubelet's cAdvisor endpoint
// contributes: CPU throttling and per-Pod network.
//
// Throttling is a ratio of two counters, and the denominator carries a `> 0`
// guard because a container with no CPU limit reports no periods at all. Both
// therefore have to advance, or the guard removes the series and the chart is
// empty for a container that is in fact being throttled.
//
// The network families are reported on the Pod's own cgroup, where cAdvisor
// leaves `container` empty — which is why the template selects on `pod` rather
// than filtering the container out.
func seedCadvisorSamples(clusterID string, at int64, offset int) []byte {
	var body []byte
	for _, sample := range []struct {
		labels map[string]string
		base   float64
		step   float64
	}{
		{map[string]string{
			"__name__":  "container_cpu_cfs_periods_total",
			"namespace": "kube-system", "pod": "probe-pod", "container": "app",
		}, 10_000, 600},
		{map[string]string{
			"__name__":  "container_cpu_cfs_throttled_periods_total",
			"namespace": "kube-system", "pod": "probe-pod", "container": "app",
		}, 1_000, 60},
		{map[string]string{
			"__name__":  "container_network_receive_bytes_total",
			"namespace": "kube-system", "pod": "probe-pod", "container": "",
			"interface": "eth0",
		}, 5_000_000, 60_000},
		{map[string]string{
			"__name__":  "container_network_transmit_bytes_total",
			"namespace": "kube-system", "pod": "probe-pod", "container": "",
			"interface": "eth0",
		}, 6_000_000, 120_000},
		{map[string]string{
			"__name__":  "container_network_receive_packets_dropped_total",
			"namespace": "kube-system", "pod": "probe-pod", "container": "",
			"interface": "eth0",
		}, 100, 6},
		{map[string]string{
			"__name__":  "container_network_transmit_packets_dropped_total",
			"namespace": "kube-system", "pod": "probe-pod", "container": "",
			"interface": "eth0",
		}, 50, 6},
		// Per-Pod disk, which the scrape keeps only where a Pod identity is
		// present: the same families are reported for cgroups outside any Pod,
		// and those are dropped before they reach here.
		{map[string]string{
			"__name__":  "container_fs_reads_bytes_total",
			"namespace": "kube-system", "pod": "probe-pod", "container": "app",
			"device": "/dev/sda",
		}, 1_000_000, 60_000},
		{map[string]string{
			"__name__":  "container_fs_writes_bytes_total",
			"namespace": "kube-system", "pod": "probe-pod", "container": "app",
			"device": "/dev/sda",
		}, 2_000_000, 120_000},
		{map[string]string{
			"__name__":  "container_oom_events_total",
			"namespace": "kube-system", "pod": "probe-pod", "container": "app",
		}, 1, 1},
	} {
		sample.labels[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(
			sample.labels,
			sample.base+sample.step*float64(10-offset),
			at,
		)...)
	}
	return body
}

// seedKubeletHealthSamples writes the kubelet's own health families.
//
// They come from the same endpoint as the volume statistics and describe the
// component every other number here is measured through: a kubelet whose
// runtime calls fail, or whose lifecycle loop has slowed down, reports a Node
// whose curves do not spike but stop moving.
func seedKubeletHealthSamples(clusterID string, at int64, offset int) []byte {
	var body []byte
	for _, sample := range []struct {
		labels map[string]string
		value  float64
	}{
		{map[string]string{
			"__name__": "kubelet_running_pods", "node": "probe-node",
		}, 1},
		{map[string]string{
			"__name__": "kubelet_running_containers", "node": "probe-node",
			"container_state": "running",
		}, 2},
	} {
		sample.labels[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(sample.labels, sample.value, at)...)
	}
	// The relist loop's average is a ratio of two counters, so both have to
	// advance: one relist a second taking 100 ms of it.
	for _, sample := range []struct {
		labels map[string]string
		base   float64
		step   float64
	}{
		{map[string]string{
			"__name__": "kubelet_runtime_operations_errors_total",
			"node":     "probe-node", "operation_type": "create_container",
		}, 10, 6},
		{map[string]string{
			"__name__": "kubelet_pleg_relist_duration_seconds_count",
			"node":     "probe-node",
		}, 1_000, 60},
		{map[string]string{
			"__name__": "kubelet_pleg_relist_duration_seconds_sum",
			"node":     "probe-node",
		}, 100, 6},
	} {
		sample.labels[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(
			sample.labels,
			sample.base+sample.step*float64(10-offset),
			at,
		)...)
	}
	return body
}

// seedVolumeStatsSamples writes the kubelet's volume statistics, the only
// place a PersistentVolumeClaim's fullness is reported. kube-state knows the
// claim exists and how large it was asked for; neither number says whether it
// is about to fill up.
func seedVolumeStatsSamples(clusterID string, at int64) []byte {
	var body []byte
	for _, sample := range []struct {
		labels map[string]string
		value  float64
	}{
		{map[string]string{
			"__name__":  "kubelet_volume_stats_capacity_bytes",
			"namespace": "kube-system", "persistentvolumeclaim": "probe-claim",
		}, 10 << 30},
		{map[string]string{
			"__name__":  "kubelet_volume_stats_used_bytes",
			"namespace": "kube-system", "persistentvolumeclaim": "probe-claim",
		}, 4 << 30},
		{map[string]string{
			"__name__":  "kubelet_volume_stats_inodes",
			"namespace": "kube-system", "persistentvolumeclaim": "probe-claim",
		}, 1_000_000},
		{map[string]string{
			"__name__":  "kubelet_volume_stats_inodes_used",
			"namespace": "kube-system", "persistentvolumeclaim": "probe-claim",
		}, 250_000},
	} {
		sample.labels[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(sample.labels, sample.value, at)...)
	}
	return body
}

func series(labels map[string]string, value float64, timestampMS int64) []byte {
	encoded := []byte{}
	for name, labelValue := range labels {
		label := protowire.AppendTag(nil, 1, protowire.BytesType)
		label = protowire.AppendString(label, name)
		label = protowire.AppendTag(label, 2, protowire.BytesType)
		label = protowire.AppendString(label, labelValue)
		encoded = protowire.AppendTag(encoded, 1, protowire.BytesType)
		encoded = protowire.AppendBytes(encoded, label)
	}
	sample := protowire.AppendTag(nil, 1, protowire.Fixed64Type)
	sample = protowire.AppendFixed64(sample, math.Float64bits(value))
	sample = protowire.AppendTag(sample, 2, protowire.VarintType)
	sample = protowire.AppendVarint(sample, uint64(timestampMS))
	encoded = protowire.AppendTag(encoded, 2, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, sample)

	request := protowire.AppendTag(nil, 1, protowire.BytesType)
	return protowire.AppendBytes(request, encoded)
}

// Explore against a real backend.
//
// The unit tests prove the guard rewrites the expression and that the rewritten
// text is what leaves this process. What they cannot prove is that
// VictoriaMetrics agrees: that it parses what the guard prints, that
// `extra_label` really does narrow a selector server-side, and — the claim the
// whole feature rests on — that an expression naming somebody else's Cluster
// comes back describing this one rather than theirs.
//
// Point YCE_TEST_METRICS_STORAGE_URL at a disposable instance, as above.
func TestExploreRunsAgainstRealStorage(t *testing.T) {
	base := metricsStorageBase(t)
	// Two Clusters with samples, only one of which the caller asks about. The
	// second exists so "the answer describes the target" is a claim with a way
	// of being false.
	target := "00000000-0000-4000-8000-0000000000e1"
	neighbour := "00000000-0000-4000-8000-0000000000e2"
	seedKubeletSamples(t, base, target)
	seedKubeletSamples(t, base, neighbour)

	service, err := NewService(
		Config{QueryURL: base + "/prometheus", MinStep: 15 * time.Second},
		stubVisibility{visibility: Visibility{Global: true}},
		stubClusters{scopes: []store.ClusterScope{
			{ClusterID: target, ClusterName: "target", Status: "active"},
			{ClusterID: neighbour, ClusterName: "neighbour", Status: "active"},
		}},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatal(err)
	}
	end := time.Now().UTC().Truncate(time.Minute)
	waitForSeed(t, service, target, end)
	waitForSeed(t, service, neighbour, end)

	run := func(t *testing.T, kind Kind, expressions ...string) []ExploreOutcome {
		t.Helper()
		input := ExploreInput{
			UserID:    userID,
			ClusterID: target,
			Kind:      kind,
			End:       end,
		}
		if kind == KindRange {
			input.Start = end.Add(-10 * time.Minute)
			input.Step = time.Minute
		}
		for index, expression := range expressions {
			input.Queries = append(input.Queries, ExploreQuery{
				RefID:      string(rune('A' + index)),
				Expression: expression,
			})
		}
		result, err := service.Explore(context.Background(), input)
		if err != nil {
			t.Fatalf("Explore() error = %v", err)
		}
		for _, outcome := range result.Queries {
			if outcome.Error != nil {
				t.Fatalf("%q failed: %s %s",
					outcome.Expression, outcome.Error.Code, outcome.Error.Detail)
			}
		}
		return result.Queries
	}

	// Every shape of expression an operator is likely to type, evaluated by the
	// real parser. A guard that printed something VictoriaMetrics reads
	// differently would fail here and nowhere else.
	t.Run("expressions the backend accepts", func(t *testing.T) {
		outcomes := run(t, KindRange,
			`node_memory_working_set_bytes`,
			`sum by (yce_cluster_id) (node_memory_working_set_bytes)`,
			`rate(node_cpu_usage_seconds_total[5m]) * 1000`,
			`{__name__="node_memory_working_set_bytes"}`,
			`max_over_time(node_memory_working_set_bytes[5m]) keep_metric_names`,
		)
		for _, outcome := range outcomes {
			if len(outcome.Series) == 0 {
				t.Errorf("%q returned nothing", outcome.Expression)
			}
			if outcome.ResultType != "matrix" {
				t.Errorf("%q result type = %q", outcome.Expression, outcome.ResultType)
			}
		}
	})

	// The claim: whatever Cluster the author names, the answer describes the
	// one the Server resolved.
	t.Run("an expression naming another Cluster still answers about the target", func(t *testing.T) {
		outcomes := run(t, KindInstant,
			`node_memory_working_set_bytes`,
			`node_memory_working_set_bytes{yce_cluster_id="`+neighbour+`"}`,
			`node_memory_working_set_bytes{yce_cluster_id=~".*"}`,
			`node_memory_working_set_bytes{yce_cluster_id!="`+target+`"}`,
		)
		for _, outcome := range outcomes {
			if len(outcome.Series) == 0 {
				t.Fatalf("%q returned nothing, so it proves nothing", outcome.Expression)
			}
			for _, series := range outcome.Series {
				if series.Labels[metricsingest.ClusterLabel] != target {
					t.Fatalf("%q returned a series from %q",
						outcome.Expression, series.Labels[metricsingest.ClusterLabel])
				}
			}
		}
	})

	// A scalar has no series to filter, and must still be a usable answer.
	t.Run("scalar", func(t *testing.T) {
		outcomes := run(t, KindInstant, `1 + 1`)
		if len(outcomes[0].Series) != 1 || len(outcomes[0].Series[0].Points) != 1 {
			t.Fatalf("scalar outcome = %+v", outcomes[0])
		}
		if value := outcomes[0].Series[0].Points[0].Value; value == nil || *value != 2 {
			t.Fatalf("scalar value = %v", value)
		}
	})

	// A backend refusal reaches the author as the backend's own account of
	// their expression.
	t.Run("a rejected expression carries the backend's reason", func(t *testing.T) {
		result, err := service.Explore(context.Background(), ExploreInput{
			UserID:    userID,
			ClusterID: target,
			Kind:      KindInstant,
			End:       end,
			Queries: []ExploreQuery{{
				RefID: "A",
				// Parses, and then fails while running: the guard's job is the
				// scope filter, not deciding whether a regular expression
				// compiles, so this is exactly the kind of failure that has to
				// come back from the backend rather than from here.
				Expression: `label_replace(node_memory_working_set_bytes, "dst", "$1", "node", "(")`,
			}},
		})
		if err != nil {
			t.Fatalf("Explore() error = %v", err)
		}
		outcome := result.Queries[0]
		if outcome.Error == nil || outcome.Error.Code != ExploreErrorRejected {
			t.Fatalf("Error = %+v, want a rejection", outcome.Error)
		}
		if outcome.Error.Detail == "" {
			t.Error("a rejection carried nothing the author can act on")
		}
	})

	// The implicit-conversion warning is the backend's own judgement, carried
	// alongside an answer rather than instead of one.
	t.Run("a likely-invalid expression is warned about, not refused", func(t *testing.T) {
		outcomes := run(t, KindInstant, `rate(sum(node_cpu_usage_seconds_total))`)
		if outcomes[0].Warning != ExploreWarningLikelyInvalid {
			t.Errorf("Warning = %q, want %q", outcomes[0].Warning, ExploreWarningLikelyInvalid)
		}
	})
}

// metricsStorageBase returns the disposable backend every real-storage test
// reads. The acceptance harness sets YCE_REQUIRE_METRICS_STORAGE so a missing
// backend fails: §11 counts a skipped gate as an ungated release, and the
// catalogue's whole point is to be run against a backend that really parses
// the expressions.
//
// The address is restricted to loopback. These tests write samples, and an
// environment variable left over from another job must never point them at a
// Cluster's real storage.
func metricsStorageBase(t *testing.T) string {
	t.Helper()
	base := strings.TrimRight(os.Getenv("YCE_TEST_METRICS_STORAGE_URL"), "/")
	if base == "" {
		if os.Getenv("YCE_REQUIRE_METRICS_STORAGE") == "1" {
			t.Fatal("YCE_TEST_METRICS_STORAGE_URL is required by the metrics catalogue gate")
		}
		t.Skip("YCE_TEST_METRICS_STORAGE_URL is not configured")
	}
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatalf("YCE_TEST_METRICS_STORAGE_URL is not a URL: %v", err)
	}
	switch parsed.Hostname() {
	case "127.0.0.1", "localhost", "::1":
	default:
		t.Fatalf("YCE_TEST_METRICS_STORAGE_URL must name a loopback disposable store, got %q", parsed.Hostname())
	}
	return base
}

// TestCatalogueStorageNegativePaths keeps the gate honest about the failures
// beside the happy path. A gate that only proves the catalogue answers cannot
// tell a refused scope from an empty one, and an unreachable backend must
// surface as an error rather than as a healthy Cluster with no series.
func TestCatalogueStorageNegativePaths(t *testing.T) {
	base := metricsStorageBase(t)
	clusterID := "00000000-0000-4000-8000-0000000000d1"
	visible := stubVisibility{visibility: Visibility{Global: true}}
	clusters := stubClusters{scopes: []store.ClusterScope{
		{ClusterID: clusterID, ClusterName: "negative", Status: "active"},
	}}
	newService := func(t *testing.T, queryURL string) *Service {
		t.Helper()
		service, err := NewService(
			Config{QueryURL: queryURL, MinStep: 15 * time.Second},
			visible,
			clusters,
			slog.New(slog.DiscardHandler),
		)
		if err != nil {
			t.Fatal(err)
		}
		return service
	}
	end := time.Now().UTC().Truncate(time.Minute)
	input := Input{
		UserID:    userID,
		Name:      "cluster_memory_usage",
		ClusterID: clusterID,
		Start:     end.Add(-10 * time.Minute),
		End:       end,
		Step:      time.Minute,
	}

	t.Run("unreachable storage is an error, not an empty answer", func(t *testing.T) {
		service := newService(t, "http://127.0.0.1:1/prometheus")
		result, err := service.Query(context.Background(), input)
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Query() error = %v, want ErrUnavailable", err)
		}
		if len(result.Series) != 0 {
			t.Fatalf("unreachable storage returned %d series", len(result.Series))
		}
	})

	t.Run("a Cluster outside visibility is refused before storage", func(t *testing.T) {
		service := newService(t, base+"/prometheus")
		outside := input
		outside.ClusterID = "00000000-0000-4000-8000-0000000000d2"
		if _, err := service.Query(context.Background(), outside); !errors.Is(err, ErrDenied) {
			t.Fatalf("Query() error = %v, want ErrDenied", err)
		}
	})

	t.Run("an unknown query name is refused", func(t *testing.T) {
		service := newService(t, base+"/prometheus")
		unknown := input
		unknown.Name = "not_a_catalogue_query"
		if _, err := service.Query(context.Background(), unknown); !errors.Is(err, ErrUnknownQuery) {
			t.Fatalf("Query() error = %v, want ErrUnknownQuery", err)
		}
	})

	t.Run("a Namespace on a query that cannot narrow is refused", func(t *testing.T) {
		service := newService(t, base+"/prometheus")
		filtered := input
		filtered.Namespace = "kube-system"
		if _, err := service.Query(context.Background(), filtered); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("Query() error = %v, want ErrInvalidInput", err)
		}
	})
}
