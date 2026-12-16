package aimodel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"yce/pkg/shared/modelegress"
)

const (
	defaultDynamicResolveTimeout = 5 * time.Second
	defaultDynamicSyncTimeout    = 15 * time.Second
	defaultDynamicMaxAddresses   = 32
	maxDynamicApprovedHosts      = 32
	maxDynamicAllowedPorts       = 32
	maxDynamicPrivateCIDRs       = 32
	dynamicSyncPollInterval      = 25 * time.Millisecond
)

// DynamicResolver matches *net.Resolver.LookupNetIP so tests can exercise DNS
// rotation and failures without touching the system resolver.
type DynamicResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// DynamicEgressConfig is the deployment-owned model authorization policy.
// ApprovedHosts and AllowedPorts are the same exact values Helm gives the
// synchronizer; the Server applies them again before Probe and Complete so an
// unapproved target or a different DNS answer can never be reached just
// because an IP-level NetworkPolicy rule permits the address.
type DynamicEgressConfig struct {
	ApprovedHosts       []string
	AllowedPorts        []int
	AllowedPrivateCIDRs []string
	TargetFile          string
	MaxAddresses        int
	ResolveTimeout      time.Duration
	SyncTimeout         time.Duration

	resolver    DynamicResolver
	dialContext func(ctx context.Context, network, address string) (net.Conn, error)
}

type dynamicPlan struct {
	host       string
	port       int
	addresses  []netip.Addr
	validUntil time.Time
}

type dynamicPlanContextKey struct{}

var (
	errDynamicTargetRejected = errors.New("model target is not approved by the deployment dynamic egress policy")
	errDynamicAddressBlocked = errors.New("model endpoint resolution contains no eligible address for dynamic egress")
)

type dynamicEgress struct {
	approvedHosts  map[string]struct{}
	allowedPorts   map[int]struct{}
	addressPolicy  *modelegress.AddressPolicy
	statusPath     string
	maxAddresses   int
	resolveTimeout time.Duration
	syncTimeout    time.Duration
	resolver       DynamicResolver
	dialContext    func(ctx context.Context, network, address string) (net.Conn, error)
	now            func() time.Time
}

func newDynamicEgress(config DynamicEgressConfig) (*dynamicEgress, error) {
	if len(config.ApprovedHosts) == 0 {
		return nil, errors.New("dynamic model egress requires at least one approved host")
	}
	if len(config.ApprovedHosts) > maxDynamicApprovedHosts {
		return nil, fmt.Errorf("dynamic model egress allows at most %d approved hosts", maxDynamicApprovedHosts)
	}
	approved := make(map[string]struct{}, len(config.ApprovedHosts))
	for _, raw := range config.ApprovedHosts {
		host, err := modelegress.CanonicalHost(raw)
		if err != nil {
			return nil, fmt.Errorf("dynamic model egress approved host is invalid: %w", err)
		}
		approved[host] = struct{}{}
	}
	ports := config.AllowedPorts
	if len(ports) == 0 {
		ports = []int{443}
	}
	if len(ports) > maxDynamicAllowedPorts {
		return nil, fmt.Errorf("dynamic model egress allows at most %d ports", maxDynamicAllowedPorts)
	}
	allowedPorts := make(map[int]struct{}, len(ports))
	for _, port := range ports {
		if port < 1 || port > 65535 {
			return nil, errors.New("dynamic model egress allowed port is invalid")
		}
		allowedPorts[port] = struct{}{}
	}
	if len(config.AllowedPrivateCIDRs) > maxDynamicPrivateCIDRs {
		return nil, fmt.Errorf("dynamic model egress allows at most %d private CIDRs", maxDynamicPrivateCIDRs)
	}
	prefixes := make([]netip.Prefix, 0, len(config.AllowedPrivateCIDRs))
	for _, raw := range config.AllowedPrivateCIDRs {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return nil, errors.New("dynamic model egress allowed private CIDR is invalid")
		}
		if err := modelegress.ValidateAllowedPrivatePrefix(prefix); err != nil {
			return nil, fmt.Errorf("dynamic model egress allowed private CIDR: %w", err)
		}
		prefixes = append(prefixes, prefix)
	}
	addressPolicy, err := modelegress.NewAddressPolicy(prefixes)
	if err != nil {
		return nil, err
	}
	if config.TargetFile == "" || !filepath.IsAbs(config.TargetFile) ||
		filepath.Clean(config.TargetFile) != config.TargetFile {
		return nil, errors.New("dynamic model egress target file must be a clean absolute path")
	}
	maxAddresses := config.MaxAddresses
	if maxAddresses == 0 {
		maxAddresses = defaultDynamicMaxAddresses
	}
	if maxAddresses < 1 || maxAddresses > 256 {
		return nil, errors.New("dynamic model egress max addresses must be between 1 and 256")
	}
	resolveTimeout := config.ResolveTimeout
	if resolveTimeout == 0 {
		resolveTimeout = defaultDynamicResolveTimeout
	}
	if resolveTimeout < 10*time.Millisecond || resolveTimeout > 30*time.Second {
		return nil, errors.New("dynamic model egress resolve timeout must be between 10ms and 30s")
	}
	syncTimeout := config.SyncTimeout
	if syncTimeout == 0 {
		syncTimeout = defaultDynamicSyncTimeout
	}
	if syncTimeout < 10*time.Millisecond || syncTimeout > time.Minute {
		return nil, errors.New("dynamic model egress sync timeout must be between 10ms and 1m")
	}
	resolver := config.resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	dialContext := config.dialContext
	if dialContext == nil {
		dialer := &net.Dialer{}
		dialContext = dialer.DialContext
	}
	return &dynamicEgress{
		approvedHosts:  approved,
		allowedPorts:   allowedPorts,
		addressPolicy:  addressPolicy,
		statusPath:     modelegress.StatusPathForTarget(config.TargetFile),
		maxAddresses:   maxAddresses,
		resolveTimeout: resolveTimeout,
		syncTimeout:    syncTimeout,
		resolver:       resolver,
		dialContext:    dialContext,
		now:            time.Now,
	}, nil
}

