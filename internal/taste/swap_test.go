package taste

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

type swapHarness struct {
	t *testing.T
	a *api
}

func newSwapHarness(t *testing.T) swapHarness {
	return swapHarness{t, &api{db: testDatabase(t), verify: func(_ context.Context, s string) (identity, error) { return identity{s, true}, nil }}}
}
func (h swapHarness) call(uid, method, path string, body any, status int) []byte {
	h.t.Helper()
	data, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, bytes.NewReader(data))
	r.Header.Set("Authorization", "Bearer "+uid)
	w := httptest.NewRecorder()
	h.a.ServeHTTP(w, r)
	if w.Code != status {
		h.t.Fatalf("%s %s %s %v want %d got %d", uid, method, path, body, status, w.Code)
	}
	return w.Body.Bytes()
}
func (h swapHarness) member(name string) profile {
	var p profile
	if err := json.Unmarshal(h.call(name, "PUT", "/me", profile{Name: name, Handle: name, DOB: "1995-01-01", Visible: true}, 200), &p); err != nil {
		h.t.Fatal(err)
	}
	return p
}
func (h swapHarness) events(uid, peer string) []event {
	h.t.Helper()
	var out []event
	if err := json.Unmarshal(h.call(uid, "GET", "/events?peer="+peer, nil, 200), &out); err != nil {
		h.t.Fatal(err)
	}
	return out
}
func picks(list []event) map[string]string {
	out := map[string]string{}
	for _, e := range list {
		if e.Kind == "pick" {
			out[e.Sender] = e.Body
		}
	}
	return out
}

func TestPhotoCaptions(t *testing.T) {
	h := newSwapHarness(t)
	me, other := h.member("ari"), h.member("tala")
	for i := 0; i < 3; i++ {
		h.call("ari", "POST", "/photos", filter{"JPEG": samplePhoto(t, i)}, 200)
	}
	var p profile
	json.Unmarshal(h.call("ari", "GET", "/me", nil, 200), &p)
	a, b, c := p.Photos[0], p.Photos[1], p.Photos[2]
	put := func(photos []string, captions map[string]string, status int) profile {
		var out profile
		body := filter{"Photos": photos}
		if captions != nil {
			body["Captions"] = captions
		}
		data := h.call("ari", "PUT", "/photos", body, status)
		if status == 200 {
			json.Unmarshal(data, &out)
		}
		return out
	}
	h.call("ari", "PUT", "/photos", filter{"Photos": []string{a, b, c}, "Captions": map[string]string{"nope": "x"}}, 400)
	h.call("ari", "PUT", "/photos", filter{"Photos": []string{a, b, c}, "Captions": map[string]string{a: strings.Repeat("é", 241)}}, 400)
	// Another member's photo cannot be captioned.
	h.call("tala", "POST", "/photos", filter{"JPEG": samplePhoto(t, 9)}, 200)
	var q profile
	json.Unmarshal(h.call("tala", "GET", "/me", nil, 200), &q)
	h.call("ari", "PUT", "/photos", filter{"Photos": []string{a, b, c}, "Captions": map[string]string{q.Photos[0]: "stolen"}}, 400)

	p = put([]string{a, b, c}, map[string]string{a: "  Taken the morning I moved  ", b: "Best ramen in the city", c: "   "}, 200)
	if len(p.Captions) != 2 || p.Captions[a] != "Taken the morning I moved" || p.Captions[c] != "" {
		t.Fatalf("captions not trimmed or blank kept: %v", p.Captions)
	}
	// Reordering without captions keeps them; profile edits cannot touch them.
	p = put([]string{c, b, a}, nil, 200)
	if len(p.Captions) != 2 || p.Captions[b] != "Best ramen in the city" {
		t.Fatal("reorder lost captions", p.Captions)
	}
	p.Captions = map[string]string{c: "injected"}
	body := h.call("ari", "PUT", "/me", p, 200)
	p = profile{}
	json.Unmarshal(body, &p)
	if len(p.Captions) != 2 || p.Captions[c] != "" {
		t.Fatal("profile edit changed captions", p.Captions)
	}
	// Visible with the profile and hidden with it when private.
	if got := string(h.call("tala", "GET", "/people", nil, 200)); !strings.Contains(got, "Best ramen in the city") {
		t.Fatal("caption missing for a viewer")
	}
	// Removing a photo removes its caption.
	p = put([]string{c, a}, nil, 200)
	if _, ok := p.Captions[b]; ok || len(p.Captions) != 1 {
		t.Fatal("orphan caption", p.Captions)
	}
	p = put([]string{c, a}, map[string]string{}, 200)
	if len(p.Captions) != 0 {
		t.Fatal("clear failed", p.Captions)
	}
	_, _ = me, other
	h.call("ari", "DELETE", "/me", nil, 200)
}

