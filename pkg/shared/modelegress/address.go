package modelegress

import (
	"errors"
	"fmt"
	"net/netip"
	"sort"
)

var hardBlockedPrefixes = mustPrefixes(
	"0.0.0.0/8",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"::/128",
	"::1/128",
	"fe80::/10",
	"ff00::/8",
	// Cloud metadata endpoints that sit inside otherwise assignable ranges.
	"100.100.100.200/32",
	"fd00:ec2::254/128",
)

// overlapBlockedPrefixes is used to reject optional private ranges that would
// themselves cover loopback, link-local/metadata, unspecified or multicast
// space. Single cloud metadata addresses inside a private range are still
// always refused at resolution time.
var overlapBlockedPrefixes = mustPrefixes(
	"0.0.0.0/8",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"::/128",
	"::1/128",
	"fe80::/10",
	"ff00::/8",
)

var conditionalBlockedPrefixes = mustPrefixes(
	"10.0.0.0/8",
	"100.64.0.0/10",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"2001::/32",
	"2001:10::/28",
	"2001:db8::/32",
	"2002::/16",
	"fc00::/7",
	"fec0::/10",
)

func mustPrefixes(values ...string) []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		prefixes = append(prefixes, netip.MustParsePrefix(value))
	}
	return prefixes
}

func prefixListContains(prefixes []netip.Prefix, addr netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func prefixesOverlap(left, right netip.Prefix) bool {
	return left.Contains(right.Addr()) || right.Contains(left.Addr())
}

// ValidateAllowedPrivatePrefix accepts only an explicit, canonical, non-full
// range that does not cover always-forbidden local/link-local/metadata space.
// The range itself is never emitted as a rule; matching addresses still become
// exact /32 or /128 destinations.
func ValidateAllowedPrivatePrefix(prefix netip.Prefix) error {
	if !prefix.IsValid() {
		return errors.New("private target range is invalid")
	}
	if prefix != prefix.Masked() {
		return errors.New("private target range must be a canonical network CIDR")
	}
	if prefix.Bits() == 0 {
		return errors.New("private target range must not cover the whole address family")
	}
	for _, blocked := range overlapBlockedPrefixes {
		if prefixesOverlap(prefix, blocked) {
			return errors.New("private target range must not overlap loopback, link-local, metadata or other always-forbidden space")
		}
	}
	return nil
}

// AddressPolicy decides whether a resolved address may be written into the
// dedicated NetworkPolicy or dialed by the Server. Sensitive and reserved
// destinations are refused by default; an explicit deployer-provided range can
// only permit conditional private/reserved targets, never always-forbidden
// local/metadata targets.
type AddressPolicy struct {
	allowedPrivate []netip.Prefix
}

func NewAddressPolicy(allowedPrivate []netip.Prefix) (*AddressPolicy, error) {
	copied := make([]netip.Prefix, 0, len(allowedPrivate))
	for _, prefix := range allowedPrivate {
		if err := ValidateAllowedPrivatePrefix(prefix); err != nil {
			return nil, err
		}
		copied = append(copied, prefix)
	}
	return &AddressPolicy{allowedPrivate: copied}, nil
}

func (policy *AddressPolicy) Eligible(raw netip.Addr) (netip.Addr, bool) {
	if !raw.IsValid() || raw.Zone() != "" {
		return netip.Addr{}, false
	}
	addr := raw.Unmap()
	if !addr.IsValid() || addr.Zone() != "" {
		return netip.Addr{}, false
	}
	if addr.Is4In6() {
		return netip.Addr{}, false
	}
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return netip.Addr{}, false
	}
	if prefixListContains(hardBlockedPrefixes, addr) {
		return netip.Addr{}, false
	}
	if prefixListContains(conditionalBlockedPrefixes, addr) {
		for _, prefix := range policy.allowedPrivate {
			if prefix.Contains(addr) {
				return addr, true
			}
		}
		return netip.Addr{}, false
	}
	// Everything else is ordinary public unicast/reserved global space. The
	// reserved global blocks above still fail closed.
	if !addr.IsGlobalUnicast() {
		return netip.Addr{}, false
	}
	return addr, true
}

// FilterAndSort normalizes, filters, deduplicates and sorts resolved
// addresses, refusing a result larger than the configured bound instead of
// silently authorizing an arbitrary subset.
func (policy *AddressPolicy) FilterAndSort(raw []netip.Addr, maxAddresses int) ([]netip.Addr, error) {
	if maxAddresses < 1 || maxAddresses > 256 {
		return nil, fmt.Errorf("maximum resolved addresses must be between %d and %d", 1, 256)
	}
	seen := make(map[netip.Addr]struct{})
	eligible := make([]netip.Addr, 0, len(raw))
	for _, address := range raw {
		normalized, ok := policy.Eligible(address)
		if !ok {
			continue
		}
		if _, exists := seen[normalized]; exists {
			continue
		}
		seen[normalized] = struct{}{}
		eligible = append(eligible, normalized)
		if len(eligible) > maxAddresses {
			return nil, fmt.Errorf("resolved address count exceeds limit %d", maxAddresses)
		}
	}
	sort.Slice(eligible, func(i, j int) bool {
		return eligible[i].Compare(eligible[j]) < 0
	})
	return eligible, nil
}
