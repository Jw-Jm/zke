package helm

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"yce/pkg/server/store"
)

func TestRepositoryClientRefusesAnHTTPSDowngradeOnRedirect(t *testing.T) {
	t.Parallel()

	service := &Service{}
	client, err := service.clientFor(store.HelmRepository{})
	if err != nil {
		t.Fatal(err)
	}
	if client.CheckRedirect == nil {
		t.Fatal("repository client follows redirects without a policy")
	}
	httpsRequest := &http.Request{URL: &url.URL{Scheme: "https"}}
	httpRequest := &http.Request{URL: &url.URL{Scheme: "http"}}
	if err := client.CheckRedirect(httpRequest, []*http.Request{httpsRequest}); err == nil {
		t.Fatal("repository client accepted an https to http redirect")
	}
	if err := client.CheckRedirect(httpsRequest, []*http.Request{httpsRequest}); err != nil {
		t.Fatalf("repository client refused an https to https redirect: %v", err)
	}
}

func TestFetchRequiresHTTPSBeforeDialing(t *testing.T) {
	t.Parallel()

	service := &Service{}
	_, err := service.fetch(context.Background(), store.HelmRepository{}, upstreamRequest{
		Target: "http://127.0.0.1/charts/index.yaml", MaxBytes: 1024,
	})
	if err == nil {
		t.Fatal("fetch accepted a plaintext repository URL")
	}
}
