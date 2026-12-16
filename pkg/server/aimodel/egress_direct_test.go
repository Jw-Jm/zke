package aimodel

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"yce/pkg/server/store"
)

func TestDirectOnlyIgnoresEnvironmentProxyForProbeAndComplete(t *testing.T) {
	// Not parallel: environment proxy variables are process-wide.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("ALL_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	targetCA := newTestPKI(t, "dynamic direct target CA")
	caFile := writeTestCAFile(t, targetCA)
	backend := newModelBackend(t, targetCA.issue(t, nil, []net.IP{net.ParseIP("127.0.0.1")}))
	prober, err := NewHTTPProberWithConfig(ClientConfig{
		CACertificateFile: caFile,
		DirectOnly:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	target := testTarget(APIProtocolChatCompletions, "https://"+backend.address+"/v1")
	if outcome := prober.Probe(context.Background(), target); !outcome.Succeeded {
		t.Fatalf("direct-only probe did not bypass environment proxy: %+v", outcome)
	}
	completion, err := prober.Complete(context.Background(), target, CompletionInput{
		Messages: []Message{{Role: RoleUser, Text: "ping"}},
	})
	if err != nil || completion.Text != "proxied" {
		t.Fatalf("direct-only complete failed: %+v, %v", completion, err)
	}

	settingsStore := &fakeStore{settings: testStoredSettings("https://" + backend.address + "/v1")}
	service := NewService(settingsStore, prober)
	outcome, err := service.Test(context.Background())
	if err != nil || !outcome.Succeeded {
		t.Fatalf("service.Test() with direct-only client failed: %+v, %v", outcome, err)
	}
	if _, _, err := service.Complete(context.Background(), CompletionInput{
		Messages: []Message{{Role: RoleUser, Text: "ping"}},
	}); err != nil {
		t.Fatalf("service.Complete() with direct-only client failed: %v", err)
	}
}

func TestDirectOnlyAndExplicitProxyAreMutuallyExclusive(t *testing.T) {
	t.Parallel()
	if _, err := NewHTTPProberWithConfig(ClientConfig{
		ProxyURL:   "https://proxy.example.internal:3128",
		DirectOnly: true,
	}); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("NewHTTPProberWithConfig() error = %v, want mutual exclusion", err)
	}
}

func TestServiceUpdateNotifiesPublisherHookAndKeepsDisabledTestSemantics(t *testing.T) {
	t.Parallel()
	settingsStore := &fakeStore{}
	prober := &recordingProber{result: Outcome{Succeeded: true}}
	service := NewService(settingsStore, prober)
	calls := 0
	service.SetOnChange(func(context.Context) { calls++ })
	input := validInput()
	if _, err := service.Update(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("onChange calls = %d, want 1", calls)
	}
	// The hook is a save hook, not an enabled gate: Test still probes a saved
	// endpoint while the console has the model disabled.
	settingsStore.settings = store.AIModelSettings{
		Enabled: false, BaseURL: "https://inference.internal/v1", Model: "model",
		APIProtocol: string(APIProtocolResponses), RequestTimeout: time.Second,
	}
	outcome, err := service.Test(context.Background())
	if err != nil || !outcome.Succeeded || prober.calls != 1 {
		t.Fatalf("disabled endpoint Test() = %+v, %v, calls=%d", outcome, err, prober.calls)
	}
}
