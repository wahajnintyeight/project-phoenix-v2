package taste

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func testSpotifyClient(t *testing.T) *spotifyClient {
	t.Helper()
	var client *spotifyClient
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if r.FormValue("grant_type") == "authorization_code" && (r.FormValue("code") != "good" && r.FormValue("code") != "refused" || r.FormValue("redirect_uri") != client.redirect) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			io.WriteString(w, `{"access_token":"`+cmp.Or(r.FormValue("code"), "test-token")+`","expires_in":3600}`)
			return
		case "/top/artists", "/top/tracks":
			if r.Header.Get("Authorization") != "Bearer good" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if r.URL.Path == "/top/artists" {
				io.WriteString(w, `{"items":[{"id":"a","name":"GIVĒON","external_urls":{"spotify":"https://open.spotify.com/artist/a"}},{"id":"b","name":"Odd link","external_urls":{"spotify":"javascript:1"}}]}`)
			} else {
				io.WriteString(w, `{"items":[{"id":"t","name":"Heartbreak Anniversary","artists":[{"name":"GIVĒON"}],"external_urls":{"spotify":"https://open.spotify.com/track/t"}}]}`)
			}
			return
		}
		io.WriteString(w, `{"artists":{"items":[{"id":"artist-mitski","name":"Mitski","external_urls":{"spotify":"https://open.spotify.com/artist/artist-mitski"}}]},"tracks":{"items":[{"id":"track-love","name":"My Love Mine All Mine","artists":[{"name":"Mitski"}],"external_urls":{"spotify":"https://open.spotify.com/track/track-love"}}]},"albums":{"items":[{"id":"album-land","name":"The Land Is Inhospitable and So Are We","artists":[{"name":"Mitski"}],"external_urls":{"spotify":"https://open.spotify.com/album/album-land"}}]}}`)
	}))
	t.Cleanup(server.Close)
	client = &spotifyClient{clientID: "test-client", clientSecret: "test-secret", tokenURL: server.URL + "/token", searchURL: server.URL + "/search", authorizeURL: server.URL + "/authorize", topURL: server.URL + "/top", redirect: "socialmobile://spotify", http: server.Client()}
	return client
}

func TestSpotifySearchNormalizesCatalogItemsAndReusesToken(t *testing.T) {
	var tokenCalls, searchCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			tokenCalls.Add(1)
			id, secret, ok := r.BasicAuth()
			if !ok || id != "client-id" || secret != "client-secret" || r.FormValue("grant_type") != "client_credentials" {
				t.Errorf("invalid token request")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"access_token":"access","expires_in":3600,"token_type":"Bearer"}`)
		case "/search":
			searchCalls.Add(1)
			if r.Header.Get("Authorization") != "Bearer access" || r.URL.Query().Get("q") != "Mitski" || r.URL.Query().Get("type") != "artist,track,album" || r.URL.Query().Get("market") != "ES" || r.URL.Query().Get("limit") != "6" {
				t.Errorf("unexpected search request: %s %s", r.Method, r.URL.String())
			}
			io.WriteString(w, `{"artists":{"items":[{"id":"a1","name":"Mitski","external_urls":{"spotify":"https://open.spotify.com/artist/a1"}}]},"tracks":{"items":[{"id":"t1","name":"My Love Mine All Mine","artists":[{"name":"Mitski"}],"external_urls":{"spotify":"https://open.spotify.com/track/t1"}}]},"albums":{"items":[{"id":"b1","name":"The Land Is Inhospitable and So Are We","artists":[{"name":"Mitski"}],"external_urls":{"spotify":"https://open.spotify.com/album/b1"}}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	service := &spotifyClient{clientID: "client-id", clientSecret: "client-secret", tokenURL: server.URL + "/token", searchURL: server.URL + "/search", http: server.Client()}
	for i := 0; i < 2; i++ {
		items, err := service.search(context.Background(), "Mitski", "ES")
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != 3 || items[0].Type != "artist" || items[1].Type != "track" || items[1].Subtitle != "Mitski" || items[2].Type != "album" || items[2].SpotifyURL != "https://open.spotify.com/album/b1" {
			t.Fatalf("unexpected items: %#v", items)
		}
	}
	if tokenCalls.Load() != 1 || searchCalls.Load() != 2 {
		t.Fatalf("token calls %d, search calls %d", tokenCalls.Load(), searchCalls.Load())
	}
}

func TestSpotifySearchRouteValidatesAndReturnsItems(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			io.WriteString(w, `{"access_token":"access","expires_in":3600}`)
			return
		}
		io.WriteString(w, `{"artists":{"items":[{"id":"a1","name":"Mitski"}]}}`)
	}))
	defer server.Close()
	a := &api{spotify: &spotifyClient{clientID: "id", clientSecret: "secret", tokenURL: server.URL + "/token", searchURL: server.URL + "/search", http: server.Client()}, verify: func(context.Context, string) (identity, error) { return identity{uid: "qa00", recent: true}, nil }}
	for _, query := range []string{"q=x&market=ES", "q=Mitski&market=Spain", "q=Mitski"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/catalog/music/search?"+query, nil)
		req.Header.Set("Authorization", "Bearer qa00")
		a.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("query %q returned %d", query, w.Code)
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/catalog/music/search?q=Mitski&market=ES", nil)
	req.Header.Set("Authorization", "Bearer qa00")
	a.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("valid search returned %d", w.Code)
	}
	var items []spotifyItem
	if err := json.Unmarshal(w.Body.Bytes(), &items); err != nil || len(items) != 1 || items[0].Name != "Mitski" {
		t.Fatalf("unexpected response %s", w.Body.String())
	}
}

func TestSpotifySearchPropagatesRateLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			io.WriteString(w, `{"access_token":"access","expires_in":3600}`)
			return
		}
		w.Header().Set("Retry-After", "23")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	a := &api{spotify: &spotifyClient{clientID: "id", clientSecret: "secret", tokenURL: server.URL + "/token", searchURL: server.URL + "/search", http: server.Client()}, verify: func(context.Context, string) (identity, error) { return identity{uid: "qa00", recent: true}, nil }}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/catalog/music/search?q=Radiohead&market=GB", nil)
	req.Header.Set("Authorization", "Bearer qa00")
	a.ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "23" {
		t.Fatalf("expected Spotify retry response, got %d and %q", w.Code, w.Header().Get("Retry-After"))
	}
}

func TestSpotifySearchRequiresServerCredentials(t *testing.T) {
	service := &spotifyClient{}
	if _, err := service.search(context.Background(), "Mitski", "US"); err != spotifyNotConfigured {
		t.Fatalf("expected unconfigured response, got %v", err)
	}
}
