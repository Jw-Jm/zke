package metricsquery

import (
	"strings"
	"time"

	"yce/pkg/server/metricsingest"
)

// The seed helpers below fill the remaining families the catalogue reads. They
// are kept apart from storage_integration_test.go because the fixture is large:
// one group per scrape source, in the same shape the source reports it.

func cloneLabels(source map[string]string) map[string]string {
	target := make(map[string]string, len(source)+2)
	for name, value := range source {
		target[name] = value
	}
	return target
}

// histogramSeries writes a Prometheus histogram the way an exporter does:
// cumulative buckets, a +Inf bucket, and the sum/count pair. count is the
// number of observations so far, so a caller passing a rising count produces a
// histogram a rate can be taken from.
func histogramSeries(labels map[string]string, family string, count float64, at int64) []byte {
	base := strings.TrimSuffix(family, "_bucket")
	var body []byte
	for _, bucket := range []struct {
		le    string
		share float64
	}{
		{"0.1", 0.5},
		{"1", 0.9},
		{"10", 0.99},
		{"+Inf", 1},
	} {
		labels := cloneLabels(labels)
		labels["__name__"] = family
		labels["le"] = bucket.le
		body = append(body, series(labels, count*bucket.share, at)...)
	}
	sum := cloneLabels(labels)
	sum["__name__"] = base + "_sum"
	body = append(body, series(sum, count*0.5, at)...)
	total := cloneLabels(labels)
	total["__name__"] = base + "_count"
	return append(body, series(total, count, at)...)
}

// seedContainerDetailSamples writes the cAdvisor families the container-detail
// and packet-level charts read, for the seeded Pod's one container.
func seedContainerDetailSamples(clusterID string, at int64, offset int) []byte {
	container := map[string]string{
		"namespace": "kube-system", "pod": "probe-pod", "container": "app",
	}
	pod := map[string]string{
		"namespace": "kube-system", "pod": "probe-pod", "container": "",
		"interface": "eth0",
	}
	var body []byte
	for _, sample := range []struct {
		labels map[string]string
		name   string
		value  float64
	}{
		{container, "container_memory_rss", 64 << 20},
		{container, "container_memory_cache", 32 << 20},
		{container, "container_processes", 12},
		{container, "container_sockets", 40},
	} {
		sample.labels[metricsingest.ClusterLabel] = clusterID
		sample.labels["__name__"] = sample.name
		body = append(body, series(sample.labels, sample.value, at)...)
	}
	for _, sample := range []struct {
		labels map[string]string
		name   string
		base   float64
		step   float64
	}{
		{container, "container_cpu_user_seconds_total", 50_000, 600},
		{container, "container_memory_failcnt", 10, 1},
		{pod, "container_network_receive_packets_total", 100_000, 6_000},
		{pod, "container_network_transmit_packets_total", 90_000, 4_800},
		{pod, "container_network_receive_errors_total", 5, 1},
		{pod, "container_network_transmit_errors_total", 3, 1},
	} {
		sample.labels[metricsingest.ClusterLabel] = clusterID
		sample.labels["__name__"] = sample.name
		body = append(body, series(
			sample.labels,
			sample.base+sample.step*float64(10-offset),
			at,
		)...)
	}
	return body
}

