// Package egresssync is the least-privilege NetworkPolicy synchronizer for
// approved model domains. It runs as its own container beside the Server,
// reads only the shared host/port/expiry file, resolves the approved target
// and updates only the Helm-created dedicated egress policy.
package egresssync

import (
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"yce/pkg/shared/modelegress"
)

const (
	EnvPolicyName          = "YCE_EGRESS_POLICY_NAME"
	EnvPolicyNamespace     = "YCE_EGRESS_POLICY_NAMESPACE"
	EnvPolicyRelease       = "YCE_EGRESS_POLICY_RELEASE"
	EnvApprovedHosts       = "YCE_EGRESS_APPROVED_HOSTS"
	EnvAllowedPorts        = "YCE_EGRESS_ALLOWED_PORTS"
	EnvAllowedPrivateCIDRs = "YCE_EGRESS_ALLOWED_PRIVATE_CIDRS"
	EnvTargetFile          = "YCE_EGRESS_TARGET_FILE"
	EnvResolveInterval     = "YCE_EGRESS_RESOLVE_INTERVAL"
	EnvResolveTimeout      = "YCE_EGRESS_RESOLVE_TIMEOUT"
	EnvMaxStale            = "YCE_EGRESS_MAX_STALE"
	EnvMaxAddresses        = "YCE_EGRESS_MAX_ADDRESSES"

	defaultResolveInterval = 60 * time.Second
	defaultResolveTimeout  = 5 * time.Second
	defaultMaxStale        = 5 * time.Minute
	defaultMaxAddresses    = 32

	minResolveInterval = 100 * time.Millisecond
	maxResolveInterval = 24 * time.Hour
	minResolveTimeout  = 100 * time.Millisecond
	maxResolveTimeout  = 30 * time.Second
	minMaxStale        = 100 * time.Millisecond
	maxMaxStale        = 24 * time.Hour
	minMaxAddresses    = 1
	maxMaxAddresses    = 256
	maxApprovedHosts   = 32
	maxAllowedPorts    = 32
	maxPrivateCIDRs    = 32
)

// Config is the validated synchronizer configuration supplied by Helm as
// environment variables. It contains no Kubernetes credentials or model
// credentials; the token comes from the projected ServiceAccount volume.
type Config struct {
	PolicyName          string
	PolicyNamespace     string
	PolicyRelease       string
	ApprovedHosts       map[string]struct{}
	AllowedPorts        map[int]struct{}
	AllowedPrivateCIDRs []netip.Prefix
	TargetFile          string
	ResolveInterval     time.Duration
	ResolveTimeout      time.Duration
	MaxStale            time.Duration
	MaxAddresses        int
}

// LoadConfig validates environment-provided values. Defaults apply only to
// optional timing and limit values; approved hosts and policy identity are
// always required, so an empty or partial installation fails closed.
func LoadConfig(getenv func(string) string) (Config, error) {
	if getenv == nil {
		return Config{}, errors.New("environment lookup is required")
	}
	readRequired := func(name string) (string, error) {
		value := strings.TrimSpace(getenv(name))
		if value == "" || value != getenv(name) || strings.ContainsAny(value, "\r\n\t") {
			return "", fmt.Errorf("%s is required and must not contain surrounding whitespace", name)
		}
		return value, nil
	}
	policyName, err := readRequired(EnvPolicyName)
	if err != nil {
		return Config{}, err
	}
	if strings.ContainsAny(policyName, " /\\") || len(policyName) > 253 {
		return Config{}, errors.New("model egress policy name is invalid")
	}
	policyNamespace, err := readRequired(EnvPolicyNamespace)
	if err != nil {
		return Config{}, err
	}
	if strings.ContainsAny(policyNamespace, " /\\") || len(policyNamespace) > 63 {
		return Config{}, errors.New("model egress policy namespace is invalid")
	}
	policyRelease, err := readRequired(EnvPolicyRelease)
	if err != nil {
		return Config{}, err
	}
	if strings.ContainsAny(policyRelease, " /\\") || len(policyRelease) > 53 {
		return Config{}, errors.New("model egress policy release is invalid")
	}
	targetFile, err := readRequired(EnvTargetFile)
	if err != nil {
		return Config{}, err
	}
	if !filepath.IsAbs(targetFile) || filepath.Clean(targetFile) != targetFile {
		return Config{}, errors.New("model egress target file must be a clean absolute path")
	}

	approvedHosts, err := parseApprovedHosts(getenv(EnvApprovedHosts))
	if err != nil {
		return Config{}, err
	}
	allowedPorts, err := parseAllowedPorts(getenv(EnvAllowedPorts))
	if err != nil {
		return Config{}, err
	}
	privateCIDRs, err := parsePrivateCIDRs(getenv(EnvAllowedPrivateCIDRs))
	if err != nil {
		return Config{}, err
	}
	resolveInterval, err := parseDurationEnv(
		getenv(EnvResolveInterval), defaultResolveInterval,
		minResolveInterval, maxResolveInterval, EnvResolveInterval,
	)
	if err != nil {
		return Config{}, err
	}
	resolveTimeout, err := parseDurationEnv(
		getenv(EnvResolveTimeout), defaultResolveTimeout,
		minResolveTimeout, maxResolveTimeout, EnvResolveTimeout,
	)
	if err != nil {
		return Config{}, err
	}
	maxStale, err := parseDurationEnv(
		getenv(EnvMaxStale), defaultMaxStale,
		minMaxStale, maxMaxStale, EnvMaxStale,
	)
	if err != nil {
		return Config{}, err
	}
	if maxStale < resolveInterval {
		return Config{}, fmt.Errorf("%s must not be shorter than %s", EnvMaxStale, EnvResolveInterval)
	}
	maxAddresses := defaultMaxAddresses
	if raw := strings.TrimSpace(getenv(EnvMaxAddresses)); raw != "" {
		parsed, parseErr := strconv.Atoi(raw)
		if parseErr != nil || parsed < minMaxAddresses || parsed > maxMaxAddresses {
			return Config{}, fmt.Errorf("%s must be an integer between %d and %d", EnvMaxAddresses, minMaxAddresses, maxMaxAddresses)
		}
		maxAddresses = parsed
	}
	return Config{
		PolicyName:          policyName,
		PolicyNamespace:     policyNamespace,
		PolicyRelease:       policyRelease,
		ApprovedHosts:       approvedHosts,
		AllowedPorts:        allowedPorts,
		AllowedPrivateCIDRs: privateCIDRs,
		TargetFile:          targetFile,
		ResolveInterval:     resolveInterval,
		ResolveTimeout:      resolveTimeout,
		MaxStale:            maxStale,
		MaxAddresses:        maxAddresses,
	}, nil
}

