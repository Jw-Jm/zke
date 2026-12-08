package server

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/togettoyou/zke/pkg/server/store"
)

type fakeWorkloadImageStore struct {
	replaced     store.ReplaceWorkloadImageParams
	remaining    int64
	replaceCalls int
	countCalls   int
}

func (fake *fakeWorkloadImageStore) ReplaceWorkloadImage(
	_ context.Context,
	input store.ReplaceWorkloadImageParams,
) (int64, error) {
	fake.replaceCalls++
	fake.replaced = input
	return 1, nil
}

func (fake *fakeWorkloadImageStore) CountWorkloadImage(
	_ context.Context,
	_ []string,
	_ string,
) (int64, error) {
	fake.countCalls++
	return fake.remaining, nil
}

func TestReconcilePlatformWorkloadImagesReplacesOnlyTheHistoricalDefault(t *testing.T) {
	t.Parallel()

	fake := &fakeWorkloadImageStore{}
	now := time.Now().UTC()
	replaced, err := reconcilePlatformWorkloadImages(
		context.Background(),
		fake,
		" registry.example.com/zke-agent:test ",
		now,
	)
	if err != nil {
		t.Fatal(err)
	}
	if replaced != 1 || fake.countCalls != 0 {
		t.Fatalf("replaced = %d, count calls = %d", replaced, fake.countCalls)
	}
	if fake.replaced.ToImage != "registry.example.com/zke-agent:test" ||
		fake.replaced.FromImage != "ghcr.io/togettoyou/zke-agent:latest" ||
		len(fake.replaced.Components) != 2 ||
		!fake.replaced.Now.Equal(now) {
		t.Fatalf("replacement = %+v", fake.replaced)
	}
}

func TestReconcilePlatformWorkloadImagesNeedsConfigOnlyWhenDefaultRemains(t *testing.T) {
	t.Parallel()

	if _, err := reconcilePlatformWorkloadImages(
		context.Background(), &fakeWorkloadImageStore{}, "", time.Now().UTC(),
	); err != nil {
		t.Fatalf("custom workload images should need no replacement: %v", err)
	}

	_, err := reconcilePlatformWorkloadImages(
		context.Background(), &fakeWorkloadImageStore{remaining: 2}, "", time.Now().UTC(),
	)
	if err == nil || !strings.Contains(err.Error(), "workload_images.agent") ||
		!strings.Contains(err.Error(), "ZKE_WORKLOAD_IMAGES_AGENT") {
		t.Fatalf("error = %v, want a locatable configuration error", err)
	}
}
