package client

import (
	"net"
	"strings"
	"testing"
)

func mustCIDR(t *testing.T, s string) *net.IPNet {
	t.Helper()
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		t.Fatalf("ParseCIDR(%q): %v", s, err)
	}
	return &net.IPNet{IP: n.IP.To4(), Mask: normalizeMask(n.Mask)}
}

func TestBlockedRangesForAClassroomSubnet(t *testing.T) {
	s := netScope{Subnet: mustCIDR(t, "192.168.1.0/24"), ServerIP: net.ParseIP("192.168.1.10")}
	got := s.blockedRanges()
	want := []string{
		"1.0.0.0-126.255.255.255",
		"128.0.0.0-169.253.255.255",
		"169.255.0.0-192.168.0.255",
		"192.168.2.0-223.255.255.255",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("blockedRanges =\n  %v\nwant\n  %v", got, want)
	}
}

// A /23 lab must not be cut in half, which is what assuming /24 would do.
func TestBlockedRangesRespectTheRealMask(t *testing.T) {
	s := netScope{Subnet: mustCIDR(t, "10.12.4.0/23"), ServerIP: net.ParseIP("10.12.5.9")}
	got := strings.Join(s.blockedRanges(), ",")
	if !strings.Contains(got, "1.0.0.0-10.12.3.255") || !strings.Contains(got, "10.12.6.0-126.255.255.255") {
		t.Errorf("a /23 was not kept whole: %s", got)
	}
	if strings.Contains(got, "10.12.5.") {
		t.Errorf("the second half of the /23 was blocked: %s", got)
	}
}

// The server outside the classroom subnet is the case that could strand a
// machine, so it is carved out whatever the subnet says.
func TestServerOutsideTheSubnetIsStillReachable(t *testing.T) {
	s := netScope{Subnet: mustCIDR(t, "192.168.1.0/24"), ServerIP: net.ParseIP("10.0.5.20")}
	got := s.blockedRanges()
	if !covers(got, "10.0.5.19") || !covers(got, "10.0.5.21") {
		t.Fatalf("expected the addresses either side of the server to be blocked: %v", got)
	}
	if covers(got, "10.0.5.20") {
		t.Errorf("the judge server itself was blocked: %v", got)
	}
}

func TestWhitelistIsCarvedOut(t *testing.T) {
	s := netScope{
		Subnet:   mustCIDR(t, "192.168.1.0/24"),
		ServerIP: net.ParseIP("192.168.1.10"),
		Allowed:  []net.IPNet{*mustCIDR(t, "203.0.113.0/24"), *mustCIDR(t, "198.51.100.7/32")},
	}
	got := s.blockedRanges()
	for _, open := range []string{"203.0.113.1", "203.0.113.255", "198.51.100.7"} {
		if covers(got, open) {
			t.Errorf("whitelisted %s was blocked: %v", open, got)
		}
	}
	for _, shut := range []string{"203.0.112.255", "203.0.114.0", "198.51.100.6", "198.51.100.8"} {
		if !covers(got, shut) {
			t.Errorf("%s should still be blocked: %v", shut, got)
		}
	}
}

// Multicast, the all-ones broadcast and 0.0.0.0/8 are never blocked: DHCP
// renewal, mDNS and 极域's screen broadcast live there.
func TestBroadcastAndMulticastAreNeverBlocked(t *testing.T) {
	s := netScope{Subnet: mustCIDR(t, "192.168.1.0/24"), ServerIP: net.ParseIP("192.168.1.10")}
	got := s.blockedRanges()
	for _, open := range []string{"0.0.0.1", "224.0.0.251", "239.255.255.250", "255.255.255.255"} {
		if covers(got, open) {
			t.Errorf("%s must stay reachable: %v", open, got)
		}
	}
}

func TestLoopbackAndLinkLocalStayReachable(t *testing.T) {
	s := netScope{Subnet: mustCIDR(t, "192.168.1.0/24"), ServerIP: net.ParseIP("192.168.1.10")}
	got := s.blockedRanges()
	for _, open := range []string{"127.0.0.1", "169.254.1.1"} {
		if covers(got, open) {
			t.Errorf("%s must stay reachable: %v", open, got)
		}
	}
}

