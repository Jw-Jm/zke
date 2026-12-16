package aimodel

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"yce/pkg/shared/modelegress"
)

type testDynamicResolver struct {
	mutex   sync.Mutex
	results map[string][]netip.Addr
	errs    map[string]error
	calls   []string
}

func (resolver *testDynamicResolver) set(host string, addresses ...string) {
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

func (resolver *testDynamicResolver) setError(host string, err error) {
	resolver.mutex.Lock()
	defer resolver.mutex.Unlock()
	if resolver.errs == nil {
		resolver.errs = make(map[string]error)
	}
	resolver.errs[host] = err
	delete(resolver.results, host)
}

func (resolver *testDynamicResolver) LookupNetIP(
	_ context.Context, _, host string,
) ([]netip.Addr, error) {
	resolver.mutex.Lock()
	defer resolver.mutex.Unlock()
	resolver.calls = append(resolver.calls, host)
	if err := resolver.errs[host]; err != nil {
		return nil, err
	}
	return append([]netip.Addr(nil), resolver.results[host]...), nil
}

type testDialRouter struct {
	mutex  sync.Mutex
	routes map[string]string
	calls  []string
}

func (router *testDialRouter) route(address, actual string) {
	router.mutex.Lock()
	defer router.mutex.Unlock()
	if router.routes == nil {
		router.routes = make(map[string]string)
	}
	router.routes[address] = actual
}

func (router *testDialRouter) dial(
	ctx context.Context, network, address string,
) (net.Conn, error) {
	router.mutex.Lock()
	router.calls = append(router.calls, address)
	actual, ok := router.routes[address]
	router.mutex.Unlock()
	if !ok || actual == "" {
		return nil, errors.New("test dial route missing")
	}
	dialer := &net.Dialer{}
	return dialer.DialContext(ctx, network, actual)
}

func (router *testDialRouter) dialed() []string {
	router.mutex.Lock()
	defer router.mutex.Unlock()
	return append([]string(nil), router.calls...)
}

func writeDynamicStatusAt(
	t *testing.T, targetFile string, appliedAt time.Time, host string, port int, addresses ...string,
) {
	t.Helper()
	status := modelegress.Status{
		Version:   modelegress.StatusVersion,
		Host:      host,
		Port:      port,
		Addresses: addresses,
		AppliedAt: appliedAt,
	}
	if err := modelegress.WriteStatusAtomic(
		modelegress.StatusPathForTarget(targetFile), status,
	); err != nil {
		t.Fatal(err)
	}
}

func writeDynamicStatus(
	t *testing.T, targetFile, host string, port int, addresses ...string,
) {
	t.Helper()
	writeDynamicStatusAt(t, targetFile, time.Now().UTC(), host, port, addresses...)
}

func newDynamicTestProber(
	t *testing.T,
	caFile, targetFile string,
	resolver DynamicResolver,
	router *testDialRouter,
	approved []string,
	ports []int,
	private []string,
	syncTimeout time.Duration,
) *HTTPProber {
	t.Helper()
	if syncTimeout == 0 {
		syncTimeout = 500 * time.Millisecond
	}
	config := DynamicEgressConfig{
		ApprovedHosts:       approved,
		AllowedPorts:        ports,
		AllowedPrivateCIDRs: private,
		TargetFile:          targetFile,
		MaxAddresses:        8,
		ResolveTimeout:      time.Second,
		SyncTimeout:         syncTimeout,
		resolver:            resolver,
	}
	if router != nil {
		config.dialContext = router.dial
	}
	prober, err := NewHTTPProberWithConfig(ClientConfig{
		CACertificateFile: caFile,
		DirectOnly:        true,
		DynamicEgress:     &config,
	})
	if err != nil {
		t.Fatal(err)
	}
	return prober
}

func TestDynamicEgressRejectsUnapprovedHostPortAndSameIPDifferentDomain(t *testing.T) {
	t.Parallel()
	ca := newTestPKI(t, "dynamic target CA")
	caFile := writeTestCAFile(t, ca)
	approved := newModelBackend(t, ca.issue(t, []string{"approved.example"}, nil))
	other := newModelBackend(t, ca.issue(t, []string{"other.example"}, nil))
	targetFile := filepath.Join(t.TempDir(), "target.json")
	resolver := &testDynamicResolver{}
	// Both names resolve to the same public IP: an IP-only policy could not
	// tell them apart, so the Server must reject the unapproved name first.
	resolver.set("approved.example", "93.184.216.34")
	resolver.set("other.example", "93.184.216.34")
	router := &testDialRouter{}
	router.route("93.184.216.34:8443", approved.address)
	router.route("93.184.216.34:443", other.address)
	writeDynamicStatus(t, targetFile, "approved.example", 8443, "93.184.216.34")
	prober := newDynamicTestProber(
		t, caFile, targetFile, resolver, router,
		[]string{"approved.example"}, []int{8443}, nil, 0,
	)

	target := testTarget(APIProtocolChatCompletions, "https://approved.example:8443/v1")
	if outcome := prober.Probe(context.Background(), target); !outcome.Succeeded {
		t.Fatalf("approved dynamic probe failed: %+v", outcome)
	}
	if completion, err := prober.Complete(context.Background(), target, CompletionInput{
		Messages: []Message{{Role: RoleUser, Text: "ping"}},
	}); err != nil || completion.Text == "" {
		t.Fatalf("approved dynamic complete failed: %+v, %v", completion, err)
	}

	for name, baseURL := range map[string]string{
		"same IP other approved-shape host": "https://other.example:8443/v1",
		"unapproved port same host":         "https://approved.example:443/v1",
		"IP literal":                        "https://93.184.216.34:8443/v1",
	} {
		t.Run(name, func(t *testing.T) {
			dialedBefore := len(router.dialed())
			rejected := testTarget(APIProtocolChatCompletions, baseURL)
			outcome := prober.Probe(context.Background(), rejected)
			if outcome.Succeeded || outcome.Failure != FailureUnreachable {
				t.Fatalf("unapproved target probe = %+v", outcome)
			}
			if _, err := prober.Complete(context.Background(), rejected, CompletionInput{
				Messages: []Message{{Role: RoleUser, Text: "ping"}},
			}); FailureOf(err) != CallTransport {
				t.Fatalf("unapproved target Complete error = %v (%s)", err, FailureOf(err))
			}
			if len(router.dialed()) != dialedBefore {
				t.Fatalf("unapproved target attempted a TCP dial: %v", router.dialed())
			}
		})
	}
	if approved.hits.Load() != 2 || other.hits.Load() != 0 {
		t.Fatalf("approved hits=%d other hits=%d", approved.hits.Load(), other.hits.Load())
	}
}

func TestDynamicEgressPinsIntersectionAndRejectsReservedAddresses(t *testing.T) {
	t.Parallel()
	ca := newTestPKI(t, "dynamic pin CA")
	caFile := writeTestCAFile(t, ca)
	backend := newModelBackend(t, ca.issue(t, []string{"approved.example"}, nil))
	targetFile := filepath.Join(t.TempDir(), "target.json")
	resolver := &testDynamicResolver{}
	resolver.set("approved.example", "93.184.216.34", "93.184.216.35")
	router := &testDialRouter{}
	router.route("93.184.216.35:8443", backend.address)
	// The synchronizer acknowledgement authorizes only .35, so the fresh
	// resolution's .34 must not be dialed even though it is eligible.
	writeDynamicStatus(t, targetFile, "approved.example", 8443, "93.184.216.35")
	prober := newDynamicTestProber(
		t, caFile, targetFile, resolver, router,
		[]string{"approved.example"}, []int{8443}, nil, 0,
	)
	target := testTarget(APIProtocolChatCompletions, "https://approved.example:8443/v1")
	if outcome := prober.Probe(context.Background(), target); !outcome.Succeeded {
		t.Fatalf("pinned probe failed: %+v", outcome)
	}
	if dials := router.dialed(); len(dials) != 1 || dials[0] != "93.184.216.35:8443" {
		t.Fatalf("dialed addresses = %v, want only acknowledged address", dials)
	}

	// Reserved/metadata/loopback answers are refused by the shared policy even
	// when the host and port are approved and the status file names them.
	for name, address := range map[string]string{
		"metadata":  "169.254.169.254",
		"loopback":  "127.0.0.1",
		"private":   "10.20.1.5",
		"multicast": "224.0.0.1",
	} {
		t.Run(name, func(t *testing.T) {
			blockedTargetFile := filepath.Join(t.TempDir(), "target.json")
			blockedResolver := &testDynamicResolver{}
			blockedResolver.set("approved.example", address)
			blockedRouter := &testDialRouter{}
			blockedRouter.route(address+":8443", backend.address)
			writeDynamicStatus(t, blockedTargetFile, "approved.example", 8443, address)
			blockedProber := newDynamicTestProber(
				t, caFile, blockedTargetFile, blockedResolver, blockedRouter,
				[]string{"approved.example"}, []int{8443}, nil, 0,
			)
			outcome := blockedProber.Probe(context.Background(), target)
			if outcome.Succeeded || outcome.Failure != FailureUnreachable {
				t.Fatalf("blocked address probe = %+v", outcome)
			}
			if len(blockedRouter.dialed()) != 0 {
				t.Fatalf("blocked address was dialed: %v", blockedRouter.dialed())
			}
		})
	}

	// An explicit bounded private allowance permits only that address.
	privateTargetFile := filepath.Join(t.TempDir(), "target.json")
	privateResolver := &testDynamicResolver{}
	privateResolver.set("approved.example", "10.20.1.5")
	privateRouter := &testDialRouter{}
	privateRouter.route("10.20.1.5:8443", backend.address)
	writeDynamicStatus(t, privateTargetFile, "approved.example", 8443, "10.20.1.5")
	privateProber := newDynamicTestProber(
		t, caFile, privateTargetFile, privateResolver, privateRouter,
		[]string{"approved.example"}, []int{8443}, []string{"10.20.0.0/16"}, 0,
	)
	if outcome := privateProber.Probe(context.Background(), target); !outcome.Succeeded {
		t.Fatalf("explicitly allowed private probe failed: %+v", outcome)
	}
}

func TestDynamicEgressRotationRevocationAndNoStaleConnectionReuse(t *testing.T) {
	t.Parallel()
	ca := newTestPKI(t, "dynamic rotation CA")
	caFile := writeTestCAFile(t, ca)
	first := newModelBackend(t, ca.issue(t, []string{"approved.example"}, nil))
	second := newModelBackend(t, ca.issue(t, []string{"approved.example"}, nil))
	targetFile := filepath.Join(t.TempDir(), "target.json")
	resolver := &testDynamicResolver{}
	resolver.set("approved.example", "93.184.216.34")
	router := &testDialRouter{}
	router.route("93.184.216.34:8443", first.address)
	router.route("93.184.216.35:8443", second.address)
	writeDynamicStatus(t, targetFile, "approved.example", 8443, "93.184.216.34")
	prober := newDynamicTestProber(
		t, caFile, targetFile, resolver, router,
		[]string{"approved.example"}, []int{8443}, nil, 120*time.Millisecond,
	)
	target := testTarget(APIProtocolChatCompletions, "https://approved.example:8443/v1")
	if outcome := prober.Probe(context.Background(), target); !outcome.Succeeded {
		t.Fatalf("initial probe failed: %+v", outcome)
	}
	if first.hits.Load() != 1 || second.hits.Load() != 0 {
		t.Fatalf("initial hits first=%d second=%d", first.hits.Load(), second.hits.Load())
	}

	// DNS rotates before the sidecar acknowledgement catches up: the new
	// address is not authorized yet, so the request fails closed without
	// reusing the idle connection to the old address or contacting either.
	resolver.set("approved.example", "93.184.216.35")
	before := len(router.dialed())
	if outcome := prober.Probe(context.Background(), target); outcome.Succeeded || outcome.Failure != FailureTimeout {
		t.Fatalf("unacknowledged DNS rotation probe = %+v", outcome)
	}
	if len(router.dialed()) != before {
		t.Fatalf("unacknowledged rotation dialed: %v", router.dialed())
	}
	if first.hits.Load() != 1 || second.hits.Load() != 0 {
		t.Fatalf("unacknowledged rotation reached backend first=%d second=%d", first.hits.Load(), second.hits.Load())
	}

	// After acknowledgement, the next request dials the new address instead of
	// reusing a connection opened for the previous address.
	writeDynamicStatus(t, targetFile, "approved.example", 8443, "93.184.216.35")
	if outcome := prober.Probe(context.Background(), target); !outcome.Succeeded {
		t.Fatalf("rotated probe failed: %+v", outcome)
	}
	if first.hits.Load() != 1 || second.hits.Load() != 1 {
		t.Fatalf("rotated hits first=%d second=%d", first.hits.Load(), second.hits.Load())
	}

	// Explicit revocation clears the status; requests fail closed before dial.
	writeDynamicStatus(t, targetFile, "", 0)
	before = len(router.dialed())
	if outcome := prober.Probe(context.Background(), target); outcome.Succeeded {
		t.Fatalf("revoked target probe succeeded: %+v", outcome)
	}
	if len(router.dialed()) != before {
		t.Fatalf("revoked target dialed: %v", router.dialed())
	}

	// DNS failure also fails closed, and recovery works without replay.
	resolver.setError("approved.example", errors.New("dns unavailable"))
	writeDynamicStatus(t, targetFile, "approved.example", 8443, "93.184.216.35")
	if outcome := prober.Probe(context.Background(), target); outcome.Succeeded {
		t.Fatalf("DNS failure probe succeeded: %+v", outcome)
	}
	resolver.set("approved.example", "93.184.216.35")
	if outcome := prober.Probe(context.Background(), target); !outcome.Succeeded {
		t.Fatalf("recovery probe failed: %+v", outcome)
	}
	if second.hits.Load() != 2 {
		t.Fatalf("recovery hits = %d, want 2", second.hits.Load())
	}
}

func TestDynamicEgressPreservesStrictTLS(t *testing.T) {
	t.Parallel()
	ca := newTestPKI(t, "dynamic TLS CA")
	unrelated := newTestPKI(t, "unrelated CA")
	caFile := writeTestCAFile(t, ca)
	wrongHost := newModelBackend(t, ca.issue(t, []string{"wrong.example"}, nil))
	untrusted := newModelBackend(t, unrelated.issue(t, []string{"approved.example"}, nil))
	target := testTarget(APIProtocolChatCompletions, "https://approved.example:8443/v1")
	for name, backend := range map[string]*modelBackend{
		"wrong certificate host": wrongHost,
		"untrusted CA":           untrusted,
	} {
		t.Run(name, func(t *testing.T) {
			targetFile := filepath.Join(t.TempDir(), "target.json")
			resolver := &testDynamicResolver{}
			resolver.set("approved.example", "93.184.216.34")
			router := &testDialRouter{}
			router.route("93.184.216.34:8443", backend.address)
			writeDynamicStatus(t, targetFile, "approved.example", 8443, "93.184.216.34")
			prober := newDynamicTestProber(
				t, caFile, targetFile, resolver, router,
				[]string{"approved.example"}, []int{8443}, nil, 0,
			)
			outcome := prober.Probe(context.Background(), target)
			if outcome.Succeeded || outcome.Failure != FailureUnreachable ||
				!strings.Contains(outcome.Detail, "证书校验失败") {
				t.Fatalf("dynamic TLS failure not classified: %+v", outcome)
			}
			if backend.hits.Load() != 0 {
				t.Fatalf("TLS failure still reached HTTP handler %d times", backend.hits.Load())
			}
		})
	}
}

func TestDynamicEgressImmediateTestWaitsCancelablyWithoutReplay(t *testing.T) {
	t.Parallel()
	ca := newTestPKI(t, "dynamic immediate CA")
	caFile := writeTestCAFile(t, ca)
	backend := newModelBackend(t, ca.issue(t, []string{"approved.example"}, nil))
	targetFile := filepath.Join(t.TempDir(), "target.json")
	resolver := &testDynamicResolver{}
	resolver.set("approved.example", "93.184.216.34")
	router := &testDialRouter{}
	router.route("93.184.216.34:8443", backend.address)
	prober := newDynamicTestProber(
		t, caFile, targetFile, resolver, router,
		[]string{"approved.example"}, []int{8443}, nil, 2*time.Second,
	)
	source := &fakeBaseURLSource{baseURL: "https://approved.example:8443/v1"}
	publisher := NewModelEgressPublisher(source, targetFile, discardLogger())
	settingsStore := &fakeStore{settings: testStoredSettings(source.baseURL)}
	service := NewService(settingsStore, prober)
	service.SetOnChange(func(ctx context.Context) {
		if err := publisher.Publish(ctx); err != nil {
			t.Errorf("publisher failed: %v", err)
		}
	})

	// Simulate the sidecar acknowledging shortly after the save returns.
	ackDone := make(chan struct{})
	go func() {
		defer close(ackDone)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			target, err := modelegress.ReadTarget(targetFile)
			if err == nil && target.Host == "approved.example" && target.Port == 8443 {
				time.Sleep(80 * time.Millisecond)
				writeDynamicStatus(t, targetFile, "approved.example", 8443, "93.184.216.34")
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	input := validInput()
	input.BaseURL = source.baseURL
	if _, err := service.Update(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	outcome, err := service.Test(context.Background())
	if err != nil || !outcome.Succeeded {
		t.Fatalf("immediate Test after save = %+v, %v", outcome, err)
	}
	<-ackDone
	if backend.hits.Load() != 1 {
		t.Fatalf("immediate Test hits = %d, want 1", backend.hits.Load())
	}

	// Without acknowledgement, Test and Complete wait boundedly, are
	// cancelable, send no request, and Complete never replays inference.
	resolver.set("approved.example", "93.184.216.35")
	started := time.Now()
	outcome, err = service.Test(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Succeeded || outcome.Failure != FailureTimeout {
		t.Fatalf("unacknowledged Test = %+v", outcome)
	}
	if elapsed := time.Since(started); elapsed < 1*time.Second || elapsed > 4*time.Second {
		t.Fatalf("sync wait was not bounded as configured: %v", elapsed)
	}
	if _, _, err := service.Complete(context.Background(), CompletionInput{
		Messages: []Message{{Role: RoleUser, Text: "ping"}},
	}); FailureOf(err) != CallTimeout {
		t.Fatalf("unacknowledged Complete error = %v (%s)", err, FailureOf(err))
	}
	if backend.hits.Load() != 1 || len(router.dialed()) != 1 {
		t.Fatalf("unacknowledged requests were sent: hits=%d dials=%v", backend.hits.Load(), router.dialed())
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	started = time.Now()
	if outcome := prober.Probe(cancelCtx, testTarget(APIProtocolChatCompletions, source.baseURL)); outcome.Succeeded {
		t.Fatalf("cancelled sync wait probe succeeded: %+v", outcome)
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("cancelled sync wait did not stop promptly: %v", elapsed)
	}

	// Recovery: acknowledge the new resolution and both Probe and Complete work.
	writeDynamicStatus(t, targetFile, "approved.example", 8443, "93.184.216.35")
	router.route("93.184.216.35:8443", backend.address)
	if outcome := prober.Probe(context.Background(), testTarget(APIProtocolChatCompletions, source.baseURL)); !outcome.Succeeded {
		t.Fatalf("recovered probe failed: %+v", outcome)
	}
	if _, err := prober.Complete(context.Background(), testTarget(APIProtocolChatCompletions, source.baseURL), CompletionInput{
		Messages: []Message{{Role: RoleUser, Text: "ping"}},
	}); err != nil {
		t.Fatalf("recovered completion failed: %v", err)
	}
	if backend.hits.Load() != 3 {
		t.Fatalf("recovered hits = %d, want 3", backend.hits.Load())
	}
}

func TestDynamicEgressRejectsExpiredFutureZeroAcknowledgementAndRecovers(t *testing.T) {
	t.Parallel()
	ca := newTestPKI(t, "dynamic status validity CA")
	caFile := writeTestCAFile(t, ca)
	backend := newModelBackend(t, ca.issue(t, []string{"approved.example"}, nil))
	target := testTarget(APIProtocolChatCompletions, "https://approved.example:8443/v1")
	now := time.Now().UTC()

	cases := map[string]time.Time{
		"expired": now.Add(-modelegress.StatusValidity - time.Second),
		"future":  now.Add(time.Minute),
	}
	for name, appliedAt := range cases {
		t.Run(name, func(t *testing.T) {
			targetFile := filepath.Join(t.TempDir(), "target.json")
			resolver := &testDynamicResolver{}
			resolver.set("approved.example", "93.184.216.34")
			router := &testDialRouter{}
			router.route("93.184.216.34:8443", backend.address)
			writeDynamicStatusAt(t, targetFile, appliedAt, "approved.example", 8443, "93.184.216.34")
			prober := newDynamicTestProber(
				t, caFile, targetFile, resolver, router,
				[]string{"approved.example"}, []int{8443}, nil, 80*time.Millisecond,
			)
			beforeHits := backend.hits.Load()
			if outcome := prober.Probe(context.Background(), target); outcome.Succeeded ||
				outcome.Failure != FailureTimeout {
				t.Fatalf("%s acknowledgement probe = %+v", name, outcome)
			}
			if _, err := prober.Complete(context.Background(), target, CompletionInput{
				Messages: []Message{{Role: RoleUser, Text: "ping"}},
			}); FailureOf(err) != CallTimeout {
				t.Fatalf("%s acknowledgement Complete error = %v (%s)", name, err, FailureOf(err))
			}
			if len(router.dialed()) != 0 || backend.hits.Load() != beforeHits {
				t.Fatalf("%s acknowledgement dialed/sent: dials=%v hits=%d", name, router.dialed(), backend.hits.Load()-beforeHits)
			}
		})
	}

	t.Run("zero", func(t *testing.T) {
		targetFile := filepath.Join(t.TempDir(), "target.json")
		resolver := &testDynamicResolver{}
		resolver.set("approved.example", "93.184.216.34")
		router := &testDialRouter{}
		router.route("93.184.216.34:8443", backend.address)
		// Raw file with zero applied_at must be ignored even if ReadStatus were
		// bypassed; ReadStatus itself rejects it, so prepare times out.
		raw := `{"version":1,"host":"approved.example","port":8443,"addresses":["93.184.216.34"],"applied_at":"0001-01-01T00:00:00Z"}`
		if err := os.WriteFile(
			modelegress.StatusPathForTarget(targetFile), []byte(raw), 0o644,
		); err != nil {
			t.Fatal(err)
		}
		prober := newDynamicTestProber(
			t, caFile, targetFile, resolver, router,
			[]string{"approved.example"}, []int{8443}, nil, 80*time.Millisecond,
		)
		if outcome := prober.Probe(context.Background(), target); outcome.Succeeded ||
			outcome.Failure != FailureTimeout {
			t.Fatalf("zero acknowledgement probe = %+v", outcome)
		}
		if _, err := prober.Complete(context.Background(), target, CompletionInput{
			Messages: []Message{{Role: RoleUser, Text: "ping"}},
		}); FailureOf(err) != CallTimeout {
			t.Fatalf("zero acknowledgement Complete error = %v (%s)", err, FailureOf(err))
		}
		if len(router.dialed()) != 0 {
			t.Fatalf("zero acknowledgement dialed: %v", router.dialed())
		}
	})

	// Recovery: a fresh acknowledgement authorizes Probe and Complete again.
	targetFile := filepath.Join(t.TempDir(), "target.json")
	resolver := &testDynamicResolver{}
	resolver.set("approved.example", "93.184.216.34")
	router := &testDialRouter{}
	router.route("93.184.216.34:8443", backend.address)
	writeDynamicStatus(t, targetFile, "approved.example", 8443, "93.184.216.34")
	prober := newDynamicTestProber(
		t, caFile, targetFile, resolver, router,
		[]string{"approved.example"}, []int{8443}, nil, 0,
	)
	beforeHits := backend.hits.Load()
	if outcome := prober.Probe(context.Background(), target); !outcome.Succeeded {
		t.Fatalf("recovered probe failed: %+v", outcome)
	}
	if _, err := prober.Complete(context.Background(), target, CompletionInput{
		Messages: []Message{{Role: RoleUser, Text: "ping"}},
	}); err != nil {
		t.Fatalf("recovered completion failed: %v", err)
	}
	if backend.hits.Load() != beforeHits+2 {
		t.Fatalf("recovered requests hits = %d, want %d", backend.hits.Load(), beforeHits+2)
	}
}

func TestDynamicEgressRejectsExpiredPlanBeforeDialing(t *testing.T) {
	t.Parallel()
	targetFile := filepath.Join(t.TempDir(), "target.json")
	resolver := &testDynamicResolver{}
	resolver.set("approved.example", "93.184.216.34")
	router := &testDialRouter{}
	router.route("93.184.216.34:8443", "127.0.0.1:1")
	now := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	engine, err := newDynamicEgress(DynamicEgressConfig{
		ApprovedHosts: []string{"approved.example"},
		AllowedPorts:  []int{8443},
		TargetFile:    targetFile,
		MaxAddresses:  8,
		resolver:      resolver,
		dialContext:   router.dial,
	})
	if err != nil {
		t.Fatal(err)
	}
	engine.now = func() time.Time { return now }
	writeDynamicStatusAt(t, targetFile, now, "approved.example", 8443, "93.184.216.34")
	prepared, err := engine.prepare(context.Background(), testTarget(
		APIProtocolChatCompletions, "https://approved.example:8443/v1",
	))
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(modelegress.StatusValidity)
	if _, err := engine.dialContextForRequest(
		prepared, "tcp", "approved.example:8443",
	); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired plan dial error = %v, want expired rejection", err)
	}
	if len(router.dialed()) != 0 {
		t.Fatalf("expired plan dialed: %v", router.dialed())
	}
}

func TestDynamicEgressRejectsInvalidDeploymentConfiguration(t *testing.T) {
	t.Parallel()
	base := DynamicEgressConfig{
		ApprovedHosts: []string{"approved.example"},
		AllowedPorts:  []int{443},
		TargetFile:    filepath.Join(t.TempDir(), "target.json"),
	}
	for name, mutate := range map[string]func(*DynamicEgressConfig){
		"no approved hosts":       func(c *DynamicEgressConfig) { c.ApprovedHosts = nil },
		"wildcard host":           func(c *DynamicEgressConfig) { c.ApprovedHosts = []string{"*.example"} },
		"ip host":                 func(c *DynamicEgressConfig) { c.ApprovedHosts = []string{"93.184.216.34"} },
		"invalid port":            func(c *DynamicEgressConfig) { c.AllowedPorts = []int{70000} },
		"loopback private range":  func(c *DynamicEgressConfig) { c.AllowedPrivateCIDRs = []string{"127.0.0.0/8"} },
		"whole private range":     func(c *DynamicEgressConfig) { c.AllowedPrivateCIDRs = []string{"0.0.0.0/0"} },
		"relative target file":    func(c *DynamicEgressConfig) { c.TargetFile = "target.json" },
		"invalid max addresses":   func(c *DynamicEgressConfig) { c.MaxAddresses = 257 },
		"invalid resolve timeout": func(c *DynamicEgressConfig) { c.ResolveTimeout = time.Millisecond },
		"invalid sync timeout":    func(c *DynamicEgressConfig) { c.SyncTimeout = 2 * time.Minute },
	} {
		t.Run(name, func(t *testing.T) {
			config := base
			mutate(&config)
			if _, err := NewHTTPProberWithConfig(ClientConfig{
				DirectOnly:    true,
				DynamicEgress: &config,
			}); err == nil {
				t.Fatalf("NewHTTPProberWithConfig accepted %s", name)
			}
		})
	}
	if _, err := NewHTTPProberWithConfig(ClientConfig{
		ProxyURL:      "https://proxy.example.internal:3128",
		DynamicEgress: &base,
	}); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("dynamic egress with proxy error = %v", err)
	}
}

func TestDynamicEgressUnacknowledgedDoesNotReplayCompletion(t *testing.T) {
	t.Parallel()
	ca := newTestPKI(t, "dynamic no replay CA")
	caFile := writeTestCAFile(t, ca)
	backend := newModelBackend(t, ca.issue(t, []string{"approved.example"}, nil))
	targetFile := filepath.Join(t.TempDir(), "target.json")
	resolver := &testDynamicResolver{}
	resolver.set("approved.example", "93.184.216.34")
	router := &testDialRouter{}
	router.route("93.184.216.34:8443", backend.address)
	prober := newDynamicTestProber(
		t, caFile, targetFile, resolver, router,
		[]string{"approved.example"}, []int{8443}, nil, 80*time.Millisecond,
	)
	target := testTarget(APIProtocolChatCompletions, "https://approved.example:8443/v1")
	// No status: Complete fails before sending, even if many retries could be
	// attempted by a caller; no request reaches the backend.
	for i := 0; i < 3; i++ {
		if _, err := prober.Complete(context.Background(), target, CompletionInput{
			Messages: []Message{{Role: RoleUser, Text: "ping"}},
		}); FailureOf(err) != CallTimeout {
			t.Fatalf("unacknowledged Complete error = %v", err)
		}
	}
	if backend.hits.Load() != 0 || len(router.dialed()) != 0 {
		t.Fatalf("unacknowledged Complete sent requests: hits=%d dials=%v", backend.hits.Load(), router.dialed())
	}
}
