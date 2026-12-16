package metricsingest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/snappy"
	"google.golang.org/protobuf/encoding/protowire"
	agentv1 "yce/api/agent/v1"
	"yce/pkg/server/agentconn"
)

var testStaleNaN = math.Float64frombits(staleNaNBits)

type decodedSample struct {
	valueBits   uint64
	timestampMS int64
}

type decodedSeries struct {
	labels  map[string]string
	samples []decodedSample
}

func decodeWriteRequest(t *testing.T, payload []byte) []decodedSeries {
	t.Helper()
	var result []decodedSeries
	set := func(series *decodedSeries, name, value string) {
		if series.labels == nil {
			series.labels = map[string]string{}
		}
		series.labels[name] = value
	}
	rest := payload
	for len(rest) > 0 {
		number, kind, consumed := protowire.ConsumeTag(rest)
		if consumed < 0 {
			t.Fatal("malformed top-level tag")
		}
		rest = rest[consumed:]
		if number != writeRequestTimeSeriesField || kind != protowire.BytesType {
			size := protowire.ConsumeFieldValue(number, kind, rest)
			if size < 0 {
				t.Fatal("malformed top-level field")
			}
			rest = rest[size:]
			continue
		}
		body, size := protowire.ConsumeBytes(rest)
		if size < 0 {
			t.Fatal("malformed series")
		}
		rest = rest[size:]
		var series decodedSeries
		inner := body
		for len(inner) > 0 {
			field, fieldKind, fieldConsumed := protowire.ConsumeTag(inner)
			if fieldConsumed < 0 {
				t.Fatal("malformed series tag")
			}
			inner = inner[fieldConsumed:]
			if field == timeSeriesLabelsField && fieldKind == protowire.BytesType {
				labelBytes, labelSize := protowire.ConsumeBytes(inner)
				if labelSize < 0 {
					t.Fatal("malformed label")
				}
				inner = inner[labelSize:]
				var name, value string
				labelRest := labelBytes
				for len(labelRest) > 0 {
					labelField, labelKind, labelConsumed := protowire.ConsumeTag(labelRest)
					if labelConsumed < 0 {
						t.Fatal("malformed label field")
					}
					labelRest = labelRest[labelConsumed:]
					if labelKind == protowire.BytesType &&
						(labelField == labelNameField || labelField == labelValueField) {
						raw, rawSize := protowire.ConsumeBytes(labelRest)
						if rawSize < 0 {
							t.Fatal("malformed label value")
						}
						labelRest = labelRest[rawSize:]
						if labelField == labelNameField {
							name = string(raw)
						} else {
							value = string(raw)
						}
						continue
					}
					skip := protowire.ConsumeFieldValue(labelField, labelKind, labelRest)
					if skip < 0 {
						t.Fatal("malformed label field value")
					}
					labelRest = labelRest[skip:]
				}
				set(&series, name, value)
				continue
			}
			if field == timeSeriesSamplesField && fieldKind == protowire.BytesType {
				sampleBytes, sampleSize := protowire.ConsumeBytes(inner)
				if sampleSize < 0 {
					t.Fatal("malformed sample")
				}
				inner = inner[sampleSize:]
				var sample decodedSample
				sampleRest := sampleBytes
				for len(sampleRest) > 0 {
					sampleField, sampleKind, sampleConsumed := protowire.ConsumeTag(sampleRest)
					if sampleConsumed < 0 {
						t.Fatal("malformed sample field")
					}
					sampleRest = sampleRest[sampleConsumed:]
					if sampleField == sampleValueField && sampleKind == protowire.Fixed64Type {
						value, valueSize := protowire.ConsumeFixed64(sampleRest)
						if valueSize < 0 {
							t.Fatal("malformed sample value")
						}
						sampleRest = sampleRest[valueSize:]
						sample.valueBits = value
						continue
					}
					if sampleField == sampleTimestampField && sampleKind == protowire.VarintType {
						value, valueSize := protowire.ConsumeVarint(sampleRest)
						if valueSize < 0 {
							t.Fatal("malformed sample timestamp")
						}
						sampleRest = sampleRest[valueSize:]
						sample.timestampMS = int64(value)
						continue
					}
					skip := protowire.ConsumeFieldValue(sampleField, sampleKind, sampleRest)
					if skip < 0 {
						t.Fatal("malformed sample field value")
					}
					sampleRest = sampleRest[skip:]
				}
				series.samples = append(series.samples, sample)
				continue
			}
			skip := protowire.ConsumeFieldValue(field, fieldKind, inner)
			if skip < 0 {
				t.Fatal("malformed series field value")
			}
			inner = inner[skip:]
		}
		result = append(result, series)
	}
	return result
}

func seriesBatch(t *testing.T, _ string, metric string, value float64, timestampMS int64, extra ...label) []byte {
	t.Helper()
	labels := []label{{name: "__name__", value: metric}}
	labels = append(labels, extra...)
	raw := encodeWriteRequest(testSeries{
		labels:  labels,
		samples: []testSample{{value: value, timestampMS: timestampMS}},
	})
	return snappy.Encode(nil, raw)
}

func ingestBatch(t *testing.T, gateway *Gateway, clusterID string, batch []byte) agentv1.ResultCode {
	t.Helper()
	outcome := gateway.IngestMetrics(
		context.Background(),
		agentconn.MetricsScope{ClusterID: clusterID},
		bytes.NewReader(batch),
		uint64(len(batch)),
	)
	return outcome.Result
}

func staleTestGateway(t *testing.T, grace time.Duration, handler http.HandlerFunc, configure func(*Config)) (*Gateway, *httptest.Server) {
	t.Helper()
	backend := httptest.NewServer(handler)
	config := Config{
		WriteURL:             backend.URL + "/api/v1/write",
		WriteTimeout:         2 * time.Second,
		MaxDecompressedBytes: 4096,
		Limits:               testLimits(),
		HTTPClient:           backend.Client(),
		StaleMarkerGrace:     grace,
	}
	if configure != nil {
		configure(&config)
	}
	gateway, err := New(config, slog.New(slog.DiscardHandler))
	if err != nil {
		backend.Close()
		t.Fatal(err)
	}
	return gateway, backend
}

func TestRewriteSeparatesStaleMarkersFromNormalSamples(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_755_216_000, 0).UTC()
	payload := encodeWriteRequest(
		testSeries{
			labels:  []label{{name: "__name__", value: "up"}},
			samples: []testSample{{value: 1, timestampMS: now.UnixMilli()}},
		},
		testSeries{
			labels:  []label{{name: "__name__", value: "up"}},
			samples: []testSample{{value: testStaleNaN, timestampMS: now.Add(time.Second).UnixMilli()}},
		},
	)
	rewritten, stats, err := rewriteBatch(
		payload,
		[]label{{name: ClusterLabel, value: "cls_real"}},
		testLimits(),
		now,
	)
	if err != nil {
		t.Fatal(err)
	}
	if stats.series != 2 || stats.samples != 2 {
		t.Fatalf("stats = %+v", stats)
	}
	if len(stats.normalSeries) != 1 || len(stats.staleSeries) != 1 {
		t.Fatalf("normal=%d stale=%d", len(stats.normalSeries), len(stats.staleSeries))
	}
	if stats.normalSeries[0].key != stats.staleSeries[0].key {
		t.Fatal("stale marker and normal sample did not share a series key")
	}
	if len(decodeWriteRequest(t, rewritten)) != 1 {
		t.Fatalf("rewritten payload = %d series, want only the normal one", len(decodeWriteRequest(t, rewritten)))
	}
}

