// Package modelegress defines the file exchanged between the Server and the
// least-privilege model egress synchronizer. It carries only the current
// approved model host, its port and an expiry: no credentials, paths, API keys
// or database material cross this boundary.
package modelegress

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// TargetVersion is the on-disk schema version.
	TargetVersion = 1
	// TargetValidity bounds how long an authorization survives without the
	// Server refreshing it. The Server refreshes well before this deadline.
	TargetValidity = 30 * time.Second
	// TargetRefreshInterval is how often the Server rewrites the current
	// target so a live Server keeps the shared file valid.
	TargetRefreshInterval = 10 * time.Second
	maxTargetFileBytes    = 4096
)

// Target is the entire content shared with the synchronizer.
type Target struct {
	Version   int       `json:"version"`
	Host      string    `json:"host"`
	Port      int       `json:"port"`
	ExpiresAt time.Time `json:"expires_at"`
}

// IsEmpty reports a cleared target. An empty target explicitly revokes the
// dynamic authorization rather than leaving the previous file in place.
func (target Target) IsEmpty() bool {
	return target.Host == ""
}

// Expired reports whether the target may no longer authorize anything.
func (target Target) Expired(now time.Time) bool {
	return target.ExpiresAt.IsZero() || !now.Before(target.ExpiresAt)
}

// Clear returns the explicit cleared target written when the configured model
// endpoint is empty or invalid.
func Clear(now time.Time) Target {
	return Target{
		Version:   TargetVersion,
		ExpiresAt: now.Add(TargetValidity),
	}
}

// CanonicalHost normalizes a DNS name for exact comparison. IP literals,
// wildcards, URLs, ports and trailing labels are refused rather than repaired.
func CanonicalHost(raw string) (string, error) {
	host := strings.ToLower(strings.TrimSuffix(raw, "."))
	if host == "" {
		return "", errors.New("model egress host is required")
	}
	if len(host) > 253 {
		return "", errors.New("model egress host is too long")
	}
	if net.ParseIP(host) != nil {
		return "", errors.New("model egress host must be an FQDN, not an IP address")
	}
	if !strings.Contains(host, ".") {
		return "", errors.New("model egress host must be a fully qualified domain name")
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 {
			return "", errors.New("model egress host contains an invalid label")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return "", errors.New("model egress host contains an invalid label")
		}
		for _, character := range label {
			if (character < 'a' || character > 'z') &&
				(character < '0' || character > '9') && character != '-' {
				return "", errors.New("model egress host contains an invalid character")
			}
		}
	}
	return host, nil
}

// TargetFromBaseURL extracts only the current host and effective HTTPS port
// from a stored BaseURL. Path, query, fragment and credentials are discarded
// even if a stored legacy row still contains them; a malformed URL yields an
// error so the caller writes an explicit cleared target.
func TargetFromBaseURL(baseURL string, now time.Time, validity time.Duration) (Target, error) {
	if baseURL == "" {
		return Clear(now), nil
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return Clear(now), errors.New("stored model BaseURL is not a valid URL")
	}
	if parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
		return Clear(now), errors.New("stored model BaseURL is not an HTTPS endpoint")
	}
	host, err := CanonicalHost(parsed.Hostname())
	if err != nil {
		return Clear(now), err
	}
	port := 443
	if rawPort := parsed.Port(); rawPort != "" {
		parsedPort, portErr := strconv.Atoi(rawPort)
		if portErr != nil || parsedPort < 1 || parsedPort > 65535 {
			return Clear(now), errors.New("stored model BaseURL contains an invalid port")
		}
		port = parsedPort
	} else if strings.HasSuffix(parsed.Host, ":") {
		return Clear(now), errors.New("stored model BaseURL contains an invalid port")
	}
	if validity <= 0 {
		validity = TargetValidity
	}
	return Target{
		Version:   TargetVersion,
		Host:      host,
		Port:      port,
		ExpiresAt: now.Add(validity),
	}, nil
}

// WriteTargetAtomic writes the target through a temp file in the same
// directory and renames it into place, so the synchronizer never reads a
// partially updated JSON document.
func WriteTargetAtomic(path string, target Target) error {
	directory := filepath.Dir(path)
	temp, err := os.CreateTemp(directory, ".model-egress-target-*")
	if err != nil {
		return fmt.Errorf("create temporary model egress target: %w", err)
	}
	tempName := temp.Name()
	defer func() {
		_ = temp.Close()
		_ = os.Remove(tempName)
	}()
	if err := temp.Chmod(0o644); err != nil {
		return fmt.Errorf("set model egress target permissions: %w", err)
	}
	encoder := json.NewEncoder(temp)
	if err := encoder.Encode(target); err != nil {
		return fmt.Errorf("encode model egress target: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync model egress target: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close model egress target: %w", err)
	}
	if err := os.Rename(tempName, path); err != nil {
		return fmt.Errorf("replace model egress target: %w", err)
	}
	return nil
}

// ReadTarget reads one bounded target document.
func ReadTarget(path string) (Target, error) {
	file, err := os.Open(path)
	if err != nil {
		return Target{}, err
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, maxTargetFileBytes+1))
	if err != nil {
		return Target{}, fmt.Errorf("read model egress target: %w", err)
	}
	if len(contents) > maxTargetFileBytes {
		return Target{}, errors.New("model egress target file is too large")
	}
	var target Target
	decoder := json.NewDecoder(strings.NewReader(string(contents)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&target); err != nil {
		return Target{}, errors.New("model egress target file is not valid JSON")
	}
	if target.Version != TargetVersion {
		return Target{}, errors.New("model egress target version is not supported")
	}
	return target, nil
}
