package metricsingest

import (
	"container/heap"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/golang/snappy"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	// A collector restart after a scrape-interval change schedules its first
	// scrape within the configured alignment boundary (250ms in rendered
	// config), then needs at most the default scrape timeout to produce a
	// sample. This grace covers that window plus a small network/queue margin
	// while still bounding how long a genuinely deleted target can look alive.
	DefaultStaleMarkerGrace       = 15 * time.Second
	DefaultMaxDeferredStaleSeries = 50_000
	DefaultMaxDeferredStaleBytes  = 32 * 1024 * 1024
	DefaultMaxRecentSamples       = 100_000
	// DefaultMaxStaleFlushAttempts and DefaultStaleFlushRetryDelay bound how
	// long a failed due flush is retried. The retry delay is clamped to grace
	// so short-window tests stay fast while production stays at one second.
	DefaultMaxStaleFlushAttempts = 3
	DefaultStaleFlushRetryDelay  = time.Second
	DefaultCloseFlushTimeout     = 10 * time.Second
	// minStaleReplacementWindow keeps short-grace tests able to cancel a
	// reload marker; production's grace is already larger.
	minStaleReplacementWindow = 2 * time.Second
)

type recentInterval struct {
	startMS   int64
	endMS     int64
	expiresAt time.Time
}

type timestampInterval struct {
	startMS int64
	endMS   int64
}

type staleEventKey struct {
	seriesKey   [32]byte
	timestampMS int64
}

type pendingStale struct {
	eventKey  staleEventKey
	stale     deferredStale
	clusterID string
	deadline  time.Time
	attempts  int
	index     int
}

func staleMarkerWireSize(bodySize int) int {
	return protowire.SizeTag(writeRequestTimeSeriesField) +
		protowire.SizeBytes(bodySize)
}

func (entry *pendingStale) bodySize() int {
	return entry.stale.encoding.bodySize(entry.stale.sample)
}

func (entry *pendingStale) appendBody(dst []byte) []byte {
	return entry.stale.encoding.appendBody(dst, entry.stale.sample)
}

type staleHeap []*pendingStale

func (h staleHeap) Len() int           { return len(h) }
func (h staleHeap) Less(i, j int) bool { return h[i].deadline.Before(h[j].deadline) }
func (h staleHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}
func (h *staleHeap) Push(value any) {
	entry := value.(*pendingStale)
	entry.index = len(*h)
	*h = append(*h, entry)
}
func (h *staleHeap) Pop() any {
	old := *h
	last := old[len(old)-1]
	old[len(old)-1] = nil
	last.index = -1
	*h = old[:len(old)-1]
	return last
}

type enqueueResult int

const (
	staleBuffered enqueueResult = iota
	staleIgnoredOlder
	staleOverflow
)

