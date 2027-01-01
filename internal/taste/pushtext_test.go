package taste

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPreview(t *testing.T) {
	if got := preview("  two\n\nlines  "); got != "two lines" {
		t.Fatal(got)
	}
	if got := preview(strings.Repeat("é", 500)); utf8.RuneCountInString(got) != previewRunes || !strings.HasSuffix(got, "…") {
		t.Fatal(got)
	}
}

func TestBothLike(t *testing.T) {
	likes := func(hidden []string, artists ...string) profile {
		return profile{Hidden: hidden, Tags: map[string][]string{"artists": artists}}
	}
	if got := bothLike(likes(nil, "A", "B", "C"), likes(nil, "c", "b", "a")); got != " You both like c and b." {
		t.Fatal(got)
	}
	if got := bothLike(likes(nil, "A"), likes(nil, "A", "B")); got != " You both like A." {
		t.Fatal(got)
	}
	// Hidden taste stays hidden, on either side.
	if got := bothLike(likes([]string{"artists"}, "A"), likes(nil, "A")) + bothLike(likes(nil, "A"), likes([]string{"artists"}, "A")); got != "" {
		t.Fatal(got)
	}
}

func TestPushText(t *testing.T) {
	h := newSwapHarness(t)
	sent := []string{}
	client := &http.Client{Transport: ticketTransport{t, &sent}}
	// Delivers what is queued and returns the notifications sent.
	drain := func() string {
		sent = sent[:0]
		for h.a.deliver(client) {
		}
		return strings.Join(sent, "|")
	}
	expect := func(want string) {
		t.Helper()
		if got := drain(); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	join := func(name string, hidden []string) profile {
		p := profile{Name: name, Handle: name, DOB: "1995-01-01", Visible: true, Hidden: hidden, Tags: map[string][]string{"artists": {"Private Band"}, "movies": {"Heat", "Arrival", "Alien"}}}
		h.call(name, "PUT", "/me", p, 200)
		h.call(name, "PUT", "/device", map[string]string{"Token": "ExpoPushToken[" + name + "_device]"}, 200)
		var m member
		if err := h.a.c("profiles").FindOne(context.Background(), filter{"data.handle": name}).Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m.Data
	}
	ari, tala := join("ari", []string{"artists"}), join("tala", nil)
	const room = "11111111-1111-4111-8111-111111111111"
	n := 0
	act := func(from string, to profile, kind, body, room string) {
		t.Helper()
		n++
		nonce := "aaaaaaaa-0000-4000-8000-0000000000" + string(rune('0'+n/10)) + string(rune('0'+n%10))
		if kind == "invite" {
			nonce = room
		}
		h.call(from, "POST", "/action", action{to.ID, kind, body, nonce, room, 0, 0, ""}, 200)
	}
	act("ari", tala, "connect", "", "")
	expect("ari: Wants to connect with you. You both like Heat and Arrival.")
	act("tala", ari, "connect", "", "")
	expect("tala: It’s a match! You both like Heat and Arrival.")
	act("ari", tala, "message", "Free\ntonight?", "")
	expect("ari: Free tonight?")
	act("ari", tala, "invite", "Movies", room)
	expect("ari: Invited you to a Movies session.")
	act("tala", ari, "join", "", room)
	expect("tala: Joined your Movies session.")
	act("tala", ari, "recommend", "Heat", room)
	expect("tala: Recommended: Heat")
	act("ari", tala, "react", "♥", room)
	expect("ari: Reacted ♥ in your session.")
	act("tala", ari, "pick", "Stalker", room)
	expect("tala: Locked in a secret pick. Make yours to see both.")
	act("ari", tala, "pick", "Solaris", room)
	expect("ari: Both blind picks are in. Open to see them.")
	act("ari", tala, "finish", "", room)
	expect("ari: Ended your Movies session.")

	// The app hides a request from a hidden profile, so no alert names them.
	moe := join("moe", nil)
	h.call("moe", "POST", "/action", action{Peer: tala.ID, Kind: "connect"}, 200)
	moe.Visible = false
	h.call("moe", "PUT", "/me", moe, 200)
	expect("")
	if left, err := h.a.c("push_jobs").CountDocuments(context.Background(), filter{}); err != nil || left != 0 {
		t.Fatal("jobs left", left, err)
	}
}
