package taste

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
)

// Songs from Audius play in the app's own player, also with the screen off,
// because its Open Music License lets music players stream them. YouTube's
// rules do not allow that. The app streams from Audius itself, so no audio
// passes through here.
const audiusMark = "audius:"

var audiusID = regexp.MustCompile("^audius:[A-Za-z0-9]{1,20}$")

// playableID says whether a room can play this song.
func playableID(id string) bool { return videoID.MatchString(id) || audiusID.MatchString(id) }

type audius struct {
	base string
	http *http.Client
}

func newAudius() *audius {
	return &audius{"https://api.audius.co/v1", &http.Client{Timeout: 8 * time.Second}}
}

type audiusTrack struct {
	ID, Title, License, Permalink string
	Duration                      float64
	BPM                           float64
	Streamable                    bool            `json:"is_streamable"`
	Gated                         bool            `json:"is_stream_gated"`
	Unlisted                      bool            `json:"is_unlisted"`
	Deleted                       bool            `json:"is_delete"`
	Keys                          []string        `json:"allowed_api_keys"`
	Released                      string          `json:"release_date"`
	Warning                       string          `json:"parental_warning_type"`
	Artwork                       json.RawMessage `json:"artwork"`
	User                          struct{ ID, Name string }
}

// free reports whether anyone may play it in full. Uploaders can keep a song to
// supporters or to certain apps, or put it under a licence of their own.
func (t audiusTrack) free() bool {
	own := strings.ToLower(t.License)
	return t.ID != "" && t.Duration > 0 && t.Streamable && !t.Gated && !t.Unlisted && !t.Deleted && len(t.Keys) == 0 &&
		!strings.Contains(own, "all rights reserved") && !strings.Contains(own, "non")
}
func (t audiusTrack) music() music {
	var art map[string]any
	_ = json.Unmarshal(t.Artwork, &art)
	cover, _ := art["480x480"].(string)
	link := ""
	if strings.HasPrefix(t.Permalink, "/") {
		link = "https://audius.co" + t.Permalink
	}
	m := music{ID: audiusMark + t.ID, Type: "song", Title: t.Title, Artists: []credit{{t.User.ID, t.User.Name}}, Artwork: cover, Duration: t.Duration, Explicit: t.Warning == "Explicit", Playable: true, Source: "audius", Link: link}
	if len(t.Released) >= 4 {
		m.Year = t.Released[:4]
	}
	if t.BPM >= 40 && t.BPM <= 240 {
		m.BPM = t.BPM
	}
	return m
}
func (s *audius) get(ctx context.Context, path string, out any) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base+path, nil)
	if err != nil {
		return err
	}
	res, err := s.http.Do(r)
	if err != nil {
		return &spotifyProviderError{status: http.StatusBadGateway}
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest, http.StatusNotFound:
		return mongo.ErrNoDocuments
	default:
		return &spotifyProviderError{status: res.StatusCode}
	}
	if json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(out) != nil {
		return &spotifyProviderError{status: http.StatusBadGateway}
	}
	return nil
}

// search finds songs, or what is popular now when nothing was typed.
func (s *audius) search(ctx context.Context, q string, limit int) (musicPage, error) {
	// A few more than asked for, since some are left out.
	v := url.Values{"limit": {strconv.Itoa(limit + 10)}, "app_name": {"Tunescene"}}
	path := "/tracks/trending?"
	if q != "" {
		v.Set("query", q)
		path = "/tracks/search?"
	}
	var found struct{ Data []audiusTrack }
	out := musicPage{Items: []music{}}
	if err := s.get(ctx, path+v.Encode(), &found); err != nil {
		return out, err
	}
	for _, t := range found.Data {
		if !t.free() {
			continue
		}
		if len(out.Items) == limit {
			out.More = true
			break
		}
		out.Items = append(out.Items, t.music())
	}
	return out, nil
}
func (s *audius) track(ctx context.Context, id string) (music, error) {
	var found struct{ Data audiusTrack }
	if err := s.get(ctx, "/tracks/"+strings.TrimPrefix(id, audiusMark)+"?app_name=Tunescene", &found); err != nil {
		return music{}, err
	}
	if !found.Data.free() {
		return music{}, invalid
	}
	return found.Data.music(), nil
}
