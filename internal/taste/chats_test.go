package taste

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestChats(t *testing.T) {
	h := newSwapHarness(t)
	ari, tala, moe, zed := h.member("ari"), h.member("tala"), h.member("moe"), h.member("zed")
	for _, p := range []profile{tala, moe, zed} {
		h.call("ari", "POST", "/action", action{Peer: p.ID, Kind: "connect"}, 200)
	}
	h.call("tala", "POST", "/action", action{Peer: ari.ID, Kind: "connect"}, 200)
	h.call("moe", "POST", "/action", action{Peer: ari.ID, Kind: "connect"}, 200)
	n := 0
	act := func(from string, to profile, kind, body, room string) {
		t.Helper()
		n++
		nonce := fmt.Sprintf("aaaaaaaa-0000-4000-8000-%012d", n)
		if kind == "invite" {
			nonce = room
		}
		h.call(from, "POST", "/action", action{to.ID, kind, body, nonce, room, 0, 0, ""}, 200)
	}
	var list []chat
	// "name:last text:unread" for each row.
	inbox := func(who string) string {
		list = nil
		if err := json.Unmarshal(h.call(who, "GET", "/chats", nil, 200), &list); err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, c := range list {
			last := "-"
			if c.Last != nil {
				last = c.Last.Kind + " " + c.Last.Body
			}
			out = append(out, fmt.Sprintf("%s:%s:%d", c.Person.Name, last, c.Unread))
		}
		return strings.Join(out, "|")
	}
	expect := func(who, want string) {
		t.Helper()
		if got := inbox(who); got != want {
			t.Fatalf("%s: got %q want %q", who, got, want)
		}
	}
	// Zed has not accepted, so is not a chat.
	expect("ari", "moe:-:0|tala:-:0")
	expect("zed", "")
	act("tala", ari, "message", "one", "")
	act("tala", ari, "message", "two", "")
	expect("ari", "tala:message two:2|moe:-:0")
	expect("tala", "ari:message two:0")
	act("moe", ari, "message", "hey", "")
	expect("ari", "moe:message hey:1|tala:message two:2")
	// Reading clears only that chat and does not reorder it.
	act("ari", tala, "read", fmt.Sprint(list[1].Last.Seq), "")
	expect("ari", "moe:message hey:1|tala:message two:0")
	// Replying counts as having seen what came before.
	act("ari", moe, "message", "hi", "")
	expect("ari", "moe:message hi:0|tala:message two:0")
	expect("moe", "ari:message hi:1")
	// A blind pick stays out of the preview and the count until both are in.
	const room = "11111111-1111-4111-8111-111111111111"
	act("ari", tala, "invite", "Movies", room)
	act("tala", ari, "join", "", room)
	act("tala", ari, "pick", "Stalker", room)
	expect("ari", "tala:join :1|moe:message hi:0")
	act("ari", tala, "pick", "Solaris", room)
	expect("ari", "tala:pick Solaris:0|moe:message hi:0")
	h.call("moe", "POST", "/action", action{Peer: ari.ID, Kind: "block"}, 200)
	expect("ari", "tala:pick Solaris:0")
	if strings.Contains(string(h.call("ari", "GET", "/chats", nil, 200)), "1995") {
		t.Fatal("birth date in inbox")
	}
}