func TestGatewayDefersReloadStaleMarkerAndDropsItOnReplacement(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var received [][]byte
	gateway, backend := staleTestGateway(t, 400*time.Millisecond, func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		if err != nil {
			writer.WriteHeader(http.StatusInternalServerError)
			return
		}
		raw, err := snappy.Decode(nil, body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, raw)
		mu.Unlock()
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	extra := label{name: "job", value: "kubelet"}
	first := seriesBatch(t, "cls_a", "up", 1, now-2000, extra)
	stale := seriesBatch(t, "cls_a", "up", testStaleNaN, now-1000, extra)
	replacement := seriesBatch(t, "cls_a", "up", 1, now, extra)
	if outcome := ingestBatch(t, gateway, "cls_a", first); outcome != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatalf("first outcome = %v", outcome)
	}
	if outcome := ingestBatch(t, gateway, "cls_a", stale); outcome != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatalf("stale outcome = %v", outcome)
	}
	mu.Lock()
	if len(received) != 1 {
		t.Fatalf("stale marker was forwarded immediately: %d writes", len(received))
	}
	mu.Unlock()
	if outcome := ingestBatch(t, gateway, "cls_a", replacement); outcome != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatalf("replacement outcome = %v", outcome)
	}
	time.Sleep(600 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("writes = %d, want 2 (stale marker should be dropped)", len(received))
	}
	for _, raw := range received {
		for _, series := range decodeWriteRequest(t, raw) {
			for _, sample := range series.samples {
				if sample.valueBits == staleNaNBits {
					t.Fatal("a stale marker reached storage after a replacement sample")
				}
			}
		}
	}
}

func TestGatewayReleasesRealStaleMarkerAfterGraceWithOriginalTimestamp(t *testing.T) {
	t.Parallel()

	type write struct {
		raw []byte
		at  time.Time
	}
	writes := make(chan write, 4)
	gateway, backend := staleTestGateway(t, 150*time.Millisecond, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, err := snappy.Decode(nil, body)
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		writes <- write{raw: raw, at: time.Now()}
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	first := seriesBatch(t, "cls_a", "node_cpu", 2, now-2000)
	staleTS := now - 1000
	stale := seriesBatch(t, "cls_a", "node_cpu", testStaleNaN, staleTS)
	if outcome := ingestBatch(t, gateway, "cls_a", first); outcome != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatalf("first outcome = %v", outcome)
	}
	select {
	case <-writes:
	case <-time.After(time.Second):
		t.Fatal("normal sample was not written")
	}
	if outcome := ingestBatch(t, gateway, "cls_a", stale); outcome != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatalf("stale outcome = %v", outcome)
	}
	select {
	case got := <-writes:
		if len(got.raw) == 0 {
			t.Fatal("empty stale write")
		}
		series := decodeWriteRequest(t, got.raw)
		if len(series) != 1 || len(series[0].samples) != 1 {
			t.Fatalf("stale write = %+v", series)
		}
		if series[0].samples[0].valueBits != staleNaNBits {
			t.Fatal("released sample is not a stale marker")
		}
		if series[0].samples[0].timestampMS != staleTS {
			t.Fatalf("stale timestamp = %d, want original %d", series[0].samples[0].timestampMS, staleTS)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("real stale marker was never released")
	}
}

func TestGatewayUpZeroIsWrittenImmediatelyAndCancelsPendingStale(t *testing.T) {
	t.Parallel()

	writes := make(chan []byte, 4)
	gateway, backend := staleTestGateway(t, 500*time.Millisecond, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		writes <- raw
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	first := seriesBatch(t, "cls_a", "up", 1, now-2000)
	stale := seriesBatch(t, "cls_a", "up", testStaleNaN, now-1000)
	failure := seriesBatch(t, "cls_a", "up", 0, now)
	if ingestBatch(t, gateway, "cls_a", first) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("first ingest failed")
	}
	<-writes
	if ingestBatch(t, gateway, "cls_a", stale) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("stale ingest failed")
	}
	if ingestBatch(t, gateway, "cls_a", failure) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("up=0 ingest failed")
	}
	select {
	case raw := <-writes:
		series := decodeWriteRequest(t, raw)
		if len(series) != 1 || series[0].samples[0].valueBits != math.Float64bits(0) {
			t.Fatalf("write = %+v, want up=0 immediately", series)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("up=0 was delayed behind a stale marker")
	}
	select {
	case raw := <-writes:
		t.Fatalf("unexpected write after up=0: %+v", decodeWriteRequest(t, raw))
	case <-time.After(700 * time.Millisecond):
	}
}

func TestGatewayStaleMarkerIsIsolatedAcrossClustersWithSameLabels(t *testing.T) {
	t.Parallel()

	writes := make(chan []byte, 4)
	gateway, backend := staleTestGateway(t, 200*time.Millisecond, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		writes <- raw
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	extra := label{name: "node", value: "node-1"}
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", 1, now-2000, extra)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("cluster a sample failed")
	}
	<-writes
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", testStaleNaN, now-1000, extra)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("cluster a stale failed")
	}
	if ingestBatch(t, gateway, "cls_b", seriesBatch(t, "cls_b", "up", 1, now, extra)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("cluster b sample failed")
	}
	select {
	case raw := <-writes:
		series := decodeWriteRequest(t, raw)
		if series[0].labels[ClusterLabel] != "cls_b" {
			t.Fatalf("closest write cluster = %q, want cls_b", series[0].labels[ClusterLabel])
		}
	case <-time.After(time.Second):
		t.Fatal("cluster b sample not written")
	}
	select {
	case raw := <-writes:
		series := decodeWriteRequest(t, raw)
		if series[0].labels[ClusterLabel] != "cls_a" ||
			series[0].samples[0].valueBits != staleNaNBits {
			t.Fatalf("expected cluster a stale marker, got %+v", series)
		}
	case <-time.After(time.Second):
		t.Fatal("cluster b sample cancelled cluster a's stale marker")
	}
}

func TestGatewayReplacementWaitsForInFlightStaleFlush(t *testing.T) {
	t.Parallel()

	firstWrite := make(chan struct{})
	releaseStale := make(chan struct{})
	var mu sync.Mutex
	var order []string
	gateway, backend := staleTestGateway(t, 100*time.Millisecond, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		series := decodeWriteRequest(t, raw)
		stale := len(series) > 0 && len(series[0].samples) > 0 &&
			series[0].samples[0].valueBits == staleNaNBits
		if stale {
			mu.Lock()
			order = append(order, "stale-start")
			mu.Unlock()
			select {
			case <-firstWrite:
			default:
				close(firstWrite)
			}
			<-releaseStale
			mu.Lock()
			order = append(order, "stale-done")
			mu.Unlock()
		} else {
			mu.Lock()
			order = append(order, "sample")
			mu.Unlock()
		}
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", 1, now-2000)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("first sample failed")
	}
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", testStaleNaN, now-1000)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("stale failed")
	}
	select {
	case <-firstWrite:
	case <-time.After(2 * time.Second):
		t.Fatal("stale flush did not start")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", 1, now+1000))
	}()
	select {
	case <-done:
		t.Fatal("replacement sample was written while stale flush was in flight")
	case <-time.After(150 * time.Millisecond):
	}
	close(releaseStale)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("replacement sample did not finish after stale flush")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(order) != 4 || order[0] != "sample" || order[1] != "stale-start" ||
		order[2] != "stale-done" || order[3] != "sample" {
		t.Fatalf("write order = %v, replacement must follow the in-flight stale marker", order)
	}
}

func TestGatewayBoundsDeferredStaleMarkersAndFlushesOnClose(t *testing.T) {
	t.Parallel()

	writes := make(chan []byte, 16)
	gateway, backend := staleTestGateway(t, time.Hour, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		writes <- raw
		writer.WriteHeader(http.StatusNoContent)
	}, func(config *Config) {
		config.MaxDeferredStaleSeries = 2
	})
	defer backend.Close()

	now := time.Now().UTC().UnixMilli()
	for index, name := range []string{"a", "b", "c"} {
		batch := seriesBatch(t, "cls_a", "up", testStaleNaN, now+int64(index), label{name: "node", value: name})
		if ingestBatch(t, gateway, "cls_a", batch) != agentv1.ResultCode_RESULT_CODE_OK {
			t.Fatalf("stale %s failed", name)
		}
	}
	select {
	case raw := <-writes:
		series := decodeWriteRequest(t, raw)
		if series[0].labels["node"] != "c" {
			t.Fatalf("overflow wrote %q, want c", series[0].labels["node"])
		}
	case <-time.After(time.Second):
		t.Fatal("overflow stale marker was not flushed immediately")
	}
	gateway.stale.mu.Lock()
	if len(gateway.stale.pending) != 2 {
		t.Fatalf("pending = %d, want bounded at 2", len(gateway.stale.pending))
	}
	gateway.stale.mu.Unlock()
	gateway.Close()
	flushed := map[string]bool{}
	for {
		select {
		case raw := <-writes:
			for _, series := range decodeWriteRequest(t, raw) {
				flushed[series.labels["node"]] = true
			}
			if len(flushed) == 2 {
				if !flushed["a"] || !flushed["b"] {
					t.Fatalf("closed flushed %v, want a and b", flushed)
				}
				return
			}
		case <-time.After(200 * time.Millisecond):
			t.Fatalf("Close left pending markers unflushed: %v", flushed)
		}
	}
}

