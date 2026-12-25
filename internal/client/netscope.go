package client

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

// What the internet block must leave reachable, and the arithmetic that turns
// that into the ranges Windows Firewall is given.
//
// All of it is portable and privilege-free so that it can be tested on any
// machine. The enforcer below it only adds the rule it is handed.
//
// The shape is forced by how Windows resolves rule conflicts: a block rule
// beats an allow rule, so "block everything, allow the classroom" is not
// expressible. The only way to permit something is to leave it out of the
// blocked ranges - which means the allowed set has to be known before the
// first rule is written, and a mistake in it is a mistake nobody sees until a
// student cannot submit.

// blockBoundsLo and blockBoundsHi are the outer limits of what is ever
// blocked. Deliberately short of 224.0.0.0: multicast and the all-ones
// broadcast carry DHCP renewals, mDNS and 极域's screen broadcast, and a block
// that took those out would break the room in ways that look nothing like
// "the internet is off".
const (
	blockBoundsLo = "1.0.0.0"
	blockBoundsHi = "223.255.255.255"
)

// alwaysKeep is reachable whatever the policy says.
//
//   - 127/8 is this machine. Blocking it would kill the client's own UI, which
//     is served over loopback.
//   - 169.254/16 is what Windows assigns itself when DHCP fails. A machine in
//     that state is already in trouble; taking away the one range it can still
//     talk on helps nobody.
var alwaysKeep = []string{"127.0.0.0/8", "169.254.0.0/16"}

// netScope is the set of addresses an internet block must not cover.
type netScope struct {
	// Subnet is the network this machine shares with the judge server: the
	// classroom. Derived from the interface that actually carries traffic to
	// the server, with that interface's own mask - not an assumed /24, because
	// a lab on a /23 would be cut in half by the assumption.
	Subnet *net.IPNet
	// ServerIP is carved out separately. The subnet above usually contains it
	// already; doing it twice costs one range and removes the failure this
	// whole feature could otherwise cause - a machine that blocks the server
	// cannot be told to unblock itself.
	ServerIP net.IP
	// Allowed is the teacher's whitelist, already resolved to addresses.
	Allowed []net.IPNet
	// Skipped names whitelist entries that could not be turned into addresses,
	// for a warning the teacher can act on. A bad entry never fails the apply:
	// an exam must not be stopped by a typo in a whitelist.
	Skipped []string
}

// LocalSubnet reports the scope's own subnet in CIDR form, for logs and for
// the teacher's dashboard. Empty when it could not be determined.
func (s netScope) LocalSubnet() string {
	if s.Subnet == nil {
		return ""
	}
	ones, _ := s.Subnet.Mask.Size()
	return fmt.Sprintf("%s/%d", s.Subnet.IP.Mask(s.Subnet.Mask), ones)
}

// scopeFor works out what to leave reachable for a client talking to
// serverAddr ("host:port"), given the teacher's whitelist.
func scopeFor(serverAddr string, allowed []string) (netScope, error) {
	var s netScope

	host, _, err := net.SplitHostPort(serverAddr)
	if err != nil {
		host = serverAddr // tolerate a bare address
	}
	subnet, local, err := subnetReaching(serverAddr)
	if err != nil {
		return s, err
	}
	s.Subnet = subnet

	// The server's own address, as this machine resolves it. A name is
	// resolved here rather than stored, because what has to be carved out is
	// the address packets actually go to.
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		s.ServerIP = ip.To4()
	} else if ips := lookupIPv4(host); len(ips) > 0 {
		s.ServerIP = ips[0]
	} else {
		// Fall back to this machine's own address, which at least keeps the
		// subnet carve-out anchored somewhere real.
		s.ServerIP = local
	}

	for _, entry := range allowed {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		nets, err := parseAllowEntry(entry)
		if err != nil {
			s.Skipped = append(s.Skipped, fmt.Sprintf("%s（%v）", entry, err))
			continue
		}
		s.Allowed = append(s.Allowed, nets...)
	}
	return s, nil
}