// staleTracker holds Prometheus staleness markers for a short bounded window.
// vmagent restarts a scrape worker whenever its scrape_interval changes and
// emits staleness markers for everything the old worker scraped, while the new
// worker waits before its first scrape. Writing those markers immediately
// makes healthy series look absent for that reschedule window. A marker is
// released with its original timestamp only if no newer real sample replaces
// it before the deadline, so real target and series loss still becomes a gap.
type staleTracker struct {
	grace            time.Duration
	maxSeries        int
	maxBytes         int
	maxRecent        int
	recentTTL        time.Duration
	maxFlushAttempts int
	flushRetryDelay  time.Duration
	now              func() time.Time

	mu          sync.Mutex
	pending     map[staleEventKey]*pendingStale
	bySeries    map[[32]byte]map[int64]*pendingStale
	encodings   map[*staleEncoding]int
	heap        staleHeap
	bytes       int
	recent      map[[32]byte][]recentInterval
	recentCount int
	closed      bool

	ctx       context.Context
	cancel    context.CancelFunc
	wake      chan struct{}
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func newStaleTracker(grace time.Duration, maxSeries, maxBytes, maxRecent int) *staleTracker {
	if grace <= 0 {
		grace = DefaultStaleMarkerGrace
	}
	if maxSeries <= 0 {
		maxSeries = DefaultMaxDeferredStaleSeries
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDeferredStaleBytes
	}
	if maxRecent <= 0 {
		maxRecent = DefaultMaxRecentSamples
	}
	recentTTL := 2 * grace
	if recentTTL < time.Second {
		recentTTL = time.Second
	}
	retryDelay := min(DefaultStaleFlushRetryDelay, grace)
	if retryDelay <= 0 {
		retryDelay = time.Millisecond
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &staleTracker{
		grace:            grace,
		maxSeries:        maxSeries,
		maxBytes:         maxBytes,
		maxRecent:        maxRecent,
		recentTTL:        recentTTL,
		maxFlushAttempts: DefaultMaxStaleFlushAttempts,
		flushRetryDelay:  retryDelay,
		now:              time.Now,
		pending:          make(map[staleEventKey]*pendingStale),
		bySeries:         make(map[[32]byte]map[int64]*pendingStale),
		encodings:        make(map[*staleEncoding]int),
		recent:           make(map[[32]byte][]recentInterval),
		ctx:              ctx,
		cancel:           cancel,
		wake:             make(chan struct{}, 1),
		stop:             make(chan struct{}),
		done:             make(chan struct{}),
	}
}

func (tracker *staleTracker) replacementWindowMS() int64 {
	window := tracker.grace
	if window < minStaleReplacementWindow {
		window = minStaleReplacementWindow
	}
	return window.Milliseconds()
}

// coverageIntervals returns the sorted disjoint event-time ranges of stale
// timestamps that a set of normal samples replaces. A normal sample at N
// replaces a marker at S when S <= N <= S+window, so it covers [N-window, N].
func coverageIntervals(timestampsMS []int64, windowMS int64) []timestampInterval {
	if len(timestampsMS) == 0 {
		return nil
	}
	sorted := timestampsMS
	if len(timestampsMS) > 1 {
		sorted = slices.Clone(timestampsMS)
		slices.Sort(sorted)
	}
	intervals := make([]timestampInterval, 0, len(sorted))
	for index, timestampMS := range sorted {
		if index > 0 && timestampMS == sorted[index-1] {
			continue
		}
		startMS := timestampMS - windowMS
		if last := len(intervals) - 1; last >= 0 && startMS <= intervals[last].endMS {
			if timestampMS > intervals[last].endMS {
				intervals[last].endMS = timestampMS
			}
			continue
		}
		intervals = append(intervals, timestampInterval{startMS: startMS, endMS: timestampMS})
	}
	return intervals
}

func intervalContains(intervals []timestampInterval, timestampMS int64) bool {
	index := sort.Search(len(intervals), func(i int) bool {
		return intervals[i].endMS >= timestampMS
	})
	return index < len(intervals) && intervals[index].startMS <= timestampMS
}

func activeRecentContains(intervals []recentInterval, timestampMS int64, now time.Time) bool {
	index := sort.Search(len(intervals), func(i int) bool {
		return intervals[i].endMS >= timestampMS
	})
	return index < len(intervals) &&
		intervals[index].startMS <= timestampMS &&
		!intervals[index].expiresAt.Before(now)
}

func mergeRecentIntervals(
	existing []recentInterval,
	added []recentInterval,
	now time.Time,
) []recentInterval {
	result := make([]recentInterval, 0, len(existing)+len(added))
	first, second := 0, 0
	for first < len(existing) || second < len(added) {
		if first < len(existing) && existing[first].expiresAt.Before(now) {
			first++
			continue
		}
		var current recentInterval
		switch {
		case first >= len(existing):
			current = added[second]
			second++
		case second >= len(added):
			current = existing[first]
			first++
		case existing[first].startMS <= added[second].startMS:
			current = existing[first]
			first++
		default:
			current = added[second]
			second++
		}
		if last := len(result) - 1; last >= 0 && current.startMS <= result[last].endMS {
			if current.endMS > result[last].endMS {
				result[last].endMS = current.endMS
			}
			if current.expiresAt.After(result[last].expiresAt) {
				result[last].expiresAt = current.expiresAt
			}
			continue
		}
		result = append(result, current)
	}
	return result
}

func (tracker *staleTracker) enqueue(entry *pendingStale) enqueueResult {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.closed {
		return staleOverflow
	}
	now := tracker.now()
	if _, ok := tracker.pending[entry.eventKey]; ok {
		// A retried identical marker must not reset its first deadline.
		return staleIgnoredOlder
	}
	if recent, ok := tracker.recent[entry.eventKey.seriesKey]; ok &&
		activeRecentContains(recent, entry.eventKey.timestampMS, now) {
		return staleIgnoredOlder
	}
	addedBytes := len(entry.stale.sample)
	if tracker.encodings[entry.stale.encoding] == 0 {
		addedBytes += len(entry.stale.encoding.labels)
	}
	if len(tracker.pending) >= tracker.maxSeries ||
		tracker.bytes+addedBytes > tracker.maxBytes {
		return staleOverflow
	}
	entry.deadline = now.Add(tracker.grace)
	entry.attempts = 0
	entry.index = -1
	tracker.pending[entry.eventKey] = entry
	events := tracker.bySeries[entry.eventKey.seriesKey]
	if events == nil {
		events = make(map[int64]*pendingStale)
		tracker.bySeries[entry.eventKey.seriesKey] = events
	}
	events[entry.eventKey.timestampMS] = entry
	tracker.bytes += addedBytes
	tracker.encodings[entry.stale.encoding]++
	heap.Push(&tracker.heap, entry)
	select {
	case tracker.wake <- struct{}{}:
	default:
	}
	return staleBuffered
}

// observeSamples records real samples that have been stored, cancelling every
// buffered stale event those samples supersede and updating a bounded recent
// coverage cache so a stale marker arriving later out of order on another
// remote-write queue is dropped instead of written behind a newer sample.
func (tracker *staleTracker) observeSamples(samples []seriesSamples) {
	if len(samples) == 0 {
		return
	}
	now := tracker.now()
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	windowMS := tracker.replacementWindowMS()
	// A batch can split the same series across many TimeSeries messages. Merge
	// them once per key so observeSamples scans the pending events and recent
	// intervals for that series once instead of once per chunk.
	grouped := make(map[[32]byte][]int64, len(samples))
	for _, sample := range samples {
		if len(sample.timestampsMS) == 0 {
			continue
		}
		grouped[sample.key] = append(grouped[sample.key], sample.timestampsMS...)
	}
	for key, timestampsMS := range grouped {
		coverage := coverageIntervals(timestampsMS, windowMS)
		if events := tracker.bySeries[key]; len(events) > 0 {
			var cancelled []*pendingStale
			for timestampMS, entry := range events {
				if intervalContains(coverage, timestampMS) {
					cancelled = append(cancelled, entry)
				}
			}
			for _, entry := range cancelled {
				tracker.removeLocked(entry)
			}
		}
		expiry := now.Add(tracker.recentTTL)
		added := make([]recentInterval, len(coverage))
		for index, interval := range coverage {
			added[index] = recentInterval{
				startMS:   interval.startMS,
				endMS:     interval.endMS,
				expiresAt: expiry,
			}
		}
		existing := tracker.recent[key]
		merged := mergeRecentIntervals(existing, added, now)
		tracker.recentCount += len(merged) - len(existing)
		if len(merged) == 0 {
			delete(tracker.recent, key)
		} else {
			tracker.recent[key] = merged
		}
		tracker.trimRecentLocked(key)
	}
}

func (tracker *staleTracker) trimRecentLocked(keepKey [32]byte) {
	for tracker.recentCount > tracker.maxRecent && len(tracker.recent) > 0 {
		evicted := false
		for key, intervals := range tracker.recent {
			if key == keepKey {
				continue
			}
			delete(tracker.recent, key)
			tracker.recentCount -= len(intervals)
			evicted = true
			break
		}
		if evicted {
			continue
		}
		intervals, ok := tracker.recent[keepKey]
		if !ok {
			return
		}
		excess := tracker.recentCount - tracker.maxRecent
		if excess >= len(intervals) {
			delete(tracker.recent, keepKey)
			tracker.recentCount -= len(intervals)
		} else {
			tracker.recent[keepKey] = intervals[excess:]
			tracker.recentCount -= excess
		}
		return
	}
}

func (tracker *staleTracker) pruneRecent() {
	now := tracker.now()
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	for key, intervals := range tracker.recent {
		kept := intervals[:0]
		for _, interval := range intervals {
			if !interval.expiresAt.Before(now) {
				kept = append(kept, interval)
			}
		}
		tracker.recentCount -= len(intervals) - len(kept)
		if len(kept) == 0 {
			delete(tracker.recent, key)
		} else {
			tracker.recent[key] = kept
		}
	}
}

func (tracker *staleTracker) removeLocked(entry *pendingStale) {
	if current, ok := tracker.pending[entry.eventKey]; !ok || current != entry {
		return
	}
	delete(tracker.pending, entry.eventKey)
	tracker.bytes -= len(entry.stale.sample)
	if references := tracker.encodings[entry.stale.encoding] - 1; references <= 0 {
		delete(tracker.encodings, entry.stale.encoding)
		tracker.bytes -= len(entry.stale.encoding.labels)
	} else {
		tracker.encodings[entry.stale.encoding] = references
	}
	if entry.index >= 0 && entry.index < len(tracker.heap) &&
		tracker.heap[entry.index] == entry {
		heap.Remove(&tracker.heap, entry.index)
	}
	if events := tracker.bySeries[entry.eventKey.seriesKey]; events != nil {
		if current, ok := events[entry.eventKey.timestampMS]; ok && current == entry {
			delete(events, entry.eventKey.timestampMS)
			if len(events) == 0 {
				delete(tracker.bySeries, entry.eventKey.seriesKey)
			}
		}
	}
}

// popDue removes heap entries whose deadline has passed. They stay in pending
// until the flusher re-checks them under the owning Cluster lock, so a sample
// arriving concurrently can still cancel the marker before it is written.
func (tracker *staleTracker) popDue(now time.Time) []*pendingStale {
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	var due []*pendingStale
	for len(tracker.heap) > 0 && !tracker.heap[0].deadline.After(now) {
		entry := heap.Pop(&tracker.heap).(*pendingStale)
		if current, ok := tracker.pending[entry.eventKey]; ok && current == entry {
			due = append(due, entry)
		}
	}
	return due
}

func (tracker *staleTracker) run(gateway *Gateway) {
	defer close(tracker.done)
	var timer *time.Timer
	pruneInterval := tracker.grace
	if pruneInterval < time.Minute {
		pruneInterval = time.Minute
	}
	pruneTicker := time.NewTicker(pruneInterval)
	defer pruneTicker.Stop()
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		tracker.mu.Lock()
		if tracker.closed {
			tracker.mu.Unlock()
			return
		}
		wait := time.Duration(-1)
		if len(tracker.heap) > 0 {
			wait = tracker.heap[0].deadline.Sub(tracker.now())
			if wait < 0 {
				wait = 0
			}
		}
		tracker.mu.Unlock()

		var timerCh <-chan time.Time
		if wait >= 0 {
			if timer == nil {
				timer = time.NewTimer(wait)
			} else {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(wait)
			}
			timerCh = timer.C
		}
		select {
		case <-tracker.stop:
			return
		case <-tracker.wake:
		case <-timerCh:
			gateway.flushDueStale()
		case <-pruneTicker.C:
			tracker.pruneRecent()
		}
	}
}

func (tracker *staleTracker) close(gateway *Gateway) {
	tracker.closeOnce.Do(func() {
		tracker.mu.Lock()
		tracker.closed = true
		close(tracker.stop)
		tracker.mu.Unlock()
		tracker.cancel()
		<-tracker.done

		tracker.mu.Lock()
		remaining := make([]*pendingStale, 0, len(tracker.pending))
		for _, entry := range tracker.pending {
			remaining = append(remaining, entry)
		}
		tracker.recent = make(map[[32]byte][]recentInterval)
		tracker.recentCount = 0
		tracker.mu.Unlock()
		timeout := gateway.writeTimeout
		if timeout <= 0 || timeout > DefaultCloseFlushTimeout {
			timeout = DefaultCloseFlushTimeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		gateway.flushPendingStale(ctx, remaining)
	})
}

func (gateway *Gateway) flushDueStale() {
	due := gateway.stale.popDue(gateway.stale.now())
	if len(due) == 0 {
		return
	}
	groups := make(map[string][]*pendingStale)
	for _, entry := range due {
		groups[entry.clusterID] = append(groups[entry.clusterID], entry)
	}
	ctx := gateway.stale.ctx
	for clusterID, entries := range groups {
		lock := gateway.clusterLock(clusterID)
		lock.Lock()
		gateway.stale.mu.Lock()
		valid := entries[:0]
		for _, entry := range entries {
			if current, ok := gateway.stale.pending[entry.eventKey]; ok && current == entry {
				valid = append(valid, entry)
			}
		}
		gateway.stale.mu.Unlock()
		if len(valid) == 0 {
			lock.Unlock()
			continue
		}
		stored, err := gateway.flushStaleEntriesLocked(ctx, valid)
		now := gateway.stale.now()
		var dropped []*pendingStale
		gateway.stale.mu.Lock()
		for index, entry := range valid {
			if index < stored {
				gateway.stale.removeLocked(entry)
				continue
			}
			if err == nil {
				continue
			}
			current, ok := gateway.stale.pending[entry.eventKey]
			if !ok || current != entry {
				continue
			}
			if gateway.stale.closed || ctx.Err() != nil {
				// Close will flush the remaining snapshot with its own bound.
				continue
			}
			entry.attempts++
			if entry.attempts >= gateway.stale.maxFlushAttempts {
				gateway.stale.removeLocked(entry)
				dropped = append(dropped, entry)
				continue
			}
			entry.deadline = now.Add(gateway.stale.flushRetryDelay * time.Duration(entry.attempts))
			heap.Push(&gateway.stale.heap, entry)
		}
		gateway.stale.mu.Unlock()
		if err != nil {
			gateway.logger.Warn(
				"deferred stale markers were not stored",
				slog.String("cluster_id", clusterID),
				slog.Int("series", len(valid)-stored),
				slog.String("error", err.Error()),
			)
			if len(dropped) > 0 {
				gateway.logger.Error(
					"deferred stale markers dropped after retries",
					slog.String("cluster_id", clusterID),
					slog.Int("series", len(dropped)),
					slog.Int("attempts", gateway.stale.maxFlushAttempts),
					slog.String("error", err.Error()),
				)
			}
		}
		lock.Unlock()
	}
}

// flushPendingStale writes buffered entries on shutdown, re-checking under each
// Cluster lock that a concurrently arriving real sample did not cancel them
// after the snapshot was taken.
func (gateway *Gateway) flushPendingStale(
	ctx context.Context,
	entries []*pendingStale,
) {
	if len(entries) == 0 {
		return
	}
	groups := make(map[string][]*pendingStale)
	for _, entry := range entries {
		groups[entry.clusterID] = append(groups[entry.clusterID], entry)
	}
	for clusterID, group := range groups {
		lock := gateway.clusterLock(clusterID)
		lock.Lock()
		gateway.stale.mu.Lock()
		valid := group[:0]
		for _, entry := range group {
			current, ok := gateway.stale.pending[entry.eventKey]
			if !ok || current != entry {
				continue
			}
			gateway.stale.removeLocked(entry)
			valid = append(valid, entry)
		}
		gateway.stale.mu.Unlock()
		if len(valid) == 0 {
			lock.Unlock()
			continue
		}
		if stored, err := gateway.flushStaleEntriesLocked(ctx, valid); err != nil {
			gateway.logger.Error(
				"deferred stale markers were not stored on shutdown",
				slog.String("cluster_id", clusterID),
				slog.Int("series", len(valid)-stored),
				slog.String("error", err.Error()),
			)
		}
		lock.Unlock()
	}
}

// flushStaleEntriesLocked stores entries in bounded batches and returns how
// many leading entries reached storage. The caller keeps ownership of the
// Cluster lock across the whole attempt so a newer sample cannot overtake a
// marker that is being released.
func (gateway *Gateway) flushStaleEntriesLocked(
	ctx context.Context,
	entries []*pendingStale,
) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}
	limit := gateway.limits.MaxSeriesPerBatch
	if limit <= 0 {
		limit = DefaultMaxSeriesPerBatch
	}
	maxBytes := gateway.maxDecompressedBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDecompressedBytes
	}
	// Validate every entry before forwarding anything: an individually
	// oversized marker must be rejected with the existing size error rather
	// than sent partially or looping on an empty batch.
	sizes := make([]int, len(entries))
	for index, entry := range entries {
		entrySize := staleMarkerWireSize(entry.bodySize())
		if entrySize > maxBytes {
			return 0, fmt.Errorf(
				"%w: deferred stale marker exceeds %d bytes",
				ErrPayloadTooLarge,
				maxBytes,
			)
		}
		sizes[index] = entrySize
	}
	for start := 0; start < len(entries); {
		end := start
		size := 0
		var payload []byte
		for end < len(entries) && end-start < limit {
			entry := entries[end]
			entrySize := sizes[end]
			if size+entrySize > maxBytes {
				break
			}
			bodySize := entry.bodySize()
			payload = protowire.AppendTag(
				payload,
				writeRequestTimeSeriesField,
				protowire.BytesType,
			)
			payload = protowire.AppendVarint(payload, uint64(bodySize))
			payload = entry.appendBody(payload)
			size += entrySize
			end++
		}
		if err := gateway.forward(ctx, snappy.Encode(nil, payload)); err != nil {
			return start, err
		}
		start = end
	}
	return len(entries), nil
}