func TestGatewayMixedBatchWithNewerNormalSampleDropsOlderStaleMarker(t *testing.T) {
	t.Parallel()

	writes := make(chan []byte, 4)
	gateway, backend := staleTestGateway(t, 15*time.Second, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		writes <- raw
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()

	now := time.Now().UTC().UnixMilli()
	raw := encodeWriteRequest(
		testSeries{
			labels:  []label{{name: "__name__", value: "up"}, {name: "node", value: "n1"}},
			samples: []testSample{{value: testStaleNaN, timestampMS: now - 61_000}},
		},
		testSeries{
			labels: []label{{name: "__name__", value: "up"}, {name: "node", value: "n1"}},
			samples: []testSample{
				{value: 1, timestampMS: now - 60_000},
				{value: 1, timestampMS: now},
			},
		},
	)
	batch := snappy.Encode(nil, raw)
	if ingestBatch(t, gateway, "cls_a", batch) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("mixed batch failed")
	}
	select {
	case got := <-writes:
		series := decodeWriteRequest(t, got)
		if len(series) != 1 || len(series[0].samples) != 2 {
			t.Fatalf("write = %+v, want both normal samples", series)
		}
		if series[0].samples[0].timestampMS != now-60_000 ||
			series[0].samples[1].timestampMS != now {
			t.Fatalf("normal timestamps = %+v", series[0].samples)
		}
	case <-time.After(time.Second):
		t.Fatal("normal part of mixed batch was not written")
	}
	gateway.Close()
	select {
	case raw := <-writes:
		t.Fatalf("stale marker from mixed batch was buffered: %+v", decodeWriteRequest(t, raw))
	case <-time.After(100 * time.Millisecond):
	}
}

func TestGatewayStaleReplacementMatchesAdjacentSamplesAcrossBatchShapes(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC().UnixMilli()
	staleTS := now - 61_000
	firstNormalTS := now - 60_000
	labels := []label{{name: "__name__", value: "up"}, {name: "node", value: "n1"}}
	singleSeries := func(samples ...testSample) []byte {
		return snappy.Encode(nil, encodeWriteRequest(testSeries{labels: labels, samples: samples}))
	}
	staleOnly := singleSeries(testSample{value: testStaleNaN, timestampMS: staleTS})
	normalOnly := singleSeries(
		testSample{value: 1, timestampMS: firstNormalTS},
		testSample{value: 1, timestampMS: now},
	)
	for _, shape := range []string{
		"single_time_series",
		"mixed_time_series",
		"stale_then_normals",
		"normals_then_stale",
	} {
		shape := shape
		t.Run(shape, func(t *testing.T) {
			t.Parallel()
			writes := make(chan []byte, 8)
			gateway, backend := staleTestGateway(t, 15*time.Second, func(writer http.ResponseWriter, request *http.Request) {
				body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
				raw, _ := snappy.Decode(nil, body)
				writes <- raw
				writer.WriteHeader(http.StatusNoContent)
			}, nil)
			defer backend.Close()

			ingest := func(batch []byte) {
				if ingestBatch(t, gateway, "cls_a", batch) != agentv1.ResultCode_RESULT_CODE_OK {
					t.Fatal("ingest failed")
				}
			}
			switch shape {
			case "single_time_series":
				ingest(singleSeries(
					testSample{value: testStaleNaN, timestampMS: staleTS},
					testSample{value: 1, timestampMS: firstNormalTS},
					testSample{value: testStaleNaN, timestampMS: now - 1000},
					testSample{value: 1, timestampMS: now},
				))
			case "mixed_time_series":
				ingest(snappy.Encode(nil, encodeWriteRequest(
					testSeries{labels: labels, samples: []testSample{{value: testStaleNaN, timestampMS: staleTS}}},
					testSeries{labels: labels, samples: []testSample{
						{value: 1, timestampMS: firstNormalTS},
						{value: 1, timestampMS: now},
					}},
				)))
			case "stale_then_normals":
				ingest(staleOnly)
				ingest(normalOnly)
			case "normals_then_stale":
				ingest(normalOnly)
				ingest(staleOnly)
			}
			var normalWrites []decodedSeries
			select {
			case raw := <-writes:
				normalWrites = decodeWriteRequest(t, raw)
			case <-time.After(time.Second):
				t.Fatal("normal samples were not written")
			}
			gateway.Close()
			for {
				select {
				case raw := <-writes:
					for _, series := range decodeWriteRequest(t, raw) {
						for _, sample := range series.samples {
							if sample.valueBits == staleNaNBits {
								t.Fatalf("replaced stale marker was buffered/written: %+v", series)
							}
						}
					}
				default:
					goto drained
				}
			}
		drained:
			var timestamps []int64
			for _, series := range normalWrites {
				for _, sample := range series.samples {
					if sample.valueBits != math.Float64bits(1) {
						t.Fatalf("unexpected normal sample value bits: %x", sample.valueBits)
					}
					timestamps = append(timestamps, sample.timestampMS)
				}
			}
			if len(timestamps) != 2 || timestamps[0] != firstNormalTS || timestamps[1] != now {
				t.Fatalf("normal timestamps = %v, want [%d %d]", timestamps, firstNormalTS, now)
			}
		})
	}
}

func TestGatewayOlderRetriedSampleDoesNotCancelPendingStaleMarker(t *testing.T) {
	t.Parallel()

	writes := make(chan []byte, 8)
	gateway, backend := staleTestGateway(t, 250*time.Millisecond, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		writes <- raw
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	extra := label{name: "node", value: "n1"}
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", 1, now-3000, extra)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("initial sample failed")
	}
	<-writes
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", testStaleNaN, now-1000, extra)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("stale failed")
	}
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", 1, now-2000, extra)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("retried older sample failed")
	}
	// The retried older sample is written immediately and must not discard the newer stale marker.
	select {
	case raw := <-writes:
		series := decodeWriteRequest(t, raw)
		if series[0].samples[0].valueBits == staleNaNBits {
			t.Fatal("older sample cancelled the pending stale marker")
		}
	case <-time.After(time.Second):
		t.Fatal("retried older sample was not written")
	}
	select {
	case raw := <-writes:
		series := decodeWriteRequest(t, raw)
		if series[0].samples[0].valueBits != staleNaNBits {
			t.Fatalf("expected stale marker release, got %+v", series)
		}
	case <-time.After(time.Second):
		t.Fatal("pending stale marker did not release after grace")
	}
}

