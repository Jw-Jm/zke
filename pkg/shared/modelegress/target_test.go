package modelegress

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCanonicalHost(t *testing.T) {
	t.Parallel()
	valid := map[string]string{
		"Model.Example.Internal":  "model.example.internal",
		"model.example.internal.": "model.example.internal",
		"api-1.models.example":    "api-1.models.example",
	}
	for raw, want := range valid {
		got, err := CanonicalHost(raw)
		if err != nil || got != want {
			t.Fatalf("CanonicalHost(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{
		"", "localhost", "*.example.com", "https://model.example.com",
		"model.example.com:443", "model.example.com/path", "192.0.2.10",
		"[2001:db8::10]", "-bad.example.com", "bad-.example.com",
		"bad_label.example.com", "a..example.com", strings.Repeat("a", 64) + ".example.com",
	} {
		if got, err := CanonicalHost(raw); err == nil {
			t.Fatalf("CanonicalHost(%q) = %q, want error", raw, got)
		}
	}
}

func TestTargetFromBaseURLUsesOnlyHostAndEffectivePort(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, testCase := range []struct {
		baseURL  string
		wantHost string
		wantPort int
	}{
		{"https://Model.Example.Internal/v1/private?token=not-carried#x", "model.example.internal", 443},
		{"https://model.example.internal./v1", "model.example.internal", 443},
		{"https://model.example.internal:8443/v1", "model.example.internal", 8443},
		{"", "", 0},
	} {
		target, err := TargetFromBaseURL(testCase.baseURL, now, 30*time.Second)
		if err != nil {
			t.Fatalf("TargetFromBaseURL(%q) error: %v", testCase.baseURL, err)
		}
		if target.Host != testCase.wantHost || target.Port != testCase.wantPort {
			t.Fatalf("TargetFromBaseURL(%q) = %+v", testCase.baseURL, target)
		}
		if target.Version != TargetVersion || target.ExpiresAt != now.Add(30*time.Second) {
			t.Fatalf("unexpected target metadata: %+v", target)
		}
	}
	for _, invalid := range []string{
		"http://model.example.internal/v1",
		"https://user:pass@model.example.internal/v1",
		"https://127.0.0.1/v1",
		"https://model.example.internal:70000/v1",
		"https://model.example.internal:/v1",
		"https:///v1",
		"%%%",
	} {
		target, err := TargetFromBaseURL(invalid, now, 30*time.Second)
		if err == nil {
			t.Fatalf("TargetFromBaseURL(%q) accepted invalid input: %+v", invalid, target)
		}
		if !target.IsEmpty() {
			t.Fatalf("TargetFromBaseURL(%q) did not return a cleared target: %+v", invalid, target)
		}
	}
}

func TestTargetAtomicFileContract(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "target.json")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	target := Target{
		Version: TargetVersion, Host: "model.example.internal", Port: 8443,
		ExpiresAt: now.Add(time.Minute),
	}
	if err := WriteTargetAtomic(path, target); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contents), "path") || strings.Contains(string(contents), "key") {
		t.Fatalf("target file carried unexpected fields: %s", contents)
	}
	got, err := ReadTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Host != target.Host || got.Port != target.Port ||
		got.Version != target.Version || !got.ExpiresAt.Equal(target.ExpiresAt) {
		t.Fatalf("ReadTarget() = %+v, want %+v", got, target)
	}
	if got.IsEmpty() || got.Expired(now) || !got.Expired(now.Add(time.Minute)) {
		t.Fatalf("unexpected empty/expired evaluation for %+v", got)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("atomic write left temporary files: %+v", entries)
	}

	for name, content := range map[string]string{
		"invalid JSON":  `{`,
		"unknown field": `{"version":1,"host":"model.example.internal","port":443,"expires_at":"2026-01-02T03:05:05Z","secret":"x"}`,
		"wrong version": `{"version":2,"host":"model.example.internal","port":443,"expires_at":"2026-01-02T03:05:05Z"}`,
		"too large":     `{"version":1,"host":"` + strings.Repeat("a", 5000) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadTarget(path); err == nil {
				t.Fatalf("ReadTarget() accepted %s", name)
			}
		})
	}
}