// seedWorkloadPodSamples gives the StatefulSet, DaemonSet and second-Namespace
// Pods the same Pod and cAdvisor families as the Deployment's Pod. Without them
// the kind-specific queries join onto no usage at all.
//
// The second Namespace deliberately repeats the Deployment, ReplicaSet and Pod
// names. A join that forgot the Namespace would fold the two together, which is
// only visible when the names are the same.
func seedWorkloadPodSamples(clusterID string, at int64, offset int) []byte {
	var body []byte
	for _, pod := range []struct {
		namespace string
		name      string
		memory    float64
	}{
		{"kube-system", "probe-sts-pod", 96 << 20},
		{"kube-system", "probe-ds-pod", 48 << 20},
		{"probe-other", "probe-pod", 128 << 20},
	} {
		container := map[string]string{
			"namespace": pod.namespace, "pod": pod.name, "container": "app",
		}
		podNet := map[string]string{
			"namespace": pod.namespace, "pod": pod.name, "container": "",
			"interface": "eth0",
		}
		for _, sample := range []struct {
			labels map[string]string
			name   string
			base   float64
			step   float64
		}{
			{container, "pod_cpu_usage_seconds_total", 100, 600},
			{container, "container_cpu_user_seconds_total", 50, 6},
			{podNet, "container_network_receive_bytes_total", 1_000_000, 60_000},
			{podNet, "container_network_transmit_bytes_total", 2_000_000, 120_000},
			{podNet, "container_network_receive_packets_total", 10_000, 600},
			{podNet, "container_network_transmit_packets_total", 9_000, 480},
			{podNet, "container_network_receive_packets_dropped_total", 2, 1},
			{podNet, "container_network_transmit_packets_dropped_total", 1, 1},
			{podNet, "container_network_receive_errors_total", 1, 1},
			{podNet, "container_network_transmit_errors_total", 1, 1},
			{container, "container_fs_reads_bytes_total", 1_000_000, 60_000},
			{container, "container_fs_writes_bytes_total", 2_000_000, 120_000},
		} {
			sample.labels[metricsingest.ClusterLabel] = clusterID
			sample.labels["__name__"] = sample.name
			body = append(body, series(
				sample.labels,
				sample.base+sample.step*float64(10-offset),
				at,
			)...)
		}
		for _, sample := range []struct {
			labels map[string]string
			name   string
			value  float64
		}{
			{container, "pod_memory_working_set_bytes", pod.memory},
			{container, "container_sockets", 20},
		} {
			sample.labels[metricsingest.ClusterLabel] = clusterID
			sample.labels["__name__"] = sample.name
			body = append(body, series(sample.labels, sample.value, at)...)
		}
	}
	return body
}

