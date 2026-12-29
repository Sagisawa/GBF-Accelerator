package config

import (
	"net/netip"
	"strings"
)

// ParseDNSServer accepts one IP literal, never a hostname, URL, zone or port.
// Empty selects the system resolver. DNS always uses port 53.
func ParseDNSServer(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil || addr.Zone() != "" || addr.Is4In6() || !addr.IsGlobalUnicast() || addr.IsPrivate() ||
		netip.MustParsePrefix("100.64.0.0/10").Contains(addr) {
		return "", false
	}
	return addr.String(), true
}
