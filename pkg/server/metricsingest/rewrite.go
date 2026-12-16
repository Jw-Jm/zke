package metricsingest

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"
)

// ScopeLabelPrefix is reserved for YCE. Every label carrying it is removed
// from an incoming batch before the Server writes its own, so a Cluster cannot
// present itself as another one by shipping the label itself.
const ScopeLabelPrefix = "yce_"

// ClusterLabel is the only scope label stored with the samples. Tenant and
// Project are deliberately absent: a Cluster's ownership is a mutable
// relationship in the Server database, and a label written today cannot be
// corrected when that relationship changes.
const ClusterLabel = ScopeLabelPrefix + "cluster_id"

// Prometheus remote write 1.0 field numbers. The format is frozen, so these
// are stable. Everything this code does not need to understand is copied
// through byte for byte instead of being decoded and re-encoded, which keeps
// payload features it has never heard of intact.
const (
	writeRequestTimeSeriesField protowire.Number = 1
	timeSeriesLabelsField       protowire.Number = 1
	timeSeriesSamplesField      protowire.Number = 2
	labelNameField              protowire.Number = 1
	labelValueField             protowire.Number = 2
	sampleValueField            protowire.Number = 1
	sampleTimestampField        protowire.Number = 2
)

// staleNaNBits is the Prometheus staleness marker value. It is carried as a
// sample value in remote write and must survive label rewriting intact unless
// the gateway deliberately defers it.
const staleNaNBits uint64 = 0x7ff0000000000002

var (
	// ErrPayloadInvalid marks a batch the Server refuses on its merits.
	// Replaying it unchanged would fail again, so it must never carry a retry
	// hint back to the collector.
	ErrPayloadInvalid = errors.New("metrics payload is invalid")
	// ErrPayloadTooLarge marks a batch that is well formed but larger than a
	// single batch is allowed to be. Splitting it is the collector's job.
	ErrPayloadTooLarge = errors.New("metrics payload exceeds a configured limit")
)

// Limits bound one batch. They protect the Server and the storage backend from
// a single Cluster, so they are enforced before anything is forwarded.
type Limits struct {
	MaxSeriesPerBatch  int
	MaxSamplesPerBatch int
	MaxLabelsPerSeries int
	MaxLabelNameBytes  int
	MaxLabelValueBytes int
	// Sample timestamps outside this window are rejected. Future samples
	// corrupt range queries and are usually a clock problem; very old samples
	// arrive as backfill the retention window may not even cover.
	MaxSampleAge    time.Duration
	MaxSampleFuture time.Duration
}

type label struct {
	name  string
	value string
}

type batchStats struct {
	series  int
	samples int
	// hashes identify the series this batch carried, so the per-Cluster
	// cardinality budget can be charged without parsing the payload a second
	// time. They are only ever fed to a sketch, never compared for equality
	// across batches, so a collision costs a slightly low estimate and nothing
	// else.
	hashes []uint64
	// normalSeries carries every normal sample timestamp per series so the
	// gateway can match each stale event against the temporal samples around it.
	normalSeries []seriesSamples
	// staleSeries holds each Prometheus staleness marker, already scope-rewritten
	// and ready to be deferred by the gateway.
	staleSeries []deferredStale
}

type seriesSamples struct {
	key          [32]byte
	timestampsMS []int64
}

// staleEncoding holds the immutable compact label bytes shared by every
// staleness marker split out of one TimeSeries. Bodies are serialized per
// bounded flush batch instead of copying the labels into every marker.
type staleEncoding struct {
	labels []byte
}

type deferredStale struct {
	key         [32]byte
	encoding    *staleEncoding
	sample      []byte
	timestampMS int64
}

func (encoding *staleEncoding) bodySize(sample []byte) int {
	return len(encoding.labels) + len(sample)
}

func (encoding *staleEncoding) appendBody(dst []byte, sample []byte) []byte {
	dst = append(dst, encoding.labels...)
	dst = append(dst, sample...)
	return dst
}

