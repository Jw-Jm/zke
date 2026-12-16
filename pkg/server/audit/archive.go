package audit

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"yce/pkg/server/store"
)

// ArchiveStore is the persistence the archiver needs. Delivery is per event:
// the archive does not advance an ordering watermark, because a watermark
// cannot prove that every event before it was actually written.
type ArchiveStore interface {
	GetAuditArchiveState(ctx context.Context) (store.AuditArchiveState, error)
	TryAcquireAuditArchiveLock(ctx context.Context) (*store.AuditArchiveLock, bool, error)
	ListUndeliveredAuditBatch(ctx context.Context, limit int) ([]store.AuditRecord, error)
	ListAuditArchiveSegments(ctx context.Context) ([]store.AuditArchiveSegment, error)
	RecordAuditArchiveSegment(
		ctx context.Context,
		segment store.AuditArchiveSegment,
		eventIDs []string,
		now time.Time,
	) error
	AdoptAuditArchiveSegment(
		ctx context.Context,
		segment store.AuditArchiveSegment,
		eventIDs []string,
		now time.Time,
	) error
	MarkAuditArchiveFailure(ctx context.Context, message string, now time.Time) error
	ClearAuditArchiveFailure(ctx context.Context, now time.Time) error
	MarkAuditArchiveHeartbeat(ctx context.Context, now time.Time) error
	MarkAuditArchiveIntegrity(ctx context.Context, ok bool, message string, now time.Time) error
	MarkAuditArchiveSegmentIntegrity(
		ctx context.Context,
		segment string,
		status string,
		now time.Time,
	) error
}

const (
	defaultArchiveBatch = 500
	maxSegmentBytes     = 64 << 20
)

// ArchiveConfig names where segments go and, for archive segment
// authentication, a key derived from the master key rather than the key
// itself. A nil directory disables archiving; the status API says so instead of
// reporting an empty success.
type ArchiveConfig struct {
	Directory string
	BatchSize int
	// HMACKeys holds the current archive key and, while the master key is being
	// rotated, the previous one. Segments are written with the first and
	// verified against any of them, so rotation does not turn an intact archive
	// into a failure report.
	HMACKeys [][]byte
	Now      func() time.Time
}

type Archiver struct {
	store  ArchiveStore
	config ArchiveConfig
	logger *slog.Logger
}

func NewArchiver(
	archiveStore ArchiveStore,
	config ArchiveConfig,
	logger *slog.Logger,
) (*Archiver, error) {
	if config.BatchSize <= 0 {
		config.BatchSize = defaultArchiveBatch
	}
	if config.Now == nil {
		config.Now = func() time.Time { return time.Now().UTC() }
	}
	if strings.TrimSpace(config.Directory) != "" {
		if err := os.MkdirAll(config.Directory, 0o700); err != nil {
			return nil, fmt.Errorf("create audit archive directory: %w", err)
		}
		if err := os.Chmod(config.Directory, 0o700); err != nil {
			return nil, fmt.Errorf("secure audit archive directory: %w", err)
		}
	}
	return &Archiver{store: archiveStore, config: config, logger: logger}, nil
}

func (archiver *Archiver) Enabled() bool {
	return archiver != nil && strings.TrimSpace(archiver.config.Directory) != ""
}

type ArchiveResult struct {
	Segment     string
	EventCount  int
	Skipped     bool
	SkippedBusy bool
}