// seedObjectDetailSamples adds the kube-state families behind lifecycle,
// replica, namespace-inventory and container-status charts.
//
// The second Namespace repeats every object name, including the ReplicaSet, so
// the two-level Deployment rollup is exercised for Namespace scoping rather
// than only for the owner chain.
func seedObjectDetailSamples(clusterID string, at int64) []byte {
	now := time.Now()
	var body []byte
	for _, sample := range []struct {
		labels map[string]string
		value  float64
	}{
		// Lifecycle timestamps are point-in-time gauges, not samples from the
		// window: an age computed from the scrape's own timestamp is always
		// zero and hides a broken query.
		{map[string]string{
			"__name__": "kube_pod_created", "namespace": "kube-system",
			"pod": "probe-pod",
		}, float64(now.Add(-3 * time.Hour).Unix())},
		{map[string]string{
			"__name__": "kube_pod_created", "namespace": "kube-system",
			"pod": "probe-sts-pod",
		}, float64(now.Add(-2 * time.Hour).Unix())},
		{map[string]string{
			"__name__": "kube_pod_created", "namespace": "kube-system",
			"pod": "probe-ds-pod",
		}, float64(now.Add(-time.Hour).Unix())},
		{map[string]string{
			"__name__": "kube_pod_created", "namespace": "probe-other",
			"pod": "probe-pod",
		}, float64(now.Add(-90 * time.Minute).Unix())},
		{map[string]string{
			"__name__": "kube_deployment_created", "namespace": "kube-system",
			"deployment": "probe-app",
		}, float64(now.Add(-6 * time.Hour).Unix())},
		{map[string]string{
			"__name__": "kube_deployment_created", "namespace": "probe-other",
			"deployment": "probe-app",
		}, float64(now.Add(-5 * time.Hour).Unix())},
		{map[string]string{
			"__name__": "kube_statefulset_created", "namespace": "kube-system",
			"statefulset": "probe-set",
		}, float64(now.Add(-4 * time.Hour).Unix())},
		{map[string]string{
			"__name__": "kube_daemonset_created", "namespace": "kube-system",
			"daemonset": "probe-agent",
		}, float64(now.Add(-7 * time.Hour).Unix())},
		{map[string]string{
			"__name__": "kube_deployment_spec_replicas", "namespace": "kube-system",
			"deployment": "probe-app",
		}, 3},
		{map[string]string{
			"__name__": "kube_deployment_status_replicas_ready", "namespace": "kube-system",
			"deployment": "probe-app",
		}, 1},
		{map[string]string{
			"__name__": "kube_deployment_status_replicas_updated", "namespace": "kube-system",
			"deployment": "probe-app",
		}, 1},
		{map[string]string{
			"__name__": "kube_deployment_status_replicas_unavailable", "namespace": "kube-system",
			"deployment": "probe-app",
		}, 2},
		{map[string]string{
			"__name__": "kube_deployment_spec_replicas", "namespace": "probe-other",
			"deployment": "probe-app",
		}, 1},
		{map[string]string{
			"__name__": "kube_deployment_status_replicas", "namespace": "probe-other",
			"deployment": "probe-app",
		}, 1},
		{map[string]string{
			"__name__": "kube_deployment_status_replicas_available", "namespace": "probe-other",
			"deployment": "probe-app",
		}, 1},
		{map[string]string{
			"__name__": "kube_deployment_status_replicas_ready", "namespace": "probe-other",
			"deployment": "probe-app",
		}, 1},
		{map[string]string{
			"__name__": "kube_deployment_status_replicas_updated", "namespace": "probe-other",
			"deployment": "probe-app",
		}, 1},
		{map[string]string{
			"__name__": "kube_deployment_status_replicas_unavailable", "namespace": "probe-other",
			"deployment": "probe-app",
		}, 0},
		{map[string]string{
			"__name__": "kube_statefulset_replicas", "namespace": "kube-system",
			"statefulset": "probe-set",
		}, 2},
		{map[string]string{
			"__name__": "kube_statefulset_status_replicas_updated", "namespace": "kube-system",
			"statefulset": "probe-set",
		}, 2},
		{map[string]string{
			"__name__": "kube_statefulset_status_replicas_available", "namespace": "kube-system",
			"statefulset": "probe-set",
		}, 2},
		{map[string]string{
			"__name__": "kube_statefulset_metadata_generation", "namespace": "kube-system",
			"statefulset": "probe-set",
		}, 3},
		{map[string]string{
			"__name__": "kube_daemonset_status_number_unavailable", "namespace": "kube-system",
			"daemonset": "probe-agent",
		}, 0},
		// The second Pod, and the owner chain the rollup has to keep apart from
		// the same-named Deployment in kube-system.
		{map[string]string{
			"__name__": "kube_pod_owner", "namespace": "kube-system",
			"pod": "probe-sts-pod", "owner_kind": "StatefulSet", "owner_name": "probe-set",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_owner", "namespace": "kube-system",
			"pod": "probe-ds-pod", "owner_kind": "DaemonSet", "owner_name": "probe-agent",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_owner", "namespace": "probe-other",
			"pod": "probe-pod", "owner_kind": "ReplicaSet", "owner_name": "probe-rs",
		}, 1},
		{map[string]string{
			"__name__": "kube_replicaset_owner", "namespace": "probe-other",
			"replicaset": "probe-rs", "owner_kind": "Deployment", "owner_name": "probe-app",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_info", "namespace": "kube-system",
			"pod": "probe-sts-pod", "node": "probe-node",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_info", "namespace": "kube-system",
			"pod": "probe-ds-pod", "node": "probe-node",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_info", "namespace": "probe-other",
			"pod": "probe-pod", "node": "probe-node",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_status_phase", "namespace": "kube-system",
			"pod": "probe-sts-pod", "phase": "Running",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_status_phase", "namespace": "kube-system",
			"pod": "probe-ds-pod", "phase": "Running",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_status_phase", "namespace": "probe-other",
			"pod": "probe-pod", "phase": "Running",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_status_ready", "namespace": "kube-system",
			"pod": "probe-sts-pod", "condition": "true",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_status_ready", "namespace": "kube-system",
			"pod": "probe-ds-pod", "condition": "true",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_status_ready", "namespace": "probe-other",
			"pod": "probe-pod", "condition": "true",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_status_unschedulable", "namespace": "kube-system",
			"pod": "probe-sts-pod",
		}, 0},
		{map[string]string{
			"__name__": "kube_pod_status_unschedulable", "namespace": "kube-system",
			"pod": "probe-ds-pod",
		}, 0},
		{map[string]string{
			"__name__": "kube_pod_status_unschedulable", "namespace": "probe-other",
			"pod": "probe-pod",
		}, 0},
		{map[string]string{
			"__name__": "kube_pod_container_status_running", "namespace": "kube-system",
			"pod": "probe-pod", "container": "app",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_container_status_running", "namespace": "kube-system",
			"pod": "probe-sts-pod", "container": "app",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_container_status_running", "namespace": "kube-system",
			"pod": "probe-ds-pod", "container": "app",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_container_status_running", "namespace": "probe-other",
			"pod": "probe-pod", "container": "app",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_container_resource_requests", "namespace": "kube-system",
			"pod": "probe-sts-pod", "container": "app", "node": "probe-node",
			"resource": "cpu", "unit": "core",
		}, 0.25},
		{map[string]string{
			"__name__": "kube_pod_container_resource_requests", "namespace": "kube-system",
			"pod": "probe-sts-pod", "container": "app", "node": "probe-node",
			"resource": "memory", "unit": "byte",
		}, 256 << 20},
		{map[string]string{
			"__name__": "kube_pod_container_resource_limits", "namespace": "kube-system",
			"pod": "probe-sts-pod", "container": "app", "node": "probe-node",
			"resource": "cpu", "unit": "core",
		}, 0.5},
		{map[string]string{
			"__name__": "kube_pod_container_resource_limits", "namespace": "kube-system",
			"pod": "probe-sts-pod", "container": "app", "node": "probe-node",
			"resource": "memory", "unit": "byte",
		}, 512 << 20},
		{map[string]string{
			"__name__": "kube_pod_container_resource_requests", "namespace": "kube-system",
			"pod": "probe-ds-pod", "container": "app", "node": "probe-node",
			"resource": "cpu", "unit": "core",
		}, 0.1},
		{map[string]string{
			"__name__": "kube_pod_container_resource_requests", "namespace": "kube-system",
			"pod": "probe-ds-pod", "container": "app", "node": "probe-node",
			"resource": "memory", "unit": "byte",
		}, 64 << 20},
		{map[string]string{
			"__name__": "kube_pod_container_resource_limits", "namespace": "kube-system",
			"pod": "probe-ds-pod", "container": "app", "node": "probe-node",
			"resource": "cpu", "unit": "core",
		}, 0.2},
		{map[string]string{
			"__name__": "kube_pod_container_resource_limits", "namespace": "kube-system",
			"pod": "probe-ds-pod", "container": "app", "node": "probe-node",
			"resource": "memory", "unit": "byte",
		}, 128 << 20},
		{map[string]string{
			"__name__": "kube_pod_container_resource_requests", "namespace": "probe-other",
			"pod": "probe-pod", "container": "app", "node": "probe-node",
			"resource": "cpu", "unit": "core",
		}, 0.5},
		{map[string]string{
			"__name__": "kube_pod_container_resource_requests", "namespace": "probe-other",
			"pod": "probe-pod", "container": "app", "node": "probe-node",
			"resource": "memory", "unit": "byte",
		}, 128 << 20},
		{map[string]string{
			"__name__": "kube_pod_container_resource_limits", "namespace": "probe-other",
			"pod": "probe-pod", "container": "app", "node": "probe-node",
			"resource": "cpu", "unit": "core",
		}, 1},
		{map[string]string{
			"__name__": "kube_pod_container_resource_limits", "namespace": "probe-other",
			"pod": "probe-pod", "container": "app", "node": "probe-node",
			"resource": "memory", "unit": "byte",
		}, 256 << 20},
		// Namespace inventory families. Each is one object, which is enough to
		// prove the selector and the Namespace filter reach the family.
		{map[string]string{
			"__name__": "kube_job_info", "namespace": "kube-system",
			"job_name": "probe-job",
		}, 1},
		{map[string]string{
			"__name__": "kube_cronjob_created", "namespace": "kube-system",
			"cronjob": "probe-cron",
		}, float64(now.Add(-8 * time.Hour).Unix())},
		{map[string]string{
			"__name__": "kube_cronjob_status_active", "namespace": "kube-system",
			"cronjob": "probe-cron",
		}, 1},
		{map[string]string{
			"__name__": "kube_persistentvolumeclaim_info", "namespace": "kube-system",
			"persistentvolumeclaim": "probe-claim", "volumename": "probe-volume",
			"storageclass": "probe-class",
		}, 1},
		{map[string]string{
			"__name__":  "kube_persistentvolumeclaim_resource_requests_storage_bytes",
			"namespace": "kube-system", "persistentvolumeclaim": "probe-claim",
		}, 10 << 30},
		{map[string]string{
			"__name__": "kube_service_info", "namespace": "kube-system",
			"service": "probe-service",
		}, 1},
		{map[string]string{
			"__name__": "kube_service_spec_type", "namespace": "kube-system",
			"service": "probe-service", "type": "LoadBalancer",
		}, 1},
		{map[string]string{
			"__name__": "kube_ingress_info", "namespace": "kube-system",
			"ingress": "probe-ingress",
		}, 1},
	} {
		sample.labels[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(sample.labels, sample.value, at)...)
	}
	return body
}

