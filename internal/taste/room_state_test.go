package taste

import (
	"fmt"
	"testing"
)

func song(n int, seconds float64) music {
	return music{ID: fmt.Sprintf("video%06d", n), Type: "song", Title: fmt.Sprintf("Song %d", n), Duration: seconds, Playable: true}
}

// A room at time 0 with a host and a guest, both here, playing the first of
// three songs lasting 100, 200 and 300 s.
func testRoom(t *testing.T) *room {
	t.Helper()
	r := &room{Host: "host", Status: "ended", Version: 1, Members: []roomMember{{ID: "host", Joined: 1}, {ID: "guest"}}}
	r.join("guest", 0)
	r.Members[1].Joined = 2
	if err := r.add("host", []music{song(1, 100), song(2, 200), song(3, 300)}, 0); err != nil {
		t.Fatal(err)
	}
	return r
}
func (r *room) at() string {
	return fmt.Sprintf("%d %s", r.index(r.Current)+1, r.Status)
}

func TestRoomClock(t *testing.T) {
	r := testRoom(t)
	if r.at() != "1 playing" || r.position(40_000) != 40 {
		t.Fatal(r.at(), r.position(40_000))
	}
	version := r.Version
	r.settle(99_999)
	if r.at() != "1 playing" || r.Version != version {
		t.Fatal("moved on early", r.at())
	}
	// Two songs run out while nobody asks. The third starts when it should have.
	r.settle(310_000)
	if r.at() != "3 playing" || r.position(310_000) != 10 || r.Version != version+2 {
		t.Fatal(r.at(), r.position(310_000), r.Version)
	}
	r.settle(700_000)
	if r.at() != "3 ended" || r.position(900_000) != 300 {
		t.Fatal(r.at(), r.position(900_000))
	}
	// A song of unknown length never runs out on its own.
	r = testRoom(t)
	r.Queue[0].Track.Duration = 0
	r.settle(9_000_000)
	if r.at() != "1 playing" {
		t.Fatal(r.at())
	}
}

func TestRoomCommands(t *testing.T) {
	n := 0
	do := func(r *room, by, name string, now int64, c command) error {
		n++
		c.Command, c.Version = name, r.Version
		c.Nonce = fmt.Sprint(n)
		r.settle(now)
		return r.apply(by, c, nil, now)
	}
	here := func(r *room, now int64) {
		r.touch("host", now)
		r.touch("guest", now)
	}
	num := func(v float64) *float64 { return &v }
	to := func(v int) *int { return &v }
	for name, test := range map[string]struct {
		command string
		c       command
		now     int64
		err     error
		at      string
		pos     float64
	}{
		"pause":             {"pause", command{}, 20_000, nil, "1 paused", 20},
		"seek":              {"seek", command{Position: num(70)}, 5_000, nil, "1 playing", 70},
		"seek past the end": {"seek", command{Position: num(700)}, 5_000, nil, "1 playing", 100},
		"seek nowhere":      {"seek", command{}, 5_000, invalid, "1 playing", 5},
		"seek backwards":    {"seek", command{Position: num(-1)}, 5_000, invalid, "1 playing", 5},
		"next":              {"next", command{}, 5_000, nil, "2 playing", 0},
		"previous restarts": {"previous", command{}, 5_000, nil, "1 playing", 0},
		"unknown":           {"dance", command{}, 5_000, invalid, "1 playing", 5},
		"select nothing":    {"select", command{Entry: "no"}, 5_000, invalid, "1 playing", 5},
		"move too far":      {"move", command{Entry: "0", To: to(3)}, 5_000, invalid, "1 playing", 5},
	} {
		r := testRoom(t)
		if err := do(r, "host", test.command, test.now, test.c); err != test.err || r.at() != test.at || r.position(test.now) != test.pos {
			t.Errorf("%s: %v %s %v", name, err, r.at(), r.position(test.now))
		}
	}

	r := testRoom(t)
	first, second, third := r.Queue[0].ID, r.Queue[1].ID, r.Queue[2].ID
	if first == second || second == third {
		t.Fatal("entries need their own IDs")
	}
	// Moving and removing around the current song must not disturb it.
	if err := do(r, "host", "move", 10_000, command{Entry: first, To: to(2)}); err != nil || r.at() != "3 playing" || r.position(10_000) != 10 {
		t.Fatal(err, r.at())
	}
	if err := do(r, "host", "remove", 10_000, command{Entry: second}); err != nil || r.at() != "2 playing" || r.position(10_000) != 10 {
		t.Fatal(err, r.at())
	}
	if err := do(r, "host", "previous", 10_000, command{}); err != nil || r.at() != "2 playing" {
		t.Fatal("previous should restart first", err, r.at())
	}
	if err := do(r, "host", "previous", 11_000, command{}); err != nil || r.at() != "1 playing" || r.Current != third {
		t.Fatal("previous should go back", err, r.at())
	}
	// Removing the current song moves to the one after it, then runs out.
	if err := do(r, "host", "remove", 12_000, command{Entry: third}); err != nil || r.Current != first || r.Status != "playing" {
		t.Fatal(err, r.at())
	}
	if err := do(r, "host", "remove", 12_000, command{Entry: first}); err != nil || r.Current != "" || r.Status != "ended" || len(r.Queue) != 0 {
		t.Fatal(err, r.at())
	}
	if err := do(r, "host", "play", 12_000, command{}); err != invalid {
		t.Fatal("nothing to play", err)
	}
	if err := r.add("host", []music{song(4, 50)}, 12_000); err != nil || r.at() != "1 playing" {
		t.Fatal("an empty room should start its first song", err, r.at())
	}

	// Guests listen. They do not steer.
	r = testRoom(t)
	for _, name := range []string{"play", "pause", "seek", "next", "previous", "select", "add", "remove", "move"} {
		if err := do(r, "guest", name, 1_000, command{Entry: r.Current, Position: num(1), To: to(1)}); err != denied {
			t.Error(name, err)
		}
	}
	if err := do(r, "stranger", "ended", 1_000, command{Entry: r.Current}); err != denied {
		t.Fatal(err)
	}

	// The song ended hint counts only near the end, and only once.
	now := int64(96_000)
	here(r, now)
	if err := do(r, "guest", "ended", now, command{Entry: r.Current}); err != nil || r.at() != "1 playing" {
		t.Fatal("skipped by a guest", err, r.at())
	}
	was := r.Current
	for _, by := range []string{"guest", "host"} {
		if err := do(r, by, "ended", 98_000, command{Entry: was}); err != nil || r.at() != "2 playing" {
			t.Fatal(err, r.at())
		}
	}

	// A phone that is behind changes nothing, and a repeated tap acts once.
	c := command{Command: "next", Version: r.Version - 1, Nonce: "late"}
	if err := r.apply("host", c, nil, 99_000); err != conflict || r.at() != "2 playing" {
		t.Fatal(err, r.at())
	}
	c.Version = r.Version
	for i := 0; i < 2; i++ {
		if err := r.apply("host", c, nil, 99_000); err != nil || r.at() != "3 playing" {
			t.Fatal(err, r.at())
		}
	}
}

