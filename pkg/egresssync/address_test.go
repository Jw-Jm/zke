package egresssync

import (
	"net/netip"
	"testing"
)

func TestAddressPolicyDefaultsAndExplicitPrivateAllowance(t *testing.T) {
	t.Parallel()
	policy, err := NewAddressPolicy([]netip.Prefix{
		netip.MustParsePrefix("10.20.0.0/16"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("fd00:1::/32"),
		netip.MustParsePrefix("100.64.0.0/10"),
	})
	if err != nil {
		t.Fatal(err)
	}
	allowed := []string{
		"93.184.216.34",
		"2606:2800:220:1:248:1893:25c8:1946",
		"10.20.1.5",
		"198.18.0.10",
		"fd00:1::5",
		"100.64.1.10",
	}
	for _, raw := range allowed {
		addr, ok := policy.Eligible(netip.MustParseAddr(raw))
		if !ok || addr.String() != raw {
			t.Fatalf("Eligible(%s) = %s, %v; want allowed", raw, addr, ok)
		}
	}
	for _, raw := range []string{
		"0.0.0.0", "127.0.0.1", "169.254.169.254", "224.0.0.1", "255.255.255.255",
		"100.100.100.200", "fd00:ec2::254", "::", "::1", "fe80::1", "ff02::1",
		"10.21.0.1", "172.16.0.1", "192.168.1.1", "192.0.2.10", "203.0.113.10", "fd00:2::1",
	} {
		if addr, ok := policy.Eligible(netip.MustParseAddr(raw)); ok {
			t.Fatalf("Eligible(%s) = %s; want blocked", raw, addr)
		}
	}
	mapped := netip.MustParseAddr("::ffff:93.184.216.34")
	if addr, ok := policy.Eligible(mapped); !ok || addr.String() != "93.184.216.34" {
		t.Fatalf("IPv4-mapped public address not unmapped/allowed: %s, %v", addr, ok)
	}
	if _, ok := policy.Eligible(netip.AddrFrom16(netip.MustParseAddr("::ffff:127.0.0.1").As16())); ok {
		t.Fatal("IPv4-mapped loopback address was allowed")
	}
	withZone := netip.MustParseAddr("fe80::1").WithZone("eth0")
	if _, ok := policy.Eligible(withZone); ok {
		t.Fatal("zoned address was allowed")
	}
}

func TestAddressPolicyBlocksSensitiveAddressesWithoutExplicitRange(t *testing.T) {
	t.Parallel()
	policy, err := NewAddressPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		"10.0.0.1", "172.16.0.1", "192.168.1.1", "100.64.0.1",
		"198.18.0.1", "192.0.2.1", "198.51.100.1", "203.0.113.1",
		"fd00::1", "2001:db8::1", "2002::1", "fec0::1",
	} {
		if addr, ok := policy.Eligible(netip.MustParseAddr(raw)); ok {
			t.Fatalf("default policy allowed reserved/private %s as %s", raw, addr)
		}
	}
}

func TestValidateAllowedPrivatePrefixRejectsBroadAndSensitiveRanges(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"10.20.0.0/16", "198.18.0.0/15", "fd00:1::/32", "100.64.0.0/10"} {
		if err := ValidateAllowedPrivatePrefix(netip.MustParsePrefix(raw)); err != nil {
			t.Fatalf("ValidateAllowedPrivatePrefix(%s) = %v, want nil", raw, err)
		}
	}
	for _, raw := range []string{
		"0.0.0.0/0", "::/0", "0.0.0.0/8", "127.0.0.1/32", "127.0.0.0/8",
		"169.254.0.0/16", "224.0.0.0/4", "240.0.0.0/4", "::1/128",
		"fe80::/10", "ff00::/8", "10.20.1.5/16",
	} {
		if err := ValidateAllowedPrivatePrefix(netip.MustParsePrefix(raw)); err == nil {
			t.Fatalf("ValidateAllowedPrivatePrefix(%s) accepted unsafe range", raw)
		}
	}
}

func TestFilterAndSortDeduplicatesSortsAndEnforcesLimit(t *testing.T) {
	t.Parallel()
	policy, err := NewAddressPolicy(nil)
	if err != nil {
		t.Fatal(err)
	}
	raw := []netip.Addr{
		netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"),
		netip.MustParseAddr("93.184.216.34"),
		netip.MustParseAddr("93.184.216.34"),
		netip.MustParseAddr("127.0.0.1"),
		netip.MustParseAddr("198.18.0.1"),
		netip.MustParseAddr("1.1.1.1"),
	}
	got, err := policy.FilterAndSort(raw, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].String() != "1.1.1.1" ||
		got[1].String() != "93.184.216.34" ||
		got[2].String() != "2606:2800:220:1:248:1893:25c8:1946" {
		t.Fatalf("FilterAndSort() = %v", got)
	}
	if _, err := policy.FilterAndSort(raw, 2); err == nil {
		t.Fatal("FilterAndSort accepted a result above maxAddresses")
	}
}
