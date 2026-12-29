package taste

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"go.mongodb.org/mongo-driver/mongo"
)

type testCatalogue struct {
	down    atomic.Bool
	lookups atomic.Int64
}

func (c *testCatalogue) search(_ context.Context, q, kind string, limit int) (musicPage, error) {
	return musicPage{Items: []music{song(1, 100)}, More: true}, nil
}
func (c *testCatalogue) album(_ context.Context, id string) (musicAlbum, error) {
	if id != "album" {
		return musicAlbum{}, mongo.ErrNoDocuments
	}
	gone := song(8, 100)
	gone.Playable = false
	return musicAlbum{ID: id, Tracks: []music{song(6, 100), gone, song(7, 100)}}, nil
}
func (c *testCatalogue) artist(_ context.Context, id string) (musicArtist, error) {
	return musicArtist{ID: id}, nil
}
func (c *testCatalogue) track(_ context.Context, id string) (music, error) {
	c.lookups.Add(1)
	if c.down.Load() {
		return music{}, &spotifyProviderError{status: 502}
	}
	for i := 1; i < 6; i++ {
		if s := song(i, 100); s.ID == id {
			return s, nil
		}
	}
	return music{}, mongo.ErrNoDocuments
}

func TestMusicService(t *testing.T) {
	status, body := 200, `{"Items":[{"ID":"a","Title":"Creep","Artists":[{"ID":"x","Name":"Radiohead"}],"Album":null,"Duration":239},{"ID":"","Title":"no"}],"More":true}`
	asked := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.String()
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Setenv("MUSIC_SERVICE_URL", server.URL)
	s := newMusicService()
	page, err := s.search(context.Background(), "a&type=b", "songs", 5)
	if err != nil || len(page.Items) != 1 || page.Items[0].Duration != 239 || !page.More || asked != "/search?limit=5&q=a%26type%3Db&type=songs" {
		t.Fatal(page, err, asked)
	}
	code := func(err error) int {
		if e, ok := err.(*spotifyProviderError); ok {
			return e.status
		}
		return 0
	}
	status = 404
	if _, err = s.track(context.Background(), "x"); err != mongo.ErrNoDocuments {
		t.Fatal(err)
	}
	status = 429
	if _, err = s.track(context.Background(), "x"); code(err) != 429 {
		t.Fatal(err)
	}
	status, body = 200, "<html>"
	if _, err = s.track(context.Background(), "x"); code(err) != 502 {
		t.Fatal(err)
	}
	server.Close()
	if _, err = s.track(context.Background(), "x"); code(err) != 502 {
		t.Fatal(err)
	}
}

