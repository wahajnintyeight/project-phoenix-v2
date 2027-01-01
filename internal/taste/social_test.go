package taste

import (
	"context"

	"encoding/json"
	"fmt"
	"github.com/gorilla/websocket"
	"io"
	"net/http"
	"net/http/httptest"

	"strings"
	"testing"
	"time"
)

type ticketTransport struct {
	t    *testing.T
	sent *[]string
}

func (m ticketTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	var p struct{ Title, Body, Priority string }
	if err := json.Unmarshal(b, &p); err != nil {
		m.t.Fatal(err)
	}
	if p.Priority != "high" {
		m.t.Fatal("a sleeping phone would miss this")
	}
	*m.sent = append(*m.sent, p.Title+": "+p.Body)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":{"status":"ok"}}`))}, nil
}
func TestMatching(t *testing.T) {
	p := profile{Handle: "abc", Name: "N", DOB: "2008-02-29", Tags: map[string][]string{"artists": {"A", "a"}, "songs": {"B"}}}
	if p.valid(time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)) || !p.valid(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("birthday")
	}
	q := profile{Tags: map[string][]string{"artists": {"a", "A"}, "movies": {"B"}}}
	score, s := match(p, q, nil)
	if score != 41 || len(s) != 1 {
		t.Fatal(score, s)
	}
	// A shared artist beats a shared language, which is not taste.
	me := profile{Tags: map[string][]string{"artists": {"Mitski", "Arooj Aftab", "Radiohead"}, "languages": {"English"}, "intentions": {"New friends"}}}
	artist := profile{Tags: map[string][]string{"artists": {"Fairuz", "Arooj Aftab", "Anouar Brahem"}}}
	language := profile{Tags: map[string][]string{"artists": {"Aldous Harding"}, "languages": {"English"}, "intentions": {"New friends"}}}
	if score, s = match(me, artist, nil); score != 25 || len(s) != 1 {
		t.Fatal(score, s)
	}
	// It also beats a shared genre, even when that is all the other person filled in.
	me.Tags["genres"] = []string{"Pop"}
	artist.Tags["genres"] = []string{"Oud"}
	genre := profile{Tags: map[string][]string{"genres": {"Pop"}}}
	near, _ := match(me, artist, nil)
	if broad, _ := match(me, genre, nil); near != 23 || broad != 16 {
		t.Fatal(near, broad)
	}
	if score, s = match(me, language, nil); score != 0 || len(s) != 0 {
		t.Fatal(score, s)
	}
	// Films are listed as shared but do not move the score.
	film := profile{Tags: map[string][]string{"movies": {"Heat"}}}
	if score, s = match(film, film, nil); score != 0 || len(s) != 1 {
		t.Fatal(score, s)
	}
	// An artist few others picked says more than one everyone did.
	of := func(artists ...string) profile { return profile{Tags: map[string][]string{"artists": artists}} }
	rare := weigh([]profile{of("Hit", "Gem"), of("Hit", "Gem"), of("Hit"), of("Hit"), of("Hit")})
	mine := of("Hit", "Gem")
	common, _ := match(mine, of("Hit", "X"), rare)
	if gem, _ := match(mine, of("Gem", "X"), rare); gem <= common {
		t.Fatal(gem, common)
	}
}
func TestSocial(t *testing.T) {
	db := testDatabase(t)
	var e error
	a := &api{db: db, verify: func(_ context.Context, s string) (identity, error) {
		if s == "bad" {
			return identity{}, denied
		}
		return identity{s, true}, nil
	}}
	call := func(u, m, path string, v any, want int) string {
		t.Helper()
		b, _ := json.Marshal(v)
		r := httptest.NewRequest(m, path, strings.NewReader(string(b)))
		r.Header.Set("Authorization", "Bearer "+u)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s %v got %d want %d", u, path, v, w.Code, want)
		}
		return w.Body.String()
	}
	call("bad", "GET", "/me", nil, 401)
	create := func(s string) string {
		p := profile{Name: s, Handle: s, DOB: "1998-01-01", Visible: true, Hidden: []string{"artists"}, Tags: map[string][]string{"watched": {"secret"}, "artists": {"secret artist"}}}
		var q profile
		json.Unmarshal([]byte(call(s, "PUT", "/me", p, 200)), &q)
		return q.ID
	}
	x, y, z := create("one"), create("two"), create("three")
	for i := 0; i < 30; i++ {
		create(fmt.Sprintf("test%d", i))
	}
	raw := call("one", "GET", "/people", nil, 200)
	var page1, page2 page
	json.Unmarshal([]byte(raw), &page1)
	json.Unmarshal([]byte(call("one", "GET", "/people?after="+page1.Next, nil, 200)), &page2)
	if strings.Contains(raw, "1998-01-01") || strings.Contains(raw, "secret") || len(page1.People) != 30 || len(page2.People) != 2 {
		t.Fatal("paging/privacy")
	}
	act := func(u, p, k, b, n, room string, status int) {
		t.Helper()
		call(u, "POST", "/action", action{p, k, b, n, room, 0, 0, ""}, status)
	}
	const nonce = "00000000-0000-0000-0000-000000000001"
	const room = "00000000-0000-0000-0000-000000000002"
	const n = "00000000-0000-0000-0000-000000000003"
	call("two", "PUT", "/device", map[string]string{"Token": "ExpoPushToken[local_test_only]"}, 200)
	act("one", y, "connect", "", "", "", 200)
	act("one", y, "message", "hello", nonce, "", 403)
	act("two", x, "connect", "", "", "", 200)
	server := httptest.NewServer(a)
	defer server.Close()
	socket, _, e := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/live", http.Header{"Authorization": {"Bearer two"}})
	if e != nil {
		t.Fatal(e)
	}
	defer socket.Close()
	for i := 0; i < 2; i++ {
		act("one", y, "message", "hello", nonce, "", 200)
	}
	socket.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, e = socket.ReadMessage(); e != nil {
		t.Fatal(e)
	}
	var jobs int64
	if jobs, e = a.c("push_jobs").CountDocuments(context.Background(), filter{"kind": "message"}); e != nil || jobs != 1 {
		t.Fatal("push dedup", jobs, e)
	}
	sent := []string{}
	client := &http.Client{Transport: ticketTransport{t, &sent}}
	if !a.deliver(client) || !a.deliver(client) || a.deliver(client) {
		t.Fatal("expected request and message tickets")
	}
	if strings.Join(sent, "|") != "one: Wants to connect with you.|one: hello" {
		t.Fatal("notification text", sent)
	}
	if strings.Count(call("two", "GET", "/events", nil, 200), "hello") != 1 {
		t.Fatal("dedup")
	}
	act("one", y, "invite", "Mixed", room, room, 200)
	act("one", y, "join", "", n, room, 403)
	act("three", x, "connect", "", "", "", 200)
	act("one", z, "connect", "", "", "", 200)
	act("three", x, "join", "", n, room, 404)
	act("two", x, "join", "", n, room, 200)
	act("one", y, "recommend", "Film", n, room, 200)
	act("two", x, "block", "", "", "", 200)
	act("one", y, "message", "hello", nonce, "", 403)
	if strings.Contains(call("two", "GET", "/events", nil, 200), "hello") {
		t.Fatal("blocked history")
	}
	call("two", "DELETE", "/me", nil, 200)
	if strings.TrimSpace(call("two", "GET", "/me", nil, 200)) != "null" {
		t.Fatal("delete")
	}
}
