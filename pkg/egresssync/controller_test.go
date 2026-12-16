package egresssync

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"yce/pkg/shared/modelegress"
)

type fakeResolver struct {
	mutex   sync.Mutex
	results map[string][]netip.Addr
	errs    map[string]error
	calls   []string
	hook    func(context.Context, string)
}

func (resolver *fakeResolver) set(host string, addresses ...string) {
	resolver.mutex.Lock()
	defer resolver.mutex.Unlock()
	if resolver.results == nil {
		resolver.results = make(map[string][]netip.Addr)
	}
	parsed := make([]netip.Addr, 0, len(addresses))
	for _, raw := range addresses {
		parsed = append(parsed, netip.MustParseAddr(raw))
	}
	resolver.results[host] = parsed
	delete(resolver.errs, host)
}

func (resolver *fakeResolver) setError(host string, err error) {
	resolver.mutex.Lock()
	defer resolver.mutex.Unlock()
	if resolver.errs == nil {
		resolver.errs = make(map[string]error)
	}
	resolver.errs[host] = err
	delete(resolver.results, host)
}

func (resolver *fakeResolver) LookupNetIP(
	ctx context.Context, _ string, host string,
) ([]netip.Addr, error) {
	resolver.mutex.Lock()
	hook := resolver.hook
	resolver.calls = append(resolver.calls, host)
	resolver.mutex.Unlock()
	if hook != nil {
		hook(ctx, host)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	resolver.mutex.Lock()
	defer resolver.mutex.Unlock()
	if err := resolver.errs[host]; err != nil {
		return nil, err
	}
	return append([]netip.Addr(nil), resolver.results[host]...), nil
}

func (resolver *fakeResolver) callCount(host string) int {
	resolver.mutex.Lock()
	defer resolver.mutex.Unlock()
	count := 0
	for _, call := range resolver.calls {
		if call == host {
			count++
		}
	}
	return count
}

type controllerHarness struct {
	t          *testing.T
	config     Config
	resolver   *fakeResolver
	store      *fakePolicyStore
	controller *Controller
	now        time.Time
	logs       *bytes.Buffer
}

func newControllerHarness(t *testing.T) *controllerHarness {
	t.Helper()
	env := validEnv()
	env[EnvApprovedHosts] = "model.example.internal,other.example.internal"
	env[EnvAllowedPorts] = "443,8443"
	env[EnvAllowedPrivateCIDRs] = "198.18.0.0/15"
	env[EnvTargetFile] = filepath.Join(t.TempDir(), "target.json")
	env[EnvResolveInterval] = "10s"
	env[EnvResolveTimeout] = "100ms"
	env[EnvMaxStale] = "30s"
	env[EnvMaxAddresses] = "8"
	config, err := LoadConfig(lookupEnv(env))
	if err != nil {
		t.Fatal(err)
	}
	resolver := &fakeResolver{}
	store := &fakePolicyStore{policy: ownedPolicy(config.PolicyRelease)}
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	reconciler := NewReconciler(config, store, logger)
	controller, err := NewController(config, resolver, reconciler, logger)
	if err != nil {
		t.Fatal(err)
	}
	harness := &controllerHarness{
		t: t, config: config, resolver: resolver, store: store,
		controller: controller, logs: logs,
		now: time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC),
	}
	controller.now = func() time.Time { return harness.now }
	return harness
}

func (harness *controllerHarness) writeTarget(host string, port int, validity time.Duration) {
	harness.t.Helper()
	target := modelegress.Target{
		Version:   modelegress.TargetVersion,
		Host:      host,
		Port:      port,
		ExpiresAt: harness.now.Add(validity),
	}
	if host == "" {
		target = modelegress.Clear(harness.now)
	}
	if err := modelegress.WriteTargetAtomic(harness.config.TargetFile, target); err != nil {
		harness.t.Fatal(err)
	}
}

func (harness *controllerHarness) step() {
	harness.t.Helper()
	if err := harness.controller.Step(context.Background()); err != nil {
		harness.t.Fatalf("Step() error: %v", err)
	}
}

