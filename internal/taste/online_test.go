package taste

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestOnline(t *testing.T) {
	a := &api{}
	if a.online("ari") {
		t.Fatal("online before connecting")
	}
	f, unfollow := a.follow("tala")
	f.friends = map[string]string{"ari": "1"}
	<-f.news
	told := func() bool {
		select {
		case <-f.news:
			return true
		default:
			return false
		}
	}
	_, first := a.listener("ari")
	if !a.online("ari") || !told() {
		t.Fatal("arriving is news")
	}
	_, second := a.listener("ari")
	first(true)
	if !a.online("ari") || told() {
		t.Fatal("one connection of two is not leaving")
	}
	second(true)
	if a.online("ari") || !told() {
		t.Fatal("goodbye counts at once")
	}
	// Cut off and back in time: nobody notices.
	_, third := a.listener("ari")
	told()
	third(false)
	if !a.online("ari") || told() {
		t.Fatal("being cut off is not leaving yet")
	}
	_, fourth := a.listener("ari")
	if told() {
		t.Fatal("coming back is not news")
	}
	fourth(false)
	select {
	case <-f.news:
	case <-time.After(onlineGrace + 2*time.Second):
		t.Fatal("never told that they left")
	}
	if a.online("ari") || len(a.gone) != 0 {
		t.Fatal("still here", a.gone)
	}
	unfollow()
	if len(a.fans) != 0 {
		t.Fatal("fan kept")
	}
}

// Friends hear about each other over /live, at once and only friends do.
func TestPresence(t *testing.T) {
	h := newSwapHarness(t)
	ari, tala, zed := h.member("ari"), h.member("tala"), h.member("zed")
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "connect"}, 200)
	h.call("tala", "POST", "/action", action{Peer: ari.ID, Kind: "connect"}, 200)
	h.call("zed", "POST", "/action", action{Peer: ari.ID, Kind: "connect"}, 200)
	server := httptest.NewServer(h.a)
	defer server.Close()
	dial := func(uid, query string) *websocket.Conn {
		t.Helper()
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/live"+query, http.Header{"Authorization": {"Bearer " + uid}})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	bye := func(c *websocket.Conn) {
		c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		c.Close()
	}
	// The next word about friends, and how long it took. Syncs are skipped.
	hear := func(c *websocket.Conn, want map[string]bool) time.Duration {
		t.Helper()
		began := time.Now()
		c.SetReadDeadline(began.Add(3 * time.Second))
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			var p presence
			if json.Unmarshal(data, &p) != nil {
				continue
			}
			if !reflect.DeepEqual(p.Online, want) {
				t.Fatal("heard", p.Online, "want", want)
			}
			return time.Since(began)
		}
	}
	mine := dial("ari", "?friends=1")
	defer mine.Close()
	hear(mine, map[string]bool{tala.ID: false})
	// Zed only asked to connect, so the next word is still about Tala.
	stranger := dial("zed", "?friends=1")
	defer stranger.Close()
	hear(stranger, map[string]bool{})
	theirs := dial("tala", "")
	on := hear(mine, map[string]bool{tala.ID: true})
	var list []chat
	json.Unmarshal(h.call("ari", "GET", "/chats", nil, 200), &list)
	if len(list) != 1 || !list[0].Online {
		t.Fatal("the list disagrees", list)
	}
	bye(theirs)
	off := hear(mine, map[string]bool{tala.ID: false})
	t.Log("online after", on, "offline after", off)
	if on > 500*time.Millisecond || off > 500*time.Millisecond {
		t.Fatal("too slow", on, off)
	}
	// A new friend shows without connecting again, a blocked one goes quiet.
	h.call("ari", "POST", "/action", action{Peer: zed.ID, Kind: "connect"}, 200)
	hear(mine, map[string]bool{zed.ID: true})
	hear(stranger, map[string]bool{ari.ID: true})
	h.call("zed", "POST", "/action", action{Peer: ari.ID, Kind: "block"}, 200)
	bye(stranger)
	theirs = dial("tala", "")
	defer theirs.Close()
	hear(mine, map[string]bool{tala.ID: true})
}

// The same over /changes, for phones that cannot open /live.
func TestPresenceChanges(t *testing.T) {
	h := newSwapHarness(t)
	ari, tala := h.member("ari"), h.member("tala")
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "connect"}, 200)
	h.call("tala", "POST", "/action", action{Peer: ari.ID, Kind: "connect"}, 200)
	type reply struct {
		Mark, Friends string
		Online        map[string]bool
	}
	ask := func(path string) (v reply) {
		t.Helper()
		if err := json.Unmarshal(h.call("ari", "GET", path, nil, 200), &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if v := ask("/changes"); v.Online != nil {
		t.Fatal("nobody asked", v)
	}
	first := ask("/changes?seen=&friends=")
	if on, ok := first.Online[tala.ID]; !ok || on {
		t.Fatal(first)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, stop := h.a.listener("tala")
		t.Cleanup(func() { stop(true) })
	}()
	began := time.Now()
	next := ask("/changes?seen=" + first.Mark + "&friends=" + first.Friends)
	if took := time.Since(began); took < 200*time.Millisecond || took > time.Second || !next.Online[tala.ID] || next.Mark != first.Mark {
		t.Fatal(took, next)
	}
}

// Without /live, putting the app away is still news at once.
func TestAway(t *testing.T) {
	a := &api{verify: func(_ context.Context, s string) (identity, error) { return identity{s, true}, nil }}
	h := swapHarness{t, a}
	f, unfollow := a.follow("tala")
	defer unfollow()
	f.friends = map[string]string{"ari": "1"}
	<-f.news
	hear := func(want bool) {
		t.Helper()
		select {
		case <-f.news:
		case <-time.After(time.Second):
			t.Fatal("not told")
		}
		if a.online("ari") != want {
			t.Fatal("online should be", want)
		}
	}
	wait := func(app string) chan bool {
		done := make(chan bool)
		mark := a.mark("ari")
		go func() {
			h.call("ari", "GET", "/changes?app="+app+"&seen="+mark, nil, 200)
			close(done)
		}()
		return done
	}
	one := wait("one")
	hear(true)
	h.call("ari", "POST", "/away?app=two", nil, 200)
	if !a.online("ari") {
		t.Fatal("another phone said goodbye")
	}
	h.call("ari", "POST", "/away?app=one", nil, 200)
	hear(false)
	<-one
	// Said between two questions.
	h.call("ari", "GET", "/changes?app=one", nil, 200)
	hear(true)
	h.call("ari", "POST", "/away?app=one", nil, 200)
	hear(false)
	if len(a.byes) != 0 {
		t.Fatal("kept", a.byes)
	}
}
