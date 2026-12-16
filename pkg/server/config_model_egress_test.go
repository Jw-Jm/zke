package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadConfigDynamicModelEgress(t *testing.T) {
	repositoryConfig := filepath.Join("..", "..", "configs", "yce-server.yaml")
	cfg, err := LoadConfig([]string{"--config", repositoryConfig})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AIOps.DynamicModelEgress.Enabled || cfg.AIOps.DynamicModelEgress.TargetFile != "" {
		t.Fatalf("dynamic model egress is enabled by default: %+v", cfg.AIOps.DynamicModelEgress)
	}

	path := filepath.Join(t.TempDir(), "server.yaml")
	write := func(content string) string {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	dynamicConfig := write(`
aiops:
  dynamic_model_egress:
    enabled: true
    target_file: /var/run/yce/model-egress/target.json
    approved_hosts: [Model.Example.Internal, other.example.internal]
    allowed_ports: [443, 8443]
    allowed_private_cidrs: [198.18.0.0/15]
    max_addresses: 8
    resolve_timeout: 1s
    sync_timeout: 3s
`)
	cfg, err = LoadConfig([]string{"--config", dynamicConfig})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AIOps.DynamicModelEgress.Enabled ||
		cfg.AIOps.DynamicModelEgress.TargetFile != "/var/run/yce/model-egress/target.json" ||
		len(cfg.AIOps.DynamicModelEgress.ApprovedHosts) != 2 ||
		len(cfg.AIOps.DynamicModelEgress.AllowedPorts) != 2 ||
		len(cfg.AIOps.DynamicModelEgress.AllowedPrivateCIDRs) != 1 ||
		cfg.AIOps.DynamicModelEgress.MaxAddresses != 8 ||
		cfg.AIOps.DynamicModelEgress.ResolveTimeout != time.Second ||
		cfg.AIOps.DynamicModelEgress.SyncTimeout != 3*time.Second {
		t.Fatalf("dynamic model egress YAML not loaded: %+v", cfg.AIOps.DynamicModelEgress)
	}

	t.Run("environment overrides", func(t *testing.T) {
		t.Setenv("YCE_AIOPS_DYNAMIC_MODEL_EGRESS_ENABLED", "true")
		t.Setenv("YCE_AIOPS_DYNAMIC_MODEL_EGRESS_TARGET_FILE", "/run/yce/target.json")
		base := write(`
aiops:
  dynamic_model_egress:
    enabled: false
    target_file: ""
    approved_hosts: [model.example.internal]
`)
		cfg, err := LoadConfig([]string{"--config", base})
		if err != nil {
			t.Fatal(err)
		}
		if !cfg.AIOps.DynamicModelEgress.Enabled ||
			cfg.AIOps.DynamicModelEgress.TargetFile != "/run/yce/target.json" {
			t.Fatalf("dynamic model egress environment overrides not applied: %+v", cfg.AIOps.DynamicModelEgress)
		}
	})

	t.Run("invalid environment boolean rejected", func(t *testing.T) {
		t.Setenv("YCE_AIOPS_DYNAMIC_MODEL_EGRESS_ENABLED", "yes")
		if _, err := LoadConfig([]string{"--config", repositoryConfig}); err == nil {
			t.Fatal("LoadConfig accepted a non-boolean dynamic egress switch")
		}
	})

	for name, content := range map[string]string{
		"missing target file": `
aiops:
  dynamic_model_egress:
    enabled: true
`,
		"padded target file": `
aiops:
  dynamic_model_egress:
    enabled: true
    target_file: " /var/run/target.json"
`,
		"proxy conflict": `
aiops:
  model_proxy_url: https://proxy.example.internal:3128
  dynamic_model_egress:
    enabled: true
    target_file: /var/run/yce/model-egress/target.json
    approved_hosts: [model.example.internal]
`,
		"missing approved hosts": `
aiops:
  dynamic_model_egress:
    enabled: true
    target_file: /var/run/yce/model-egress/target.json
`,
		"wildcard approved host": `
aiops:
  dynamic_model_egress:
    enabled: true
    target_file: /var/run/yce/model-egress/target.json
    approved_hosts: ["*.example.internal"]
`,
		"invalid allowed port": `
aiops:
  dynamic_model_egress:
    enabled: true
    target_file: /var/run/yce/model-egress/target.json
    approved_hosts: [model.example.internal]
    allowed_ports: [70000]
`,
		"loopback private range": `
aiops:
  dynamic_model_egress:
    enabled: true
    target_file: /var/run/yce/model-egress/target.json
    approved_hosts: [model.example.internal]
    allowed_private_cidrs: [127.0.0.0/8]
`,
		"non-absolute target": `
aiops:
  dynamic_model_egress:
    enabled: true
    target_file: var/run/target.json
    approved_hosts: [model.example.internal]
`,
		"sync timeout too long": `
aiops:
  dynamic_model_egress:
    enabled: true
    target_file: /var/run/yce/model-egress/target.json
    approved_hosts: [model.example.internal]
    sync_timeout: 2m
`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadConfig([]string{"--config", write(content)}); err == nil {
				t.Fatalf("LoadConfig accepted %s", name)
			}
		})
	}
}
