package server

import (
	"net/netip"
	"testing"
	"time"
)

func TestGuardBansAfterMaxFails(t *testing.T) {
	g := NewGuard(3, 10*time.Minute)
	now := time.Now()

	for i := 1; i < 3; i++ {
		if _, banned := g.RecordFailure("1.2.3.4", now); banned {
			t.Fatalf("banned too early at failure %d", i)
		}
		if g.IsBanned("1.2.3.4", now) {
			t.Fatal("banned before threshold")
		}
	}
	if d, banned := g.RecordFailure("1.2.3.4", now); !banned || d != 10*time.Minute {
		t.Fatalf("third failure: banned=%v d=%v, want banned for 10m", banned, d)
	}
	if !g.IsBanned("1.2.3.4", now.Add(9*time.Minute)) {
		t.Fatal("should still be banned at +9m")
	}
	if g.IsBanned("1.2.3.4", now.Add(10*time.Minute)) {
		t.Fatal("should be unbanned at +10m")
	}
}

func TestGuardBanEscalates(t *testing.T) {
	g := NewGuard(2, 10*time.Minute)
	now := time.Now()

	// First ban cycle: 10m
	if d, banned := g.RecordFailure("1.1.1.1", now); banned || d != 0 {
		t.Fatalf("first failure should not ban, got %v %v", banned, d)
	}
	d1, _ := g.RecordFailure("1.1.1.1", now)
	if d1 != 10*time.Minute {
		t.Fatalf("cycle 1 ban = %v, want 10m", d1)
	}

	// Fail again after the first ban expires: 20m
	now2 := now.Add(11 * time.Minute)
	g.RecordFailure("1.1.1.1", now2)
	d2, _ := g.RecordFailure("1.1.1.1", now2)
	if d2 != 20*time.Minute {
		t.Fatalf("cycle 2 ban = %v, want 20m", d2)
	}

	// Third cycle: 40m
	now3 := now2.Add(21 * time.Minute)
	g.RecordFailure("1.1.1.1", now3)
	d3, _ := g.RecordFailure("1.1.1.1", now3)
	if d3 != 40*time.Minute {
		t.Fatalf("cycle 3 ban = %v, want 40m", d3)
	}
}

func TestGuardBanCapsAtMax(t *testing.T) {
	g := NewGuard(1, 12*time.Hour)
	now := time.Now()
	d, banned := g.RecordFailure("2.2.2.2", now)
	if !banned || d != 12*time.Hour {
		t.Fatalf("first ban = %v %v, want 12h", banned, d)
	}
	// Next cycle would be 24h (== cap), then cap holds.
	d2, _ := g.RecordFailure("2.2.2.2", now.Add(13*time.Hour))
	if d2 != 24*time.Hour {
		t.Fatalf("second ban = %v, want 24h cap", d2)
	}
	d3, _ := g.RecordFailure("2.2.2.2", now.Add((13+25)*time.Hour))
	if d3 != 24*time.Hour {
		t.Fatalf("third ban = %v, want 24h cap", d3)
	}
}

func TestGuardSuccessResets(t *testing.T) {
	g := NewGuard(3, 10*time.Minute)
	now := time.Now()
	g.RecordFailure("3.3.3.3", now)
	g.RecordFailure("3.3.3.3", now)
	g.RecordSuccess("3.3.3.3", now)
	// Three more failures needed again, not just one.
	if _, banned := g.RecordFailure("3.3.3.3", now); banned {
		t.Fatal("success should reset the failure counter")
	}
}

func TestGuardOtherIPsUnaffected(t *testing.T) {
	g := NewGuard(1, 10*time.Minute)
	now := time.Now()
	g.RecordFailure("4.4.4.4", now)
	if g.IsBanned("5.5.5.5", now) {
		t.Fatal("ban must not leak to other IPs")
	}
}

func TestParseAllowList(t *testing.T) {
	l, err := ParseAllowList("1.2.3.4, 10.0.0.0/8 ,2001:db8::/32")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	cases := []struct {
		ip   string
		want bool
	}{
		{"1.2.3.4", true},
		{"1.2.3.5", false},
		{"10.1.2.3", true},
		{"11.0.0.1", false},
		{"2001:db8::1", true},
		{"2001:db9::1", false},
		{"::ffff:10.2.3.4", true}, // IPv4-mapped matches the v4 prefix
	}
	for _, c := range cases {
		if got := l.Allows(netip.MustParseAddr(c.ip)); got != c.want {
			t.Errorf("Allows(%s) = %v, want %v", c.ip, got, c.want)
		}
	}
}

func TestParseAllowListEmptyAllowsAll(t *testing.T) {
	l, err := ParseAllowList("")
	if err != nil || !l.Empty() {
		t.Fatalf("empty spec should yield allow-all, got err=%v empty=%v", err, l.Empty())
	}
	if !l.Allows(netip.MustParseAddr("8.8.8.8")) {
		t.Fatal("empty list must allow everyone")
	}
}

func TestParseAllowListInvalid(t *testing.T) {
	for _, bad := range []string{"1.2.3.4.5", "10.0.0.0/99", "foo"} {
		if _, err := ParseAllowList(bad); err == nil {
			t.Errorf("ParseAllowList(%q) should fail", bad)
		}
	}
}