func (harness *controllerHarness) policyCIDRs() []string {
	harness.store.mutex.Lock()
	defer harness.store.mutex.Unlock()
	if len(harness.store.policy.Spec.Egress) == 0 {
		return nil
	}
	cidrs := make([]string, 0)
	for _, peer := range harness.store.policy.Spec.Egress[0].To {
		cidrs = append(cidrs, peer.IPBlock.CIDR)
	}
	return cidrs
}

func (harness *controllerHarness) policyPort() int32 {
	harness.store.mutex.Lock()
	defer harness.store.mutex.Unlock()
	if len(harness.store.policy.Spec.Egress) == 0 {
		return 0
	}
	return harness.store.policy.Spec.Egress[0].Ports[0].Port.IntVal
}

func TestControllerStartupClearsStalePolicyAndUnapprovedTarget(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	// Simulate a previous synchronizer process that left an old dynamic rule.
	stale, err := desiredEgress([]netip.Addr{netip.MustParseAddr("93.184.216.34")}, 443)
	if err != nil {
		t.Fatal(err)
	}
	harness.store.policy.Spec.Egress = stale
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 0 {
		t.Fatalf("startup without target did not clear stale policy: %v", got)
	}

	harness.writeTarget("unapproved.example.internal", 443, time.Minute)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 0 {
		t.Fatalf("unapproved host expanded policy: %v", got)
	}
	if harness.resolver.callCount("unapproved.example.internal") != 0 {
		t.Fatal("resolver was called for an unapproved host")
	}
	if !strings.Contains(harness.logs.String(), "not approved") {
		t.Fatalf("unapproved target was not observable in logs: %s", harness.logs.String())
	}
}

func TestControllerAppliesMultiAddressAndCurrentPortOnly(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.set(
		"model.example.internal",
		"2606:2800:220:1:248:1893:25c8:1946",
		"93.184.216.34",
		"93.184.216.34",
		"127.0.0.1",
		"169.254.169.254",
		"198.18.0.10",
	)
	harness.writeTarget("model.example.internal", 8443, time.Minute)
	harness.step()
	got := harness.policyCIDRs()
	want := []string{
		"93.184.216.34/32",
		"198.18.0.10/32",
		"2606:2800:220:1:248:1893:25c8:1946/128",
	}
	if len(got) != len(want) {
		t.Fatalf("policy CIDRs = %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("policy CIDRs = %v, want %v", got, want)
		}
	}
	if port := harness.policyPort(); port != 8443 {
		t.Fatalf("policy port = %d, want current target port 8443", port)
	}
	// Repeated steps within the verification window must not write again.
	updates := harness.store.updates
	harness.now = harness.now.Add(time.Second)
	harness.step()
	if harness.store.updates != updates {
		t.Fatal("unchanged policy was written again")
	}
}

func TestControllerRevokesOnClearExpirySwitchAndRotation(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.set("model.example.internal", "93.184.216.34")
	harness.writeTarget("model.example.internal", 443, time.Minute)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 1 || got[0] != "93.184.216.34/32" {
		t.Fatalf("initial policy = %v", got)
	}

	// Approved host switch replaces rather than adds.
	harness.resolver.set("other.example.internal", "1.1.1.1")
	harness.now = harness.now.Add(time.Second)
	harness.writeTarget("other.example.internal", 443, time.Minute)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 1 || got[0] != "1.1.1.1/32" {
		t.Fatalf("host switch policy = %v, want only new host address", got)
	}

	// Multi-address rotation replaces the old address.
	harness.resolver.set("other.example.internal", "1.0.0.1", "9.9.9.9")
	harness.now = harness.now.Add(harness.config.ResolveInterval)
	harness.step()
	got := harness.policyCIDRs()
	if len(got) != 2 || got[0] != "1.0.0.1/32" || got[1] != "9.9.9.9/32" {
		t.Fatalf("rotation policy = %v", got)
	}

	// Explicit clear revokes all dynamic egress.
	harness.now = harness.now.Add(time.Second)
	harness.writeTarget("", 0, time.Minute)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 0 {
		t.Fatalf("clear policy = %v, want empty", got)
	}

	// Expiry also revokes without a fresh Server target.
	harness.now = harness.now.Add(time.Second)
	harness.writeTarget("model.example.internal", 8443, 2*time.Second)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 1 || got[0] != "93.184.216.34/32" {
		t.Fatalf("expiry setup policy = %v", got)
	}
	harness.now = harness.now.Add(3 * time.Second)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 0 {
		t.Fatalf("expired target did not revoke policy: %v", got)
	}
}

