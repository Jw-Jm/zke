package audit

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"yce/pkg/server/store"
)

type fakeArchiveStore struct {
	state     store.AuditArchiveState
	records   []store.AuditRecord
	segments  []store.AuditArchiveSegment
	busy      bool
	failMark  bool
	markCalls int
	failure   string
	integrity string
}

func (fake *fakeArchiveStore) GetAuditArchiveState(context.Context) (store.AuditArchiveState, error) {
	return fake.state, nil
}

func (fake *fakeArchiveStore) TryAcquireAuditArchiveLock(context.Context) (*store.AuditArchiveLock, bool, error) {
	if fake.busy {
		return nil, false, nil
	}
	return nil, true, nil
}

func (fake *fakeArchiveStore) ListUndeliveredAuditBatch(
	_ context.Context,
	limit int,
) ([]store.AuditRecord, error) {
	if limit > len(fake.records) {
		limit = len(fake.records)
	}
	return append([]store.AuditRecord{}, fake.records[:limit]...), nil
}

func (fake *fakeArchiveStore) ListAuditArchiveSegments(
	context.Context,
) ([]store.AuditArchiveSegment, error) {
	return append([]store.AuditArchiveSegment{}, fake.segments...), nil
}

func (fake *fakeArchiveStore) RecordAuditArchiveSegment(
	_ context.Context,
	segment store.AuditArchiveSegment,
	eventIDs []string,
	_ time.Time,
) error {
	return fake.record(segment, eventIDs)
}

func (fake *fakeArchiveStore) AdoptAuditArchiveSegment(
	_ context.Context,
	segment store.AuditArchiveSegment,
	eventIDs []string,
	_ time.Time,
) error {
	return fake.record(segment, eventIDs)
}

func (fake *fakeArchiveStore) record(
	segment store.AuditArchiveSegment,
	eventIDs []string,
) error {
	fake.markCalls++
	if fake.failMark {
		return errors.New("database unavailable")
	}
	fake.segments = append(fake.segments, segment)
	delivered := make(map[string]bool, len(eventIDs))
	for _, id := range eventIDs {
		delivered[id] = true
	}
	remaining := make([]store.AuditRecord, 0, len(fake.records))
	for _, record := range fake.records {
		if !delivered[record.ID] {
			remaining = append(remaining, record)
		}
	}
	fake.records = remaining
	fake.state.LastSegment = segment.Segment
	fake.state.LastArchivedCount = segment.EventCount
	fake.state.WatermarkCreatedAt = segment.LastCreatedAt
	fake.state.WatermarkID = segment.LastEventID
	return nil
}

func (fake *fakeArchiveStore) MarkAuditArchiveFailure(
	_ context.Context,
	message string,
	_ time.Time,
) error {
	fake.failure = message
	return nil
}

func (fake *fakeArchiveStore) MarkAuditArchiveHeartbeat(
	_ context.Context,
	now time.Time,
) error {
	fake.state.HeartbeatAt = now
	return nil
}

func (fake *fakeArchiveStore) ClearAuditArchiveFailure(
	_ context.Context,
	now time.Time,
) error {
	fake.failure = ""
	fake.state.ConsecutiveFailures = 0
	fake.state.LastError = ""
	fake.state.LastAttemptAt = now
	return nil
}

func (fake *fakeArchiveStore) MarkAuditArchiveIntegrity(
	_ context.Context,
	ok bool,
	message string,
	_ time.Time,
) error {
	if ok {
		fake.integrity = "ok"
	} else {
		fake.integrity = message
	}
	return nil
}

func (fake *fakeArchiveStore) MarkAuditArchiveSegmentIntegrity(
	_ context.Context,
	segment string,
	status string,
	_ time.Time,
) error {
	for index := range fake.segments {
		if fake.segments[index].Segment == segment {
			fake.segments[index].IntegrityStatus = status
		}
	}
	return nil
}

func archiveFixture(count int) []store.AuditRecord {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	records := make([]store.AuditRecord, 0, count)
	for index := 0; index < count; index++ {
		records = append(records, store.AuditRecord{
			ID:         "00000000-0000-4000-8000-0000000000" + string(rune('a'+index)),
			ActorType:  "user",
			ScopeType:  "global",
			Action:     "auth.login",
			TargetType: "session",
			Result:     "succeeded",
			RequestID:  "req-" + string(rune('a'+index)),
			CreatedAt:  base.Add(time.Duration(index) * time.Second),
			Detail:     map[string]string{"reason": "test"},
		})
	}
	return records
}

