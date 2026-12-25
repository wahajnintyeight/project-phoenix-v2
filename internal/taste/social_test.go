package taste

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/gorilla/websocket"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type ticketTransport struct{ t *testing.T }

func (m ticketTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	if strings.Contains(string(b), "hello") || !strings.Contains(string(b), "new activity") {
		m.t.Fatal("private notification payload")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":{"status":"ok"}}`))}, nil
}
func TestMatching(t *testing.T) {
	p := profile{Handle: "abc", Name: "N", DOB: "2008-02-29", Tags: map[string][]string{"artists": {"A", "a"}, "songs": {"B"}}}
	if p.valid(time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)) || !p.valid(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("birthday")
	}
	q := profile{Tags: map[string][]string{"artists": {"a", "A"}, "movies": {"B"}}}
	score, s := match(p, q, [5]float64{35, 35, 15, 10, 5})
	if score != 100 || len(s) != 1 {
		t.Fatal(score, s)
	}
}
func TestSocial(t *testing.T) {
	dsn := os.Getenv("SOCIAL_TEST_DSN")
	if dsn == "" {
		t.Skip("set SOCIAL_TEST_DSN to a disposable empty database")
	}
	db, e := sql.Open("postgres", dsn)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	run := func(f string) {
		b, e := os.ReadFile(f)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = db.Exec(string(b)); e != nil {
			t.Fatal(e)
		}
	}
	run("up.sql")
	defer run("down.sql")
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
	if strings.Contains(raw, "1998") || strings.Contains(raw, "secret") || len(page1.People) != 30 || len(page2.People) != 2 {
		t.Fatal("paging/privacy")
	}
	act := func(u, p, k, b, n, room string, status int) {
		t.Helper()
		call(u, "POST", "/action", action{p, k, b, n, room}, status)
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
	var jobs int
	if e = db.QueryRow("SELECT count(*) FROM social.push_jobs WHERE kind='message'").Scan(&jobs); e != nil || jobs != 1 {
		t.Fatal("push dedup", jobs, e)
	}
	client := &http.Client{Transport: ticketTransport{t}}
	if !a.deliver(client) || !a.deliver(client) || a.deliver(client) {
		t.Fatal("expected request and message tickets")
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