func TestControllerDNSFailureIsBoundedAndRecoverable(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.set("model.example.internal", "93.184.216.34")
	harness.writeTarget("model.example.internal", 443, time.Minute*5)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 1 {
		t.Fatalf("initial policy = %v", got)
	}

	// DNS failure does not add any authorization and keeps the previous result
	// only inside the configured stale deadline.
	harness.resolver.setError("model.example.internal", errors.New("dns timeout"))
	harness.now = harness.now.Add(harness.config.ResolveInterval)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 1 || got[0] != "93.184.216.34/32" {
		t.Fatalf("failure inside stale deadline = %v", got)
	}
	harness.now = harness.now.Add(4 * time.Second)
	harness.writeTarget("model.example.internal", 443, 5*time.Minute)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 1 {
		t.Fatalf("policy changed before stale deadline: %v", got)
	}
	// Advance beyond maxStale: old result must be revoked even though the
	// target file expiry is still far in the future.
	harness.now = harness.now.Add(harness.config.MaxStale)
	harness.writeTarget("model.example.internal", 443, 5*time.Minute)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 0 {
		t.Fatalf("stale DNS result was retained indefinitely: %v", got)
	}
	if !strings.Contains(harness.logs.String(), "revoking stale") {
		t.Fatalf("stale revocation was not logged: %s", harness.logs.String())
	}

	// Recovery after DNS returns re-authorizes only the new result. The failed
	// attempts have backed off, so advance past the bounded retry interval.
	harness.resolver.set("model.example.internal", "9.9.9.9")
	harness.now = harness.now.Add(2 * harness.config.ResolveInterval)
	harness.writeTarget("model.example.internal", 443, 5*time.Minute)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 1 || got[0] != "9.9.9.9/32" {
		t.Fatalf("DNS recovery policy = %v", got)
	}
	if !strings.Contains(harness.logs.String(), "resolved approved model egress target") {
		t.Fatalf("recovery was not logged: %s", harness.logs.String())
	}
}

func TestControllerDNSFailureBeforeAnySuccessNeverAuthorizes(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.setError("model.example.internal", errors.New("no such host"))
	harness.writeTarget("model.example.internal", 443, time.Minute)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 0 {
		t.Fatalf("DNS failure without previous result authorized %v", got)
	}
	if !strings.Contains(harness.logs.String(), "no new authorization") {
		t.Fatalf("DNS failure was not observable: %s", harness.logs.String())
	}
}

func TestControllerDNSRebindingToSensitiveAddressRevokesImmediately(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.set("model.example.internal", "93.184.216.34")
	harness.writeTarget("model.example.internal", 443, time.Minute)
	harness.step()
	harness.resolver.set("model.example.internal", "169.254.169.254", "127.0.0.1")
	harness.now = harness.now.Add(harness.config.ResolveInterval)
	harness.writeTarget("model.example.internal", 443, time.Minute)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 0 {
		t.Fatalf("DNS rebinding to sensitive addresses kept authorization: %v", got)
	}
}

func TestControllerRejectsOverLimitResolutionAndTooManyAddresses(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.set(
		"model.example.internal",
		"1.1.1.1", "1.0.0.1", "8.8.8.8", "8.8.4.4", "9.9.9.9",
		"4.2.2.1", "4.2.2.2", "4.2.2.3", "4.2.2.4",
	)
	harness.writeTarget("model.example.internal", 443, time.Minute)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 0 {
		t.Fatalf("over-limit DNS result was partially authorized: %v", got)
	}
	if !strings.Contains(harness.logs.String(), "exceeds limit") {
		t.Fatalf("over-limit resolution was not observable: %s", harness.logs.String())
	}
}

