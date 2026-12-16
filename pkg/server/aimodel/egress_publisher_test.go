package aimodel

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"yce/pkg/shared/modelegress"
)

type fakeBaseURLSource struct {
	baseURL string
	err     error
}

func (source *fakeBaseURLSource) GetAIModelEgressBaseURL(context.Context) (string, error) {
	if source.err != nil {
		return "", source.err
	}
	return source.baseURL, nil
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestPublisherWritesOnlyHostPortAndExpiry(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target.json")
	source := &fakeBaseURLSource{
		baseURL: "https://Model.Example.Internal:8443/private/path?token=should-not-be-copied",
	}
	publisher := NewModelEgressPublisher(source, path, discardLogger())
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	publisher.now = func() time.Time { return now }
	if err := publisher.Publish(context.Background()); err != nil {
		t.Fatal(err)
	}
	target, err := modelegress.ReadTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	if target.Host != "model.example.internal" || target.Port != 8443 ||
		!target.ExpiresAt.Equal(now.Add(publisher.validity)) {
		t.Fatalf("unexpected target: %+v", target)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private", "token", "should-not-be-copied", "APIKey"} {
		if strings.Contains(string(contents), secret) {
			t.Fatalf("target file leaked %q: %s", secret, contents)
		}
	}
}

func TestPublisherClearsOnEmptyAndInvalidBaseURLWithoutReadingKey(t *testing.T) {
	t.Parallel()
	for _, baseURL := range []string{"", "ftp://model.example.internal/v1"} {
		path := filepath.Join(t.TempDir(), "target.json")
		publisher := NewModelEgressPublisher(&fakeBaseURLSource{baseURL: baseURL}, path, discardLogger())
		err := publisher.Publish(context.Background())
		if baseURL == "" && err != nil {
			t.Fatalf("empty BaseURL publish error: %v", err)
		}
		if baseURL != "" && err == nil {
			t.Fatal("invalid BaseURL did not report an error")
		}
		target, readErr := modelegress.ReadTarget(path)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if !target.IsEmpty() {
			t.Fatalf("BaseURL %q did not clear target: %+v", baseURL, target)
		}
	}
}

func TestPublisherLeavesExistingTargetToExpireOnDatabaseError(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target.json")
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	source := &fakeBaseURLSource{baseURL: "https://model.example.internal/v1"}
	publisher := NewModelEgressPublisher(source, path, discardLogger())
	publisher.now = func() time.Time { return now }
	if err := publisher.Publish(context.Background()); err != nil {
		t.Fatal(err)
	}
	before, err := modelegress.ReadTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	source.err = errors.New("database unavailable")
	publisher.now = func() time.Time { return now.Add(5 * time.Second) }
	if err := publisher.Publish(context.Background()); err == nil {
		t.Fatal("database error was not reported")
	}
	after, err := modelegress.ReadTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ExpiresAt.Equal(before.ExpiresAt) {
		t.Fatalf("database error unexpectedly rewrote target expiry: %+v -> %+v", before, after)
	}
}

func TestPublisherTriggerAndRunRefresh(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target.json")
	source := &fakeBaseURLSource{baseURL: "https://model.example.internal/v1"}
	publisher := NewModelEgressPublisher(source, path, discardLogger())
	publisher.refresh = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	var wait sync.WaitGroup
	wait.Add(1)
	go func() {
		defer wait.Done()
		publisher.Run(ctx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if target, err := modelegress.ReadTarget(path); err == nil && !target.IsEmpty() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("publisher Run did not write the initial target")
		}
		time.Sleep(5 * time.Millisecond)
	}
	source.baseURL = "https://second.example.internal/v1"
	publisher.Trigger()
	deadline = time.Now().Add(2 * time.Second)
	for {
		if target, err := modelegress.ReadTarget(path); err == nil && target.Host == "second.example.internal" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("publisher Trigger did not update the target")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	wait.Wait()
}
