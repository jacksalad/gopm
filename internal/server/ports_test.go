package server

import "testing"

func TestParsePortRanges(t *testing.T) {
	r, err := ParsePortRanges(" 8000-8002 ,3000, 6000-5990 ,443")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if r.Empty() {
		t.Fatal("list with entries must not be empty")
	}
	cases := map[int]bool{
		8000: true, 8001: true, 8002: true,
		7999: false, 8003: false,
		3000: true, 3001: false,
		5990: true, 6000: true, 5989: false, 6001: false, // reversed range is normalized
		443: true, 444: false,
		22: false, 65535: false,
	}
	for port, want := range cases {
		if got := r.Allows(port); got != want {
			t.Errorf("Allows(%d) = %v, want %v", port, got, want)
		}
	}
	// Round-trips for logging.
	if got, want := r.String(), "8000-8002,3000,5990-6000,443"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
}

func TestParsePortRangesEmptyAllowsAll(t *testing.T) {
	for _, spec := range []string{"", "   "} {
		r, err := ParsePortRanges(spec)
		if err != nil {
			t.Fatalf("ParsePortRanges(%q): %v", spec, err)
		}
		if !r.Empty() {
			t.Fatalf("ParsePortRanges(%q) should yield an empty set", spec)
		}
		for _, port := range []int{1, 80, 22, 65535} {
			if !r.Allows(port) {
				t.Errorf("empty set must allow port %d", port)
			}
		}
	}
}

func TestParsePortRangesInvalid(t *testing.T) {
	for _, bad := range []string{
		"abc", "0", "65536", "8000-", "-8000", "80-40-20", "1.5", "8000-abc", ",,,",
	} {
		if _, err := ParsePortRanges(bad); err == nil {
			t.Errorf("ParsePortRanges(%q) should fail", bad)
		}
	}
}