func TestControllerIgnoresStaleResolutionAfterTargetChange(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.set("model.example.internal", "93.184.216.34")
	harness.resolver.set("other.example.internal", "1.1.1.1")
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	harness.resolver.hook = func(ctx context.Context, host string) {
		if host != "model.example.internal" {
			return
		}
		once.Do(func() { close(entered) })
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	harness.writeTarget("model.example.internal", 443, time.Minute)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = harness.controller.Step(context.Background())
	}()
	<-entered
	harness.writeTarget("other.example.internal", 443, time.Minute)
	close(release)
	<-done
	if got := harness.policyCIDRs(); len(got) != 0 {
		t.Fatalf("stale target resolution was applied after target switch: %v", got)
	}
	if harness.store.updates != 0 {
		t.Fatalf("stale resolution wrote policy %d times", harness.store.updates)
	}
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 1 || got[0] != "1.1.1.1/32" {
		t.Fatalf("new target was not applied after stale resolution: %v", got)
	}
}

func TestControllerDNSLookupTimeoutAndContextCancellation(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.hook = func(ctx context.Context, _ string) {
		<-ctx.Done()
	}
	harness.writeTarget("model.example.internal", 443, time.Minute)
	start := time.Now()
	if err := harness.controller.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("DNS timeout was not bounded by resolve timeout: %v", elapsed)
	}
	if got := harness.policyCIDRs(); len(got) != 0 {
		t.Fatalf("timed-out DNS lookup authorized policy: %v", got)
	}
	if !strings.Contains(harness.logs.String(), "no new authorization") {
		t.Fatalf("DNS timeout not logged observably: %s", harness.logs.String())
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	harness.writeTarget("model.example.internal", 443, time.Minute)
	if err := harness.controller.Step(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Step() error = %v, want context.Canceled", err)
	}
}

func TestControllerRunStopsOnCancellation(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.config.ResolveInterval = 50 * time.Millisecond
	harness.config.ResolveTimeout = 5 * time.Second
	harness.config.MaxStale = time.Second
	reconciler := NewReconciler(harness.config, harness.store, nil)
	controller, err := NewController(harness.config, harness.resolver, reconciler, nil)
	if err != nil {
		t.Fatal(err)
	}
	controller.now = func() time.Time { return harness.now }
	entered := make(chan struct{})
	harness.resolver.hook = func(ctx context.Context, _ string) {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-ctx.Done()
	}
	harness.writeTarget("model.example.internal", 443, time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		controller.Run(ctx)
	}()
	<-entered
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop promptly on cancellation")
	}
}

func TestControllerPolicyAPIFailureIsObservableAndRecovers(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.set("model.example.internal", "93.184.216.34")
	harness.store.updateErrs = []error{errors.New("api server unreachable")}
	harness.writeTarget("model.example.internal", 443, time.Minute)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 0 {
		t.Fatalf("failed API update somehow changed policy: %v", got)
	}
	if !strings.Contains(harness.logs.String(), "synchronization failed") ||
		!strings.Contains(harness.logs.String(), "hard boundary") {
		t.Fatalf("policy API failure not observable: %s", harness.logs.String())
	}
	harness.now = harness.now.Add(100 * time.Millisecond)
	harness.step()
	if harness.store.updateCalls != 1 {
		t.Fatalf("backoff did not delay retry: update calls=%d", harness.store.updateCalls)
	}
	harness.now = harness.now.Add(time.Second)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 1 || got[0] != "93.184.216.34/32" {
		t.Fatalf("policy did not recover after API failure: %v", got)
	}
	if !strings.Contains(harness.logs.String(), "recovered") {
		t.Fatalf("policy recovery was not logged: %s", harness.logs.String())
	}
}