func TestRoomLimits(t *testing.T) {
	r := testRoom(t)
	many := make([]music, 300)
	for i := range many {
		many[i] = song(i, 10)
	}
	if err := r.add("host", many, 0); err != nil || len(r.Queue) != roomQueue || r.at() != "1 playing" {
		t.Fatal(err, len(r.Queue), r.at())
	}
	if err := r.add("host", many, 0); err != invalid || len(r.Queue) != roomQueue {
		t.Fatal(err, len(r.Queue))
	}
	for i := 0; i < 300; i++ {
		r.remember(fmt.Sprint(i))
	}
	if len(r.Nonces) != roomNonces || !r.used("299") || r.used("1") {
		t.Fatal(len(r.Nonces))
	}
}

func TestRoomPresence(t *testing.T) {
	r := testRoom(t)
	if r.touch("guest", 2_000) || !r.touch("guest", 6_000) || r.touch("stranger", 6_000) {
		t.Fatal("which polls are saved")
	}
	// The host goes quiet. A brief gap changes nothing.
	r.touch("guest", 29_000)
	r.settle(29_000)
	if r.Host != "host" || r.member("host").state(29_000) != "away" {
		t.Fatal(r.Host, r.member("host").state(29_000))
	}
	version := r.Version
	r.settle(30_000)
	if r.Host != "guest" || r.Version != version+1 {
		t.Fatal(r.Host)
	}
	r.touch("host", 31_000)
	r.settle(31_000)
	if r.Host != "guest" {
		t.Fatal("a returning host is an ordinary member")
	}
	r.leave("guest", 32_000)
	if r.Host != "host" || r.member("guest").state(32_000) != "invited" || r.Status != "playing" {
		t.Fatal(r.Host, r.Status)
	}
	// The last one out stops the music where it was.
	r.leave("host", 40_000)
	if r.Status != "paused" || r.position(500_000) != 40 {
		t.Fatal(r.Status, r.position(500_000))
	}
	if r.closed(639_999) || !r.closed(640_000) {
		t.Fatal("closing")
	}
	r.join("guest", 100_000)
	r.settle(100_000)
	if r.Host != "guest" {
		t.Fatal("somebody has to be able to press play", r.Host)
	}

	// The one who has been here longest takes over.
	r = testRoom(t)
	r.Members = append(r.Members, roomMember{ID: "older", Joined: 1, Seen: 40_000, Since: -5}, roomMember{ID: "newer", Joined: 1, Seen: 40_000, Since: 30_000})
	r.settle(40_000)
	if r.Host != "older" {
		t.Fatal(r.Host)
	}
	r.drop("older", 41_000)
	if r.Host != "newer" || r.member("older") != nil {
		t.Fatal(r.Host)
	}
}
