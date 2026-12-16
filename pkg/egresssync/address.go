package egresssync

import (
	"net/netip"

	"yce/pkg/shared/modelegress"
)

// AddressPolicy and its validation live in the shared modelegress package so
// the Server's model client and the synchronizer apply the exact same
// eligibility rules to resolved addresses.

type AddressPolicy = modelegress.AddressPolicy

func NewAddressPolicy(allowedPrivate []netip.Prefix) (*AddressPolicy, error) {
	return modelegress.NewAddressPolicy(allowedPrivate)
}

func ValidateAllowedPrivatePrefix(prefix netip.Prefix) error {
	return modelegress.ValidateAllowedPrivatePrefix(prefix)
}