// prepare validates the exact target host and port, resolves once, waits
// boundedly for the synchronizer acknowledgement of the same target and
// returns a context carrying the pinned dial plan. No network request is sent
// before this completes, so wait timeout or cancellation never replays an
// inference request.
func (engine *dynamicEgress) prepare(ctx context.Context, target Target) (context.Context, error) {
	host, port, err := targetHostPort(target.BaseURL)
	if err != nil {
		return ctx, err
	}
	if _, ok := engine.approvedHosts[host]; !ok {
		return ctx, errDynamicTargetRejected
	}
	if _, ok := engine.allowedPorts[port]; !ok {
		return ctx, errDynamicTargetRejected
	}
	resolveCtx, cancel := context.WithTimeout(ctx, engine.resolveTimeout)
	rawAddresses, resolveErr := engine.resolver.LookupNetIP(resolveCtx, "ip", host)
	cancel()
	if resolveErr != nil {
		if ctx.Err() != nil {
			return ctx, ctx.Err()
		}
		if errors.Is(resolveErr, context.DeadlineExceeded) || errors.Is(resolveCtx.Err(), context.DeadlineExceeded) {
			return ctx, context.DeadlineExceeded
		}
		return ctx, fmt.Errorf("resolve dynamic model target: %w", resolveErr)
	}
	resolved, err := engine.addressPolicy.FilterAndSort(rawAddresses, engine.maxAddresses)
	if err != nil || len(resolved) == 0 {
		return ctx, errDynamicAddressBlocked
	}
	plan := &dynamicPlan{host: host, port: port}
	waitCtx, waitCancel := context.WithTimeout(ctx, engine.syncTimeout)
	defer waitCancel()
	for {
		status, statusErr := modelegress.ReadStatus(engine.statusPath)
		if statusErr == nil && status.Host == host && status.Port == port &&
			status.Fresh(engine.now().UTC()) {
			authorized := make(map[netip.Addr]struct{}, len(status.Addresses))
			for _, raw := range status.Addresses {
				if addr, parseErr := netip.ParseAddr(raw); parseErr == nil {
					authorized[addr] = struct{}{}
				}
			}
			plan.addresses = plan.addresses[:0]
			for _, addr := range resolved {
				if _, ok := authorized[addr]; ok {
					plan.addresses = append(plan.addresses, addr)
				}
			}
			if len(plan.addresses) > 0 {
				plan.validUntil = status.AppliedAt.Add(modelegress.StatusValidity)
				return context.WithValue(ctx, dynamicPlanContextKey{}, plan), nil
			}
		}
		timer := time.NewTimer(dynamicSyncPollInterval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return ctx, ctx.Err()
			}
			return ctx, waitCtx.Err()
		case <-timer.C:
		}
	}
}

func targetHostPort(rawBaseURL string) (string, int, error) {
	parsed, err := url.Parse(rawBaseURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", 0, errDynamicTargetRejected
	}
	host, err := modelegress.CanonicalHost(parsed.Hostname())
	if err != nil {
		return "", 0, errDynamicTargetRejected
	}
	port := 443
	if rawPort := parsed.Port(); rawPort != "" {
		parsedPort, parseErr := strconv.Atoi(rawPort)
		if parseErr != nil || parsedPort < 1 || parsedPort > 65535 {
			return "", 0, errDynamicTargetRejected
		}
		port = parsedPort
	} else if strings.HasSuffix(parsed.Host, ":") {
		return "", 0, errDynamicTargetRejected
	}
	return host, port, nil
}

// dialContext pins the TCP connection to exactly the addresses validated and
// synchronized for this request. It accepts only the approved host and port
// from the request URL; any other address or a missing plan fails closed. Each
// candidate is dialed by literal IP, so net.Dialer cannot trigger a second DNS
// resolution.
func (engine *dynamicEgress) dialContextForRequest(
	ctx context.Context,
	network, address string,
) (net.Conn, error) {
	plan, ok := ctx.Value(dynamicPlanContextKey{}).(*dynamicPlan)
	if !ok || plan == nil || len(plan.addresses) == 0 || plan.validUntil.IsZero() {
		return nil, errors.New("dynamic model egress dial requires a validated request plan")
	}
	if !engine.now().UTC().Before(plan.validUntil) {
		return nil, errors.New("dynamic model egress acknowledgement expired before dialing")
	}
	requestHost, requestPort, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errors.New("dynamic model egress dial address is invalid")
	}
	if strings.TrimSuffix(strings.ToLower(requestHost), ".") != plan.host ||
		requestPort != strconv.Itoa(plan.port) {
		return nil, errors.New("dynamic model egress dial target does not match the validated request")
	}
	var lastErr error
	for _, candidate := range plan.addresses {
		conn, dialErr := engine.dialContext(
			ctx, network, net.JoinHostPort(candidate.String(), requestPort),
		)
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no validated address available for dynamic model dial")
	}
	return nil, lastErr
}
