package modelegress

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// StatusVersion is the on-disk schema version of the synchronizer status.
	StatusVersion = 1
	// StatusFileName is stored beside the target in the shared emptyDir.
	StatusFileName = "status.json"
	// StatusValidity bounds how long a synchronizer acknowledgement stays
	// usable. A healthy synchronizer refreshes AppliedAt well before this, so a
	// stopped or failing synchronizer stops authorizing Server requests within
	// a finite window even if its last NetworkPolicy remains persisted.
	StatusValidity = 30 * time.Second
	// StatusRefreshInterval is how often the running synchronizer republishes
	// the acknowledgement without rewriting an unchanged NetworkPolicy.
	StatusRefreshInterval = 10 * time.Second
	maxStatusBytes        = 32 * 1024
)

// Status is the synchronizer's acknowledgement of the dynamic policy it last
// applied successfully. It carries no credentials, paths or API keys: only the
// approved target identity and the exact resolved addresses currently written
// to the NetworkPolicy. The Server uses it to wait briefly for synchronization
// and to restrict dialing to addresses both freshly resolved and currently
// authorized.
type Status struct {
	Version   int       `json:"version"`
	Host      string    `json:"host"`
	Port      int       `json:"port"`
	Addresses []string  `json:"addresses,omitempty"`
	AppliedAt time.Time `json:"applied_at"`
}

// StatusPathForTarget returns the status file path sharing the target's
// directory.
func StatusPathForTarget(targetFile string) string {
	return filepath.Join(filepath.Dir(targetFile), StatusFileName)
}

// Fresh reports whether the acknowledgement is usable at now: zero and future
// timestamps are rejected explicitly, and a confirmation older than
// StatusValidity has expired.
func (status Status) Fresh(now time.Time) bool {
	if status.AppliedAt.IsZero() || status.AppliedAt.After(now) {
		return false
	}
	return now.Before(status.AppliedAt.Add(StatusValidity))
}

// WriteStatusAtomic writes the status through a temp file in the same
// directory and renames it into place.
func WriteStatusAtomic(path string, status Status) error {
	if status.Version == 0 {
		status.Version = StatusVersion
	}
	if err := validateStatus(&status); err != nil {
		return err
	}
	directory := filepath.Dir(path)
	temp, err := os.CreateTemp(directory, ".model-egress-status-*")
	if err != nil {
		return fmt.Errorf("create temporary model egress status: %w", err)
	}
	tempName := temp.Name()
	defer func() {
		_ = temp.Close()
		_ = os.Remove(tempName)
	}()
	if err := temp.Chmod(0o644); err != nil {
		return fmt.Errorf("set model egress status permissions: %w", err)
	}
	if err := json.NewEncoder(temp).Encode(status); err != nil {
		return fmt.Errorf("encode model egress status: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync model egress status: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close model egress status: %w", err)
	}
	if err := os.Rename(tempName, path); err != nil {
		return fmt.Errorf("replace model egress status: %w", err)
	}
	return nil
}

// ReadStatus reads one bounded status document and validates its shape.
func ReadStatus(path string) (Status, error) {
	file, err := os.Open(path)
	if err != nil {
		return Status{}, err
	}
	defer file.Close()
	contents, err := io.ReadAll(io.LimitReader(file, maxStatusBytes+1))
	if err != nil {
		return Status{}, fmt.Errorf("read model egress status: %w", err)
	}
	if len(contents) > maxStatusBytes {
		return Status{}, errors.New("model egress status file is too large")
	}
	var status Status
	decoder := json.NewDecoder(strings.NewReader(string(contents)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&status); err != nil {
		return Status{}, errors.New("model egress status file is not valid JSON")
	}
	if status.Version != StatusVersion {
		return Status{}, errors.New("model egress status version is not supported")
	}
	if err := validateStatus(&status); err != nil {
		return Status{}, err
	}
	return status, nil
}

func validateStatus(status *Status) error {
	if status.Version != StatusVersion {
		return errors.New("model egress status version is not supported")
	}
	if status.AppliedAt.IsZero() {
		return errors.New("model egress status applied_at is required")
	}
	if status.Host == "" {
		if status.Port != 0 || len(status.Addresses) != 0 {
			return errors.New("cleared model egress status must not carry a target or addresses")
		}
		return nil
	}
	host, err := CanonicalHost(status.Host)
	if err != nil || host != status.Host {
		return errors.New("model egress status host is invalid")
	}
	if status.Port < 1 || status.Port > 65535 {
		return errors.New("model egress status port is invalid")
	}
	if len(status.Addresses) > 256 {
		return errors.New("model egress status carries too many addresses")
	}
	seen := make(map[netip.Addr]struct{}, len(status.Addresses))
	for _, raw := range status.Addresses {
		addr, parseErr := netip.ParseAddr(raw)
		if parseErr != nil || addr.Zone() != "" || addr.String() != raw {
			return errors.New("model egress status contains an invalid address")
		}
		if _, duplicate := seen[addr]; duplicate {
			return errors.New("model egress status contains a duplicate address")
		}
		seen[addr] = struct{}{}
	}
	return nil
}