// What the old implementation allowed and this one does not: a phone hotspot
// and any other private network the classroom is not on. That gap is the
// reason for the change - a proxy on such an address defeated the whole block.
func TestOtherPrivateNetworksAreNowBlocked(t *testing.T) {
	s := netScope{Subnet: mustCIDR(t, "192.168.1.0/24"), ServerIP: net.ParseIP("192.168.1.10")}
	got := s.blockedRanges()
	for _, shut := range []string{"192.168.43.1", "10.0.0.1", "172.16.0.1", "192.168.2.1"} {
		if !covers(got, shut) {
			t.Errorf("%s should be blocked now: %v", shut, got)
		}
	}
}

func TestRangesAreOrderedAndWellFormed(t *testing.T) {
	s := netScope{
		Subnet:   mustCIDR(t, "192.168.1.0/24"),
		ServerIP: net.ParseIP("10.0.5.20"),
		Allowed:  []net.IPNet{*mustCIDR(t, "203.0.113.0/24")},
	}
	var prev uint32
	for i, r := range s.blockedRanges() {
		lo, hi, ok := parseRange(r)
		if !ok {
			t.Fatalf("range %q is malformed", r)
		}
		if lo > hi {
			t.Errorf("range %q runs backwards", r)
		}
		if i > 0 && lo <= prev {
			t.Errorf("range %q overlaps or repeats the previous one", r)
		}
		prev = hi
	}
}

// Overlapping keeps - the normal case, since the server sits inside its own
// subnet - must not produce an inverted or duplicated range.
func TestOverlappingKeepsMerge(t *testing.T) {
	s := netScope{
		Subnet:   mustCIDR(t, "192.168.1.0/24"),
		ServerIP: net.ParseIP("192.168.1.10"),
		Allowed: []net.IPNet{
			*mustCIDR(t, "192.168.1.0/25"), // inside the subnet
			*mustCIDR(t, "192.168.2.0/24"), // adjacent to it
		},
	}
	got := s.blockedRanges()
	if covers(got, "192.168.2.50") {
		t.Errorf("adjacent whitelisted network was blocked: %v", got)
	}
	for _, r := range got {
		lo, hi, ok := parseRange(r)
		if !ok || lo > hi {
			t.Errorf("merge produced a bad range %q", r)
		}
	}
}

func TestLocalSubnetString(t *testing.T) {
	s := netScope{Subnet: mustCIDR(t, "192.168.1.0/24")}
	if s.LocalSubnet() != "192.168.1.0/24" {
		t.Errorf("LocalSubnet = %q", s.LocalSubnet())
	}
	if (netScope{}).LocalSubnet() != "" {
		t.Error("an unknown subnet should render as empty")
	}
}

func TestParseAllowEntry(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"10.1.2.0/24", "10.1.2.0/24"},
		{"10.1.2.3", "10.1.2.3/32"},
	} {
		got, err := parseAllowEntry(tc.in)
		if err != nil {
			t.Errorf("parseAllowEntry(%q): %v", tc.in, err)
			continue
		}
		if len(got) != 1 || got[0].String() != tc.want {
			t.Errorf("parseAllowEntry(%q) = %v, want %s", tc.in, got, tc.want)
		}
	}
	if _, err := parseAllowEntry("这不是地址"); err == nil {
		t.Error("a line that is neither an address nor a resolvable name should be rejected")
	}
	if _, err := parseAllowEntry("2001:db8::/32"); err == nil {
		t.Error("IPv6 is not supported yet and should say so")
	}
}

// --- helpers ---

func parseRange(r string) (lo, hi uint32, ok bool) {
	parts := strings.SplitN(r, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	a, b := net.ParseIP(parts[0]), net.ParseIP(parts[1])
	if a == nil || b == nil {
		return 0, 0, false
	}
	return ipToU32(a), ipToU32(b), true
}

// covers reports whether addr falls inside any of the blocked ranges.
func covers(ranges ipv4Ranges, addr string) bool {
	v := ipToU32(net.ParseIP(addr))
	for _, r := range ranges {
		lo, hi, ok := parseRange(r)
		if ok && v >= lo && v <= hi {
			return true
		}
	}
	return false
}
