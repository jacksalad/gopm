package server

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Defaults and limits for auth-failure protection. All are overridable via
// flags; they only affect clients that fail authentication, so correctly
// configured clients never notice them.
const (
	DefaultMaxAuthFails = 5
	DefaultBanDuration  = 10 * time.Minute
	maxBanDuration      = 24 * time.Hour
	authFailDelay       = 200 * time.Millisecond
	banSweepInterval    = 10 * time.Minute
	entryMaxIdle        = 24 * time.Hour
)

// Guard tracks failed authentication attempts per source IP and bans repeat
// offenders with exponentially increasing durations. It is safe for
// concurrent use. Time is injected via the now parameter for testability.
type Guard struct {
	maxFails int
	banBase  time.Duration

	mu      sync.Mutex
	entries map[string]*guardEntry
}

type guardEntry struct {
	fails       int
	banCycle    int
	bannedUntil time.Time
	lastSeen    time.Time
}

// NewGuard creates a guard that bans an IP for banBase after maxFails failed
// auth attempts. Each subsequent ban cycle doubles the duration, capped at
// maxBanDuration.
func NewGuard(maxFails int, banBase time.Duration) *Guard {
	if maxFails <= 0 {
		maxFails = DefaultMaxAuthFails
	}
	if banBase <= 0 {
		banBase = DefaultBanDuration
	}
	return &Guard{
		maxFails: maxFails,
		banBase:  banBase,
		entries:  make(map[string]*guardEntry),
	}
}

// IsBanned reports whether the IP is currently banned.
func (g *Guard) IsBanned(ip string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	e, ok := g.entries[ip]
	if !ok {
		return false
	}
	e.lastSeen = now
	return now.Before(e.bannedUntil)
}

// RecordFailure records a failed auth attempt. If it reaches the failure
// threshold, the IP is banned and the ban duration is returned.
func (g *Guard) RecordFailure(ip string, now time.Time) (bannedFor time.Duration, banned bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	e, ok := g.entries[ip]
	if !ok {
		e = &guardEntry{}
		g.entries[ip] = e
	}
	e.lastSeen = now
	if now.Before(e.bannedUntil) {
		return 0, false // already banned; nothing to escalate
	}
	e.fails++
	if e.fails < g.maxFails {
		return 0, false
	}

	e.fails = 0
	e.banCycle++
	d := g.banBase << (e.banCycle - 1)
	if d > maxBanDuration || d <= 0 {
		d = maxBanDuration
	}
	e.bannedUntil = now.Add(d)
	return d, true
}

// RecordSuccess clears the failure state for an IP after a successful auth.
func (g *Guard) RecordSuccess(ip string, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.entries, ip)
}

// sweep removes entries that are neither banned nor recently active. It must
// be called with g.mu held.
func (g *Guard) sweepLocked(now time.Time) {
	for ip, e := range g.entries {
		if now.After(e.bannedUntil) && now.Sub(e.lastSeen) > entryMaxIdle {
			delete(g.entries, ip)
		}
	}
}

// sweepLoop periodically drops stale entries until done is closed.
func (g *Guard) sweepLoop(done <-chan struct{}) {
	ticker := time.NewTicker(banSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			now := time.Now()
			g.mu.Lock()
			g.sweepLocked(now)
			g.mu.Unlock()
		case <-done:
			return
		}
	}
}

// AllowList restricts which source IPs may use the control port. An empty
// list allows everyone (the default, preserving legacy behavior).
type AllowList struct {
	prefixes []netip.Prefix
}

// ParseAllowList parses a comma-separated list of CIDRs or bare IPs
// (e.g. "1.2.3.4,10.0.0.0/8,2001:db8::/32"). An empty string yields an
// empty (allow-all) list.
func ParseAllowList(spec string) (AllowList, error) {
	var l AllowList
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return l, nil
	}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := parsePrefix(part)
		if err != nil {
			return AllowList{}, err
		}
		l.prefixes = append(l.prefixes, p)
	}
	if len(l.prefixes) == 0 {
		return AllowList{}, fmt.Errorf("allow list has no valid entries")
	}
	return l, nil
}

// parsePrefix accepts either a CIDR or a bare IP (converted to a /32 or
// /128 prefix).
func parsePrefix(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		return netip.ParsePrefix(s)
	}
	addr, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("invalid allow list entry %q: %w", s, err)
	}
	addr = addr.Unmap()
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

// Empty reports whether the list allows everyone.
func (l AllowList) Empty() bool {
	return len(l.prefixes) == 0
}

// String renders the list back to comma-separated form for logging.
func (l AllowList) String() string {
	parts := make([]string, len(l.prefixes))
	for i, p := range l.prefixes {
		parts[i] = p.String()
	}
	return strings.Join(parts, ",")
}

// Allows reports whether ip matches any prefix in the list.
func (l AllowList) Allows(ip netip.Addr) bool {
	if l.Empty() {
		return true
	}
	ip = ip.Unmap()
	for _, p := range l.prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// remoteIP extracts the unmapped source IP from a TCP connection. The second
// return value is a display string that never fails even for exotic
// remote addresses.
func remoteIP(conn net.Conn) (netip.Addr, string) {
	addr := conn.RemoteAddr().String()
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return netip.Addr{}, addr
	}
	ip := ap.Addr().Unmap()
	return ip, ip.String()
}