// seedControlPlaneSamples writes the process, API-request and histogram
// families the control-plane views read. One target per standard component,
// which is the shape a self-hosted control plane exposes.
func seedControlPlaneSamples(clusterID string, at int64, offset int) []byte {
	var body []byte
	counter := func(name string, labels map[string]string, base, step float64) {
		labels = cloneLabels(labels)
		labels["__name__"] = name
		labels[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(labels, base+step*float64(10-offset), at)...)
	}
	gauge := func(name string, labels map[string]string, value float64) {
		labels = cloneLabels(labels)
		labels["__name__"] = name
		labels[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(labels, value, at)...)
	}
	histogram := func(family string, labels map[string]string, base, step float64) {
		labels = cloneLabels(labels)
		labels[metricsingest.ClusterLabel] = clusterID
		body = append(body, histogramSeries(
			labels, family, base+step*float64(10-offset), at,
		)...)
	}

	for _, component := range []struct {
		job      string
		instance string
		up       float64
		cpu      float64
		memory   float64
		rest     float64
	}{
		{"kube-apiserver", "10.0.0.1:6443", 1, 1_000, 512 << 20, 900},
		{"kube-controller-manager", "10.0.0.1:10257", 1, 500, 256 << 20, 400},
		{"kube-scheduler", "10.0.0.1:10259", 1, 200, 128 << 20, 200},
		{"kube-proxy", "10.0.0.3:10249", 1, 100, 64 << 20, 100},
		{"kubelet", "10.0.0.2:10250", 1, 800, 256 << 20, 300},
		{"kube-state-metrics", "10.0.0.4:8080", 1, 0, 0, 0},
		{"kubelet-cadvisor", "10.0.0.2:10250", 1, 0, 0, 0},
		{"coredns", "10.0.0.10:9153", 1, 0, 0, 0},
		{"dcgm-exporter", "10.0.0.5:9400", 1, 0, 0, 0},
	} {
		labels := map[string]string{
			"job": component.job, "instance": component.instance,
		}
		gauge("up", labels, component.up)
		if component.cpu == 0 {
			continue
		}
		counter("process_cpu_seconds_total", labels, component.cpu, 60)
		gauge("process_resident_memory_bytes", labels, component.memory)
		gauge("go_goroutines", labels, 80)
		counter("rest_client_requests_total", map[string]string{
			"job": component.job, "instance": component.instance, "code": "200",
		}, component.rest, 30)
	}

	// The controller manager's queues, which the control-plane and
	// controller-manager views both read.
	queue := map[string]string{
		"job": "kube-controller-manager", "instance": "10.0.0.1:10257",
		"name": "probe",
	}
	gauge("workqueue_depth", queue, 3)
	counter("workqueue_adds_total", queue, 1_000, 60)
	histogram("workqueue_queue_duration_seconds_bucket", queue, 1_000, 60)

	// The API server's request mix. Both 2xx and 5xx are present so an
	// availability or error-budget query has a denominator and a numerator.
	api := func(verb, code string) map[string]string {
		return map[string]string{
			"job": "kube-apiserver", "instance": "10.0.0.1:6443",
			"verb": verb, "code": code,
		}
	}
	counter("apiserver_request_total", api("GET", "200"), 10_000, 600)
	counter("apiserver_request_total", api("LIST", "200"), 5_000, 300)
	counter("apiserver_request_total", api("WATCH", "200"), 4_000, 240)
	counter("apiserver_request_total", api("GET", "500"), 100, 6)
	counter("apiserver_request_total", api("POST", "200"), 2_000, 120)
	counter("apiserver_request_total", api("PUT", "200"), 1_000, 60)
	counter("apiserver_request_total", api("PATCH", "200"), 800, 48)
	counter("apiserver_request_total", api("DELETE", "500"), 20, 1)
	histogram("apiserver_request_duration_seconds_bucket", map[string]string{
		"job": "kube-apiserver", "instance": "10.0.0.1:6443", "verb": "GET",
	}, 10_000, 600)
	histogram("apiserver_request_duration_seconds_bucket", map[string]string{
		"job": "kube-apiserver", "instance": "10.0.0.1:6443", "verb": "POST",
	}, 2_000, 120)
	histogram("apiserver_response_sizes_bucket", map[string]string{
		"job": "kube-apiserver", "instance": "10.0.0.1:6443", "verb": "GET",
	}, 10_000, 600)
	gauge("apiserver_current_inflight_requests", map[string]string{
		"job": "kube-apiserver", "instance": "10.0.0.1:6443",
	}, 7)
	counter("apiserver_watch_events_total", map[string]string{
		"job": "kube-apiserver", "instance": "10.0.0.1:6443",
	}, 2_000, 120)
	counter("apiserver_selfrequest_total", map[string]string{
		"job": "kube-apiserver", "instance": "10.0.0.1:6443",
	}, 500, 30)
	counter("list_too_many_objects_events_total", map[string]string{
		"job": "kube-apiserver", "instance": "10.0.0.1:6443",
	}, 10, 1)
	counter("watch_too_old_objects_events_total", map[string]string{
		"job": "kube-apiserver", "instance": "10.0.0.1:6443",
	}, 5, 1)

	// The scheduler's queue and scheduling attempts.
	gauge("scheduler_pending_pods", map[string]string{
		"job": "kube-scheduler", "instance": "10.0.0.1:10259",
	}, 2)
	histogram("scheduler_pod_scheduling_attempts_bucket", map[string]string{
		"job": "kube-scheduler", "instance": "10.0.0.1:10259",
	}, 500, 30)

	// kube-proxy's rule sync and network programming loops.
	proxy := map[string]string{
		"job": "kube-proxy", "instance": "10.0.0.3:10249",
	}
	counter("kubeproxy_sync_proxy_rules_duration_seconds_count", proxy, 1_000, 60)
	histogram("kubeproxy_sync_proxy_rules_duration_seconds_bucket", proxy, 1_000, 60)
	counter("kubeproxy_network_programming_duration_seconds_count", proxy, 800, 48)
	histogram("kubeproxy_network_programming_duration_seconds_bucket", proxy, 800, 48)
	return body
}