func TestStatusFreshRejectsZeroFutureExpiredAndAcceptsFresh(t *testing.T) {
	t.Parallel()
	applied := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	status := Status{
		Version:   StatusVersion,
		Host:      "model.example.internal",
		Port:      443,
		Addresses: []string{"93.184.216.34"},
		AppliedAt: applied,
	}
	if status.Fresh(applied) != true {
		t.Fatal("fresh status rejected at applied_at")
	}
	if !status.Fresh(applied.Add(StatusValidity - time.Nanosecond)) {
		t.Fatal("status rejected just before validity boundary")
	}
	if status.Fresh(applied.Add(StatusValidity)) {
		t.Fatal("status accepted at validity boundary")
	}
	if status.Fresh(applied.Add(StatusValidity + time.Second)) {
		t.Fatal("expired status accepted")
	}
	if status.Fresh(applied.Add(-time.Nanosecond)) {
		t.Fatal("future status accepted")
	}
	zero := status
	zero.AppliedAt = time.Time{}
	if zero.Fresh(applied) {
		t.Fatal("zero applied_at status accepted")
	}
	if StatusValidity <= StatusRefreshInterval {
		t.Fatalf("status validity %v must exceed refresh interval %v", StatusValidity, StatusRefreshInterval)
	}
}

func TestStatusAtomicContract(t *testing.T) {
	t.Parallel()
	path := StatusPathForTarget(filepath.Join(t.TempDir(), "target.json"))
	status := Status{
		Version:   StatusVersion,
		Host:      "model.example.internal",
		Port:      8443,
		Addresses: []string{"93.184.216.34", "2606:2800:220:1:248:1893:25c8:1946"},
		AppliedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	if err := WriteStatusAtomic(path, status); err != nil {
		t.Fatal(err)
	}
	got, err := ReadStatus(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Host != status.Host || got.Port != status.Port ||
		len(got.Addresses) != 2 || !got.AppliedAt.Equal(status.AppliedAt) {
		t.Fatalf("ReadStatus() = %+v, want %+v", got, status)
	}
	cleared := Status{
		Version:   StatusVersion,
		AppliedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	if err := WriteStatusAtomic(path, cleared); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadStatus(path); err != nil || got.Host != "" || got.Port != 0 || len(got.Addresses) != 0 {
		t.Fatalf("cleared status = %+v, %v", got, err)
	}
	if err := WriteStatusAtomic(path, Status{Version: StatusVersion}); err == nil {
		t.Fatal("WriteStatusAtomic accepted a zero applied_at")
	}
	for name, content := range map[string]string{
		"unknown field":         `{"version":1,"host":"model.example.internal","port":443,"addresses":[],"applied_at":"2026-01-02T03:04:05Z","secret":"x"}`,
		"wrong version":         `{"version":2,"host":"","port":0,"applied_at":"2026-01-02T03:04:05Z"}`,
		"zero applied_at":       `{"version":1,"host":"model.example.internal","port":443,"addresses":[],"applied_at":"0001-01-01T00:00:00Z"}`,
		"cleared with address":  `{"version":1,"host":"","port":0,"addresses":["93.184.216.34"],"applied_at":"2026-01-02T03:04:05Z"}`,
		"non-canonical address": `{"version":1,"host":"model.example.internal","port":443,"addresses":["093.184.216.34"],"applied_at":"2026-01-02T03:04:05Z"}`,
		"duplicate address":     `{"version":1,"host":"model.example.internal","port":443,"addresses":["93.184.216.34","93.184.216.34"],"applied_at":"2026-01-02T03:04:05Z"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadStatus(path); err == nil {
				t.Fatalf("ReadStatus accepted %s", name)
			}
		})
	}
}
