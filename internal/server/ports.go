package server

import (
	"fmt"
	"strconv"
	"strings"
)

// PortRanges is the set of map ports clients are allowed to register.
type PortRanges struct {
	ranges []portRange
}

type portRange struct {
	lo, hi int // inclusive
}

// ParsePortRanges parses a comma-separated list of ports and inclusive
// ranges (e.g. "8000-9000,3000,443"). An empty string yields an empty set
// that allows every port (the default, preserving legacy behavior).
func ParsePortRanges(spec string) (PortRanges, error) {
	var r PortRanges
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return r, nil
	}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		lo, hi, err := parsePortRange(part)
		if err != nil {
			return PortRanges{}, err
		}
		r.ranges = append(r.ranges, portRange{lo, hi})
	}
	if len(r.ranges) == 0 {
		return PortRanges{}, fmt.Errorf("allow ports has no valid entries")
	}
	return r, nil
}

// parsePortRange accepts either a single port or "lo-hi".
func parsePortRange(s string) (int, int, error) {
	loS, hiS, isRange := strings.Cut(s, "-")
	lo, err := parsePort(loS)
	if err != nil {
		return 0, 0, err
	}
	if !isRange {
		return lo, lo, nil
	}
	hi, err := parsePort(hiS)
	if err != nil {
		return 0, 0, err
	}
	if lo > hi {
		lo, hi = hi, lo
	}
	return lo, hi, nil
}

func parsePort(s string) (int, error) {
	// ParseUint rather than Atoi so signs, blanks and port 0 are rejected.
	p, err := strconv.ParseUint(strings.TrimSpace(s), 10, 16)
	if err != nil || p == 0 {
		return 0, fmt.Errorf("invalid port %q", s)
	}
	return int(p), nil
}

// Empty reports whether the set allows every port.
func (r PortRanges) Empty() bool {
	return len(r.ranges) == 0
}

// Allows reports whether port is in the set.
func (r PortRanges) Allows(port int) bool {
	if r.Empty() {
		return true
	}
	for _, pr := range r.ranges {
		if port >= pr.lo && port <= pr.hi {
			return true
		}
	}
	return false
}

// String renders the set back to comma-separated form for logging.
func (r PortRanges) String() string {
	parts := make([]string, len(r.ranges))
	for i, pr := range r.ranges {
		if pr.lo == pr.hi {
			parts[i] = strconv.Itoa(pr.lo)
		} else {
			parts[i] = fmt.Sprintf("%d-%d", pr.lo, pr.hi)
		}
	}
	return strings.Join(parts, ",")
}
