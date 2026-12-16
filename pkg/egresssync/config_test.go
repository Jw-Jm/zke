package egresssync

import (
	"strings"
	"testing"
	"time"
)

func validEnv() map[string]string {
	return map[string]string{
		EnvPolicyName:          "yce-model-egress",
		EnvPolicyNamespace:     "yce-system",
		EnvPolicyRelease:       "yce",
		EnvApprovedHosts:       "Model.Example.Internal, model2.example.internal",
		EnvAllowedPorts:        "443,8443",
		EnvAllowedPrivateCIDRs: "198.18.0.0/15,10.20.0.0/16",
		EnvTargetFile:          "/var/run/yce/model-egress/target.json",
		EnvResolveInterval:     "5s",
		EnvResolveTimeout:      "1s",
		EnvMaxStale:            "30s",
		EnvMaxAddresses:        "8",
	}
}

func lookupEnv(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestLoadConfigValidAndDefaults(t *testing.T) {
	t.Parallel()
	config, err := LoadConfig(lookupEnv(validEnv()))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := config.ApprovedHosts["model.example.internal"]; !ok || len(config.ApprovedHosts) != 2 {
		t.Fatalf("approved hosts not normalized/deduplicated: %+v", config.ApprovedHosts)
	}
	if _, ok := config.AllowedPorts[443]; !ok {
		t.Fatal("443 missing from allowed ports")
	}
	if _, ok := config.AllowedPorts[8443]; !ok {
		t.Fatal("8443 missing from allowed ports")
	}
	if len(config.AllowedPrivateCIDRs) != 2 || config.ResolveInterval != 5*time.Second ||
		config.ResolveTimeout != time.Second || config.MaxStale != 30*time.Second ||
		config.MaxAddresses != 8 {
		t.Fatalf("unexpected parsed config: %+v", config)
	}

	minimal := map[string]string{
		EnvPolicyName:      "yce-model-egress",
		EnvPolicyNamespace: "yce-system",
		EnvPolicyRelease:   "yce",
		EnvApprovedHosts:   "model.example.internal",
		EnvTargetFile:      "/var/run/yce/model-egress/target.json",
	}
	config, err = LoadConfig(lookupEnv(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := config.AllowedPorts[443]; !ok || len(config.AllowedPorts) != 1 {
		t.Fatalf("default allowed port is not 443 alone: %+v", config.AllowedPorts)
	}
	if config.ResolveInterval != 60*time.Second || config.ResolveTimeout != 5*time.Second ||
		config.MaxStale != 5*time.Minute || config.MaxAddresses != 32 {
		t.Fatalf("defaults not applied: %+v", config)
	}
}

func TestLoadConfigRejectsInvalidValues(t *testing.T) {
	t.Parallel()
	cases := map[string]func(map[string]string){
		"missing policy name":      func(env map[string]string) { delete(env, EnvPolicyName) },
		"policy name whitespace":   func(env map[string]string) { env[EnvPolicyName] = " yce" },
		"empty hosts":              func(env map[string]string) { env[EnvApprovedHosts] = "" },
		"wildcard host":            func(env map[string]string) { env[EnvApprovedHosts] = "*.example.com" },
		"URL host":                 func(env map[string]string) { env[EnvApprovedHosts] = "https://model.example.com" },
		"IP host":                  func(env map[string]string) { env[EnvApprovedHosts] = "93.184.216.34" },
		"single label host":        func(env map[string]string) { env[EnvApprovedHosts] = "model" },
		"empty host entry":         func(env map[string]string) { env[EnvApprovedHosts] = "model.example.com,,other.example.com" },
		"invalid port zero":        func(env map[string]string) { env[EnvAllowedPorts] = "0" },
		"invalid port high":        func(env map[string]string) { env[EnvAllowedPorts] = "65536" },
		"invalid port text":        func(env map[string]string) { env[EnvAllowedPorts] = "443,http" },
		"empty port entry":         func(env map[string]string) { env[EnvAllowedPorts] = "443,,8443" },
		"whole IPv4 range":         func(env map[string]string) { env[EnvAllowedPrivateCIDRs] = "0.0.0.0/0" },
		"whole IPv6 range":         func(env map[string]string) { env[EnvAllowedPrivateCIDRs] = "::/0" },
		"loopback range":           func(env map[string]string) { env[EnvAllowedPrivateCIDRs] = "127.0.0.1/32" },
		"link local range":         func(env map[string]string) { env[EnvAllowedPrivateCIDRs] = "169.254.0.0/16" },
		"non canonical range":      func(env map[string]string) { env[EnvAllowedPrivateCIDRs] = "10.20.1.5/16" },
		"invalid CIDR":             func(env map[string]string) { env[EnvAllowedPrivateCIDRs] = "not-a-cidr" },
		"relative target":          func(env map[string]string) { env[EnvTargetFile] = "var/run/target.json" },
		"unclean target":           func(env map[string]string) { env[EnvTargetFile] = "/var/run/../target.json" },
		"invalid interval":         func(env map[string]string) { env[EnvResolveInterval] = "soon" },
		"too small interval":       func(env map[string]string) { env[EnvResolveInterval] = "1ms" },
		"stale shorter than poll":  func(env map[string]string) { env[EnvMaxStale] = "1s" },
		"invalid timeout":          func(env map[string]string) { env[EnvResolveTimeout] = "0s" },
		"max addresses zero":       func(env map[string]string) { env[EnvMaxAddresses] = "0" },
		"max addresses too high":   func(env map[string]string) { env[EnvMaxAddresses] = "257" },
		"max addresses nonnumeric": func(env map[string]string) { env[EnvMaxAddresses] = "many" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			env := validEnv()
			mutate(env)
			if _, err := LoadConfig(lookupEnv(env)); err == nil {
				t.Fatalf("LoadConfig accepted invalid config %s", name)
			}
		})
	}
}

func TestLoadConfigErrorDoesNotEchoApprovedHostOrPrivateRange(t *testing.T) {
	t.Parallel()
	env := validEnv()
	env[EnvAllowedPrivateCIDRs] = "secret-range-marker"
	_, err := LoadConfig(lookupEnv(env))
	if err == nil {
		t.Fatal("LoadConfig accepted invalid CIDR")
	}
	if strings.Contains(err.Error(), "secret-range-marker") {
		t.Fatalf("error echoed invalid input: %v", err)
	}
}
