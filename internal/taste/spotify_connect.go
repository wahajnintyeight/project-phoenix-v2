package taste

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/mongo/options"
)

// spotifyTaste is a snapshot the member chose to show. Tokens are never stored.
// It must stay out of match(): Spotify's terms forbid profiling with its data.
type spotifyTaste struct {
	Artists, Songs []spotifyPick
	Updated        time.Time
}
type spotifyPick struct{ Name, By, URL string }
type spotifyStart struct{ URL, Redirect string }

const spotifyTopLimit = "5"

var spotifyState = regexp.MustCompile(`^[A-Za-z0-9-]{16,64}$`)

func (s *spotifyClient) connectable() bool {
	return s != nil && s.clientID != "" && s.clientSecret != "" && s.redirect != ""
}

// start returns the Spotify consent page. The app makes the state, checks it when
// Spotify returns, and sends the code back with the member's own credentials.
func (s *spotifyClient) start(state string) (spotifyStart, error) {
	if !spotifyState.MatchString(state) {
		return spotifyStart{}, invalid
	}
	if !s.connectable() {
		return spotifyStart{}, spotifyNotConfigured
	}
	q := url.Values{"client_id": {s.clientID}, "response_type": {"code"}, "redirect_uri": {s.redirect}, "scope": {"user-top-read"}, "state": {state}, "show_dialog": {"true"}}
	return spotifyStart{s.authorizeURL + "?" + q.Encode(), s.redirect}, nil
}

func (s *spotifyClient) call(req *http.Request, v any) error {
	resp, err := s.http.Do(req)
	if err != nil {
		return &spotifyProviderError{status: http.StatusBadGateway}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &spotifyProviderError{status: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After")}
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v) != nil {
		return &spotifyProviderError{status: http.StatusBadGateway}
	}
	return nil
}

func (s *spotifyClient) top(ctx context.Context, token, kind string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.topURL+"/"+kind+"?time_range=medium_term&limit="+spotifyTopLimit, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return s.call(req, v)
}

func (s *spotifyClient) taste(ctx context.Context, code string) (*spotifyTaste, error) {
	if !s.connectable() {
		return nil, spotifyNotConfigured
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {s.redirect}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(s.clientID, s.clientSecret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var token spotifyToken
	if err = s.call(req, &token); err != nil {
		var provider *spotifyProviderError
		if errors.As(err, &provider) && provider.status == http.StatusBadRequest {
			return nil, invalid // expired or already used code
		}
		return nil, err
	}
	var artists struct{ Items []spotifyArtist }
	var tracks struct{ Items []spotifyTrack }
	if err = s.top(ctx, token.AccessToken, "artists", &artists); err == nil {
		err = s.top(ctx, token.AccessToken, "tracks", &tracks)
	}
	if err != nil {
		var provider *spotifyProviderError
		if errors.As(err, &provider) && provider.status == http.StatusForbidden {
			return nil, denied // app owner lacks Premium, or the member is not on the app's list
		}
		return nil, err
	}
	out := &spotifyTaste{Artists: []spotifyPick{}, Songs: []spotifyPick{}, Updated: time.Now().UTC().Truncate(time.Second)}
	for _, x := range artists.Items {
		if x.Name != "" {
			out.Artists = append(out.Artists, spotifyPick{Name: x.Name, URL: spotifyLink(x.ExternalURLs)})
		}
	}
	for _, x := range tracks.Items {
		if x.Name != "" {
			out.Songs = append(out.Songs, spotifyPick{x.Name, artistsLabel(x.Artists), spotifyLink(x.ExternalURLs)})
		}
	}
	return out, nil
}

func spotifyLink(urls map[string]string) string {
	if link := urls["spotify"]; strings.HasPrefix(link, "https://open.spotify.com/") {
		return link
	}
	return ""
}

// connectSpotify runs outside a transaction because a code works only once and a
// transaction may retry. The single update is atomic.
func (a *api) connectSpotify(ctx context.Context, m member, r *http.Request) (any, error) {
	var taste *spotifyTaste
	if r.Method == http.MethodPost {
		var x struct{ Code string }
		if !read(r, &x) || x.Code == "" || len(x.Code) > 2048 {
			return nil, invalid
		}
		if !a.allow("connect:"+m.UID, 6) {
			return nil, tooManyRequests
		}
		var err error
		if taste, err = a.spotify.taste(ctx, x.Code); err != nil {
			return nil, err
		}
	}
	var saved member
	err := a.c("profiles").FindOneAndUpdate(ctx, filter{"_id": m.ID}, filter{"$set": filter{"data.spotify": taste}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&saved)
	return saved.Data, err
}