func TestRooms(t *testing.T) {
	db := testDatabase(t)
	music := &testCatalogue{}
	var now atomic.Int64
	now.Store(1_000_000)
	a := &api{db: db, music: music, clock: now.Load, verify: func(_ context.Context, s string) (identity, error) { return identity{s, true}, nil }}
	send := func(u, m, path string, v any) (int, string) {
		b, _ := json.Marshal(v)
		r := httptest.NewRequest(m, path, strings.NewReader(string(b)))
		r.Header.Set("Authorization", "Bearer "+u)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	call := func(u, m, path string, v any, want int) string {
		t.Helper()
		code, body := send(u, m, path, v)
		if code != want {
			t.Fatalf("%s %s %s %v got %d want %d", u, m, path, v, code, want)
		}
		return body
	}
	view := func(s string) (r roomView) {
		t.Helper()
		if err := json.Unmarshal([]byte(s), &r); err != nil {
			t.Fatal(err, s)
		}
		return
	}
	create := func(s string) string {
		var q profile
		json.Unmarshal([]byte(call(s, "PUT", "/me", profile{Name: s, Handle: s, DOB: "1998-01-01", Visible: true, Hidden: []string{"artists"}, Tags: map[string][]string{"artists": {"secret"}}}, 200)), &q)
		return q.ID
	}
	host, guest, third, other := create("host"), create("guest"), create("third"), create("other")
	friends := func(u, x, v, y string) {
		call(u, "POST", "/action", action{Peer: y, Kind: "connect"}, 200)
		call(v, "POST", "/action", action{Peer: x, Kind: "connect"}, 200)
	}
	friends("host", host, "guest", guest)
	friends("host", host, "third", third)
	call("guest", "PUT", "/device", map[string]string{"Token": "ExpoPushToken[local_test_only]"}, 200)

	type start struct{ Peer, Track, Album, Nonce string }
	open := start{Peer: guest, Track: song(1, 0).ID, Nonce: newID()}
	call("host", "POST", "/rooms", start{Peer: other, Nonce: newID()}, 403)
	call("host", "POST", "/rooms", start{Peer: guest, Nonce: "x"}, 400)
	call("host", "POST", "/rooms", start{Peer: guest, Track: "nowhere0000", Nonce: newID()}, 404)
	music.down.Store(true)
	call("host", "POST", "/rooms", open, 502)
	music.down.Store(false)

	// The same tap sent four times at once opens one room and sends one invitation.
	var wait sync.WaitGroup
	ids := make([]string, 4)
	for i := range ids {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, body := send("host", "POST", "/rooms", open)
			var r roomView
			json.Unmarshal([]byte(body), &r)
			ids[i] = r.ID
		}()
	}
	wait.Wait()
	for _, id := range ids {
		if id == "" || id != ids[0] {
			t.Fatal(ids)
		}
	}
	path := "/rooms/" + ids[0]
	ctx := context.Background()
	if n, _ := a.c("events").CountDocuments(ctx, filter{"kind": "listen"}); n != 1 {
		t.Fatal("invitations", n)
	}
	var job pushJob
	if err := a.c("push_jobs").FindOne(ctx, filter{"kind": "listen"}).Decode(&job); err != nil {
		t.Fatal(err)
	}
	if title, body, _ := a.pushText(ctx, job); title != "host" || body != "Wants to listen to Song 1 with you." {
		t.Fatal(title, body)
	}
	if s := call("guest", "GET", "/events", nil, 200); !strings.Contains(s, ids[0]) {
		t.Fatal("the invitation should be in the chat", s)
	}

	r := view(call("guest", "GET", path, nil, 200))
	if r.Host != host || r.Status != "playing" || len(r.Members) != 2 || r.Members[1].State != "invited" || r.Queue[0].Track.Title != "Song 1" {
		t.Fatal(r)
	}
	if s := call("guest", "GET", path, nil, 200); strings.Contains(s, "secret") || strings.Contains(s, "1998") {
		t.Fatal("private details", s)
	}
	for _, u := range []string{"other", "third"} {
		call(u, "GET", path, nil, 404)
		call(u, "POST", path+"/join", nil, 404)
	}
	// A late joiner lands where the music is.
	now.Add(42_000)
	call("host", "GET", path, nil, 200)
	r = view(call("guest", "POST", path+"/join", nil, 200))
	if at := r.Position + float64(r.Now-r.At)/1000; at != 42 || r.Members[1].State != "here" || r.Host != host {
		t.Fatal(at, r)
	}
	do := func(u string, c command, want int) roomView {
		t.Helper()
		if c.Nonce == "" {
			c.Nonce = newID()
		}
		s := call(u, "POST", path+"/commands", c, want)
		if want != 200 {
			return roomView{}
		}
		return view(s)
	}
	do("guest", command{Command: "pause", Version: r.Version}, 403)
	looked := music.lookups.Load()
	do("guest", command{Command: "add", Track: song(2, 0).ID, Version: r.Version}, 403)
	if music.lookups.Load() != looked {
		t.Fatal("a refused command should not reach the catalogue")
	}
	add := command{Command: "add", Track: song(2, 0).ID, Version: r.Version, Nonce: newID()}
	r = do("host", add, 200)
	r = do("host", add, 200)
	if len(r.Queue) != 2 || r.Queue[1].By != host {
		t.Fatal("added twice", r.Queue)
	}
	do("host", command{Command: "pause", Version: r.Version - 1}, 409)
	r = do("host", command{Command: "add", Album: "album", Version: r.Version}, 200)
	if len(r.Queue) != 4 {
		t.Fatal("only what can be played", len(r.Queue))
	}
	do("host", command{Command: "add", Version: r.Version}, 400)

	// Two different commands at the same version: exactly one wins.
	codes := make([]int, 6)
	for i := range codes {
		wait.Add(1)
		go func() {
			defer wait.Done()
			codes[i], _ = send("host", "POST", path+"/commands", command{Command: "next", Version: r.Version, Nonce: newID()})
		}()
	}
	wait.Wait()
	won := 0
	for _, c := range codes {
		if c == 200 {
			won++
		} else if c != 409 {
			t.Fatal(codes)
		}
	}
	r = view(call("guest", "GET", path, nil, 200))
	if won != 1 || r.Current != r.Queue[1].ID {
		t.Fatal(codes, r.Current)
	}

	// The server moves on by itself, and both phones agree.
	now.Add(12_000)
	call("host", "GET", path, nil, 200)
	now.Add(93_000)
	x, y := view(call("host", "GET", path, nil, 200)), view(call("guest", "GET", path, nil, 200))
	if x.Current != r.Queue[2].ID || y.Current != x.Current || x.At != y.At || x.Version != y.Version {
		t.Fatal(x.Current, y.Current, x.At, y.At)
	}

	// A remark is pinned to its second for everyone, once, and never gets in the
	// way of the host.
	remark := map[string]any{"Entry": x.Current, "Position": 3.5, "Body": " ooh  the bass ", "Nonce": newID()}
	call("guest", "POST", path+"/moments", remark, 200)
	call("guest", "POST", path+"/moments", remark, 200)
	r = view(call("host", "GET", path, nil, 200))
	if len(r.Moments) != 1 || r.Moments[0].Body != "ooh the bass" || r.Moments[0].At != 3.5 || r.Moments[0].By != guest || r.Version != x.Version {
		t.Fatal(r.Moments, r.Version, x.Version)
	}
	call("other", "POST", path+"/moments", remark, 404)
	call("third", "POST", path+"/moments", remark, 404)
	for _, bad := range []map[string]any{
		{"Entry": x.Current, "Position": 1, "Body": " ", "Nonce": newID()},
		{"Entry": x.Current, "Position": 1, "Body": strings.Repeat("a", 121), "Nonce": newID()},
		{"Entry": x.Current, "Position": -1, "Body": "a", "Nonce": newID()},
		{"Entry": newID(), "Position": 1, "Body": "a", "Nonce": newID()},
	} {
		call("guest", "POST", path+"/moments", bad, 400)
	}

	call("guest", "POST", path+"/invite", map[string]string{"Peer": other}, 403)
	call("host", "POST", path+"/invite", map[string]string{"Peer": other}, 403)
	call("host", "POST", path+"/invite", map[string]string{"Peer": third}, 200)
	call("host", "POST", path+"/invite", map[string]string{"Peer": third}, 200)
	if n, _ := a.c("events").CountDocuments(ctx, filter{"kind": "listen", "peer": third}); n != 1 {
		t.Fatal("invited twice", n)
	}
	call("third", "POST", path+"/join", nil, 200)

	// Guests who blocked each other do not see each other.
	call("guest", "POST", "/action", action{Peer: third, Kind: "block"}, 200)
	if r = view(call("third", "GET", path, nil, 200)); len(r.Members) != 2 {
		t.Fatal("blocked guest shown", len(r.Members))
	}
	if len(r.Moments) != 0 {
		t.Fatal("a blocked guest's remark is shown")
	}
	// Blocking the host ends it for that guest at once.
	call("third", "POST", "/action", action{Peer: host, Kind: "block"}, 200)
	call("third", "GET", path, nil, 404)
	if s := call("third", "GET", "/rooms", nil, 200); strings.TrimSpace(s) != "[]" {
		t.Fatal(s)
	}
	if r = view(call("host", "GET", path, nil, 200)); len(r.Members) != 2 {
		t.Fatal(len(r.Members))
	}

	// The host leaves, the guest takes over and can steer.
	call("guest", "GET", path, nil, 200)
	call("host", "POST", path+"/leave", nil, 200)
	r = view(call("guest", "GET", path, nil, 200))
	if r.Host != guest {
		t.Fatal(r.Host)
	}
	do("guest", command{Command: "pause", Version: r.Version}, 200)
	call("guest", "DELETE", "/me", nil, 200)
	r = view(call("host", "POST", path+"/join", nil, 200))
	if r.Host != host || len(r.Members) != 1 || r.Status != "paused" {
		t.Fatal(r)
	}
	now.Add(roomEmpty)
	call("host", "GET", path, nil, 404)
	if s := call("host", "GET", "/rooms", nil, 200); strings.TrimSpace(s) != "[]" {
		t.Fatal(s)
	}

	// A handover to someone who blocked another guest puts that guest out in the
	// same answer, not the next one.
	fourth := create("fourth")
	friends("host", host, "fourth", fourth)
	friends("host", host, "other", other)
	r = view(call("host", "POST", "/rooms", start{Peer: other, Track: song(1, 0).ID, Nonce: newID()}, 200))
	path = "/rooms/" + r.ID
	call("other", "POST", path+"/join", nil, 200)
	call("host", "POST", path+"/invite", map[string]string{"Peer": fourth}, 200)
	call("fourth", "POST", path+"/join", nil, 200)
	call("host", "POST", path+"/leave", nil, 200)
	r = view(call("other", "GET", path, nil, 200))
	do("other", command{Command: "add", Track: song(2, 0).ID, Version: r.Version}, 200)
	call("host", "POST", path+"/join", nil, 200)
	call("other", "POST", path+"/leave", nil, 200)
	now.Add(1)
	call("other", "POST", path+"/join", nil, 200)
	call("fourth", "POST", "/action", action{Peer: other, Kind: "block"}, 200)
	// The song that guest queued no longer says who queued it.
	if s := call("fourth", "GET", path, nil, 200); strings.Contains(s, other) || !strings.Contains(s, "Song 2") {
		t.Fatal("a blocked guest is still named", s)
	}
	call("other", "GET", path, nil, 200)
	for range 2 {
		now.Add(10_000)
		call("fourth", "GET", path, nil, 200)
		call("other", "GET", path, nil, 200)
	}
	now.Add(11_000)
	call("other", "GET", path, nil, 404)
	if r = view(call("fourth", "GET", path, nil, 200)); r.Host != fourth {
		t.Fatal(r.Host)
	}

	call("host", "GET", "/music/search?q=creep&type=songs", nil, 200)
	for _, q := range []string{"q=&type=songs", "q=a&type=videos", "q=a&type=songs&limit=41"} {
		call("host", "GET", "/music/search?"+q, nil, 400)
	}
	call("host", "GET", "/music/albums/none", nil, 404)
	call("host", "GET", "/music/albums/a%2Fb", nil, 400)
}