// ArchiveOnce reconciles the directory with the delivery ledger, then writes at
// most one segment. A busy lock is not an error: another Server process is
// already delivering the same stream.
func (archiver *Archiver) ArchiveOnce(ctx context.Context) (ArchiveResult, error) {
	if !archiver.Enabled() {
		return ArchiveResult{Skipped: true}, nil
	}
	lock, acquired, err := archiver.store.TryAcquireAuditArchiveLock(ctx)
	if err != nil {
		return ArchiveResult{}, err
	}
	if !acquired {
		return ArchiveResult{SkippedBusy: true}, nil
	}
	defer func() {
		unlockContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = lock.Close(unlockContext)
	}()

	if err := archiver.store.MarkAuditArchiveHeartbeat(ctx, archiver.config.Now()); err != nil {
		archiver.recordFailure(ctx, err)
		return ArchiveResult{}, err
	}
	if err := archiver.reconcile(ctx); err != nil {
		archiver.recordFailure(ctx, err)
		return ArchiveResult{}, err
	}
	if err := archiver.store.ClearAuditArchiveFailure(ctx, archiver.config.Now()); err != nil {
		archiver.recordFailure(ctx, err)
		return ArchiveResult{}, err
	}

	records, err := archiver.store.ListUndeliveredAuditBatch(
		ctx,
		archiver.config.BatchSize,
	)
	if err != nil {
		archiver.recordFailure(ctx, err)
		return ArchiveResult{}, err
	}
	if len(records) == 0 {
		return ArchiveResult{}, nil
	}

	segment, contents, record, err := buildArchiveSegment(
		records,
		archiver.config.HMACKeys,
	)
	if err != nil {
		archiver.recordFailure(ctx, err)
		return ArchiveResult{}, err
	}
	if err := writeSegment(archiver.config.Directory, segment, contents); err != nil {
		archiver.recordFailure(ctx, err)
		return ArchiveResult{}, err
	}
	eventIDs := make([]string, 0, len(records))
	for _, item := range records {
		eventIDs = append(eventIDs, item.ID)
	}
	if err := archiver.store.RecordAuditArchiveSegment(
		ctx,
		record,
		eventIDs,
		archiver.config.Now(),
	); err != nil {
		archiver.recordFailure(ctx, err)
		return ArchiveResult{}, err
	}
	return ArchiveResult{Segment: segment, EventCount: len(records)}, nil
}

// reconcile adopts a segment file left behind by a crash between the durable
// rename and the delivery commit, and reports a registered file that has gone
// missing. The content of a file that is already registered is checked by
// CheckIntegrity (the retention gate) and by the explicit verification path;
// re-reading every segment on each archive write would turn a large archive into
// continuous I/O.
func (archiver *Archiver) reconcile(ctx context.Context) error {
	segments, err := archiver.store.ListAuditArchiveSegments(ctx)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(archiver.config.Directory)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("list audit archive segments: %w", err)
	}
	present := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ndjson") {
			continue
		}
		present[entry.Name()] = true
	}

	registered := make(map[string]store.AuditArchiveSegment, len(segments))
	for _, segment := range segments {
		registered[segment.Segment] = segment
	}

	names := make([]string, 0, len(present))
	for name := range present {
		if _, exists := registered[name]; !exists {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if err := archiver.adopt(ctx, name); err != nil {
			_ = archiver.store.MarkAuditArchiveIntegrity(
				ctx, false, err.Error(), archiver.config.Now(),
			)
			return err
		}
	}

	var missing []string
	for _, segment := range segments {
		if present[segment.Segment] {
			continue
		}
		missing = append(missing, segment.Segment)
		_ = archiver.store.MarkAuditArchiveSegmentIntegrity(
			ctx, segment.Segment, "missing", archiver.config.Now(),
		)
	}
	if len(missing) > 0 {
		message := "archive segments are missing: " + strings.Join(missing, ", ")
		_ = archiver.store.MarkAuditArchiveIntegrity(
			ctx, false, message, archiver.config.Now(),
		)
		if archiver.logger != nil {
			archiver.logger.Error(
				"audit archive integrity is broken",
				slog.String("error", message),
			)
		}
		return nil
	}

	for _, segment := range segments {
		if segment.IntegrityStatus == "corrupt" {
			message := "archive segment is corrupt: " + segment.Segment
			_ = archiver.store.MarkAuditArchiveIntegrity(
				ctx, false, message, archiver.config.Now(),
			)
			return nil
		}
	}
	return archiver.store.MarkAuditArchiveIntegrity(
		ctx, true, "", archiver.config.Now(),
	)
}