func TestGatewayConcurrentTargetsAndClustersKeepOrderingAndScope(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	staleCount := map[string]int{}
	sampleCount := map[string]int{}
	gateway, backend := staleTestGateway(t, 300*time.Millisecond, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		series := decodeWriteRequest(t, raw)
		mu.Lock()
		for _, item := range series {
			key := item.labels[ClusterLabel] + "/" + item.labels["target"]
			for _, sample := range item.samples {
				if sample.valueBits == staleNaNBits {
					staleCount[key]++
				} else {
					sampleCount[key]++
				}
			}
		}
		mu.Unlock()
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	var wg sync.WaitGroup
	for target := 0; target < 4; target++ {
		for _, cluster := range []string{"cls_a", "cls_b"} {
			target, cluster := target, cluster
			wg.Add(1)
			go func() {
				defer wg.Done()
				name := string(rune('a' + target))
				extra := label{name: "target", value: name}
				base := now + int64(target)
				_ = ingestBatch(t, gateway, cluster, seriesBatch(t, cluster, "up", 1, base-3000, extra))
				_ = ingestBatch(t, gateway, cluster, seriesBatch(t, cluster, "up", testStaleNaN, base-1000, extra))
				if target%2 == 0 {
					_ = ingestBatch(t, gateway, cluster, seriesBatch(t, cluster, "up", 1, base, extra))
				}
			}()
		}
	}
	wg.Wait()
	time.Sleep(500 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if sampleCount["cls_a/a"] < 2 || sampleCount["cls_b/a"] < 2 {
		t.Fatalf("replacement samples missing: %v", sampleCount)
	}
	for target := 0; target < 4; target++ {
		name := string(rune('a' + target))
		for _, cluster := range []string{"cls_a", "cls_b"} {
			key := cluster + "/" + name
			if target%2 == 0 {
				if staleCount[key] != 0 {
					t.Fatalf("replaced target %s got stale markers: %d", key, staleCount[key])
				}
			} else if staleCount[key] != 1 {
				t.Fatalf("deleted target %s stale markers = %d, want 1", key, staleCount[key])
			}
		}
	}
}

func TestGatewayRetriedStaleBatchIsNotDuplicated(t *testing.T) {
	t.Parallel()

	writes := make(chan []byte, 4)
	gateway, backend := staleTestGateway(t, 250*time.Millisecond, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		writes <- raw
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	batch := seriesBatch(t, "cls_a", "up", testStaleNaN, now-1000, label{name: "node", value: "n1"})
	if ingestBatch(t, gateway, "cls_a", batch) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("first stale batch failed")
	}
	if ingestBatch(t, gateway, "cls_a", batch) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("retried stale batch failed")
	}
	select {
	case <-writes:
	case <-time.After(2 * time.Second):
		t.Fatal("stale marker was not released")
	}
	select {
	case raw := <-writes:
		t.Fatalf("retried stale marker was duplicated: %+v", decodeWriteRequest(t, raw))
	case <-time.After(300 * time.Millisecond):
	}
}

func TestGatewayDropsOlderStaleMarkerArrivingAfterNewerSample(t *testing.T) {
	t.Parallel()

	writes := make(chan []byte, 4)
	gateway, backend := staleTestGateway(t, 150*time.Millisecond, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		writes <- raw
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	extra := label{name: "node", value: "n1"}
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", 1, now, extra)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("newer sample failed")
	}
	select {
	case raw := <-writes:
		series := decodeWriteRequest(t, raw)
		if series[0].samples[0].valueBits != math.Float64bits(1) {
			t.Fatalf("first write = %+v", series)
		}
	case <-time.After(time.Second):
		t.Fatal("newer sample was not written")
	}
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", testStaleNaN, now-1000, extra)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("late older stale failed")
	}
	select {
	case raw := <-writes:
		t.Fatalf("late older stale marker was buffered/written: %+v", decodeWriteRequest(t, raw))
	case <-time.After(400 * time.Millisecond):
	}
}

// A replacement sample that is minutes newer than the marker is backfill, not
// the scrape that replaced the reload marker. The marker must still be stored
// at its original timestamp so the historical gap stays visible.
func TestGatewayBackfilledNormalSampleDoesNotCancelRealStaleMarker(t *testing.T) {
	t.Parallel()

	writes := make(chan []byte, 4)
	gateway, backend := staleTestGateway(t, 200*time.Millisecond, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		writes <- raw
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	staleTS := now - 2*time.Minute.Milliseconds()
	extra := label{name: "node", value: "n1"}
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", testStaleNaN, staleTS, extra)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("stale ingest failed")
	}
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", 1, now, extra)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("backfilled normal ingest failed")
	}
	select {
	case raw := <-writes:
		series := decodeWriteRequest(t, raw)
		if len(series) != 1 || len(series[0].samples) != 1 ||
			series[0].samples[0].valueBits == staleNaNBits {
			t.Fatalf("first write = %+v, want the normal backfill", series)
		}
	case <-time.After(time.Second):
		t.Fatal("backfilled normal sample was not written")
	}
	select {
	case raw := <-writes:
		series := decodeWriteRequest(t, raw)
		if len(series) != 1 || len(series[0].samples) != 1 ||
			series[0].samples[0].valueBits != staleNaNBits {
			t.Fatalf("second write = %+v, want the stale marker", series)
		}
		if series[0].samples[0].timestampMS != staleTS {
			t.Fatalf("stale timestamp = %d, want original %d", series[0].samples[0].timestampMS, staleTS)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("real stale marker was cancelled by backfill")
	}
}

// The same event-time rule applies when the marker and the backfill sample
// share one WriteRequest, which is what a reconnect can produce.
func TestGatewayBatchWithBackfilledNormalKeepsOlderStaleMarker(t *testing.T) {
	t.Parallel()

	writes := make(chan []byte, 8)
	gateway, backend := staleTestGateway(t, 200*time.Millisecond, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		writes <- raw
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	staleTS := now - 2*time.Minute.Milliseconds()
	backfillTS := now - time.Minute.Milliseconds()
	reloadStaleTS := now - 1000
	labels := []label{{name: "__name__", value: "up"}, {name: "node", value: "n1"}}
	batch := snappy.Encode(nil, encodeWriteRequest(testSeries{
		labels: labels,
		samples: []testSample{
			{value: testStaleNaN, timestampMS: staleTS},
			{value: 1, timestampMS: backfillTS},
			{value: testStaleNaN, timestampMS: reloadStaleTS},
			{value: 1, timestampMS: now},
		},
	}))
	if ingestBatch(t, gateway, "cls_a", batch) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("mixed batch failed")
	}
	select {
	case raw := <-writes:
		series := decodeWriteRequest(t, raw)
		if len(series) != 1 || len(series[0].samples) != 2 {
			t.Fatalf("first write = %+v, want both normal samples", series)
		}
		if series[0].samples[0].timestampMS != backfillTS ||
			series[0].samples[1].timestampMS != now {
			t.Fatalf("normal timestamps = %+v", series[0].samples)
		}
	case <-time.After(time.Second):
		t.Fatal("normal part of mixed batch was not written")
	}
	select {
	case raw := <-writes:
		series := decodeWriteRequest(t, raw)
		if len(series) != 1 || len(series[0].samples) != 1 ||
			series[0].samples[0].valueBits != staleNaNBits ||
			series[0].samples[0].timestampMS != staleTS {
			t.Fatalf("second write = %+v, want only the older real stale marker", series)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("mixed batch erased the real stale marker")
	}
	select {
	case raw := <-writes:
		t.Fatalf("unexpected extra write (recovered stale marker was not cancelled): %+v", decodeWriteRequest(t, raw))
	case <-time.After(150 * time.Millisecond):
	}
}

func testDeferredStale(sample byte) deferredStale {
	return deferredStale{
		encoding:    &staleEncoding{labels: []byte{0x0a}},
		sample:      []byte{sample},
		timestampMS: int64(sample),
	}
}

func TestStaleTrackerDistinctMarkersKeepIndependentFirstDeadlines(t *testing.T) {
	t.Parallel()

	tracker := newStaleTracker(10*time.Second, 10, 4096, 10)
	defer tracker.cancel()
	base := time.Unix(1_755_216_000, 0).UTC()
	tracker.now = func() time.Time { return base }
	key := [32]byte{1}
	firstKey := staleEventKey{seriesKey: key, timestampMS: 1000}
	secondKey := staleEventKey{seriesKey: key, timestampMS: 2000}
	if result := tracker.enqueue(&pendingStale{eventKey: firstKey, stale: testDeferredStale(1)}); result != staleBuffered {
		t.Fatalf("first enqueue = %v", result)
	}
	firstDeadline := tracker.pending[firstKey].deadline
	tracker.now = func() time.Time { return base.Add(2 * time.Second) }
	if result := tracker.enqueue(&pendingStale{eventKey: secondKey, stale: testDeferredStale(2)}); result != staleBuffered {
		t.Fatalf("second enqueue = %v", result)
	}
	if len(tracker.pending) != 2 {
		t.Fatalf("pending = %d, want two independent stale events", len(tracker.pending))
	}
	if !tracker.pending[firstKey].deadline.Equal(firstDeadline) {
		t.Fatalf("first deadline moved from %v to %v", firstDeadline, tracker.pending[firstKey].deadline)
	}
	secondDeadline := tracker.pending[secondKey].deadline
	if got, want := secondDeadline.Sub(base.Add(2*time.Second)), 10*time.Second; got != want {
		t.Fatalf("second deadline offset = %v, want %v", got, want)
	}
	tracker.now = func() time.Time { return base.Add(3 * time.Second) }
	if result := tracker.enqueue(&pendingStale{eventKey: firstKey, stale: testDeferredStale(9)}); result != staleIgnoredOlder {
		t.Fatalf("duplicate enqueue = %v, want ignored", result)
	}
	if current := tracker.pending[firstKey]; !current.deadline.Equal(firstDeadline) || current.stale.sample[0] != 1 {
		t.Fatalf("duplicate reset first marker: %+v", current)
	}
	tracker.observeSamples([]seriesSamples{{key: key, timestampsMS: []int64{1500}}})
	if _, ok := tracker.pending[firstKey]; ok {
		t.Fatal("normal sample at 1500 did not cancel the matching stale event")
	}
	if _, ok := tracker.pending[secondKey]; !ok {
		t.Fatal("normal sample at 1500 cancelled a later independent stale event")
	}
	if len(tracker.bySeries[key]) != 1 {
		t.Fatal("series index retained a cancelled pending event")
	}
}

func TestStaleTrackerRecentCoverageMergesAndStaysBounded(t *testing.T) {
	t.Parallel()

	tracker := newStaleTracker(time.Second, 10, 4096, 3)
	defer tracker.cancel()
	base := time.Unix(1_755_216_000, 0).UTC()
	tracker.now = func() time.Time { return base.Add(10 * time.Second) }
	keyA := [32]byte{1}
	tracker.observeSamples([]seriesSamples{{key: keyA, timestampsMS: []int64{1000, 2000, 3000}}})
	if got := len(tracker.recent[keyA]); got != 1 || tracker.recentCount != 1 {
		t.Fatalf("overlapping coverage = %d intervals, count %d; want 1/1", got, tracker.recentCount)
	}
	for index := byte(2); index <= 6; index++ {
		key := [32]byte{index}
		tracker.observeSamples([]seriesSamples{{key: key, timestampsMS: []int64{int64(index) * 100000}}})
		if tracker.recentCount > tracker.maxRecent {
			t.Fatalf("recent coverage count = %d, exceeds maxRecent %d", tracker.recentCount, tracker.maxRecent)
		}
	}
	if tracker.recentCount > tracker.maxRecent {
		t.Fatalf("recent coverage count = %d, exceeds maxRecent %d", tracker.recentCount, tracker.maxRecent)
	}
}

func TestGatewayOverflowStaleFlushFailureReturnsRetryableResult(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	failStatus := http.StatusServiceUnavailable
	gateway, backend := staleTestGateway(t, time.Hour, func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		status := failStatus
		mu.Unlock()
		if status != 0 {
			writer.WriteHeader(status)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}, func(config *Config) {
		config.MaxDeferredStaleSeries = 1
	})
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", testStaleNaN, now-1000, label{name: "node", value: "a"})) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("filling the deferred buffer failed")
	}
	mu.Lock()
	failStatus = http.StatusServiceUnavailable
	mu.Unlock()
	outcome := gateway.IngestMetrics(
		context.Background(),
		agentconn.MetricsScope{ClusterID: "cls_a"},
		bytes.NewReader(seriesBatch(t, "cls_a", "up", testStaleNaN, now-900, label{name: "node", value: "b"})),
		uint64(len(seriesBatch(t, "cls_a", "up", testStaleNaN, now-900, label{name: "node", value: "b"}))),
	)
	if outcome.Result != agentv1.ResultCode_RESULT_CODE_RESOURCE_EXHAUSTED ||
		outcome.Reason != "StorageThrottled" || outcome.RetryAfterMillis == 0 {
		t.Fatalf("overflow failure outcome = %+v", outcome)
	}
}