func newTestArchiver(t *testing.T, fake *fakeArchiveStore, key []byte) (*Archiver, string) {
	t.Helper()
	directory := t.TempDir()
	archiver, err := NewArchiver(fake, ArchiveConfig{
		Directory: directory,
		BatchSize: 10,
		HMACKeys:  [][]byte{key},
		Now:       func() time.Time { return time.Now().UTC() },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return archiver, directory
}

func TestArchiveWritesVerifiableSegmentAndRecordsDelivery(t *testing.T) {
	t.Parallel()

	fake := &fakeArchiveStore{records: archiveFixture(3)}
	archiver, directory := newTestArchiver(t, fake, []byte("archive-key"))
	result, err := archiver.ArchiveOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.EventCount != 3 {
		t.Fatalf("archived %d events, want 3", result.EventCount)
	}
	if len(fake.segments) != 1 || fake.segments[0].EventCount != 3 {
		t.Fatalf("delivery segments = %+v", fake.segments)
	}
	if fake.integrity != "ok" {
		t.Fatalf("archive integrity = %q", fake.integrity)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("archive directory has %d entries, want 1", len(entries))
	}
	report, err := VerifyArchive(directory, [][]byte{[]byte("archive-key")}, fake.segments)
	if err != nil {
		t.Fatal(err)
	}
	if report.Verified != 1 || report.Segments != 1 || len(report.Failures) != 0 {
		t.Fatalf("verification = %+v", report)
	}

	// A second run has nothing new, and must not write another segment.
	second, err := archiver.ArchiveOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second.EventCount != 0 {
		t.Fatalf("second archive wrote %d events", second.EventCount)
	}
}

func TestArchiveAdoptsDurableSegmentBeforeWritingTheNextBatch(t *testing.T) {
	t.Parallel()

	first := archiveFixture(2)
	fake := &fakeArchiveStore{records: first, failMark: true}
	archiver, directory := newTestArchiver(t, fake, []byte("archive-key"))
	if _, err := archiver.ArchiveOnce(context.Background()); err == nil {
		t.Fatal("expected the failed delivery commit to be reported")
	}
	if entries, _ := os.ReadDir(directory); len(entries) != 1 {
		t.Fatalf("segments = %v", entries)
	}

	// A new event with an earlier created_at arrives while delivery is failing.
	// The watermark-free selection and the adopted file must not lose it or
	// repeat the two already-written events.
	earlier := archiveFixture(1)[0]
	earlier.ID = "00000000-0000-4000-8000-0000000000ff"
	earlier.CreatedAt = earlier.CreatedAt.Add(-time.Hour)
	fake.records = append(fake.records, earlier)
	fake.failMark = false

	if _, err := archiver.ArchiveOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fake.records) != 0 {
		t.Fatalf("undelivered events remain: %+v", fake.records)
	}
	if len(fake.segments) != 2 {
		t.Fatalf("segments = %+v", fake.segments)
	}
	if fake.segments[0].EventCount != 2 || fake.segments[1].EventCount != 1 {
		t.Fatalf("delivery evidence = %+v", fake.segments)
	}
}

func TestArchiveTamperingAndKeyRotationAreDetected(t *testing.T) {
	t.Parallel()

	fake := &fakeArchiveStore{records: archiveFixture(2)}
	archiver, directory := newTestArchiver(t, fake, []byte("archive-key"))
	if _, err := archiver.ArchiveOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("segments = %v, err = %v", entries, err)
	}
	path := filepath.Join(directory, entries[0].Name())
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Replace(contents, []byte("auth.login"), []byte("auth.logout"), 1)
	if err := os.WriteFile(path, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := VerifyArchive(directory, [][]byte{[]byte("archive-key")}, fake.segments)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Failures) == 0 || report.Verified != 0 {
		t.Fatalf("tampered segment passed verification: %+v", report)
	}

	// A body and digest rewritten together still fail the keyed MAC.
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	report, err = VerifyArchive(directory, [][]byte{[]byte("different-key")}, fake.segments)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Failures) != 1 || !strings.Contains(report.Failures[0], "MAC") {
		t.Fatalf("wrong archive key was not detected: %+v", report)
	}
	// During a master key rotation the previous archive key is accepted, so
	// already-written segments stay authentic until they are re-archived.
	report, err = VerifyArchive(
		directory,
		[][]byte{[]byte("new-key"), []byte("archive-key")},
		fake.segments,
	)
	if err != nil {
		t.Fatal(err)
	}
	if report.Verified != 1 || len(report.Failures) != 0 {
		t.Fatalf("previous archive key was not accepted: %+v", report)
	}
}