// subnetReaching returns the network of the interface that carries traffic to
// addr, and this machine's address on it.
//
// The route is asked for rather than guessed: a lab machine can easily have a
// second adapter - Wi-Fi, a phone tethered over USB, a VM host-only network -
// and the one that reaches the judge server is the one that is the classroom.
// Everything on the others is exactly what this feature exists to block.
//
// The UDP "connection" sends no packet; it only makes the kernel pick a route
// and bind a local address.
func subnetReaching(addr string) (*net.IPNet, net.IP, error) {
	c, err := net.Dial("udp4", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("无法判断本机到服务端 %s 走哪个网段: %w", addr, err)
	}
	local := c.LocalAddr().(*net.UDPAddr).IP.To4()
	_ = c.Close()
	if local == nil {
		return nil, nil, fmt.Errorf("到服务端 %s 的本机地址不是 IPv4", addr)
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, local, fmt.Errorf("读取网卡列表失败: %w", err)
	}
	for _, ifc := range ifaces {
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil {
				continue
			}
			if n.IP.To4().Equal(local) {
				return &net.IPNet{IP: n.IP.To4(), Mask: normalizeMask(n.Mask)}, local, nil
			}
		}
	}
	return nil, local, fmt.Errorf("没有找到持有地址 %s 的网卡", local)
}

// normalizeMask reduces a 16-byte mask to its 4-byte form so that IPv4
// arithmetic below can rely on the length.
func normalizeMask(m net.IPMask) net.IPMask {
	if len(m) == net.IPv6len {
		if ones, bits := m.Size(); bits == 128 && ones >= 96 {
			return net.CIDRMask(ones-96, 32)
		}
	}
	return m
}

// parseAllowEntry turns one whitelist line into networks. CIDR and plain
// addresses are exact; a host name is resolved once, here, before the block
// goes in - which is the only moment it can be, since name resolution is one
// of the things the block takes away.
func parseAllowEntry(entry string) ([]net.IPNet, error) {
	if _, n, err := net.ParseCIDR(entry); err == nil {
		if n.IP.To4() == nil {
			return nil, fmt.Errorf("暂不支持 IPv6 网段")
		}
		return []net.IPNet{{IP: n.IP.To4(), Mask: normalizeMask(n.Mask)}}, nil
	}
	if ip := net.ParseIP(entry); ip != nil {
		if ip.To4() == nil {
			return nil, fmt.Errorf("暂不支持 IPv6 地址")
		}
		return []net.IPNet{{IP: ip.To4(), Mask: net.CIDRMask(32, 32)}}, nil
	}
	ips := lookupIPv4(entry)
	if len(ips) == 0 {
		return nil, fmt.Errorf("既不是 IP/网段，域名也解析不出来")
	}
	out := make([]net.IPNet, 0, len(ips))
	for _, ip := range ips {
		out = append(out, net.IPNet{IP: ip, Mask: net.CIDRMask(32, 32)})
	}
	return out, nil
}

// lookupIPv4Timeout is short because this sits on the apply path, which runs
// while a student is waiting to start. A name that does not resolve quickly is
// reported as skipped rather than holding up the exam.
const lookupIPv4Timeout = 2 * time.Second

func lookupIPv4(host string) []net.IP {
	ctx, cancel := context.WithTimeout(context.Background(), lookupIPv4Timeout)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil
	}
	var out []net.IP
	for _, a := range addrs {
		if v4 := a.IP.To4(); v4 != nil {
			out = append(out, v4)
		}
	}
	return out
}

// privateNetworks is what the block permitted before it was narrowed to the
// classroom: every private range, everywhere.
//
// Kept as the fallback for the one case where the narrow scope cannot be
// worked out - the route to the judge server cannot be determined, which
// usually means the server is already unreachable. Blocking the wide way then
// is the lesser evil: students stay off the internet and the LAN keeps
// working, where applying nothing would leave the room wide open. It is
// reported, not silent, because it is weaker than what the teacher asked for.
var privateNetworks = []string{
	"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16",
}