// seedKubeletComponentSamples writes the kubelet families the kubelet summary
// reads beyond volume statistics and PLEG: runtime, pod worker, storage and
// cgroup managers. They all carry job="kubelet", which is what the control
// plane selector matches.
func seedKubeletComponentSamples(clusterID string, at int64, offset int) []byte {
	var body []byte
	labels := map[string]string{
		"job": "kubelet", "instance": "10.0.0.2:10250", "node": "probe-node",
	}
	counter := func(name string, base, step float64) {
		current := cloneLabels(labels)
		current["__name__"] = name
		current[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(
			current, base+step*float64(10-offset), at,
		)...)
	}
	gauge := func(name string, value float64) {
		current := cloneLabels(labels)
		current["__name__"] = name
		current[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(current, value, at)...)
	}
	histogram := func(family string, base, step float64) {
		current := cloneLabels(labels)
		current[metricsingest.ClusterLabel] = clusterID
		body = append(body, histogramSeries(
			current, family, base+step*float64(10-offset), at,
		)...)
	}
	counter("kubelet_runtime_operations_total", 5_000, 300)
	histogram("kubelet_runtime_operations_duration_seconds_bucket", 5_000, 300)
	gauge("kubelet_node_config_error", 0)
	gauge("volume_manager_total_volumes", 2)
	counter("kubelet_pod_start_duration_seconds_count", 100, 6)
	histogram("kubelet_pod_worker_duration_seconds_bucket", 1_000, 60)
	counter("storage_operation_duration_seconds_count", 2_000, 120)
	histogram("storage_operation_duration_seconds_bucket", 2_000, 120)
	counter("storage_operation_errors_total", 10, 1)
	counter("kubelet_cgroup_manager_duration_seconds_count", 1_000, 60)
	histogram("kubelet_cgroup_manager_duration_seconds_bucket", 1_000, 60)
	return body
}

