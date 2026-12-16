package agent

// renderPlatformScrapeJobs discovers standard Kubernetes component exporters
// that already exist in a cluster. YCE does not install or mutate these
// workloads: it only reads endpoints that are reachable with the collector's
// ServiceAccount. Jobs that are absent simply have no targets, while the
// collector self-metrics make an unreachable discovered target visible.
func renderPlatformScrapeJobs() string {
	return `  - job_name: coredns
    scheme: http
    metrics_path: /metrics
    scrape_align_interval: 250ms
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_label_k8s_app]
        regex: kube-dns
        action: keep
      - source_labels: [__meta_kubernetes_pod_ip]
        target_label: __address__
        replacement: $1:9153
      - source_labels: [__meta_kubernetes_namespace]
        target_label: namespace
      - source_labels: [__meta_kubernetes_pod_name]
        target_label: pod
      - regex: ^yce_.*$
        action: labeldrop
  - job_name: kube-apiserver
    scheme: https
    metrics_path: /metrics
    scrape_align_interval: 250ms
    tls_config:
      insecure_skip_verify: true
    authorization:
      type: Bearer
      credentials_file: /var/run/secrets/kubernetes.io/serviceaccount/token
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_label_component]
        regex: kube-apiserver
        action: keep
      - source_labels: [__meta_kubernetes_pod_ip]
        target_label: __address__
        replacement: $1:6443
      - source_labels: [__meta_kubernetes_pod_node_name]
        target_label: node
      - regex: ^yce_.*$
        action: labeldrop
  - job_name: kube-controller-manager
    scheme: https
    metrics_path: /metrics
    scrape_align_interval: 250ms
    tls_config:
      insecure_skip_verify: true
    authorization:
      type: Bearer
      credentials_file: /var/run/secrets/kubernetes.io/serviceaccount/token
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_label_component]
        regex: kube-controller-manager
        action: keep
      - source_labels: [__meta_kubernetes_pod_ip]
        target_label: __address__
        replacement: $1:10257
      - source_labels: [__meta_kubernetes_pod_node_name]
        target_label: node
      - regex: ^yce_.*$
        action: labeldrop
  - job_name: kube-scheduler
    scheme: https
    metrics_path: /metrics
    scrape_align_interval: 250ms
    tls_config:
      insecure_skip_verify: true
    authorization:
      type: Bearer
      credentials_file: /var/run/secrets/kubernetes.io/serviceaccount/token
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_label_component]
        regex: kube-scheduler
        action: keep
      - source_labels: [__meta_kubernetes_pod_ip]
        target_label: __address__
        replacement: $1:10259
      - source_labels: [__meta_kubernetes_pod_node_name]
        target_label: node
      - regex: ^yce_.*$
        action: labeldrop
  - job_name: kube-proxy
    scheme: http
    metrics_path: /metrics
    scrape_align_interval: 250ms
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_label_k8s_app]
        regex: kube-proxy
        action: keep
      - source_labels: [__meta_kubernetes_pod_ip]
        target_label: __address__
        replacement: $1:10249
      - source_labels: [__meta_kubernetes_pod_node_name]
        target_label: node
      - regex: ^yce_.*$
        action: labeldrop
  - job_name: dcgm-exporter
    scheme: http
    metrics_path: /metrics
    scrape_align_interval: 250ms
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels: [__meta_kubernetes_pod_label_app_kubernetes_io_name, __meta_kubernetes_pod_label_app]
        regex: (nvidia-dcgm-exporter|dcgm-exporter);.*|.*;(nvidia-dcgm-exporter|dcgm-exporter)
        action: keep
      - source_labels: [__meta_kubernetes_pod_ip]
        target_label: __address__
        replacement: $1:9400
      - source_labels: [__meta_kubernetes_pod_node_name]
        target_label: node
      # The exporter's own Namespace and Pod identify the scrape target, not
      # the workload using the device. DCGM reports the using workload in its
      # own namespace/pod labels; promoting the target's values over them would
      # rename those to exported_* and file every GPU under the exporter.
      - source_labels: [__meta_kubernetes_namespace]
        target_label: exporter_namespace
      - source_labels: [__meta_kubernetes_pod_name]
        target_label: exporter_pod
      - regex: ^yce_.*$
        action: labeldrop
`
}