// rewriteBatch enforces the limits and replaces the scope identity of every
// series in an uncompressed remote write request.
func rewriteBatch(
	payload []byte,
	scope []label,
	limits Limits,
	now time.Time,
) ([]byte, batchStats, error) {
	var stats batchStats
	rewritten := make([]byte, 0, len(payload)+len(payload)/8)
	rest := payload
	for len(rest) > 0 {
		number, kind, consumed := protowire.ConsumeTag(rest)
		if consumed < 0 {
			return nil, stats, fmt.Errorf("%w: malformed field tag", ErrPayloadInvalid)
		}
		rest = rest[consumed:]
		if number == writeRequestTimeSeriesField && kind == protowire.BytesType {
			series, size := protowire.ConsumeBytes(rest)
			if size < 0 {
				return nil, stats, fmt.Errorf(
					"%w: malformed time series",
					ErrPayloadInvalid,
				)
			}
			rest = rest[size:]
			stats.series++
			if stats.series > limits.MaxSeriesPerBatch {
				return nil, stats, fmt.Errorf(
					"%w: batch carries more than %d series",
					ErrPayloadTooLarge,
					limits.MaxSeriesPerBatch,
				)
			}
			replacement, err := rewriteTimeSeries(series, scope, limits, now, &stats)
			if err != nil {
				return nil, stats, err
			}
			if len(replacement.normal) > 0 {
				rewritten = protowire.AppendTag(rewritten, number, protowire.BytesType)
				rewritten = protowire.AppendBytes(rewritten, replacement.normal)
			}
			if len(replacement.normalTimestampsMS) > 0 {
				stats.normalSeries = append(stats.normalSeries, seriesSamples{
					key:          replacement.key,
					timestampsMS: replacement.normalTimestampsMS,
				})
			}
			for _, stale := range replacement.stales {
				stats.staleSeries = append(stats.staleSeries, deferredStale{
					key:         replacement.key,
					encoding:    stale.encoding,
					sample:      stale.sample,
					timestampMS: stale.timestampMS,
				})
			}
			continue
		}
		if number == writeRequestTimeSeriesField {
			return nil, stats, fmt.Errorf(
				"%w: time series has an unexpected wire type",
				ErrPayloadInvalid,
			)
		}
		size := protowire.ConsumeFieldValue(number, kind, rest)
		if size < 0 {
			return nil, stats, fmt.Errorf("%w: malformed field", ErrPayloadInvalid)
		}
		rewritten = protowire.AppendTag(rewritten, number, kind)
		rewritten = append(rewritten, rest[:size]...)
		rest = rest[size:]
	}
	// A batch with no time series is not an error. Collectors send metric
	// metadata — HELP and TYPE, `WriteRequest.metadata` — in requests of their
	// own, and vmagent does so from its very first scrape. Rejecting those made
	// every other batch look fine while a steady stream of valid ones came back
	// as "the Server rejected this".
	return rewritten, stats, nil
}

type rewrittenSeries struct {
	key                [32]byte
	normal             []byte
	stales             []staleSample
	normalTimestampsMS []int64
}

type staleSample struct {
	encoding    *staleEncoding
	sample      []byte
	timestampMS int64
}