// seedCoreDNSSamples writes the CoreDNS plugin families. One DNS target with
// one zone and two response codes is enough to exercise each grouping the
// catalogue uses.
func seedCoreDNSSamples(clusterID string, at int64, offset int) []byte {
	var body []byte
	labels := map[string]string{
		"job": "coredns", "instance": "10.0.0.10:9153",
		"namespace": "kube-system", "pod": "probe-coredns",
	}
	counter := func(name string, extra map[string]string, base, step float64) {
		current := cloneLabels(labels)
		for key, value := range extra {
			current[key] = value
		}
		current["__name__"] = name
		current[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(
			current, base+step*float64(10-offset), at,
		)...)
	}
	gauge := func(name string, value float64) {
		current := cloneLabels(labels)
		current["__name__"] = name
		current[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(current, value, at)...)
	}
	histogram := func(family string, extra map[string]string, base, step float64) {
		current := cloneLabels(labels)
		for key, value := range extra {
			current[key] = value
		}
		current[metricsingest.ClusterLabel] = clusterID
		body = append(body, histogramSeries(
			current, family, base+step*float64(10-offset), at,
		)...)
	}

	query := map[string]string{
		"type": "A", "zone": "cluster.local.", "proto": "udp",
	}
	counter("coredns_dns_requests_total", query, 10_000, 600)
	counter("coredns_dns_responses_total", map[string]string{
		"proto": "udp", "rcode": "NOERROR",
	}, 9_000, 540)
	counter("coredns_dns_responses_total", map[string]string{
		"proto": "udp", "rcode": "NXDOMAIN",
	}, 500, 30)
	histogram("coredns_dns_request_duration_seconds_bucket", map[string]string{
		"proto": "udp",
	}, 10_000, 600)
	histogram("coredns_dns_request_size_bytes_bucket", map[string]string{
		"proto": "udp",
	}, 10_000, 600)
	histogram("coredns_dns_response_size_bytes_bucket", map[string]string{
		"proto": "udp",
	}, 10_000, 600)
	counter("coredns_cache_hits_total", map[string]string{
		"type": "success",
	}, 5_000, 300)
	counter("coredns_cache_misses_total", map[string]string{
		"type": "miss",
	}, 1_000, 60)
	gauge("coredns_cache_entries", 128)
	counter("coredns_forward_requests_total", map[string]string{
		"to": "10.0.0.53:53",
	}, 2_000, 120)
	counter("coredns_forward_healthcheck_failures_total", nil, 10, 1)
	counter("coredns_proxy_healthcheck_failures_total", nil, 8, 1)
	histogram("coredns_proxy_request_duration_seconds_bucket", map[string]string{
		"to": "10.0.0.53:53", "proto": "udp",
	}, 2_000, 120)

	counter("process_cpu_seconds_total", nil, 500, 30)
	gauge("process_resident_memory_bytes", 128<<20)
	gauge("go_goroutines", 40)
	return body
}