func TestAudius(t *testing.T) {
	asked := ""
	body := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path + "?" + r.URL.Query().Get("query")
		if strings.HasSuffix(r.URL.Path, "/none") {
			w.WriteHeader(400)
			return
		}
		w.Write([]byte(body))
	}))
	defer server.Close()
	s := &musicService{open: &audius{server.URL, server.Client()}}
	good := `{"id":"NkQx","title":"Glow","duration":165,"bpm":87.5,"license":null,"permalink":"/ellerie/glow","is_streamable":true,"release_date":"2026-11-27T21:06:10Z","artwork":{"480x480":"https://a/480.jpg","mirrors":["x"]},"user":{"id":"u1","name":"ellerie"}}`
	bad := []string{}
	for _, change := range []string{`"is_stream_gated":true`, `"is_unlisted":true`, `"is_delete":true`, `"allowed_api_keys":["k"]`, `"license":"All rights reserved"`, `"license":"Attribution-NonCommercial"`, `"is_streamable":false`, `"duration":0`} {
		bad = append(bad, strings.TrimSuffix(good, "}")+","+change+"}")
	}
	body = `{"data":[` + strings.Join(append(bad, good), ",") + `]}`
	page, err := s.search(context.Background(), "glow", "indie", 20)
	if err != nil || len(page.Items) != 1 || asked != "/tracks/search?glow" {
		t.Fatal(page, err, asked)
	}
	m := page.Items[0]
	if m.ID != "audius:NkQx" || m.Source != "audius" || m.Link != "https://audius.co/ellerie/glow" || m.Artwork != "https://a/480.jpg" || m.BPM != 87.5 || m.Year != "2026" || m.Artists[0].Name != "ellerie" || !m.Playable {
		t.Fatal(m)
	}
	if _, err = s.search(context.Background(), "", "indie", 5); err != nil || asked != "/tracks/trending?" {
		t.Fatal(err, asked)
	}
	body = `{"data":` + good + `}`
	if m, err = s.track(context.Background(), "audius:NkQx"); err != nil || m.Title != "Glow" || asked != "/tracks/NkQx?" {
		t.Fatal(m, err, asked)
	}
	body = `{"data":` + bad[0] + `}`
	if _, err = s.track(context.Background(), "audius:NkQx"); err != invalid {
		t.Fatal("a song kept to supporters must not play", err)
	}
	if _, err = s.track(context.Background(), "audius:none"); err != mongo.ErrNoDocuments {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"audius:NkQx": true, "video000001": true, "audius:../x": false, "audius:": false, "NkQx": false} {
		if playableID(id) != want {
			t.Fatal(id)
		}
	}
}