func (archiver *Archiver) adopt(ctx context.Context, name string) error {
	path := filepath.Join(archiver.config.Directory, name)
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("inspect audit archive segment %s: %w", name, err)
	}
	if info.Size() > maxSegmentBytes {
		return fmt.Errorf("audit archive segment %s is too large", name)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read audit archive segment %s: %w", name, err)
	}
	parsed, err := decodeSegment(contents, archiver.config.HMACKeys)
	if err != nil {
		return fmt.Errorf("existing audit archive segment %s: %w", name, err)
	}
	if parsed.manifest.Segment != name {
		return fmt.Errorf("audit archive segment %s names %s", name, parsed.manifest.Segment)
	}
	record, eventIDs, err := archiveRecordFromSegment(parsed)
	if err != nil {
		return fmt.Errorf("existing audit archive segment %s: %w", name, err)
	}
	if err := archiver.store.AdoptAuditArchiveSegment(
		ctx, record, eventIDs, archiver.config.Now(),
	); err != nil {
		return fmt.Errorf("adopt audit archive segment %s: %w", name, err)
	}
	if archiver.logger != nil {
		archiver.logger.Info(
			"adopted durable audit archive segment",
			slog.String("segment", name),
			slog.Int("events", len(eventIDs)),
		)
	}
	return nil
}

// CheckIntegrity reconciles the directory with the delivery ledger and then
// re-reads every registered segment, because a file that merely exists is not
// proof that its content is still the one that was delivered. Retention treats
// this as the gate: false (including a busy lock) means "could not confirm", and
// "could not confirm" must not become "delete". It is cheap enough for the
// retention cycle (hourly by default) even though it is not run on every
// archive write.
func (archiver *Archiver) CheckIntegrity(ctx context.Context) (bool, error) {
	if !archiver.Enabled() {
		return false, nil
	}
	lock, acquired, err := archiver.store.TryAcquireAuditArchiveLock(ctx)
	if err != nil {
		return false, err
	}
	if !acquired {
		if archiver.logger != nil {
			archiver.logger.Warn(
				"audit archive integrity check deferred: another archive worker is active",
			)
		}
		return false, nil
	}
	defer func() {
		unlockContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = lock.Close(unlockContext)
	}()
	if err := archiver.reconcile(ctx); err != nil {
		return false, err
	}
	_, ok, err := archiver.verifyRegisteredSegments(ctx)
	if err != nil {
		return false, err
	}
	return ok, nil
}

// verifyRegisteredSegments re-reads every registered segment and persists the
// result. Retention calls it while holding the archive lock, so adoption, the
// retention gate and the recorded verdict cannot disagree about the same file.
// An explicit status check runs as a point-in-time snapshot.
func (archiver *Archiver) verifyRegisteredSegments(
	ctx context.Context,
) (ArchiveVerification, bool, error) {
	segments, err := archiver.store.ListAuditArchiveSegments(ctx)
	if err != nil {
		return ArchiveVerification{}, false, err
	}
	report, statuses, err := verifyArchiveSegments(
		archiver.config.Directory, archiver.config.HMACKeys, segments,
	)
	if err != nil {
		return report, false, err
	}
	now := archiver.config.Now()
	for _, segment := range segments {
		integrity, exists := statuses[segment.Segment]
		if !exists {
			integrity = "missing"
		}
		if err := archiver.store.MarkAuditArchiveSegmentIntegrity(
			ctx, segment.Segment, integrity, now,
		); err != nil {
			return report, false, err
		}
	}
	ok := len(report.Failures) == 0
	message := strings.Join(report.Failures, "; ")
	if err := archiver.store.MarkAuditArchiveIntegrity(ctx, ok, message, now); err != nil {
		return report, false, err
	}
	if !ok && archiver.logger != nil {
		archiver.logger.Error(
			"audit archive integrity check failed",
			slog.String("error", message),
		)
	}
	return report, ok, nil
}