// seedGPUPodOwnershipSamples writes three DCGM devices on one Node. Two carry
// the same Pod name in different Namespaces, and one has no workload binding at
// all. A query that reads the exporter's own labels, folds the Namespaces
// together, or groups the unbound device into an empty Pod series fails here.
func seedGPUPodOwnershipSamples(clusterID string, at int64) []byte {
	var body []byte
	for _, device := range []struct {
		gpu       string
		namespace string
		pod       string
		used      float64
	}{
		{"0", "tenant-a", "worker", 4_096},
		{"1", "tenant-b", "worker", 2_048},
		{"2", "", "", 512},
	} {
		labels := map[string]string{
			"job": "dcgm-exporter", "instance": "10.0.0.5:9400",
			"node": "probe-node", "gpu": device.gpu,
			"UUID": "GPU-00000000-0000-0000-0000-00000000000" + device.gpu,
		}
		if device.namespace != "" {
			labels["namespace"] = device.namespace
			labels["pod"] = device.pod
		}
		utilization := map[string]float64{"0": 50, "1": 75, "2": 10}[device.gpu]
		for _, sample := range []struct {
			name  string
			value float64
		}{
			{"DCGM_FI_DEV_GPU_UTIL", utilization},
			{"DCGM_FI_DEV_FB_USED", device.used},
			{"DCGM_FI_DEV_FB_TOTAL", 24_576},
		} {
			current := cloneLabels(labels)
			current["__name__"] = sample.name
			current[metricsingest.ClusterLabel] = clusterID
			body = append(body, series(current, sample.value, at)...)
		}
	}
	return body
}