func rewriteTimeSeries(
	series []byte,
	scope []label,
	limits Limits,
	now time.Time,
	stats *batchStats,
) (rewrittenSeries, error) {
	labels := make([]label, 0, 16)
	samples := make([]byte, 0, 256)
	var normalTimestampsMS []int64
	var staleSamples map[int64][]byte
	unknown := make([]byte, 0, 128)
	hasSamples := false
	rest := series
	for len(rest) > 0 {
		number, kind, consumed := protowire.ConsumeTag(rest)
		if consumed < 0 {
			return rewrittenSeries{}, fmt.Errorf("%w: malformed series field tag", ErrPayloadInvalid)
		}
		rest = rest[consumed:]
		switch {
		case number == timeSeriesLabelsField && kind == protowire.BytesType:
			value, size := protowire.ConsumeBytes(rest)
			if size < 0 {
				return rewrittenSeries{}, fmt.Errorf("%w: malformed label", ErrPayloadInvalid)
			}
			rest = rest[size:]
			parsed, err := parseLabel(value, limits)
			if err != nil {
				return rewrittenSeries{}, err
			}
			if strings.HasPrefix(parsed.name, ScopeLabelPrefix) {
				// Dropped, not rejected: a collector may legitimately be
				// scraping something that already uses the prefix, and the
				// Server's own value replaces it either way.
				continue
			}
			if parsed.value == "" {
				// An empty value means the label is absent in Prometheus data
				// model terms; keeping it would only create a second identity
				// for the same series.
				continue
			}
			labels = append(labels, parsed)
		case number == timeSeriesSamplesField && kind == protowire.BytesType:
			value, size := protowire.ConsumeBytes(rest)
			if size < 0 {
				return rewrittenSeries{}, fmt.Errorf("%w: malformed sample", ErrPayloadInvalid)
			}
			rest = rest[size:]
			timestampMS, stale, err := validateSample(value, limits, now)
			if err != nil {
				return rewrittenSeries{}, err
			}
			stats.samples++
			if stats.samples > limits.MaxSamplesPerBatch {
				return rewrittenSeries{}, fmt.Errorf(
					"%w: batch carries more than %d samples",
					ErrPayloadTooLarge,
					limits.MaxSamplesPerBatch,
				)
			}
			encoded := make(
				[]byte,
				0,
				protowire.SizeTag(number)+protowire.SizeBytes(len(value)),
			)
			encoded = protowire.AppendTag(encoded, number, kind)
			encoded = protowire.AppendBytes(encoded, value)
			if stale {
				// Keep every distinct marker: a TimeSeries can contain multiple
				// independent gaps, and each one must be matched against its own
				// adjacent normal samples rather than only the newest marker.
				if staleSamples == nil {
					staleSamples = make(map[int64][]byte)
				}
				if _, exists := staleSamples[timestampMS]; !exists {
					staleSamples[timestampMS] = encoded
				}
			} else {
				hasSamples = true
				samples = append(samples, encoded...)
				normalTimestampsMS = append(normalTimestampsMS, timestampMS)
			}
		case number == timeSeriesLabelsField:
			// A label field that is not a length-delimited message cannot be
			// decoded, and copying it through would let an undecodable label
			// past the scope rewrite.
			return rewrittenSeries{}, fmt.Errorf("%w: label has an unexpected wire type", ErrPayloadInvalid)
		default:
			size := protowire.ConsumeFieldValue(number, kind, rest)
			if size < 0 {
				return rewrittenSeries{}, fmt.Errorf("%w: malformed series field", ErrPayloadInvalid)
			}
			unknown = protowire.AppendTag(unknown, number, kind)
			unknown = append(unknown, rest[:size]...)
			rest = rest[size:]
		}
	}
	labels = append(labels, scope...)
	if len(labels) > limits.MaxLabelsPerSeries {
		return rewrittenSeries{}, fmt.Errorf(
			"%w: series carries more than %d labels",
			ErrPayloadTooLarge,
			limits.MaxLabelsPerSeries,
		)
	}
	// Remote write requires labels sorted by name. The scope label cannot
	// simply be appended: "yce_" sorts before label names starting with "zk"
	// and after everything else, so its position depends on the payload.
	slices.SortFunc(labels, func(first, second label) int {
		return strings.Compare(first.name, second.name)
	})
	named := false
	for index, current := range labels {
		if index > 0 && labels[index-1].name == current.name {
			return rewrittenSeries{}, fmt.Errorf(
				"%w: series repeats label %q",
				ErrPayloadInvalid,
				current.name,
			)
		}
		if current.name == "__name__" {
			named = true
		}
	}
	if !named {
		return rewrittenSeries{}, fmt.Errorf("%w: series has no metric name", ErrPayloadInvalid)
	}
	stats.hashes = append(stats.hashes, hashLabels(labels))

	// Allocate only the label encoding's real size: a TimeSeries may carry a
	// large normal-sample payload, and an oversized backing array retained by
	// the shared stale encoding would escape the tracker's byte budget.
	labelSize := 0
	for _, current := range labels {
		messageSize := protowire.SizeTag(labelNameField) +
			protowire.SizeBytes(len(current.name)) +
			protowire.SizeTag(labelValueField) +
			protowire.SizeBytes(len(current.value))
		labelSize += protowire.SizeTag(timeSeriesLabelsField) +
			protowire.SizeBytes(messageSize)
	}
	labelBytes := make([]byte, 0, labelSize)
	for _, current := range labels {
		encoded := protowire.AppendTag(nil, labelNameField, protowire.BytesType)
		encoded = protowire.AppendString(encoded, current.name)
		encoded = protowire.AppendTag(encoded, labelValueField, protowire.BytesType)
		encoded = protowire.AppendString(encoded, current.value)
		labelBytes = protowire.AppendTag(
			labelBytes,
			timeSeriesLabelsField,
			protowire.BytesType,
		)
		labelBytes = protowire.AppendBytes(labelBytes, encoded)
	}
	key := sha256.Sum256(labelBytes)

	result := rewrittenSeries{key: key}
	// Unknown extension fields are decoupled from the staleness-marker
	// lifecycle: they travel once with the normal part, even when it carries no
	// samples, so cancelling every marker or never having one cannot drop them.
	if hasSamples || len(unknown) > 0 {
		normal := make([]byte, 0, len(labelBytes)+len(samples)+len(unknown))
		normal = append(normal, labelBytes...)
		normal = append(normal, samples...)
		normal = append(normal, unknown...)
		result.normal = normal
		result.normalTimestampsMS = normalTimestampsMS
	}
	if len(staleSamples) > 0 {
		timestamps := make([]int64, 0, len(staleSamples))
		for timestampMS := range staleSamples {
			timestamps = append(timestamps, timestampMS)
		}
		slices.Sort(timestamps)
		encoding := &staleEncoding{labels: labelBytes}
		result.stales = make([]staleSample, 0, len(timestamps))
		for _, timestampMS := range timestamps {
			result.stales = append(result.stales, staleSample{
				encoding:    encoding,
				sample:      staleSamples[timestampMS],
				timestampMS: timestampMS,
			})
		}
	}
	return result, nil
}