func (archiver *Archiver) recordFailure(ctx context.Context, cause error) {
	if archiver.logger != nil {
		archiver.logger.Error(
			"audit archive delivery failed",
			slog.String("error", cause.Error()),
			slog.String("directory", archiver.config.Directory),
		)
	}
	failureContext, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := archiver.store.MarkAuditArchiveFailure(
		failureContext,
		cause.Error(),
		archiver.config.Now(),
	); err != nil && archiver.logger != nil {
		archiver.logger.Error(
			"record audit archive failure",
			slog.String("error", err.Error()),
		)
	}
}

// Run archives on an interval and backs off while delivery keeps failing, so a
// full disk does not turn into a log line every few seconds. The persisted
// failure count is what the status API shows.
func (archiver *Archiver) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	for {
		result, err := archiver.ArchiveOnce(ctx)
		delay := interval
		if err != nil && ctx.Err() == nil {
			if state, stateErr := archiver.store.GetAuditArchiveState(ctx); stateErr == nil {
				delay = interval * time.Duration(minInt(state.ConsecutiveFailures+1, 6))
			}
		} else if result.EventCount > 0 {
			if archiver.logger != nil {
				archiver.logger.Info(
					"archived audit events",
					slog.String("segment", result.Segment),
					slog.Int("events", result.EventCount),
				)
			}
			// A full batch means there is a backlog. Drain it at a short
			// cadence instead of one segment per configured interval.
			if result.EventCount >= archiver.config.BatchSize {
				delay = time.Second
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func minInt(left, right int) int {
	if left < right {
		return left
	}
	return right
}

type archiveEvent struct {
	Type          string            `json:"type"`
	ID            string            `json:"id"`
	ActorType     string            `json:"actor_type"`
	ActorUserID   string            `json:"actor_user_id,omitempty"`
	ActorUserName string            `json:"actor_user_name,omitempty"`
	ActorAgentID  string            `json:"actor_agent_id,omitempty"`
	ScopeType     string            `json:"scope_type"`
	TenantID      string            `json:"tenant_id,omitempty"`
	TenantName    string            `json:"tenant_name,omitempty"`
	ProjectID     string            `json:"project_id,omitempty"`
	ProjectName   string            `json:"project_name,omitempty"`
	ClusterID     string            `json:"cluster_id,omitempty"`
	ClusterName   string            `json:"cluster_name,omitempty"`
	Action        string            `json:"action"`
	TargetType    string            `json:"target_type"`
	TargetID      string            `json:"target_id,omitempty"`
	TargetName    string            `json:"target_name,omitempty"`
	Result        string            `json:"result"`
	RequestID     string            `json:"request_id"`
	ActorIP       string            `json:"actor_ip,omitempty"`
	Detail        map[string]string `json:"detail,omitempty"`
	CreatedAt     string            `json:"created_at"`
}

type archiveHeader struct {
	Type         string `json:"type"`
	Segment      string `json:"segment"`
	AfterID      string `json:"after_id,omitempty"`
	AfterCreated string `json:"after_created_at,omitempty"`
}

type archiveManifest struct {
	Type        string `json:"type"`
	Segment     string `json:"segment"`
	Count       int    `json:"count"`
	FirstID     string `json:"first_id"`
	LastID      string `json:"last_id"`
	LastCreated string `json:"last_created_at"`
	Digest      string `json:"digest"`
	KeyVersion  string `json:"key_version,omitempty"`
	HMAC        string `json:"hmac"`
}

type parsedArchiveSegment struct {
	header   archiveHeader
	manifest archiveManifest
	events   []archiveEvent
}

func buildArchiveSegment(
	records []store.AuditRecord,
	hmacKeys [][]byte,
) (string, []byte, store.AuditArchiveSegment, error) {
	first := records[0]
	last := records[len(records)-1]
	segment := fmt.Sprintf(
		"audit-%s-%s-%s-%s.ndjson",
		first.CreatedAt.UTC().Format("20060102T150405Z"),
		first.ID[:8],
		last.CreatedAt.UTC().Format("20060102T150405Z"),
		last.ID[:8],
	)
	var body bytes.Buffer
	header := archiveHeader{Type: "header", Segment: segment}
	headerBytes, err := json.Marshal(header)
	if err != nil {
		return "", nil, store.AuditArchiveSegment{}, fmt.Errorf("encode audit archive header: %w", err)
	}
	body.Write(headerBytes)
	body.WriteByte('\n')
	for _, record := range records {
		line, err := json.Marshal(archiveEventFromRecord(record))
		if err != nil {
			return "", nil, store.AuditArchiveSegment{}, fmt.Errorf("encode audit archive event: %w", err)
		}
		body.Write(line)
		body.WriteByte('\n')
	}
	digest := sha256.Sum256(body.Bytes())
	manifest := archiveManifest{
		Type:        "manifest",
		Segment:     segment,
		Count:       len(records),
		FirstID:     first.ID,
		LastID:      last.ID,
		LastCreated: last.CreatedAt.UTC().Format(time.RFC3339Nano),
		Digest:      "sha256:" + hex.EncodeToString(digest[:]),
	}
	if len(hmacKeys) > 0 && len(hmacKeys[0]) > 0 {
		manifest.KeyVersion = archiveKeyFingerprint(hmacKeys[0])
		mac := hmac.New(sha256.New, hmacKeys[0])
		mac.Write(body.Bytes())
		manifest.HMAC = "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil))
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return "", nil, store.AuditArchiveSegment{}, fmt.Errorf("encode audit archive manifest: %w", err)
	}
	body.Write(manifestBytes)
	body.WriteByte('\n')
	return segment, body.Bytes(), store.AuditArchiveSegment{
		Segment:        segment,
		EventCount:     int64(len(records)),
		FirstEventID:   first.ID,
		LastEventID:    last.ID,
		FirstCreatedAt: first.CreatedAt.UTC(),
		LastCreatedAt:  last.CreatedAt.UTC(),
		Digest:         manifest.Digest,
		KeyVersion:     manifest.KeyVersion,
	}, nil
}

func archiveEventFromRecord(record store.AuditRecord) archiveEvent {
	return archiveEvent{
		Type:          "event",
		ID:            record.ID,
		ActorType:     record.ActorType,
		ActorUserID:   record.ActorUserID,
		ActorUserName: record.ActorUserName,
		ActorAgentID:  record.ActorAgentID,
		ScopeType:     record.ScopeType,
		TenantID:      record.TenantID,
		TenantName:    record.TenantName,
		ProjectID:     record.ProjectID,
		ProjectName:   record.ProjectName,
		ClusterID:     record.ClusterID,
		ClusterName:   record.ClusterName,
		Action:        record.Action,
		TargetType:    record.TargetType,
		TargetID:      record.TargetID,
		TargetName:    record.TargetName,
		Result:        record.Result,
		RequestID:     record.RequestID,
		ActorIP:       record.ActorIP,
		Detail:        record.Detail,
		CreatedAt:     record.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

// writeSegment is idempotent only for the exact bytes the caller is recording:
// an existing file with the same name but different content is refused, not
// silently reused. The temporary file is flushed and the directory is synced
// after the rename, so the delivery row cannot become visible before the data
// it claims is on disk.
func writeSegment(directory, segment string, contents []byte) error {
	path := filepath.Join(directory, segment)
	if existing, err := os.ReadFile(path); err == nil {
		if !bytes.Equal(existing, contents) {
			return fmt.Errorf(
				"existing audit archive segment %s differs from the delivery being recorded",
				segment,
			)
		}
		if _, err := decodeSegment(existing, nil); err != nil {
			return fmt.Errorf("existing audit archive segment %s: %w", segment, err)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect audit archive segment: %w", err)
	}
	temporary, err := os.CreateTemp(directory, ".audit-segment-*.tmp")
	if err != nil {
		return fmt.Errorf("create audit archive segment: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		temporary.Close()
		return fmt.Errorf("secure audit archive segment: %w", err)
	}
	if _, err := temporary.Write(contents); err != nil {
		temporary.Close()
		return fmt.Errorf("write audit archive segment: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("flush audit archive segment: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close audit archive segment: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("publish audit archive segment: %w", err)
	}
	if err := syncDirectory(directory); err != nil {
		return fmt.Errorf("flush audit archive directory: %w", err)
	}
	return nil
}

func syncDirectory(directory string) error {
	handle, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}

func decodeSegment(contents []byte, hmacKeys [][]byte) (parsedArchiveSegment, error) {
	trimmed := bytes.TrimSuffix(contents, []byte("\n"))
	if len(trimmed) == 0 {
		return parsedArchiveSegment{}, errors.New("segment is empty")
	}
	lines := bytes.Split(trimmed, []byte("\n"))
	if len(lines) < 3 {
		return parsedArchiveSegment{}, errors.New("segment has no events")
	}
	var header archiveHeader
	if err := json.Unmarshal(lines[0], &header); err != nil || header.Type != "header" {
		return parsedArchiveSegment{}, errors.New("segment header is unreadable")
	}
	var manifest archiveManifest
	if err := json.Unmarshal(lines[len(lines)-1], &manifest); err != nil {
		return parsedArchiveSegment{}, errors.New("segment manifest is unreadable")
	}
	if manifest.Type != "manifest" {
		return parsedArchiveSegment{}, errors.New("segment does not end with a manifest")
	}
	body := trimmed[:len(trimmed)-len(lines[len(lines)-1])]
	digest := sha256.Sum256(body)
	if manifest.Digest != "sha256:"+hex.EncodeToString(digest[:]) {
		return parsedArchiveSegment{}, errors.New("segment digest does not match")
	}
	if manifest.Segment != header.Segment {
		return parsedArchiveSegment{}, errors.New("segment manifest names a different segment")
	}
	events := make([]archiveEvent, 0, len(lines)-2)
	for _, line := range lines[1 : len(lines)-1] {
		var event archiveEvent
		if err := json.Unmarshal(line, &event); err != nil || event.Type != "event" {
			return parsedArchiveSegment{}, errors.New("segment event is unreadable")
		}
		events = append(events, event)
	}
	if manifest.Count != len(events) {
		return parsedArchiveSegment{}, errors.New("segment count does not match its events")
	}
	if len(events) == 0 ||
		manifest.FirstID != events[0].ID ||
		manifest.LastID != events[len(events)-1].ID {
		return parsedArchiveSegment{}, errors.New("segment manifest names different events")
	}
	if hmacKeys != nil {
		if err := verifySegmentHMAC(contents, hmacKeys); err != nil {
			return parsedArchiveSegment{}, err
		}
	}
	return parsedArchiveSegment{header: header, manifest: manifest, events: events}, nil
}

func archiveRecordFromSegment(
	parsed parsedArchiveSegment,
) (store.AuditArchiveSegment, []string, error) {
	if len(parsed.events) == 0 {
		return store.AuditArchiveSegment{}, nil, errors.New("segment has no events")
	}
	firstCreated, err := time.Parse(time.RFC3339Nano, parsed.events[0].CreatedAt)
	if err != nil {
		return store.AuditArchiveSegment{}, nil, errors.New("segment first event time is invalid")
	}
	lastCreated, err := time.Parse(
		time.RFC3339Nano, parsed.events[len(parsed.events)-1].CreatedAt,
	)
	if err != nil {
		return store.AuditArchiveSegment{}, nil, errors.New("segment last event time is invalid")
	}
	eventIDs := make([]string, 0, len(parsed.events))
	for _, event := range parsed.events {
		eventIDs = append(eventIDs, event.ID)
	}
	return store.AuditArchiveSegment{
		Segment:        parsed.manifest.Segment,
		EventCount:     int64(parsed.manifest.Count),
		FirstEventID:   parsed.manifest.FirstID,
		LastEventID:    parsed.manifest.LastID,
		FirstCreatedAt: firstCreated.UTC(),
		LastCreatedAt:  lastCreated.UTC(),
		Digest:         parsed.manifest.Digest,
		KeyVersion:     parsed.manifest.KeyVersion,
	}, eventIDs, nil
}

func archiveKeyFingerprint(key []byte) string {
	digest := sha256.Sum256(append([]byte("yce-audit-archive-key:"), key...))
	return hex.EncodeToString(digest[:8])
}

type ArchiveVerification struct {
	CheckedAt time.Time `json:"checked_at"`
	Segments  int       `json:"segments"`
	Verified  int       `json:"verified"`
	Failures  []string  `json:"failures,omitempty"`
}

// VerifyArchive compares the directory with the durable segment ledger and
// re-reads every registered segment. A file that exists without a ledger row, a
// ledger row whose file has gone missing, a truncated or replaced segment and a
// segment written with a key that is no longer configured are all failures.
func VerifyArchive(
	directory string,
	hmacKeys [][]byte,
	segments []store.AuditArchiveSegment,
) (ArchiveVerification, error) {
	report, _, err := verifyArchiveSegments(directory, hmacKeys, segments)
	return report, err
}

func verifyArchiveSegments(
	directory string,
	hmacKeys [][]byte,
	segments []store.AuditArchiveSegment,
) (ArchiveVerification, map[string]string, error) {
	report := ArchiveVerification{
		CheckedAt: time.Now().UTC(),
		Segments:  len(segments),
	}
	statuses := make(map[string]string, len(segments))
	if strings.TrimSpace(directory) == "" {
		return report, statuses, errors.New("audit archive directory is not configured")
	}
	entries, err := os.ReadDir(directory)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, statuses, fmt.Errorf("list audit archive segments: %w", err)
	}
	present := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".ndjson") {
			continue
		}
		present[entry.Name()] = true
	}

	registered := make(map[string]store.AuditArchiveSegment, len(segments))
	for _, segment := range segments {
		registered[segment.Segment] = segment
	}

	for _, segment := range segments {
		if !present[segment.Segment] {
			statuses[segment.Segment] = "missing"
			report.Failures = append(
				report.Failures,
				segment.Segment+": missing from the archive directory",
			)
			continue
		}
		path := filepath.Join(directory, segment.Segment)
		info, err := os.Stat(path)
		if err != nil {
			statuses[segment.Segment] = "corrupt"
			report.Failures = append(report.Failures, segment.Segment+": unreadable")
			continue
		}
		if info.Size() > maxSegmentBytes {
			statuses[segment.Segment] = "corrupt"
			report.Failures = append(
				report.Failures, segment.Segment+": too large to verify",
			)
			continue
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			statuses[segment.Segment] = "corrupt"
			report.Failures = append(report.Failures, segment.Segment+": unreadable")
			continue
		}
		parsed, err := decodeSegment(contents, hmacKeys)
		if err != nil {
			statuses[segment.Segment] = "corrupt"
			report.Failures = append(
				report.Failures, segment.Segment+": "+err.Error(),
			)
			continue
		}
		if parsed.manifest.Segment != segment.Segment ||
			parsed.manifest.Digest != segment.Digest ||
			int64(parsed.manifest.Count) != segment.EventCount ||
			parsed.manifest.FirstID != segment.FirstEventID ||
			parsed.manifest.LastID != segment.LastEventID {
			statuses[segment.Segment] = "corrupt"
			report.Failures = append(
				report.Failures,
				segment.Segment+": does not match its delivery record",
			)
			continue
		}
		statuses[segment.Segment] = "verified"
		report.Verified++
	}

	names := make([]string, 0, len(present))
	for name := range present {
		if _, exists := registered[name]; !exists {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		report.Failures = append(
			report.Failures,
			name+": segment is not recorded in the delivery ledger",
		)
	}
	sort.Strings(report.Failures)
	return report, statuses, nil
}

func verifySegmentHMAC(contents []byte, hmacKeys [][]byte) error {
	trimmed := bytes.TrimSuffix(contents, []byte("\n"))
	index := bytes.LastIndexByte(trimmed, '\n')
	if index < 0 {
		return errors.New("segment has no manifest")
	}
	body := trimmed[:index+1]
	var manifest archiveManifest
	if err := json.Unmarshal(trimmed[index+1:], &manifest); err != nil {
		return errors.New("segment manifest is unreadable")
	}
	if manifest.HMAC == "" {
		return errors.New("segment has no archive MAC")
	}
	if manifest.KeyVersion != "" {
		known := false
		for _, key := range hmacKeys {
			if len(key) > 0 && archiveKeyFingerprint(key) == manifest.KeyVersion {
				known = true
				break
			}
		}
		if !known {
			return fmt.Errorf(
				"segment MAC cannot be verified: archive key %s is not configured",
				manifest.KeyVersion,
			)
		}
	}
	for _, key := range hmacKeys {
		if len(key) == 0 {
			continue
		}
		mac := hmac.New(sha256.New, key)
		mac.Write(body)
		expected := "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil))
		if hmac.Equal([]byte(manifest.HMAC), []byte(expected)) {
			return nil
		}
	}
	return errors.New("segment MAC does not match")
}

// ArchiveStatus is the operator-facing view: delivery state, integrity and a
// verification of the registered segments. It carries no event content.
type ArchiveStatus struct {
	Directory    string                  `json:"directory"`
	Enabled      bool                    `json:"enabled"`
	State        store.AuditArchiveState `json:"state"`
	Verification *ArchiveVerification    `json:"verification,omitempty"`
}

func (archiver *Archiver) Status(
	ctx context.Context,
	verify bool,
) (ArchiveStatus, error) {
	status := ArchiveStatus{Enabled: archiver.Enabled()}
	if archiver == nil {
		return status, nil
	}
	status.Directory = archiver.config.Directory
	state, err := archiver.store.GetAuditArchiveState(ctx)
	if err != nil {
		return status, err
	}
	status.State = state
	if !verify || !archiver.Enabled() {
		return status, nil
	}
	report, _, err := archiver.verifyRegisteredSegments(ctx)
	if err != nil {
		return status, err
	}
	state, err = archiver.store.GetAuditArchiveState(ctx)
	if err != nil {
		return status, err
	}
	status.State = state
	status.Verification = &report
	return status, nil
}

// ExportLine encodes one event for the controlled export stream. It is the same
// shape the archive writes, so an exported file can be compared with an
// archived segment without a translation step.
func ExportLine(event Event) ([]byte, error) {
	line, err := json.Marshal(archiveEvent{
		Type:          "event",
		ID:            event.ID,
		ActorType:     event.ActorType,
		ActorUserID:   event.ActorUserID,
		ActorUserName: event.ActorUserName,
		ActorAgentID:  event.ActorAgentID,
		ScopeType:     event.ScopeType,
		TenantID:      event.TenantID,
		TenantName:    event.TenantName,
		ProjectID:     event.ProjectID,
		ProjectName:   event.ProjectName,
		ClusterID:     event.ClusterID,
		ClusterName:   event.ClusterName,
		Action:        event.Action,
		TargetType:    event.TargetType,
		TargetID:      event.TargetID,
		TargetName:    event.TargetName,
		Result:        event.Result,
		RequestID:     event.RequestID,
		ActorIP:       event.ActorIP,
		Detail:        event.Detail,
		CreatedAt:     event.CreatedAt.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return nil, fmt.Errorf("encode audit export event: %w", err)
	}
	return line, nil
}

// ExportManifestFor is the trailer the export writes after the last event, so a
// recipient can detect a truncated or edited file without the Server.
func ExportManifestFor(
	digest [sha256.Size]byte,
	count int,
	from time.Time,
	to time.Time,
) ([]byte, error) {
	manifest := struct {
		Type      string `json:"type"`
		Count     int    `json:"count"`
		From      string `json:"from"`
		To        string `json:"to"`
		Digest    string `json:"digest"`
		Generated string `json:"generated_at"`
	}{
		Type:      "manifest",
		Count:     count,
		From:      from.UTC().Format(time.RFC3339Nano),
		To:        to.UTC().Format(time.RFC3339Nano),
		Digest:    "sha256:" + hex.EncodeToString(digest[:]),
		Generated: time.Now().UTC().Format(time.RFC3339Nano),
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("encode audit export manifest: %w", err)
	}
	return encoded, nil
}