func TestVerifyArchiveReportsMissingAndUnregisteredSegments(t *testing.T) {
	t.Parallel()

	fake := &fakeArchiveStore{records: archiveFixture(1)}
	archiver, directory := newTestArchiver(t, fake, []byte("archive-key"))
	if _, err := archiver.ArchiveOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("segments = %v, err = %v", entries, err)
	}
	if err := os.Remove(filepath.Join(directory, entries[0].Name())); err != nil {
		t.Fatal(err)
	}
	report, err := VerifyArchive(directory, [][]byte{[]byte("archive-key")}, fake.segments)
	if err != nil {
		t.Fatal(err)
	}
	if report.Segments != 1 || report.Verified != 0 ||
		len(report.Failures) != 1 ||
		!strings.Contains(report.Failures[0], "missing") {
		t.Fatalf("missing segment was not reported: %+v", report)
	}

	// A file that is present without a delivery record is not silently adopted
	// by a verification; it is a failure until the archiver reconciles it.
	unregistered := filepath.Join(directory, "audit-unregistered.ndjson")
	if err := os.WriteFile(unregistered, []byte("not a segment\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	report, err = VerifyArchive(directory, [][]byte{[]byte("archive-key")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Failures) != 1 ||
		!strings.Contains(report.Failures[0], "delivery ledger") {
		t.Fatalf("unregistered segment was not reported: %+v", report)
	}
}

func TestArchiveVerificationFailureBlocksIntegrity(t *testing.T) {
	t.Parallel()

	fake := &fakeArchiveStore{records: archiveFixture(1)}
	archiver, directory := newTestArchiver(t, fake, []byte("archive-key"))
	if _, err := archiver.ArchiveOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("segments = %v, err = %v", entries, err)
	}
	if err := os.Remove(filepath.Join(directory, entries[0].Name())); err != nil {
		t.Fatal(err)
	}
	status, err := archiver.Status(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if status.Verification == nil || len(status.Verification.Failures) == 0 {
		t.Fatalf("verification = %+v", status.Verification)
	}
	if fake.integrity == "ok" {
		t.Fatal("a failed verification left the archive marked healthy")
	}
}

// CheckIntegrity is the retention gate. A segment that was recorded as verified
// and never re-checked through the API must still be re-read: a truncated file
// leaves the delivery row intact but no longer holds the delivered content.
func TestCheckIntegrityReReadsSegmentsInsteadOfTrustingTheRecordedVerdict(t *testing.T) {
	t.Parallel()

	fake := &fakeArchiveStore{records: archiveFixture(2)}
	archiver, directory := newTestArchiver(t, fake, []byte("archive-key"))
	if _, err := archiver.ArchiveOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 {
		t.Fatalf("segments = %v, err = %v", entries, err)
	}
	path := filepath.Join(directory, entries[0].Name())
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, contents[:8], 0o600); err != nil {
		t.Fatal(err)
	}

	healthy, err := archiver.CheckIntegrity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if healthy {
		t.Fatal("a truncated segment passed the retention gate")
	}
	if fake.integrity == "ok" {
		t.Fatal("a truncated segment left the archive marked healthy")
	}
	if len(fake.segments) != 1 || fake.segments[0].IntegrityStatus != "corrupt" {
		t.Fatalf("segment verdict = %+v", fake.segments)
	}

	// A configured key that no longer matches is a failure even when the file
	// itself is intact.
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	archiver.config.HMACKeys = [][]byte{[]byte("different-key")}
	healthy, err = archiver.CheckIntegrity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if healthy {
		t.Fatal("a segment written with another key passed the retention gate")
	}

	// Restoring the key and the file is a safe recovery: the next gate passes.
	archiver.config.HMACKeys = [][]byte{[]byte("archive-key")}
	healthy, err = archiver.CheckIntegrity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !healthy || fake.integrity != "ok" {
		t.Fatalf("restored archive healthy = %v, integrity = %q", healthy, fake.integrity)
	}
	if fake.segments[0].IntegrityStatus != "verified" {
		t.Fatalf("restored segment verdict = %+v", fake.segments)
	}

	// Replacing the content while keeping a readable structure must fail the
	// digest just like a truncation.
	replaced := bytes.Replace(contents, []byte("auth.login"), []byte("auth.logout"), 1)
	if bytes.Equal(replaced, contents) {
		t.Fatal("fixture replacement did not change the segment")
	}
	if err := os.WriteFile(path, replaced, 0o600); err != nil {
		t.Fatal(err)
	}
	healthy, err = archiver.CheckIntegrity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if healthy {
		t.Fatal("a replaced segment passed the retention gate")
	}
}

func TestCheckIntegrityRefusesADisabledArchive(t *testing.T) {
	t.Parallel()

	fake := &fakeArchiveStore{records: archiveFixture(1)}
	archiver, err := NewArchiver(fake, ArchiveConfig{BatchSize: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	healthy, err := archiver.CheckIntegrity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if healthy {
		t.Fatal("a disabled archive was treated as healthy")
	}
}

func TestArchiveBusyLockIsNotAnError(t *testing.T) {
	t.Parallel()

	fake := &fakeArchiveStore{records: archiveFixture(1), busy: true}
	archiver, _ := newTestArchiver(t, fake, nil)
	result, err := archiver.ArchiveOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !result.SkippedBusy || result.EventCount != 0 {
		t.Fatalf("busy result = %+v", result)
	}
}

func TestWriteSegmentRejectsDifferentContentUnderTheSameName(t *testing.T) {
	t.Parallel()

	directory := t.TempDir()
	name := "audit-20260102T030405Z-00000000-20260102T030406Z-00000001.ndjson"
	if err := writeSegment(directory, name, []byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if err := writeSegment(directory, name, []byte("second\n")); err == nil {
		t.Fatal("same-name segment with different content was accepted")
	}
}