func TestControllerPeriodicVerifyDetectsTamperedPolicyWithoutNoChangeWrite(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.set("model.example.internal", "93.184.216.34")
	harness.writeTarget("model.example.internal", 443, time.Minute)
	harness.step()
	updates := harness.store.updates
	harness.now = harness.now.Add(harness.config.ResolveInterval)
	harness.step()
	if harness.store.updates != updates {
		t.Fatal("periodic verification rewrote an unchanged policy")
	}
	// Simulate external tampering: selector is still valid, egress emptied.
	harness.store.mutex.Lock()
	harness.store.policy.Spec.Egress = nil
	harness.store.mutex.Unlock()
	harness.now = harness.now.Add(harness.config.ResolveInterval)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 1 || got[0] != "93.184.216.34/32" {
		t.Fatalf("periodic verification did not recover tampered policy: %v", got)
	}
}

func TestControllerPublishesStatusAcknowledgementForAppliedTarget(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.set("model.example.internal", "93.184.216.34")
	harness.writeTarget("model.example.internal", 8443, time.Minute)
	harness.step()
	status, err := modelegress.ReadStatus(modelegress.StatusPathForTarget(harness.config.TargetFile))
	if err != nil {
		t.Fatal(err)
	}
	if status.Host != "model.example.internal" || status.Port != 8443 ||
		len(status.Addresses) != 1 || status.Addresses[0] != "93.184.216.34" ||
		status.AppliedAt.IsZero() {
		t.Fatalf("unexpected status acknowledgement: %+v", status)
	}

	harness.writeTarget("", 0, time.Minute)
	harness.now = harness.now.Add(time.Second)
	harness.step()
	status, err = modelegress.ReadStatus(modelegress.StatusPathForTarget(harness.config.TargetFile))
	if err != nil {
		t.Fatal(err)
	}
	if status.Host != "" || status.Port != 0 || len(status.Addresses) != 0 {
		t.Fatalf("cleared target left acknowledgement: %+v", status)
	}
}

func TestControllerDoesNotAcknowledgeFailedPolicyUpdate(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.set("model.example.internal", "93.184.216.34")
	harness.store.updateErrs = []error{errors.New("api server unreachable")}
	harness.writeTarget("model.example.internal", 8443, time.Minute)
	harness.step()
	if _, err := modelegress.ReadStatus(modelegress.StatusPathForTarget(harness.config.TargetFile)); err == nil {
		t.Fatal("failed policy update wrote a synchronization acknowledgement")
	}
}

func TestControllerRefreshesStatusOnLongCycleWithoutPolicyWrites(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.config.ResolveInterval = 2 * time.Minute
	harness.config.MaxStale = 5 * time.Minute
	reconciler := NewReconciler(harness.config, harness.store, nil)
	controller, err := NewController(harness.config, harness.resolver, reconciler, nil)
	if err != nil {
		t.Fatal(err)
	}
	controller.now = func() time.Time { return harness.now }
	harness.controller = controller
	harness.resolver.set("model.example.internal", "93.184.216.34")
	harness.writeTarget("model.example.internal", 443, 10*time.Minute)
	harness.step()
	if harness.store.updates != 1 {
		t.Fatalf("initial policy updates = %d, want 1", harness.store.updates)
	}
	// ResolveInterval (2m) is intentionally longer than StatusValidity (30s).
	// The running synchronizer must keep the acknowledgement fresh across a
	// normal long cycle without rewriting the unchanged NetworkPolicy.
	for step := 1; step <= 15; step++ {
		harness.now = harness.now.Add(10 * time.Second)
		harness.step()
		status, readErr := modelegress.ReadStatus(
			modelegress.StatusPathForTarget(harness.config.TargetFile),
		)
		if readErr != nil {
			t.Fatalf("step %d status read error: %v", step, readErr)
		}
		if status.Host != "model.example.internal" || status.Port != 443 ||
			len(status.Addresses) != 1 || status.Addresses[0] != "93.184.216.34" {
			t.Fatalf("step %d unexpected status: %+v", step, status)
		}
		if !status.Fresh(harness.now) {
			t.Fatalf("step %d status expired during normal long cycle: %+v at %v", step, status, harness.now)
		}
	}
	if harness.store.updates != 1 {
		t.Fatalf("status refresh rewrote unchanged policy: updates=%d", harness.store.updates)
	}
}