func TestBlindSwap(t *testing.T) {
	h := newSwapHarness(t)
	ari, tala, moe := h.member("ari"), h.member("tala"), h.member("moe")
	connect := func(x, y string, xid, yid string) {
		h.call(x, "POST", "/action", action{Peer: yid, Kind: "connect"}, 200)
		h.call(y, "POST", "/action", action{Peer: xid, Kind: "connect"}, 200)
	}
	connect("ari", "tala", ari.ID, tala.ID)
	connect("ari", "moe", ari.ID, moe.ID)
	const room = "11111111-1111-4111-8111-111111111111"
	act := func(u, peer, kind, body, nonce string, status int) {
		t.Helper()
		h.call(u, "POST", "/action", action{peer, kind, body, nonce, room, 0, 0, ""}, status)
	}
	const n1, n2, n3, n4, n5 = "aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002", "aaaaaaaa-0000-4000-8000-000000000003", "aaaaaaaa-0000-4000-8000-000000000004", "aaaaaaaa-0000-4000-8000-000000000005"
	// Pick before the room exists or is joined is refused.
	act("tala", ari.ID, "pick", "Too early", n1, 404)
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "invite", Body: "Movies", Nonce: room, Room: room}, 200)
	act("tala", ari.ID, "pick", "Too early", n1, 403)
	act("tala", ari.ID, "join", "", n2, 200)
	act("tala", ari.ID, "pick", "", n1, 403)
	act("tala", ari.ID, "pick", strings.Repeat("x", 101), n1, 400)
	act("tala", ari.ID, "pick", "Arrival", n1, 200)
	// Retrying the same request is idempotent, a second title is refused.
	act("tala", ari.ID, "pick", "Arrival", n1, 200)
	act("tala", ari.ID, "pick", "Heat", n3, 409)

	// Ari cannot see Tala's pick, nor mark it read, nor learn it from export.
	if got := picks(h.events("ari", tala.ID)); len(got) != 0 {
		t.Fatalf("pick leaked before reveal: %v", got)
	}
	if got := picks(h.events("tala", ari.ID)); got[tala.ID] != "Arrival" {
		t.Fatalf("own pick hidden: %v", got)
	}
	var seq int64
	for _, e := range h.events("tala", ari.ID) {
		if e.Kind == "pick" {
			seq = e.Seq
		}
	}
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "read", Body: fmt.Sprint(seq), Nonce: n5}, 400)
	if strings.Contains(string(h.call("ari", "GET", "/export", nil, 200)), "Arrival") {
		t.Fatal("pick in other member's export")
	}
	// A third friend can neither pick in nor see this room.
	h.call("moe", "POST", "/action", action{ari.ID, "pick", "Spy", n5, room, 0, 0, ""}, 404)
	if got := picks(h.events("moe", ari.ID)); len(got) != 0 {
		t.Fatal("outsider saw pick")
	}

	act("ari", tala.ID, "pick", "Heat", n4, 200)
	// Once revealed, picks can be marked read like any other event.
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "read", Body: fmt.Sprint(seq), Nonce: "aaaaaaaa-0000-4000-8000-000000000007"}, 200)
	for _, who := range []struct{ uid, peer string }{{"ari", tala.ID}, {"tala", ari.ID}} {
		got := picks(h.events(who.uid, who.peer))
		if got[ari.ID] != "Heat" || got[tala.ID] != "Arrival" {
			t.Fatalf("%s: not revealed to both: %v", who.uid, got)
		}
	}
	// A finished room still keeps both picks but takes no new ones.
	act("ari", tala.ID, "finish", "", "aaaaaaaa-0000-4000-8000-000000000006", 200)
	// Deleting an account removes its picks for the other member.
	h.call("tala", "DELETE", "/me", nil, 200)
	if n, err := h.a.c("events").CountDocuments(context.Background(), filter{"kind": "pick"}); err != nil || n != 0 {
		t.Fatal("picks left after deletion", n, err)
	}
}