// fallbackRanges blocks everything except the private networks, which is
// exactly what this feature replaced.
func fallbackRanges() ipv4Ranges {
	s := netScope{}
	for _, cidr := range privateNetworks {
		if _, n, err := net.ParseCIDR(cidr); err == nil {
			s.Allowed = append(s.Allowed, net.IPNet{IP: n.IP.To4(), Mask: normalizeMask(n.Mask)})
		}
	}
	return s.blockedRanges()
}

// ------------------------------------------------------------- arithmetic

// ipv4Ranges are address ranges in the "a.b.c.d-e.f.g.h" form netsh's
// remoteip= takes.
type ipv4Ranges []string

type ipSpan struct{ lo, hi uint32 }

func ipToU32(ip net.IP) uint32 {
	ip = ip.To4()
	if ip == nil {
		return 0
	}
	return uint32(ip[0])<<24 | uint32(ip[1])<<16 | uint32(ip[2])<<8 | uint32(ip[3])
}

func u32ToIP(v uint32) string {
	return fmt.Sprintf("%d.%d.%d.%d", byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}

func spanOf(n net.IPNet) ipSpan {
	ip := n.IP.To4()
	mask := normalizeMask(n.Mask)
	if ip == nil || len(mask) != net.IPv4len {
		return ipSpan{}
	}
	base := ipToU32(ip.Mask(mask))
	var m uint32
	for i := 0; i < 4; i++ {
		m = m<<8 | uint32(mask[i])
	}
	return ipSpan{lo: base, hi: base | ^m}
}

// blockedRanges is the complement of everything this scope keeps, clipped to
// the bounds above.
//
// Returning the complement rather than "block all, allow these" is not a
// stylistic choice: see this file's header. It also means an empty result is
// meaningful and dangerous - it says nothing would be blocked - so callers
// check for it rather than writing a rule that does nothing.
func (s netScope) blockedRanges() ipv4Ranges {
	keep := make([]ipSpan, 0, len(s.Allowed)+4)
	for _, cidr := range alwaysKeep {
		_, n, err := net.ParseCIDR(cidr)
		if err == nil {
			keep = append(keep, spanOf(*n))
		}
	}
	if s.Subnet != nil {
		keep = append(keep, spanOf(*s.Subnet))
	}
	if ip := s.ServerIP.To4(); ip != nil {
		keep = append(keep, ipSpan{lo: ipToU32(ip), hi: ipToU32(ip)})
	}
	for _, n := range s.Allowed {
		keep = append(keep, spanOf(n))
	}

	// Merge, so that overlapping entries - the server inside its own subnet is
	// the normal case - produce one gap rather than an invalid range.
	sort.Slice(keep, func(i, j int) bool { return keep[i].lo < keep[j].lo })
	merged := make([]ipSpan, 0, len(keep))
	for _, k := range keep {
		if n := len(merged); n > 0 && k.lo <= merged[n-1].hi+1 && merged[n-1].hi != ^uint32(0) {
			if k.hi > merged[n-1].hi {
				merged[n-1].hi = k.hi
			}
			continue
		}
		merged = append(merged, k)
	}

	lo := ipToU32(net.ParseIP(blockBoundsLo))
	hi := ipToU32(net.ParseIP(blockBoundsHi))
	var out ipv4Ranges
	cur := lo
	for _, k := range merged {
		if k.hi < cur {
			continue
		}
		if k.lo > cur {
			end := k.lo - 1
			if end > hi {
				end = hi
			}
			if cur <= end {
				out = append(out, u32ToIP(cur)+"-"+u32ToIP(end))
			}
		}
		if k.hi == ^uint32(0) {
			return out
		}
		cur = k.hi + 1
		if cur > hi {
			return out
		}
	}
	if cur <= hi {
		out = append(out, u32ToIP(cur)+"-"+u32ToIP(hi))
	}
	return out
}
