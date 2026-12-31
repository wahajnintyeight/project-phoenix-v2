package taste

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	monitor "go.mongodb.org/mongo-driver/event"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Lists carry each main photo, only to people who may see it, in few trips.
func TestListsLinkMainPhotos(t *testing.T) {
	var commands atomic.Int64
	db := testDatabaseWithOptions(t, options.Client().SetMonitor(&monitor.CommandMonitor{Started: func(_ context.Context, e *monitor.CommandStartedEvent) {
		if e.CommandName == "find" || e.CommandName == "aggregate" {
			commands.Add(1)
		}
	}}))
	store := &memoryStore{files: map[string][]byte{}}
	a := &api{db: db, photos: store, verify: func(_ context.Context, s string) (identity, error) { return identity{s, true}, nil }}
	call := func(who, method, path string, body any, status int, reply any) {
		t.Helper()
		data, _ := json.Marshal(body)
		r := httptest.NewRequest(method, path, bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer "+who)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s %s want %d got %d", who, method, path, status, w.Code)
		}
		if reply != nil {
			if err := json.Unmarshal(w.Body.Bytes(), reply); err != nil {
				t.Fatal(err)
			}
		}
	}
	me := map[string]profile{}
	for i, name := range []string{"ari", "tala", "noor"} {
		var p profile
		call(name, "PUT", "/me", profile{Name: name, Handle: name, DOB: "1995-01-01", Visible: true}, 200, nil)
		call(name, "POST", "/photos", filter{"JPEG": samplePhoto(t, i+1)}, 200, &p)
		me[name] = p
	}
	act := func(who, peer, kind string) {
		t.Helper()
		call(who, "POST", "/action", action{Peer: me[peer].ID, Kind: kind}, 200, nil)
	}
	people := func(path string) map[string]person {
		t.Helper()
		var list []person
		if strings.HasPrefix(path, "/people") || path == "/connections" {
			var out page
			call("ari", "GET", path, nil, 200, &out)
			list = out.People
		} else if path == "/chats" {
			var out []chat
			call("ari", "GET", path, nil, 200, &out)
			for _, c := range out {
				list = append(list, c.Person)
			}
		} else {
			call("ari", "GET", path, nil, 200, &list)
		}
		found := map[string]person{}
		for _, p := range list {
			found[p.Handle] = p
		}
		return found
	}
	linked := func(path, name string) {
		t.Helper()
		var direct map[string]string
		call("ari", "GET", "/photos/"+me[name].Photos[0]+"?link=1", nil, 200, &direct)
		if got := people(path)[name].Photo; got == "" || got != direct["URL"] {
			t.Fatalf("%s: %s has photo %q, want %q", path, name, got, direct["URL"])
		}
	}
	linked("/people", "tala")
	linked("/people", "noor")
	act("tala", "ari", "connect")
	linked("/requests", "tala")
	act("ari", "tala", "connect")
	linked("/connections", "tala")
	linked("/chats", "tala")

	// The first list has to look the photos up. After that, it is one trip for
	// the member and their connections, and one for the people.
	commands.Store(0)
	people("/people")
	if n := commands.Load(); n != 2 {
		t.Errorf("a list took %d reads, want 2", n)
	}

	for _, name := range []string{"tala", "noor"} {
		hide := me[name]
		hide.Visible = false
		call(name, "PUT", "/me", hide, 200, nil)
	}
	linked("/connections", "tala") // A friend still sees it. A stranger does not.
	if p, ok := people("/people")["noor"]; ok {
		t.Error("a hidden member is listed", p.Photo)
	}
	call("ari", "GET", "/photos/"+me["noor"].Photos[0]+"?link=1", nil, 404, nil)

	act("ari", "noor", "block")
	if p, ok := people("/blocked")["noor"]; !ok || p.Photo != "" {
		t.Error("a blocked member's photo is linked", ok, p.Photo)
	}
	call("ari", "GET", "/photos/"+me["noor"].Photos[0]+"?link=1", nil, 404, nil)
	call("nobody", "GET", "/photos/"+me["noor"].Photos[0]+"?link=1", nil, 404, nil)
	call("nobody", "GET", "/people", nil, 404, nil)
}
