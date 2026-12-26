package taste

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestConnectSpotify(t *testing.T) {
	a := &api{db: testDatabase(t), spotify: testSpotifyClient(t), weights: [5]float64{35, 35, 15, 10, 5}, verify: func(_ context.Context, s string) (identity, error) { return identity{s, true}, nil }}
	call := func(user, method, path, body string, code int) (p profile, raw string) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+user)
		a.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatal(method, path, w.Code, "want", code)
		}
		raw = w.Body.String()
		json.Unmarshal([]byte(raw), &p)
		return
	}
	state := "0123456789abcdef"
	me := `{"Name":"Ann","Handle":"ann","DOB":"1990-01-01","Visible":true,"Spotify":{"Artists":[{"Name":"Forged"}]}}`
	call("ann", "POST", "/spotify", `{"Code":"good"}`, 404) // no profile yet
	if p, _ := call("ann", "PUT", "/me", me, 200); p.Spotify != nil {
		t.Fatal("PUT /me accepted Spotify data")
	}
	call("bob", "PUT", "/me", strings.ReplaceAll(strings.ReplaceAll(me, "Ann", "Bob"), "ann", "bob"), 200)

	_, raw := call("ann", "GET", "/spotify?state="+state, "", 200)
	var s spotifyStart
	json.Unmarshal([]byte(raw), &s)
	u, err := url.Parse(s.URL)
	if err != nil || u.Query().Get("state") != state || u.Query().Get("scope") != "user-top-read" || u.Query().Get("redirect_uri") != s.Redirect || strings.Contains(raw, "test-secret") {
		t.Fatal(raw)
	}
	call("ann", "GET", "/spotify?state=short", "", 400)
	call("ann", "POST", "/spotify", `{"Code":""}`, 400)
	call("ann", "POST", "/spotify", `{"Code":"used"}`, 400)
	call("ann", "POST", "/spotify", `{"Code":"refused"}`, 403)

	p, raw := call("ann", "POST", "/spotify", `{"Code":"good"}`, 200)
	if p.Spotify == nil || len(p.Spotify.Artists) != 2 || p.Spotify.Artists[1].URL != "" || p.Spotify.Songs[0].By != "GIVĒON" || p.Spotify.Updated.IsZero() || strings.Contains(raw, "access") {
		t.Fatal(raw)
	}
	if p, _ = call("ann", "PUT", "/me", me, 200); p.Spotify == nil || p.Spotify.Artists[0].Name != "GIVĒON" {
		t.Fatal("editing the profile changed Spotify data")
	}
	_, raw = call("bob", "GET", "/people", "", 200)
	var found page
	json.Unmarshal([]byte(raw), &found)
	if len(found.People) != 1 || found.People[0].Spotify == nil || found.People[0].Score != 0 {
		t.Fatal(raw)
	}
	if p, _ = call("ann", "DELETE", "/spotify", "", 200); p.Spotify != nil || p.Name != "Ann" {
		t.Fatal("still connected")
	}
	if p, _ = call("ann", "GET", "/me", "", 200); p.Spotify != nil {
		t.Fatal("still stored")
	}
	a.spotify = &spotifyClient{}
	call("ann", "GET", "/spotify?state="+state, "", http.StatusServiceUnavailable)
}