// hashLabels identifies a series by its whole label set. The labels are already
// sorted and deduplicated here, so the same series always hashes the same way
// regardless of the order the collector sent its labels in. Separators are
// bytes that cannot occur in a label name and are rejected in a value, so
// {a="b",c="d"} and {ab="", cd=""} cannot collide by construction.
func hashLabels(labels []label) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	hash := uint64(offset64)
	write := func(value string) {
		for index := range len(value) {
			hash ^= uint64(value[index])
			hash *= prime64
		}
	}
	for _, current := range labels {
		write(current.name)
		hash ^= 0xff
		hash *= prime64
		write(current.value)
		hash ^= 0xfe
		hash *= prime64
	}
	return hash
}

func parseLabel(encoded []byte, limits Limits) (label, error) {
	var parsed label
	rest := encoded
	for len(rest) > 0 {
		number, kind, consumed := protowire.ConsumeTag(rest)
		if consumed < 0 {
			return label{}, fmt.Errorf("%w: malformed label field", ErrPayloadInvalid)
		}
		rest = rest[consumed:]
		if kind == protowire.BytesType &&
			(number == labelNameField || number == labelValueField) {
			value, size := protowire.ConsumeBytes(rest)
			if size < 0 {
				return label{}, fmt.Errorf("%w: malformed label value", ErrPayloadInvalid)
			}
			rest = rest[size:]
			if number == labelNameField {
				parsed.name = string(value)
			} else {
				parsed.value = string(value)
			}
			continue
		}
		size := protowire.ConsumeFieldValue(number, kind, rest)
		if size < 0 {
			return label{}, fmt.Errorf("%w: malformed label field", ErrPayloadInvalid)
		}
		rest = rest[size:]
	}
	if !validLabelName(parsed.name) {
		return label{}, fmt.Errorf("%w: invalid label name", ErrPayloadInvalid)
	}
	if len(parsed.name) > limits.MaxLabelNameBytes {
		return label{}, fmt.Errorf(
			"%w: label name exceeds %d bytes",
			ErrPayloadTooLarge,
			limits.MaxLabelNameBytes,
		)
	}
	if len(parsed.value) > limits.MaxLabelValueBytes {
		return label{}, fmt.Errorf(
			"%w: label value exceeds %d bytes",
			ErrPayloadTooLarge,
			limits.MaxLabelValueBytes,
		)
	}
	if !utf8.ValidString(parsed.value) {
		return label{}, fmt.Errorf("%w: label value is not valid UTF-8", ErrPayloadInvalid)
	}
	return parsed, nil
}

func validLabelName(name string) bool {
	if name == "" {
		return false
	}
	for index := range len(name) {
		character := name[index]
		switch {
		case character >= 'a' && character <= 'z',
			character >= 'A' && character <= 'Z',
			character == '_':
		case character >= '0' && character <= '9':
			if index == 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func validateSample(encoded []byte, limits Limits, now time.Time) (int64, bool, error) {
	var timestamp int64
	found := false
	stale := false
	rest := encoded
	for len(rest) > 0 {
		number, kind, consumed := protowire.ConsumeTag(rest)
		if consumed < 0 {
			return 0, false, fmt.Errorf("%w: malformed sample field", ErrPayloadInvalid)
		}
		rest = rest[consumed:]
		if number == sampleValueField && kind == protowire.Fixed64Type {
			value, size := protowire.ConsumeFixed64(rest)
			if size < 0 {
				return 0, false, fmt.Errorf("%w: malformed sample value", ErrPayloadInvalid)
			}
			rest = rest[size:]
			stale = value == staleNaNBits
			continue
		}
		if number == sampleTimestampField && kind == protowire.VarintType {
			value, size := protowire.ConsumeVarint(rest)
			if size < 0 {
				return 0, false, fmt.Errorf("%w: malformed sample timestamp", ErrPayloadInvalid)
			}
			rest = rest[size:]
			timestamp = int64(value)
			found = true
			continue
		}
		size := protowire.ConsumeFieldValue(number, kind, rest)
		if size < 0 {
			return 0, false, fmt.Errorf("%w: malformed sample field", ErrPayloadInvalid)
		}
		rest = rest[size:]
	}
	if !found || timestamp <= 0 {
		return 0, false, fmt.Errorf("%w: sample has no timestamp", ErrPayloadInvalid)
	}
	sampledAt := time.UnixMilli(timestamp)
	if sampledAt.After(now.Add(limits.MaxSampleFuture)) {
		return 0, false, fmt.Errorf("%w: sample timestamp is in the future", ErrPayloadInvalid)
	}
	if sampledAt.Before(now.Add(-limits.MaxSampleAge)) {
		return 0, false, fmt.Errorf("%w: sample timestamp is too old", ErrPayloadInvalid)
	}
	return timestamp, stale, nil
}