func parseApprovedHosts(raw string) (map[string]struct{}, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fmt.Errorf("%s must name at least one approved model FQDN", EnvApprovedHosts)
	}
	hosts := make(map[string]struct{})
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, fmt.Errorf("%s contains an empty host entry", EnvApprovedHosts)
		}
		host, err := modelegress.CanonicalHost(item)
		if err != nil {
			return nil, fmt.Errorf("%s contains an invalid host: %w", EnvApprovedHosts, err)
		}
		if _, exists := hosts[host]; exists {
			continue
		}
		hosts[host] = struct{}{}
		if len(hosts) > maxApprovedHosts {
			return nil, fmt.Errorf("%s exceeds %d approved hosts", EnvApprovedHosts, maxApprovedHosts)
		}
	}
	return hosts, nil
}

func parseAllowedPorts(raw string) (map[int]struct{}, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[int]struct{}{443: {}}, nil
	}
	ports := make(map[int]struct{})
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, fmt.Errorf("%s contains an empty port entry", EnvAllowedPorts)
		}
		port, err := strconv.Atoi(item)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("%s must contain TCP ports between 1 and 65535", EnvAllowedPorts)
		}
		ports[port] = struct{}{}
		if len(ports) > maxAllowedPorts {
			return nil, fmt.Errorf("%s exceeds %d ports", EnvAllowedPorts, maxAllowedPorts)
		}
	}
	return ports, nil
}

func parsePrivateCIDRs(raw string) ([]netip.Prefix, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	prefixes := make([]netip.Prefix, 0)
	seen := make(map[netip.Prefix]struct{})
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, fmt.Errorf("%s contains an empty CIDR entry", EnvAllowedPrivateCIDRs)
		}
		prefix, err := netip.ParsePrefix(item)
		if err != nil {
			return nil, fmt.Errorf("%s must contain canonical CIDRs", EnvAllowedPrivateCIDRs)
		}
		if err := ValidateAllowedPrivatePrefix(prefix); err != nil {
			return nil, fmt.Errorf("%s: %w", EnvAllowedPrivateCIDRs, err)
		}
		if _, exists := seen[prefix]; exists {
			continue
		}
		seen[prefix] = struct{}{}
		prefixes = append(prefixes, prefix)
		if len(prefixes) > maxPrivateCIDRs {
			return nil, fmt.Errorf("%s exceeds %d CIDRs", EnvAllowedPrivateCIDRs, maxPrivateCIDRs)
		}
	}
	sort.Slice(prefixes, func(i, j int) bool {
		return prefixes[i].String() < prefixes[j].String()
	})
	return prefixes, nil
}

func parseDurationEnv(
	raw string,
	fallback, minimum, maximum time.Duration,
	name string,
) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback, nil
	}
	value, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid duration", name)
	}
	if value < minimum || value > maximum {
		return 0, fmt.Errorf("%s must be between %s and %s", name, minimum, maximum)
	}
	return value, nil
}
