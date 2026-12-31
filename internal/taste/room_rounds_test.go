package taste

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mongoevent "go.mongodb.org/mongo-driver/event"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestHotRequestDatabaseRounds(t *testing.T) {
	const delay = 40 * time.Millisecond
	var count atomic.Int64
	var record atomic.Bool
	db := testDatabaseWithOptions(t, options.Client().SetMonitor(&mongoevent.CommandMonitor{
		Started: func(context.Context, *mongoevent.CommandStartedEvent) {
			if record.Load() {
				count.Add(1)
				time.Sleep(delay)
			}
		},
	}))
	ctx := context.Background()
	const now = int64(1_000_000)
	a := &api{db: db, music: &testCatalogue{}, clock: func() int64 { return now },
		verify: func(_ context.Context, s string) (identity, error) { return identity{s, true}, nil }}
	if err := a.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	host, guest := newID(), newID()
	for i, id := range []string{host, guest} {
		name := []string{"host", "guest"}[i]
		if _, err := a.c("profiles").InsertOne(ctx, member{ID: id, UID: name, Data: profile{ID: id, Handle: name}}); err != nil {
			t.Fatal(err)
		}
	}
	x := room{ID: newID(), Host: host, Last: now, Status: "ended", At: now,
		Members: []roomMember{{ID: host, Joined: now, Seen: now}, {ID: guest}}}
	if err := x.add(host, []music{song(1, 100)}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.c("rooms").InsertOne(ctx, x); err != nil {
		t.Fatal(err)
	}
	for _, e := range []edge{{host, guest, "connect"}, {guest, host, "connect"}} {
		if _, err := a.c("actions").InsertOne(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []event{
		{Seq: 1, Sender: host, Peer: guest, Kind: "message", Nonce: newID()},
		{Seq: 2, Sender: guest, Peer: host, Kind: "message", ReplyTo: 1, Nonce: newID()},
		{Seq: 3, Sender: guest, Peer: host, Kind: "message", ReplyTo: 1, Nonce: newID()},
	} {
		if _, err := a.c("events").InsertOne(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	shot := strings.Repeat("a", 32)
	if _, err := a.c("photos").InsertOne(ctx, photo{ID: shot, Owner: guest, JPEG: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.c("profiles").UpdateOne(ctx, filter{"_id": guest}, filter{"$set": filter{"data.photos": []string{shot}}}); err != nil {
		t.Fatal(err)
	}
	run := func(name, method, path, body string, commands int64) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer host")
		w := httptest.NewRecorder()
		count.Store(0)
		record.Store(true)
		start := time.Now()
		a.ServeHTTP(w, req)
		duration := time.Since(start)
		record.Store(false)
		if w.Code != 200 {
			t.Fatalf("%s returned %d: %s", name, w.Code, w.Body.String())
		}
		t.Logf("%s: %d Mongo commands, %s with %s delay per command", name, count.Load(), duration.Round(time.Millisecond), delay)
		if count.Load() != commands {
			t.Errorf("%s: want %d Mongo commands", name, commands)
		}
	}
	path := "/rooms/" + x.ID
	run("steady poll", "GET", path, "", 4)
	run("play", "POST", path+"/commands", `{"Command":"play","Version":1,"Nonce":"`+newID()+`"}`, 5)
	run("inbox with unread messages", "GET", "/chats", "", 6)
	run("history with two replies", "GET", "/events?peer="+guest, "", 3)
	run("people", "GET", "/people", "", 2)
	run("profile", "GET", "/me", "", 1)
	// Three at once, then whether these two may see each other.
	run("photo", "GET", "/photos/"+shot+"?link=1", "", 4)
}
