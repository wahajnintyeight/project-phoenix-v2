package taste

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestOnline(t *testing.T) {
	a, now := &api{}, time.Now()
	if a.online("ari", now) {
		t.Fatal("online before connecting")
	}
	_, first := a.listener("ari")
	_, second := a.listener("ari")
	first()
	if !a.online("ari", now.Add(time.Hour)) {
		t.Fatal("offline with a connection still open")
	}
	second()
	if !a.online("ari", time.Now()) {
		t.Fatal("offline as soon as the connection dropped")
	}
	if a.online("ari", time.Now().Add(onlineGrace)) {
		t.Fatal("online long after leaving")
	}
	a.left("tala", time.Now().Add(onlineGrace))
	if len(a.gone) != 1 {
		t.Fatal("kept someone who left long ago", a.gone)
	}
}

func TestChatsOnline(t *testing.T) {
	h := newSwapHarness(t)
	ari, tala := h.member("ari"), h.member("tala")
	h.member("zed")
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "connect"}, 200)
	h.call("tala", "POST", "/action", action{Peer: ari.ID, Kind: "connect"}, 200)
	h.call("zed", "POST", "/action", action{Peer: ari.ID, Kind: "connect"}, 200)
	online := func() bool {
		t.Helper()
		var list []chat
		if err := json.Unmarshal(h.call("ari", "GET", "/chats", nil, 200), &list); err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].Person.ID != tala.ID {
			t.Fatal("only friends belong here", list)
		}
		return list[0].Online
	}
	if online() {
		t.Fatal("online without the app open")
	}
	h.call("tala", "GET", "/changes", nil, 200)
	h.call("zed", "GET", "/changes", nil, 200)
	if !online() {
		t.Fatal("offline with the app open")
	}
	// Someone who only asked to connect is not reported to anyone.
	for _, path := range []string{"/requests", "/connections", "/people"} {
		if strings.Contains(string(h.call("ari", "GET", path, nil, 200)), "Online") {
			t.Fatal(path, "tells who is online")
		}
	}
}