func TestControllerPolicyFailureStopsStatusRefreshAndRecoveryRestoresIt(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.set("model.example.internal", "93.184.216.34")
	harness.writeTarget("model.example.internal", 443, 5*time.Minute)
	harness.step()
	statusPath := modelegress.StatusPathForTarget(harness.config.TargetFile)
	initial, err := modelegress.ReadStatus(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	// Make the periodic verification fail: the synchronizer must not keep
	// publishing a fresh acknowledgement while it cannot confirm the policy.
	harness.store.getErr = errors.New("api server unreachable")
	harness.now = harness.now.Add(harness.config.ResolveInterval)
	harness.step()
	afterFailure, err := modelegress.ReadStatus(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterFailure.AppliedAt.Equal(initial.AppliedAt) {
		t.Fatalf("failed policy verification refreshed status: %+v -> %+v", initial, afterFailure)
	}
	harness.now = initial.AppliedAt.Add(modelegress.StatusValidity + time.Second)
	harness.step()
	if status, readErr := modelegress.ReadStatus(statusPath); readErr != nil {
		t.Fatal(readErr)
	} else if status.Fresh(harness.now) {
		t.Fatalf("status remained fresh while policy verification kept failing: %+v", status)
	}
	// Recovery verifies the unchanged policy without rewriting it and publishes
	// a fresh acknowledgement again.
	harness.store.getErr = nil
	harness.now = harness.now.Add(2 * time.Second)
	harness.step()
	recovered, err := modelegress.ReadStatus(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	if !recovered.Fresh(harness.now) || !recovered.AppliedAt.After(initial.AppliedAt) {
		t.Fatalf("recovery did not publish a fresh status: %+v at %v", recovered, harness.now)
	}
	if harness.store.updates != 1 {
		t.Fatalf("recovery rewrote unchanged policy: updates=%d", harness.store.updates)
	}
}

func TestControllerStoppedExpiryAndRestoreStatusLifecycle(t *testing.T) {
	t.Parallel()
	harness := newControllerHarness(t)
	harness.resolver.set("model.example.internal", "93.184.216.34")
	harness.writeTarget("model.example.internal", 443, 2*time.Second)
	harness.step()
	statusPath := modelegress.StatusPathForTarget(harness.config.TargetFile)
	status, err := modelegress.ReadStatus(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Fresh(harness.now) {
		t.Fatalf("initial status not fresh: %+v", status)
	}
	// No Step calls simulate a stopped synchronizer: the old file cannot stay
	// usable past its finite validity.
	if status.Fresh(harness.now.Add(modelegress.StatusValidity)) {
		t.Fatal("acknowledgement stayed fresh with a stopped synchronizer")
	}
	// Target expiry clears both the persisted rule and acknowledgement.
	harness.now = harness.now.Add(3 * time.Second)
	harness.step()
	if got := harness.policyCIDRs(); len(got) != 0 {
		t.Fatalf("expired target kept policy: %v", got)
	}
	cleared, err := modelegress.ReadStatus(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	if cleared.Host != "" || cleared.Port != 0 || len(cleared.Addresses) != 0 {
		t.Fatalf("expired target left a usable acknowledgement: %+v", cleared)
	}
	// Re-publishing a valid target restores a fresh acknowledgement.
	harness.writeTarget("model.example.internal", 443, 5*time.Minute)
	harness.now = harness.now.Add(time.Second)
	harness.step()
	restored, err := modelegress.ReadStatus(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Host != "model.example.internal" || restored.Port != 443 ||
		!restored.Fresh(harness.now) {
		t.Fatalf("restored target status = %+v at %v", restored, harness.now)
	}
	if got := harness.policyCIDRs(); len(got) != 1 || got[0] != "93.184.216.34/32" {
		t.Fatalf("restored policy = %v", got)
	}
}
