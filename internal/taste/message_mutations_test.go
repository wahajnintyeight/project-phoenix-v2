package taste

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestMessageMutations(t *testing.T) {
	h := newSwapHarness(t)
	ari, tala, moe := h.member("ari"), h.member("tala"), h.member("moe")
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "connect"}, 200)
	h.call("tala", "POST", "/action", action{Peer: ari.ID, Kind: "connect"}, 200)
	n := 0
	send := func(who string, a action, status int) action {
		n++
		a.Nonce = fmt.Sprintf("aaaaaaaa-0000-4000-8000-%012d", n)
		h.call(who, "POST", "/action", a, status)
		return a
	}
	original := send("ari", action{Peer: tala.ID, Kind: "message", Body: "secret text"}, 200)
	var events []event
	events = nil
	json.Unmarshal(h.call("ari", "GET", "/events?peer="+tala.ID, nil, 200), &events)
	seq := events[0].Seq
	send("tala", action{Peer: ari.ID, Kind: "message-reaction", Body: "bad", Target: seq}, 400)
	send("moe", action{Peer: ari.ID, Kind: "message-reaction", Body: "👍", Target: seq}, 403)
	_ = moe
	reaction := send("tala", action{Peer: ari.ID, Kind: "message-reaction", Body: "👍", Target: seq}, 200)
	h.call("tala", "POST", "/action", reaction, 200)
	events = nil
	json.Unmarshal(h.call("ari", "GET", "/events?peer="+tala.ID, nil, 200), &events)
	if len(events) != 1 || events[0].Reactions[tala.ID] != "👍" {
		t.Fatal(events)
	}
	send("tala", action{Peer: ari.ID, Kind: "message-reaction", Body: "🔥", Target: seq}, 200)
	send("tala", action{Peer: ari.ID, Kind: "message-reaction", Body: "🔥", Target: seq}, 200)
	events = nil
	json.Unmarshal(h.call("ari", "GET", "/events?peer="+tala.ID, nil, 200), &events)
	if len(events[0].Reactions) != 0 {
		t.Fatal(events)
	}
	var inbox []chat
	if err := json.Unmarshal(h.call("ari", "GET", "/chats", nil, 200), &inbox); err != nil || len(inbox) != 1 || inbox[0].Unread != 0 || inbox[0].Last.Seq != seq {
		t.Fatal(inbox, err)
	}
	send("tala", action{Peer: ari.ID, Kind: "message-reaction", Body: "👍", Target: seq}, 200)
	send("tala", action{Peer: ari.ID, Kind: "message", Body: "reply", ReplyTo: seq}, 200)
	latest := h.events("ari", tala.ID)
	var older []event
	if err := json.Unmarshal(h.call("ari", "GET", fmt.Sprintf("/events?peer=%s&before=%d", tala.ID, latest[0].Seq), nil, 200), &older); err != nil || len(older) != 1 || older[0].Reactions[tala.ID] != "👍" {
		t.Fatal(older, err)
	}
	if _, err := h.a.c("events").UpdateOne(context.Background(), filter{"seq": seq}, filter{"$unset": filter{"fingerprint": ""}}); err != nil {
		t.Fatal(err)
	}
	send("tala", action{Peer: ari.ID, Kind: "message-delete", Target: seq}, 403)
	send("ari", action{Peer: tala.ID, Kind: "message-delete", Target: seq}, 200)
	h.call("ari", "POST", "/action", original, 200)
	raw := h.call("tala", "GET", "/events?peer="+ari.ID, nil, 200)
	if strings.Contains(string(raw), "secret text") {
		t.Fatal(string(raw))
	}
	json.Unmarshal(raw, &events)
	if len(events) != 2 || events[0].Quote == nil || !events[0].Quote.Deleted || !events[1].Deleted {
		t.Fatal(events)
	}
}
func TestChatNoticesAfterCommit(t *testing.T) {
	h := newSwapHarness(t)
	h.a.notices = make(chan chatNotice, 4)
	ari, tala := h.member("ari"), h.member("tala")
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "connect"}, 200)
	h.call("tala", "POST", "/action", action{Peer: ari.ID, Kind: "connect"}, 200)
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "message", Body: "hi", Nonce: "aaaaaaaa-0000-4000-8000-000000000001"}, 200)
	select {
	case got := <-h.a.notices:
		if got.UID != "ari" || got.Peer != tala.ID {
			t.Fatal(got)
		}
	default:
		t.Fatal("missing committed notification")
	}
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "message", Body: "", Nonce: "aaaaaaaa-0000-4000-8000-000000000002"}, 400)
	select {
	case got := <-h.a.notices:
		t.Fatal("notified failed transaction", got)
	default:
	}
}
func TestChatNoticePublisher(t *testing.T) {
	h := newSwapHarness(t)
	ari, tala := h.member("ari"), h.member("tala")
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "connect"}, 200)
	h.call("tala", "POST", "/action", action{Peer: ari.ID, Kind: "connect"}, 200)
	h.a.notices = make(chan chatNotice, 4)
	published := make(chan [2]string, 1)
	h.a.publishChatChange = func(a, b string) { published <- [2]string{a, b} }
	done := make(chan struct{})
	go func() { h.a.chatNoticeLoop(); close(done) }()
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "message", Body: "private text", Nonce: "aaaaaaaa-0000-4000-8000-000000000001"}, 200)
	select {
	case got := <-published:
		if got != [2]string{ari.ID, tala.ID} {
			t.Fatal(got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing publication")
	}
	close(h.a.notices)
	<-done
}
func TestChatNoticeQueueDoesNotBlock(t *testing.T) {
	a := &api{notices: make(chan chatNotice, 1)}
	a.queueChatNotice("uid", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	done := make(chan struct{})
	go func() { a.queueChatNotice("uid", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("full queue blocked request")
	}
}
