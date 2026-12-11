// Package ipfilter parses operator-configured source IP/CIDR exclusion lists.
package ipfilter

import (
	"fmt"
	"net/netip"
	"strings"
)

// Set is an immutable collection of IP addresses and CIDR prefixes.
type Set struct {
	prefixes []netip.Prefix
	entries  []string // normalized textual form (IP or CIDR)
}

// Parse parses a comma-separated list of IPs/CIDRs (e.g. the EXCLUDE_SRC_IPS
// env var). Empty input yields an empty Set. Invalid entries return an error
// that names the entry's position, never its value.
func Parse(raw string) (*Set, error) {
	s := &Set{}
	for i, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		var p netip.Prefix
		if strings.Contains(part, "/") {
			pp, err := netip.ParsePrefix(part)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR at entry %d", i+1)
			}
			p = pp.Masked()
		} else {
			a, err := netip.ParseAddr(part)
			if err != nil {
				return nil, fmt.Errorf("invalid IP at entry %d", i+1)
			}
			a = a.Unmap()
			p = netip.PrefixFrom(a, a.BitLen())
		}
		s.prefixes = append(s.prefixes, p)
		if p.Bits() == p.Addr().BitLen() {
			s.entries = append(s.entries, p.Addr().String())
		} else {
			s.entries = append(s.entries, p.String())
		}
	}
	return s, nil
}

// Len returns the number of entries.
func (s *Set) Len() int {
	if s == nil {
		return 0
	}
	return len(s.prefixes)
}

// Entries returns normalized entries (single IPs without /32 or /128).
func (s *Set) Entries() []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s.entries...)
}

// Contains reports whether ip is covered by any entry. Unparseable input is
// not matched.
func (s *Set) Contains(ip string) bool {
	if s == nil || len(s.prefixes) == 0 {
		return false
	}
	a, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range s.prefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
