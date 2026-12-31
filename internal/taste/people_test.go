package taste

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func TestSearchRequestsAndUnblock(t *testing.T) {
	h := newSwapHarness(t)
	ari := h.member("ari")
	save := func(name string, hidden []string, tags map[string][]string) profile {
		var p profile
		body := profile{Name: name, Handle: name, DOB: "1995-01-01", Visible: true, Bio: "private bio", Hidden: hidden, Tags: tags}
		json.Unmarshal(h.call(name, "PUT", "/me", body, 200), &p)
		return p
	}
	tala := save("tala", nil, map[string][]string{"film genres": {"Film Noir"}, "watched": {"Secret Film"}})
	moe := save("moe", []string{"artists"}, map[string][]string{"artists": {"Noir Désir"}})
	names := func(list []person) string {
		out := []string{}
		for _, p := range list {
			out = append(out, p.Name+":"+p.Relation)
		}
		return strings.Join(out, "|")
	}
	search := func(q, want string) {
		t.Helper()
		var got page
		json.Unmarshal(h.call("ari", "GET", "/people?q="+url.QueryEscape(q), nil, 200), &got)
		if names(got.People) != want {
			t.Fatalf("%q: got %q want %q", q, names(got.People), want)
		}
	}
	// Only a whole username finds someone. Taste and parts of names do not.
	search("noir", "")
	search("tal", "")
	search("secret film", "")
	search(".*", "")
	search("MOE", "moe:new")
	search(" @moe", "moe:new")
	h.call("ari", "GET", "/people?q="+strings.Repeat("x", 81), nil, 400)

	list := func(who, path, want string) string {
		t.Helper()
		raw := h.call(who, "GET", path, nil, 200)
		var got []person
		json.Unmarshal(raw, &got)
		if names(got) != want {
			t.Fatalf("%s %s: got %q want %q", who, path, names(got), want)
		}
		return string(raw)
	}
	act := func(who, peer, kind string, status int) {
		t.Helper()
		h.call(who, "POST", "/action", action{Peer: peer, Kind: kind}, status)
	}
	list("ari", "/requests", "")
	act("tala", ari.ID, "connect", 200)
	act("moe", ari.ID, "connect", 200)
	list("ari", "/requests", "moe:incoming|tala:incoming")
	list("tala", "/requests", "")
	act("ari", tala.ID, "connect", 200)
	list("ari", "/requests", "moe:incoming")
	// Friends can still be found by username.
	search("tala", "tala:friends")

	act("ari", tala.ID, "block", 200)
	search("tala", "")
	if raw := list("ari", "/blocked", "tala:blocked"); strings.Contains(raw, "private bio") || strings.Contains(raw, "Noir") {
		t.Fatal("blocked profile shows too much", raw)
	}
	list("tala", "/blocked", "")
	// The blocked member cannot lift it.
	act("tala", ari.ID, "unblock", 200)
	act("tala", ari.ID, "connect", 403)
	act("ari", tala.ID, "unblock", 200)
	list("ari", "/blocked", "")
	search("tala", "tala:new")
	act("ari", moe.ID, "unblock", 200)
	list("ari", "/requests", "moe:incoming")
	// So can people already passed, whose request is gone.
	act("ari", moe.ID, "pass", 200)
	search("moe", "moe:new")
}
