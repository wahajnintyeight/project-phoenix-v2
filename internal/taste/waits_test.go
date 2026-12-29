package taste

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWaits(t *testing.T) {
	a := &api{db: testDatabase(t), music: &testCatalogue{}, verify: func(_ context.Context, s string) (identity, error) { return identity{s, true}, nil }}
	call := func(u, m, path string, v, out any) time.Duration {
		t.Helper()
		b, _ := json.Marshal(v)
		r := httptest.NewRequest(m, path, strings.NewReader(string(b)))
		r.Header.Set("Authorization", "Bearer "+u)
		w := httptest.NewRecorder()
		began := time.Now()
		a.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Errorf("%s %s %s: %d", u, m, path, w.Code)
		} else if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Error(err)
			}
		}
		return time.Since(began)
	}
	var host, guest profile
	call("host", "PUT", "/me", profile{Name: "host", Handle: "host", DOB: "1998-01-01", Visible: true}, &host)
	call("guest", "PUT", "/me", profile{Name: "guest", Handle: "guest", DOB: "1998-01-01", Visible: true}, &guest)

	// A change between two questions is not missed.
	var mark, next struct{ Mark string }
	call("guest", "GET", "/changes", nil, &mark)
	call("host", "POST", "/action", action{Peer: guest.ID, Kind: "connect"}, nil)
	if took := call("guest", "GET", "/changes?seen="+mark.Mark, nil, &next); took > 2*time.Second || next.Mark == mark.Mark {
		t.Fatal(took, mark, next)
	}
	// One that comes later ends the wait.
	go func() {
		time.Sleep(300 * time.Millisecond)
		call("guest", "POST", "/action", action{Peer: host.ID, Kind: "connect"}, nil)
	}()
	if took := call("host", "GET", "/changes?seen="+func() string { var m struct{ Mark string }; call("host", "GET", "/changes", nil, &m); return m.Mark }(), nil, nil); took < 200*time.Millisecond || took > 3*time.Second {
		t.Fatal(took)
	}

	var r, seen roomView
	call("host", "POST", "/rooms", map[string]string{"Peer": guest.ID, "Track": song(1, 0).ID, "Nonce": newID()}, &r)
	path := "/rooms/" + r.ID
	call("guest", "POST", path+"/join", nil, &seen)
	if seen.Tag == "" || seen.Tag == r.Tag {
		t.Fatal("joining should show", seen.Tag)
	}
	if took := call("guest", "GET", path+"?seen="+r.Tag, nil, &seen); took > 2*time.Second {
		t.Fatal("an old view should be answered at once", took)
	}
	for _, act := range []struct {
		path string
		body any
	}{
		{"/commands", command{Command: "pause", Version: seen.Version, Nonce: newID()}},
		{"/moments", map[string]any{"Entry": seen.Current, "Body": "ooh", "Position": 1, "Nonce": newID()}},
	} {
		done := make(chan roomView, 1)
		go func() {
			var v roomView
			call("guest", "GET", path+"?seen="+seen.Tag, nil, &v)
			done <- v
		}()
		time.Sleep(400 * time.Millisecond)
		began := time.Now()
		call("host", "POST", path+act.path, act.body, nil)
		v := <-done
		if time.Since(began) > 2*time.Second || v.Tag == seen.Tag || v.Status != "paused" || v.Held < 300 || len(v.Members) != 2 {
			t.Fatal(act.path, time.Since(began), v)
		}
		seen = v
	}
	if len(seen.Moments) != 1 {
		t.Fatal(seen.Moments)
	}
	// Somebody removed while waiting is told so.
	x := room{ID: r.ID, Members: []roomMember{{ID: host.ID}}, Rev: 1 << 40}
	go func() { time.Sleep(300 * time.Millisecond); a.tellRoom(r.ID, &x) }()
	if _, err := a.waitRoom(context.Background(), "guest", r.ID, seen.Tag); err == nil {
		t.Fatal("no longer a member")
	}
	if len(a.watchers) != 0 || len(a.listeners) != 0 {
		t.Fatal("left behind", a.watchers, a.listeners)
	}
	// The wait ends with the song.
	v := roomView{Status: "playing", Current: "x", Queue: []roomEntry{{ID: "x", Track: music{Duration: 10}}}, Position: 7, Now: 2000}
	if h := v.hold(); h != 1050*time.Millisecond {
		t.Fatal(h)
	}
}

// Three invitations tapped one after the other all arrive.
func TestInvitesTogether(t *testing.T) {
	a := &api{db: testDatabase(t), music: &testCatalogue{}, verify: func(_ context.Context, s string) (identity, error) { return identity{s, true}, nil }}
	call := func(u, m, path string, v, out any) int {
		b, _ := json.Marshal(v)
		r := httptest.NewRequest(m, path, strings.NewReader(string(b)))
		r.Header.Set("Authorization", "Bearer "+u)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if out != nil {
			json.Unmarshal(w.Body.Bytes(), out)
		}
		return w.Code
	}
	ids := map[string]string{}
	for _, u := range []string{"host", "one", "two", "three", "four", "five"} {
		var p profile
		call(u, "PUT", "/me", profile{Name: u, Handle: u, DOB: "1998-01-01", Visible: true}, &p)
		ids[u] = p.ID
		if u != "host" {
			call(u, "POST", "/action", action{Peer: ids["host"], Kind: "connect"}, nil)
			call("host", "POST", "/action", action{Peer: p.ID, Kind: "connect"}, nil)
		}
	}
	var r roomView
	call("host", "POST", "/rooms", map[string]string{"Peer": ids["one"], "Track": song(1, 0).ID, "Nonce": newID()}, &r)
	var wait sync.WaitGroup
	for _, u := range []string{"two", "three", "four", "five"} {
		wait.Add(1)
		go func() {
			defer wait.Done()
			began := time.Now()
			code := call("host", "POST", "/rooms/"+r.ID+"/invite", map[string]string{"Peer": ids[u]}, nil)
			t.Log(u, code, time.Since(began))
			if code != 200 {
				t.Error(u, code)
			}
		}()
	}
	wait.Wait()
	if call("host", "GET", "/rooms/"+r.ID, nil, &r); len(r.Members) != 6 {
		t.Fatal(r.Members)
	}
}
