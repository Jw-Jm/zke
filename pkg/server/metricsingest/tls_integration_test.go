package metricsingest_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang/snappy"
	agentv1 "yce/api/agent/v1"
	"yce/pkg/server/agentconn"
	"yce/pkg/server/metricsingest"
	"yce/pkg/shared/tlsconf"
)

// The production path verifies the storage certificate. Running the same write
// and read over https with a private CA is the only way to know that both ends
// agree on the name and the chain rather than only on the wire format.
//
//	docker run -d -p 8428:8428 \
//	  -v tls:/run/yce-tls:ro victoriametrics/victoria-metrics:v1.149.0 \
//	  -tls -tlsCertFile=/run/yce-tls/metrics.crt -tlsKeyFile=/run/yce-tls/metrics.key
//	YCE_TEST_METRICS_STORAGE_URL=https://127.0.0.1:8428 \
//	YCE_TEST_METRICS_STORAGE_CA=tls/ca.crt go test ./pkg/server/metricsingest/
func TestTLSIngestAndQueryVerifyTheStorageCertificate(t *testing.T) {
	base := strings.TrimRight(os.Getenv("YCE_TEST_METRICS_STORAGE_URL"), "/")
	caFile := os.Getenv("YCE_TEST_METRICS_STORAGE_CA")
	if base == "" || caFile == "" {
		t.Skip("YCE_TEST_METRICS_STORAGE_URL and YCE_TEST_METRICS_STORAGE_CA are not configured")
	}
	client, err := tlsconf.HTTPClient(10*time.Second, caFile, nil)
	if err != nil {
		t.Fatal(err)
	}
	gateway, err := metricsingest.New(
		metricsingest.Config{
			WriteURL:     base + "/api/v1/write",
			WriteTimeout: 10 * time.Second,
			HTTPClient:   client,
		},
		slog.New(slog.DiscardHandler),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()
	metric := "yce_tls_ingest_probe"
	clusterID := "00000000-0000-4000-8000-0000000000cc"
	batch := snappy.Encode(nil, writeRequest(metric, map[string]string{
		"node": "node-1",
	}, 7, time.Now().Add(-time.Minute).UnixMilli()))
	outcome := gateway.IngestMetrics(
		context.Background(),
		agentconn.MetricsScope{ClusterID: clusterID},
		strings.NewReader(string(batch)),
		uint64(len(batch)),
	)
	if outcome.Result != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatalf("ingest outcome = %+v", outcome)
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		response, err := client.PostForm(
			base+"/prometheus/api/v1/query",
			url.Values{"query": {metric}},
		)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode == http.StatusOK && strings.Contains(string(body), metric) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("metric %s never became queryable over https: %s", metric, body)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
