package taste

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestScoreHoldsBackShortLists(t *testing.T) {
	w := [3]float64{35, 35, 15}
	same := func(n int) int {
		list := []string{}
		for i := range n {
			list = append(list, fmt.Sprint("Artist ", i))
		}
		p := profile{Tags: map[string][]string{"artists": list}}
		score, _ := match(p, p, w)
		return score
	}
	if one, two, ten := same(1), same(2), same(10); one != 50 || two != 67 || ten != 91 {
		t.Fatal(one, two, ten)
	}
}

func TestPlace(t *testing.T) {
	id := "00000000-0000-4000-8000-000000000001"
	for _, p := range []place{{7, id, "", ""}, {100, id, id, id}} {
		if got, ok := readPlace(p.String()); !ok || got != p {
			t.Error(p, got, ok)
		}
	}
	for _, s := range []string{"x", "7." + id, "-1." + id + "..", "7.$gt.."} {
		if _, ok := readPlace(s); ok {
			t.Error("accepted", s)
		}
	}
}

// Pages stay in order and miss nobody while the reader swipes people away.
func TestPick(t *testing.T) {
	id := func(i int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", i) }
	pool := []ranking{}
	for i := range 95 {
		pool = append(pool, ranking{id(i), i * 37 % 11})
	}
	at := place{to: id(94)}
	seen := []ranking{}
	for {
		order, next := pick(pool, at)
		seen = append(seen, order...)
		if next == at.to {
			break
		}
		// Everyone shown so far leaves the pool, the last one included.
		left := []ranking{}
		for _, r := range pool {
			if !slices.Contains(seen, r) {
				left = append(left, r)
			}
		}
		pool = left
		var ok bool
		if at, ok = readPlace(next); !ok {
			t.Fatal(next)
		}
	}
	if len(seen) != 95 {
		t.Fatal(len(seen))
	}
	for i := 1; i < len(seen); i++ {
		if !seen[i-1].before(seen[i]) {
			t.Fatal("out of order at", i)
		}
	}
}

func TestDiscoverRanksEveryone(t *testing.T) {
	h := newSwapHarness(t)
	save := func(name, country string, artists []string, prefer *preferences, want int) (p profile, raw string) {
		t.Helper()
		body := profile{Name: name, Handle: name, DOB: "1995-01-01", Country: country, Visible: true, Tags: map[string][]string{"artists": artists}, Preferences: prefer}
		data := h.call(name, "PUT", "/me", body, want)
		json.Unmarshal(data, &p)
		return p, string(data)
	}
	loved := []string{"A", "B", "C", "D", "E", "F"}
	me, raw := save("ari", "Spain", loved, &preferences{Country: "Japan"}, 200)
	if me.Preferences == nil || !strings.Contains(raw, `"Preferences":{"Country":"Japan"}`) {
		t.Fatal("preferences were not kept", raw)
	}
	save("ari", "Spain", loved, &preferences{Country: strings.Repeat("x", 101)}, 400)
	// An app that leaves preferences out does not lose them.
	if me, _ = save("ari", "Spain", loved, nil, 200); me.Preferences == nil || me.Preferences.Country != "Japan" {
		t.Fatal("preferences were lost")
	}
	const others = 70
	for i := range others {
		save(fmt.Sprintf("fan%02d", i), []string{"Japan", "spain ", "Peru"}[i%3], loved[:i%7], &preferences{Country: "Secretland"}, 200)
	}
	// Walks every page, swiping on the first card of each as a member would.
	walk := func(query string, swipe bool) (people []person) {
		t.Helper()
		after := ""
		for range 20 {
			raw := h.call("ari", "GET", "/people?"+query+"&after="+url.QueryEscape(after), nil, 200)
			if strings.Contains(string(raw), "Secretland") || strings.Contains(string(raw), "Preferences") {
				t.Fatal("someone else's preferences were shown")
			}
			var got page
			json.Unmarshal(raw, &got)
			people = append(people, got.People...)
			if got.Next == "" {
				return people
			}
			if swipe && len(got.People) > 0 {
				h.call("ari", "POST", "/action", action{Peer: got.People[len(got.People)-1].ID, Kind: "pass"}, 200)
			}
			after = got.Next
		}
		t.Fatal("pages never end")
		return
	}
	check := func(people []person, want int, sorted bool) {
		t.Helper()
		seen := map[string]bool{}
		for i, p := range people {
			if seen[p.ID] {
				t.Fatal(p.Name, "came twice")
			}
			seen[p.ID] = true
			if sorted && i > 0 && p.Score > people[i-1].Score {
				t.Fatal("a better match came later")
			}
		}
		if len(people) != want {
			t.Fatalf("got %d people, want %d", len(people), want)
		}
	}
	check(walk("country=", false), others, true)
	check(walk("country=Japan", false), 24, true)
	check(walk("country=Spain&country=peru", false), 46, true)
	h.call("ari", "GET", "/people?after=nonsense", nil, 400)
	h.call("ari", "GET", "/people?"+strings.Repeat("&country=x", 1)+strings.Repeat("&country=", 200), nil, 200)

	// Smaller pools still reach everyone once, even while swiping.
	old := poolSize
	poolSize = 40
	defer func() { poolSize = old }()
	check(walk("", true), others, false)
}