// seedGPUSamples writes one DCGM device. The framebuffer and BAR1 values are
// in MiB, the unit the exporter reports, so the byte assertions downstream
// prove the catalogue converts them.
func seedGPUSamples(clusterID string, at int64) []byte {
	var body []byte
	labels := map[string]string{
		"job": "dcgm-exporter", "instance": "10.0.0.5:9400",
		"node": "probe-node", "gpu": "0",
		"UUID":   "GPU-00000000-0000-0000-0000-000000000001",
		"device": "nvidia0", "namespace": "kube-system", "pod": "probe-pod",
	}
	for _, sample := range []struct {
		name  string
		value float64
	}{
		{"DCGM_FI_DEV_COUNT", 1},
		{"DCGM_FI_DEV_FB_USED", 4_096},
		{"DCGM_FI_DEV_FB_TOTAL", 24_576},
		{"DCGM_FI_DEV_BAR1_USED", 24},
		{"DCGM_FI_DEV_BAR1_TOTAL", 1_024},
		{"DCGM_FI_DEV_GPU_UTIL", 50},
		{"DCGM_FI_DEV_MEM_COPY_UTIL", 25},
		{"DCGM_FI_DEV_ENC_UTIL", 0},
		{"DCGM_FI_DEV_DEC_UTIL", 0},
		{"DCGM_FI_DEV_GPU_TEMP", 60},
		{"DCGM_FI_DEV_MEMORY_TEMP", 55},
		{"DCGM_FI_DEV_POWER_USAGE", 200},
		{"DCGM_FI_DEV_TOTAL_ENERGY_CONSUMPTION", 1_000_000},
		{"DCGM_FI_DEV_XID_ERRORS", 0},
		{"DCGM_FI_DEV_SM_CLOCK", 1_800},
		{"DCGM_FI_DEV_MEM_CLOCK", 1_200},
		{"DCGM_FI_DEV_APP_SM_CLOCK", 1_700},
		{"DCGM_FI_DEV_APP_MEM_CLOCK", 1_100},
		{"DCGM_FI_DEV_VIDEO_CLOCK", 1_000},
		{"DCGM_FI_DEV_CLOCK_THROTTLE_REASONS", 0},
		{"DCGM_FI_DEV_RETIRED_SBE", 0},
		{"DCGM_FI_DEV_RETIRED_DBE", 0},
		{"DCGM_FI_DEV_POWER_VIOLATION", 0},
		{"DCGM_FI_DEV_THERMAL_VIOLATION", 0},
		{"DCGM_FI_DEV_SYNC_BOOST_VIOLATION", 0},
		{"DCGM_FI_DEV_RELIABILITY_VIOLATION", 0},
		{"DCGM_FI_DEV_BOARD_LIMIT_VIOLATION", 0},
		{"DCGM_FI_DEV_LOW_UTIL_VIOLATION", 0},
		{"DCGM_FI_PROF_GR_ENGINE_ACTIVE", 0.5},
		{"DCGM_FI_PROF_DRAM_ACTIVE", 0.6},
		{"DCGM_FI_PROF_PIPE_FP16_ACTIVE", 0.1},
		{"DCGM_FI_PROF_PIPE_FP32_ACTIVE", 0.2},
		{"DCGM_FI_PROF_PIPE_FP64_ACTIVE", 0},
		{"DCGM_FI_PROF_SM_ACTIVE", 0.4},
		{"DCGM_FI_PROF_SM_OCCUPANCY", 0.3},
		{"DCGM_FI_PROF_PIPE_TENSOR_ACTIVE", 0.2},
		{"DCGM_FI_PROF_PCIE_RX_BYTES", 1_000_000},
		{"DCGM_FI_PROF_PCIE_TX_BYTES", 2_000_000},
		{"DCGM_FI_PROF_NVLINK_RX_BYTES", 3_000_000},
		{"DCGM_FI_PROF_NVLINK_TX_BYTES", 4_000_000},
	} {
		current := cloneLabels(labels)
		current["__name__"] = sample.name
		current[metricsingest.ClusterLabel] = clusterID
		body = append(body, series(current, sample.value, at)...)
	}
	return body
}