func TestGatewayDueStaleFlushFailureRetriesThenDropsWithVisibleLog(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	var logBuffer lockedBuffer
	backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		attempts.Add(1)
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	defer backend.Close()
	gateway, err := New(Config{
		WriteURL:         backend.URL + "/api/v1/write",
		WriteTimeout:     time.Second,
		StaleMarkerGrace: 50 * time.Millisecond,
		HTTPClient:       backend.Client(),
	}, slog.New(slog.NewTextHandler(&logBuffer, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", testStaleNaN, now-1000)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("stale ingest failed")
	}
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(logBuffer.String(), "dropped after retries") {
		if time.Now().After(deadline) {
			t.Fatalf("drop was not logged; attempts=%d log=%s", attempts.Load(), logBuffer.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if attempts.Load() != DefaultMaxStaleFlushAttempts {
		t.Fatalf("attempts = %d, want %d", attempts.Load(), DefaultMaxStaleFlushAttempts)
	}
	gateway.stale.mu.Lock()
	pending := len(gateway.stale.pending)
	gateway.stale.mu.Unlock()
	if pending != 0 {
		t.Fatalf("pending = %d after retries were exhausted", pending)
	}
	logged := logBuffer.String()
	if !strings.Contains(logged, "cluster_id=cls_a") ||
		!strings.Contains(logged, "deferred stale markers dropped after retries") {
		t.Fatalf("drop log lacks context: %s", logged)
	}
}

func TestGatewayOverflowStaleFlushRejectionIsNotRetryable(t *testing.T) {
	t.Parallel()

	gateway, backend := staleTestGateway(t, time.Hour, func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusBadRequest)
	}, func(config *Config) {
		config.MaxDeferredStaleSeries = 1
	})
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", testStaleNaN, now-1000, label{name: "node", value: "a"})) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("filling the deferred buffer failed")
	}
	body := seriesBatch(t, "cls_a", "up", testStaleNaN, now-900, label{name: "node", value: "b"})
	outcome := gateway.IngestMetrics(
		context.Background(),
		agentconn.MetricsScope{ClusterID: "cls_a"},
		bytes.NewReader(body),
		uint64(len(body)),
	)
	if outcome.Result != agentv1.ResultCode_RESULT_CODE_INVALID_ARGUMENT ||
		outcome.Reason != "StorageRejected" || outcome.RetryAfterMillis != 0 {
		t.Fatalf("overflow rejection outcome = %+v", outcome)
	}
}

func TestGatewayDueStaleFlushRetriesAfterTransientFailure(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	writes := make(chan []byte, 4)
	backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if attempts.Add(1) == 1 {
			writer.WriteHeader(http.StatusInternalServerError)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		writes <- raw
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()
	gateway, err := New(Config{
		WriteURL:         backend.URL + "/api/v1/write",
		WriteTimeout:     time.Second,
		StaleMarkerGrace: 50 * time.Millisecond,
		HTTPClient:       backend.Client(),
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	staleTS := now - 1000
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", testStaleNaN, staleTS)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("stale ingest failed")
	}
	select {
	case raw := <-writes:
		series := decodeWriteRequest(t, raw)
		if len(series) != 1 || series[0].samples[0].valueBits != staleNaNBits ||
			series[0].samples[0].timestampMS != staleTS {
			t.Fatalf("retried write = %+v", series)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("transient flush failure was not retried")
	}
	if attempts.Load() < 2 {
		t.Fatalf("attempts = %d, want a retry", attempts.Load())
	}
}

func TestStaleTrackerCountsSharedEncodingBytesOnce(t *testing.T) {
	t.Parallel()

	encoding := &staleEncoding{
		labels: bytes.Repeat([]byte{1}, 20),
	}
	sample := bytes.Repeat([]byte{9}, 6)
	base := time.Unix(1_755_216_000, 0).UTC()
	tracker := newStaleTracker(time.Second, 10, 64, 10)
	defer tracker.cancel()
	tracker.now = func() time.Time { return base }
	for index := int64(0); index < 3; index++ {
		timestampMS := base.UnixMilli() + index*5000
		result := tracker.enqueue(&pendingStale{
			eventKey: staleEventKey{
				seriesKey:   [32]byte{1},
				timestampMS: timestampMS,
			},
			stale: deferredStale{
				encoding:    encoding,
				sample:      sample,
				timestampMS: timestampMS,
			},
		})
		if result != staleBuffered {
			t.Fatalf("marker %d enqueue = %v, want buffered", index, result)
		}
	}
	if want := 20 + 3*6; tracker.bytes != want {
		t.Fatalf("tracked bytes = %d, want %d", tracker.bytes, want)
	}
	tracker.observeSamples([]seriesSamples{{
		key:          [32]byte{1},
		timestampsMS: []int64{base.UnixMilli() + 5000},
	}})
	if len(tracker.pending) != 2 || tracker.bytes != 20+2*6 {
		t.Fatalf("pending=%d bytes=%d after cancel, want 2/%d", len(tracker.pending), tracker.bytes, 20+2*6)
	}

	small := newStaleTracker(10*time.Second, 10, 35, 10)
	defer small.cancel()
	small.now = func() time.Time { return base }
	first := small.enqueue(&pendingStale{
		eventKey: staleEventKey{seriesKey: [32]byte{2}, timestampMS: 1},
		stale:    deferredStale{encoding: encoding, sample: sample, timestampMS: 1},
	})
	second := small.enqueue(&pendingStale{
		eventKey: staleEventKey{seriesKey: [32]byte{2}, timestampMS: 2},
		stale:    deferredStale{encoding: encoding, sample: sample, timestampMS: 2},
	})
	third := small.enqueue(&pendingStale{
		eventKey: staleEventKey{seriesKey: [32]byte{2}, timestampMS: 3},
		stale:    deferredStale{encoding: encoding, sample: sample, timestampMS: 3},
	})
	if first != staleBuffered || second != staleBuffered || third != staleOverflow {
		t.Fatalf("small budget results = %v/%v/%v, want buffered/buffered/overflow", first, second, third)
	}
	if small.bytes != 20+2*6 || len(small.pending) != 2 {
		t.Fatalf("small budget bytes=%d pending=%d, overflow wrote partial state", small.bytes, len(small.pending))
	}
}

func TestStaleTrackerMergesSameKeyBatchChunksBeforeObserving(t *testing.T) {
	t.Parallel()

	tracker := newStaleTracker(time.Second, 10, 4096, 10)
	defer tracker.cancel()
	base := time.Unix(1_755_216_000, 0).UTC()
	tracker.now = func() time.Time { return base }
	key := [32]byte{7}
	for index := int64(0); index < 5; index++ {
		timestampMS := base.UnixMilli() + index*1000
		if result := tracker.enqueue(&pendingStale{
			eventKey: staleEventKey{seriesKey: key, timestampMS: timestampMS},
			stale: deferredStale{
				encoding:    &staleEncoding{labels: []byte{1}},
				sample:      []byte{2},
				timestampMS: timestampMS,
			},
		}); result != staleBuffered {
			t.Fatalf("marker %d enqueue = %v", index, result)
		}
	}
	chunks := make([]seriesSamples, 0, 5)
	for index := int64(0); index < 5; index++ {
		chunks = append(chunks, seriesSamples{
			key:          key,
			timestampsMS: []int64{base.UnixMilli() + index*1000},
		})
	}
	tracker.observeSamples(chunks)
	if len(tracker.pending) != 0 {
		t.Fatalf("pending = %d, want all same-key markers cancelled", len(tracker.pending))
	}
	if got := len(tracker.recent[key]); got != 1 {
		t.Fatalf("recent intervals = %d, want one merged interval", got)
	}
}

func TestGatewayStaleUnknownFieldsSurviveOneMarkerCancellation(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var writes [][]byte
	gateway, backend := staleTestGateway(t, 15*time.Second, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		mu.Lock()
		writes = append(writes, raw)
		mu.Unlock()
		writer.WriteHeader(http.StatusNoContent)
	}, nil)
	defer backend.Close()

	now := time.Now().UTC().UnixMilli()
	extra := protowire.AppendTag(nil, 3, protowire.BytesType)
	extra = protowire.AppendBytes(extra, []byte("opaque"))
	labels := []label{{name: "__name__", value: "up"}, {name: "node", value: "n1"}}
	raw := encodeWriteRequest(
		testSeries{
			labels: labels,
			samples: []testSample{
				{value: testStaleNaN, timestampMS: now - 120_000},
				{value: testStaleNaN, timestampMS: now - 61_000},
			},
			extra: extra,
		},
		testSeries{
			labels: labels,
			samples: []testSample{
				{value: 1, timestampMS: now - 60_000},
				{value: 1, timestampMS: now},
			},
		},
	)
	if ingestBatch(t, gateway, "cls_a", snappy.Encode(nil, raw)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("mixed batch failed")
	}
	gateway.Close()
	mu.Lock()
	defer mu.Unlock()
	staleMarkers := 0
	unknownCount := 0
	for _, write := range writes {
		for _, series := range decodeWriteRequest(t, write) {
			for _, sample := range series.samples {
				if sample.valueBits == staleNaNBits {
					staleMarkers++
					if sample.timestampMS != now-120_000 {
						t.Fatalf("unexpected stale marker timestamp %d", sample.timestampMS)
					}
				}
			}
		}
		unknownCount += bytes.Count(write, []byte("opaque"))
	}
	if staleMarkers != 1 {
		t.Fatalf("stale markers = %d, want the one real older gap", staleMarkers)
	}
	if unknownCount != 1 {
		t.Fatalf("unknown field occurrences = %d, want 1", unknownCount)
	}
}

func TestGatewayOverflowStaleBatchesShareLabelsAndKeepUnknownOnce(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var writes [][]byte
	gateway, backend := staleTestGateway(t, time.Hour, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		mu.Lock()
		writes = append(writes, raw)
		mu.Unlock()
		writer.WriteHeader(http.StatusNoContent)
	}, func(config *Config) {
		config.MaxDeferredStaleSeries = 1
	})
	defer backend.Close()

	now := time.Now().UTC().UnixMilli()
	extra := protowire.AppendTag(nil, 3, protowire.BytesType)
	extra = protowire.AppendBytes(extra, []byte("opaque"))
	samples := make([]testSample, 0, 6)
	for index := int64(0); index < 6; index++ {
		samples = append(samples, testSample{
			value:       testStaleNaN,
			timestampMS: now - 6000 + index*1000,
		})
	}
	raw := encodeWriteRequest(testSeries{
		labels:  []label{{name: "__name__", value: "up"}, {name: "node", value: "n1"}},
		samples: samples,
		extra:   extra,
	})
	if ingestBatch(t, gateway, "cls_a", snappy.Encode(nil, raw)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("multi-marker overflow batch failed")
	}
	gateway.Close()
	mu.Lock()
	defer mu.Unlock()
	staleMarkers := 0
	unknownCount := 0
	for _, write := range writes {
		if len(decodeWriteRequest(t, write)) > testLimits().MaxSeriesPerBatch {
			t.Fatalf("write carried more than the per-batch series limit")
		}
		for _, series := range decodeWriteRequest(t, write) {
			for _, sample := range series.samples {
				if sample.valueBits == staleNaNBits {
					staleMarkers++
				}
			}
		}
		unknownCount += bytes.Count(write, []byte("opaque"))
	}
	if staleMarkers != 6 {
		t.Fatalf("stale markers = %d, want 6", staleMarkers)
	}
	if unknownCount != 1 {
		t.Fatalf("unknown field occurrences = %d, want 1 across all batches", unknownCount)
	}
}

func TestGatewayRetriedStaleFlushKeepsUnknownFieldsOnce(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	var writesReady atomic.Int32
	var mu sync.Mutex
	var writes [][]byte
	backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// The first request carries the extension-only normal part; fail the
		// first stale-marker flush so its retry path is exercised.
		if attempts.Add(1) == 2 {
			writer.WriteHeader(http.StatusInternalServerError)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		mu.Lock()
		writes = append(writes, raw)
		mu.Unlock()
		for _, series := range decodeWriteRequest(t, raw) {
			for _, sample := range series.samples {
				if sample.valueBits == staleNaNBits {
					writesReady.Store(1)
				}
			}
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()
	gateway, err := New(Config{
		WriteURL:         backend.URL + "/api/v1/write",
		WriteTimeout:     time.Second,
		StaleMarkerGrace: 50 * time.Millisecond,
		HTTPClient:       backend.Client(),
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	extra := protowire.AppendTag(nil, 3, protowire.BytesType)
	extra = protowire.AppendBytes(extra, []byte("opaque"))
	raw := encodeWriteRequest(testSeries{
		labels: []label{{name: "__name__", value: "up"}},
		samples: []testSample{
			{value: testStaleNaN, timestampMS: now - 2000},
			{value: testStaleNaN, timestampMS: now - 1000},
		},
		extra: extra,
	})
	if ingestBatch(t, gateway, "cls_a", snappy.Encode(nil, raw)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("stale ingest failed")
	}
	deadline := time.Now().Add(2 * time.Second)
	for attempts.Load() < 2 || writesReady.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("retry did not complete; attempts=%d writes_ready=%v", attempts.Load(), writesReady.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	unknownCount := 0
	staleMarkers := 0
	for _, write := range writes {
		unknownCount += bytes.Count(write, []byte("opaque"))
		for _, series := range decodeWriteRequest(t, write) {
			for _, sample := range series.samples {
				if sample.valueBits == staleNaNBits {
					staleMarkers++
				}
			}
		}
	}
	if unknownCount != 1 {
		t.Fatalf("unknown field occurrences = %d, want 1", unknownCount)
	}
	if staleMarkers != 2 {
		t.Fatalf("stale markers = %d, want 2 across the retry", staleMarkers)
	}
}

func TestGatewayStaleUnknownFieldsSurviveFullCancellationAndExtensionOnly(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC().UnixMilli()
	extra := protowire.AppendTag(nil, 3, protowire.BytesType)
	extra = protowire.AppendBytes(extra, []byte("opaque"))
	labels := []label{{name: "__name__", value: "up"}, {name: "node", value: "n1"}}
	staleSeries := func() testSeries {
		return testSeries{
			labels: labels,
			samples: []testSample{
				{value: testStaleNaN, timestampMS: now - 61_000},
				{value: testStaleNaN, timestampMS: now - 1000},
			},
			extra: extra,
		}
	}
	normalSeries := func() testSeries {
		return testSeries{
			labels: labels,
			samples: []testSample{
				{value: 1, timestampMS: now - 60_000},
				{value: 1, timestampMS: now},
			},
		}
	}
	for _, shape := range []string{
		"same_batch_all_cancelled",
		"cross_batch_all_cancelled",
		"extension_only",
	} {
		shape := shape
		t.Run(shape, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var writes [][]byte
			gateway, backend := staleTestGateway(t, 15*time.Second, func(writer http.ResponseWriter, request *http.Request) {
				body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
				raw, err := snappy.Decode(nil, body)
				if err != nil {
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				writes = append(writes, raw)
				mu.Unlock()
				writer.WriteHeader(http.StatusNoContent)
			}, nil)
			defer backend.Close()
			defer gateway.Close()

			ingest := func(batch []byte) {
				t.Helper()
				if ingestBatch(t, gateway, "cls_a", batch) != agentv1.ResultCode_RESULT_CODE_OK {
					t.Fatal("ingest failed")
				}
			}
			switch shape {
			case "same_batch_all_cancelled":
				ingest(snappy.Encode(nil, encodeWriteRequest(staleSeries(), normalSeries())))
			case "cross_batch_all_cancelled":
				ingest(snappy.Encode(nil, encodeWriteRequest(staleSeries())))
				ingest(snappy.Encode(nil, encodeWriteRequest(normalSeries())))
			case "extension_only":
				ingest(snappy.Encode(nil, encodeWriteRequest(testSeries{
					labels: labels,
					extra:  extra,
				})))
			}
			gateway.Close()
			mu.Lock()
			defer mu.Unlock()
			staleMarkers := 0
			unknownCount := 0
			normalTimestamps := map[int64]int{}
			for _, write := range writes {
				unknownCount += bytes.Count(write, []byte("opaque"))
				for _, series := range decodeWriteRequest(t, write) {
					if series.labels[ClusterLabel] != "cls_a" ||
						series.labels["node"] != "n1" {
						t.Fatalf("labels = %v", series.labels)
					}
					for _, sample := range series.samples {
						if sample.valueBits == staleNaNBits {
							staleMarkers++
							t.Fatalf("cancelled stale marker reached storage: %+v", series)
						}
						normalTimestamps[sample.timestampMS]++
					}
				}
			}
			if staleMarkers != 0 {
				t.Fatalf("stale markers = %d, want 0", staleMarkers)
			}
			if unknownCount != 1 {
				t.Fatalf("unknown field occurrences = %d, want 1", unknownCount)
			}
			if shape == "extension_only" {
				if len(normalTimestamps) != 0 {
					t.Fatalf("extension-only series fabricated samples: %v", normalTimestamps)
				}
			} else if normalTimestamps[now-60_000] != 1 || normalTimestamps[now] != 1 ||
				len(normalTimestamps) != 2 {
				t.Fatalf("normal samples = %v, want both real samples exactly once", normalTimestamps)
			}
		})
	}
}

func TestGatewayOversizedSingleDeferredStaleMarkerRejectedBeforeForwarding(t *testing.T) {
	t.Parallel()

	var writes atomic.Int32
	gateway, backend := staleTestGateway(t, time.Hour, func(writer http.ResponseWriter, request *http.Request) {
		writes.Add(1)
		writer.WriteHeader(http.StatusNoContent)
	}, func(config *Config) {
		config.MaxDecompressedBytes = 4096
	})
	defer backend.Close()
	defer gateway.Close()
	gateway.maxDecompressedBytes = 64

	small := &pendingStale{stale: deferredStale{
		encoding:    &staleEncoding{labels: []byte{1, 2, 3, 4}},
		sample:      bytes.Repeat([]byte{5}, 8),
		timestampMS: 1,
	}}
	oversized := &pendingStale{stale: deferredStale{
		encoding:    &staleEncoding{labels: bytes.Repeat([]byte{6}, 96)},
		sample:      bytes.Repeat([]byte{7}, 8),
		timestampMS: 2,
	}}
	for _, entries := range [][]*pendingStale{{oversized}, {small, oversized}} {
		stored, err := gateway.flushStaleEntriesLocked(context.Background(), entries)
		if stored != 0 || !errors.Is(err, ErrPayloadTooLarge) {
			t.Fatalf("flush = (%d, %v), want rejection before forwarding", stored, err)
		}
	}
	if writes.Load() != 0 {
		t.Fatalf("rejected oversized flush reached storage: %d writes", writes.Load())
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if stored, err := gateway.flushStaleEntriesLocked(cancelled, []*pendingStale{small}); stored != 0 ||
		!errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled flush = (%d, %v), want no store", stored, err)
	}
	if writes.Load() != 0 {
		t.Fatalf("cancelled flush reached storage: %d writes", writes.Load())
	}
	if stored, err := gateway.flushStaleEntriesLocked(context.Background(), []*pendingStale{small}); stored != 1 || err != nil {
		t.Fatalf("bounded flush = (%d, %v), want stored", stored, err)
	}
	if writes.Load() != 1 {
		t.Fatalf("writes = %d, want 1", writes.Load())
	}
}

func TestGatewayOverflowOversizedStaleMarkerReturnsPayloadTooLarge(t *testing.T) {
	t.Parallel()

	for _, capacity := range []int{1, 2} {
		t.Run("capacity "+strconv.Itoa(capacity), func(t *testing.T) {
			t.Parallel()

			var writes atomic.Int32
			gateway, backend := staleTestGateway(t, time.Hour, func(writer http.ResponseWriter, request *http.Request) {
				writes.Add(1)
				writer.WriteHeader(http.StatusNoContent)
			}, func(config *Config) {
				config.MaxDeferredStaleSeries = capacity
			})
			defer backend.Close()
			defer gateway.Close()

			now := time.Now().UTC().UnixMilli()
			clusterID := "cluster-with-a-deliberately-long-identity"
			raw := encodeWriteRequest(testSeries{
				labels: []label{{name: "__name__", value: "up"}},
				samples: []testSample{
					{value: testStaleNaN, timestampMS: now - 2000},
					{value: testStaleNaN, timestampMS: now - 1000},
				},
			})
			gateway.maxDecompressedBytes = len(raw)
			batch := snappy.Encode(nil, raw)
			outcome := gateway.IngestMetrics(
				context.Background(),
				agentconn.MetricsScope{ClusterID: clusterID},
				bytes.NewReader(batch),
				uint64(len(batch)),
			)
			if outcome.Result != agentv1.ResultCode_RESULT_CODE_INVALID_ARGUMENT ||
				outcome.Reason != "PayloadTooLarge" || outcome.RetryAfterMillis != 0 {
				t.Fatalf("outcome = %+v, want non-retryable PayloadTooLarge", outcome)
			}
			if writes.Load() != 0 {
				t.Fatalf("oversized marker reached storage: %d writes", writes.Load())
			}
			gateway.stale.mu.Lock()
			pending := len(gateway.stale.pending)
			gateway.stale.mu.Unlock()
			if pending != 0 {
				t.Fatalf("pending = %d, want no partial staging", pending)
			}
		})
	}
}

func TestGatewayOversizedMixedBatchIsRejectedWithoutSideEffects(t *testing.T) {
	t.Parallel()

	var writes atomic.Int32
	gateway, backend := staleTestGateway(t, time.Hour, func(writer http.ResponseWriter, request *http.Request) {
		writes.Add(1)
		writer.WriteHeader(http.StatusNoContent)
	}, func(config *Config) {
		config.MaxDeferredStaleSeries = 2
	})
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	clusterID := strings.Repeat("c", 120)
	labels := []label{{name: "__name__", value: "up"}, {name: "node", value: "n1"}}
	if ingestBatch(t, gateway, clusterID, seriesBatch(t, clusterID, "up", testStaleNaN, now-1000, label{name: "node", value: "n1"})) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("pre-staging a marker failed")
	}
	if writes.Load() != 0 {
		t.Fatalf("buffered marker was written early: %d writes", writes.Load())
	}
	gateway.stale.mu.Lock()
	if len(gateway.stale.pending) != 1 {
		gateway.stale.mu.Unlock()
		t.Fatalf("pending = %d, want 1 pre-staged marker", len(gateway.stale.pending))
	}
	var stagedKey staleEventKey
	for key := range gateway.stale.pending {
		stagedKey = key
	}
	gateway.stale.mu.Unlock()

	extra := protowire.AppendTag(nil, 3, protowire.BytesType)
	extra = protowire.AppendBytes(extra, []byte("opaque"))
	raw := encodeWriteRequest(testSeries{
		labels: labels,
		samples: []testSample{
			{value: testStaleNaN, timestampMS: now - 3000},
			{value: 1, timestampMS: now - 500},
		},
		extra: extra,
	})
	gateway.maxDecompressedBytes = len(raw)
	batch := snappy.Encode(nil, raw)
	outcome := gateway.IngestMetrics(
		context.Background(),
		agentconn.MetricsScope{ClusterID: clusterID},
		bytes.NewReader(batch),
		uint64(len(batch)),
	)
	if outcome.Result != agentv1.ResultCode_RESULT_CODE_INVALID_ARGUMENT ||
		outcome.Reason != "PayloadTooLarge" || outcome.RetryAfterMillis != 0 {
		t.Fatalf("outcome = %+v, want non-retryable PayloadTooLarge", outcome)
	}
	if writes.Load() != 0 {
		t.Fatalf("rejected mixed batch reached storage: %d writes", writes.Load())
	}
	gateway.stale.mu.Lock()
	pending := len(gateway.stale.pending)
	_, retained := gateway.stale.pending[stagedKey]
	gateway.stale.mu.Unlock()
	if pending != 1 || !retained {
		t.Fatalf("pending = %d, retained staged marker = %v, want untouched pre-staged event", pending, retained)
	}
}

func TestGatewayDeferredStaleMarkerExactlyAtByteLimitIsAccepted(t *testing.T) {
	t.Parallel()

	var writes atomic.Int32
	var mu sync.Mutex
	var written []byte
	gateway, backend := staleTestGateway(t, time.Hour, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		mu.Lock()
		written = raw
		mu.Unlock()
		writes.Add(1)
		writer.WriteHeader(http.StatusNoContent)
	}, func(config *Config) {
		config.MaxDeferredStaleSeries = 1
	})
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	clusterID := strings.Repeat("c", 120)
	raw := encodeWriteRequest(testSeries{
		labels:  []label{{name: "__name__", value: "up"}},
		samples: []testSample{{value: testStaleNaN, timestampMS: now - 1000}},
	})
	_, stats, err := rewriteBatch(
		raw,
		[]label{{name: ClusterLabel, value: clusterID}},
		testLimits(),
		time.Now().UTC(),
	)
	if err != nil || len(stats.staleSeries) != 1 {
		t.Fatalf("rewrite = %v, stale markers = %d, want 1", err, len(stats.staleSeries))
	}
	markerSize := staleMarkerWireSize(
		stats.staleSeries[0].encoding.bodySize(stats.staleSeries[0].sample),
	)
	if len(raw) > markerSize {
		t.Fatalf("raw payload %d bytes exceeds marker limit %d", len(raw), markerSize)
	}
	gateway.maxDecompressedBytes = markerSize
	if outcome := ingestBatch(t, gateway, clusterID, snappy.Encode(nil, raw)); outcome != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatalf("ingest result = %v, want OK at exact marker limit", outcome)
	}
	gateway.Close()
	if writes.Load() != 1 {
		t.Fatalf("writes = %d, want 1", writes.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(written) != markerSize {
		t.Fatalf("written payload = %d bytes, want %d", len(written), markerSize)
	}
	decoded := decodeWriteRequest(t, written)
	if len(decoded) != 1 || len(decoded[0].samples) != 1 ||
		decoded[0].samples[0].valueBits != staleNaNBits {
		t.Fatalf("decoded written payload = %+v, want the single stale marker", decoded)
	}
}

func TestGatewayDeferredStaleMarkersSplitAcrossByteLimitedBatches(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var writes [][]byte
	gateway, backend := staleTestGateway(t, time.Hour, func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(request.Body, 1<<20))
		raw, _ := snappy.Decode(nil, body)
		mu.Lock()
		writes = append(writes, raw)
		mu.Unlock()
		writer.WriteHeader(http.StatusNoContent)
	}, func(config *Config) {
		config.MaxDeferredStaleSeries = 1
	})
	defer backend.Close()
	defer gateway.Close()

	now := time.Now().UTC().UnixMilli()
	clusterID := strings.Repeat("c", 120)
	samples := make([]testSample, 0, 5)
	for index := int64(0); index < 5; index++ {
		samples = append(samples, testSample{
			value:       testStaleNaN,
			timestampMS: now - 5000 + index*1000,
		})
	}
	raw := encodeWriteRequest(testSeries{
		labels:  []label{{name: "__name__", value: "up"}},
		samples: samples,
	})
	_, stats, err := rewriteBatch(
		raw,
		[]label{{name: ClusterLabel, value: clusterID}},
		testLimits(),
		time.Now().UTC(),
	)
	if err != nil || len(stats.staleSeries) != 5 {
		t.Fatalf("rewrite = %v, stale markers = %d, want 5", err, len(stats.staleSeries))
	}
	markerSize := staleMarkerWireSize(
		stats.staleSeries[0].encoding.bodySize(stats.staleSeries[0].sample),
	)
	maxBytes := 2 * markerSize
	if len(raw) > maxBytes {
		t.Fatalf("raw payload %d bytes exceeds batch limit %d", len(raw), maxBytes)
	}
	gateway.maxDecompressedBytes = maxBytes
	if outcome := ingestBatch(t, gateway, clusterID, snappy.Encode(nil, raw)); outcome != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatalf("ingest result = %v, want OK with batchable markers", outcome)
	}
	gateway.Close()
	mu.Lock()
	defer mu.Unlock()
	markers := 0
	for _, write := range writes {
		if len(write) > maxBytes {
			t.Fatalf("write payload = %d bytes, exceeds limit %d", len(write), maxBytes)
		}
		for _, series := range decodeWriteRequest(t, write) {
			for _, sample := range series.samples {
				if sample.valueBits == staleNaNBits {
					markers++
				}
			}
		}
	}
	if markers != 5 {
		t.Fatalf("stale markers = %d across %d writes, want 5", markers, len(writes))
	}
}

func TestGatewayCloseFlushIsBoundedWhenStorageHangs(t *testing.T) {
	t.Parallel()

	var logBuffer lockedBuffer
	backend := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		select {
		case <-request.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
	}))
	defer backend.Close()
	gateway, err := New(Config{
		WriteURL:         backend.URL + "/api/v1/write",
		WriteTimeout:     100 * time.Millisecond,
		StaleMarkerGrace: time.Hour,
		HTTPClient:       backend.Client(),
	}, slog.New(slog.NewTextHandler(&logBuffer, nil)))
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().UnixMilli()
	if ingestBatch(t, gateway, "cls_a", seriesBatch(t, "cls_a", "up", testStaleNaN, now-1000)) != agentv1.ResultCode_RESULT_CODE_OK {
		t.Fatal("stale ingest failed")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		gateway.Close()
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Close waited past its bound on a hanging storage write")
	}
	if !strings.Contains(logBuffer.String(), "not stored on shutdown") {
		t.Fatalf("shutdown failure was not logged: %s", logBuffer.String())
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (buffer *lockedBuffer) Write(data []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.buf.Write(data)
}

func (buffer *lockedBuffer) String() string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.buf.String()
}
