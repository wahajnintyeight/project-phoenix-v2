package taste

import (
	"encoding/json"
	"testing"
	"time"
)

func TestCountUndos(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for name, c := range map[string]struct {
		used []time.Time
		left int
		next time.Duration
	}{
		"none":           {nil, 2, 0},
		"one":            {[]time.Time{ago(time.Hour)}, 1, 23 * time.Hour},
		"both":           {[]time.Time{ago(20 * time.Hour), ago(time.Hour)}, 0, 4 * time.Hour},
		"one came back":  {[]time.Time{ago(24 * time.Hour), ago(time.Hour)}, 1, 23 * time.Hour},
		"just before":    {[]time.Time{ago(24*time.Hour - time.Second), ago(time.Hour)}, 0, time.Second},
		"both came back": {[]time.Time{ago(50 * time.Hour), ago(25 * time.Hour)}, 2, 0},
		"limit lowered":  {[]time.Time{ago(3 * time.Hour), ago(2 * time.Hour), ago(time.Hour)}, 0, 21 * time.Hour},
	} {
		_, got := countUndos(c.used, now)
		if got.Left != c.left || (got.Next == nil) != (c.next == 0) || got.Next != nil && got.Next.Sub(now) != c.next {
			t.Errorf("%s: got %d %v", name, got.Left, got.Next)
		}
	}
}

func TestUndoLimit(t *testing.T) {
	h := newSwapHarness(t)
	now := time.Now().UnixMilli()
	h.a.clock = func() int64 { return now }
	ari, tala, moe := h.member("ari"), h.member("tala"), h.member("moe")
	act := func(who, peer, kind string, status int) []byte {
		t.Helper()
		return h.call(who, "POST", "/action", action{Peer: peer, Kind: kind}, status)
	}
	left := func(raw []byte, want int) {
		t.Helper()
		var got undos
		if json.Unmarshal(raw, &got) != nil || got.Left != want {
			t.Fatalf("got %s want %d left", raw, want)
		}
	}
	left(h.call("ari", "GET", "/undos", nil, 200), 2)
	// Nothing was passed, so nothing is used up.
	left(act("ari", tala.ID, "undo", 200), 2)
	act("ari", tala.ID, "pass", 200)
	left(act("ari", tala.ID, "undo", 200), 1)
	left(act("ari", tala.ID, "undo", 200), 1)
	now += time.Hour.Milliseconds()
	act("ari", moe.ID, "pass", 200)
	left(act("ari", moe.ID, "undo", 200), 0)

	act("ari", moe.ID, "pass", 200)
	act("ari", moe.ID, "undo", 429)
	left(h.call("ari", "GET", "/undos", nil, 200), 0)
	// Everyone has their own two.
	act("tala", ari.ID, "pass", 200)
	left(act("tala", ari.ID, "undo", 200), 1)

	// The first comes back a day after it was used. The refusal kept the pass,
	// or this undo would find nothing and use up nothing.
	now += 23 * time.Hour.Milliseconds()
	left(h.call("ari", "GET", "/undos", nil, 200), 1)
	left(act("ari", moe.ID, "undo", 200), 0)
}
