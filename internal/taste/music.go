package taste

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/mongo"
)

type credit struct{ ID, Name string }

// music is one song, album or artist. A song's ID is its YouTube video ID,
// which only the official player in the app uses, or an Audius ID after
// "audius:". No audio passes through here.
type music struct {
	ID, Type, Title string
	Artists         []credit
	Album           *credit
	Artwork         string
	Duration        float64
	Year            string
	Explicit        bool
	Disc, Number    int
	Playable        bool
	Version         string
	// Source is empty for YouTube. Link is where the song lives, which the
	// licence of Audius asks apps to show. BPM is 0 when unknown.
	Source, Link string
	BPM          float64
}
type musicPage struct {
	Items []music
	More  bool
}
type musicAlbum struct {
	ID, Title     string
	Artists       []credit
	Artwork, Year string
	Tracks        []music
}
type musicArtist struct {
	ID, Name, Artwork, About string
	Songs, Albums, Singles   []music
	Partial                  bool
}

// catalogue keeps rooms apart from whoever supplies the music data.
type catalogue interface {
	search(ctx context.Context, q, kind string, limit int) (musicPage, error)
	album(ctx context.Context, id string) (musicAlbum, error)
	artist(ctx context.Context, id string) (musicArtist, error)
	track(ctx context.Context, id string) (music, error)
}

var musicID = regexp.MustCompile("^[A-Za-z0-9_-]{1,128}$")
var videoID = regexp.MustCompile("^[A-Za-z0-9_-]{11}$")

// musicService talks to the Python service on the private container network.
type musicService struct {
	base string
	http *http.Client
	open *audius
}

func newMusicService() *musicService {
	base := os.Getenv("MUSIC_SERVICE_URL")
	if base == "" {
		base = "http://music-service:8890"
	}
	return &musicService{strings.TrimRight(base, "/"), &http.Client{Timeout: 11 * time.Second}, newAudius()}
}
func (s *musicService) get(ctx context.Context, path string, out any) error {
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
	case http.StatusBadRequest:
		return invalid
	case http.StatusNotFound:
		return mongo.ErrNoDocuments
	default:
		return &spotifyProviderError{status: res.StatusCode}
	}
	if json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out) != nil {
		return &spotifyProviderError{status: http.StatusBadGateway}
	}
	return nil
}
func (s *musicService) search(ctx context.Context, q, kind string, limit int) (musicPage, error) {
	if kind == "indie" {
		return s.open.search(ctx, q, limit)
	}
	out := musicPage{}
	err := s.get(ctx, "/search?"+url.Values{"q": {q}, "type": {kind}, "limit": {strconv.Itoa(limit)}}.Encode(), &out)
	out.Items = listed(out.Items)
	return out, err
}
func (s *musicService) album(ctx context.Context, id string) (musicAlbum, error) {
	out := musicAlbum{}
	err := s.get(ctx, "/albums/"+id, &out)
	out.Tracks = listed(out.Tracks)
	return out, err
}
func (s *musicService) artist(ctx context.Context, id string) (musicArtist, error) {
	out := musicArtist{}
	err := s.get(ctx, "/artists/"+id, &out)
	out.Songs, out.Albums, out.Singles = listed(out.Songs), listed(out.Albums), listed(out.Singles)
	return out, err
}
func (s *musicService) track(ctx context.Context, id string) (music, error) {
	if audiusID.MatchString(id) {
		return s.open.track(ctx, id)
	}
	out := music{}
	err := s.get(ctx, "/tracks/"+id, &out)
	return out, err
}

// listed drops rows without an ID, which could be neither opened nor played.
func listed(rows []music) []music {
	out := []music{}
	for _, m := range rows {
		if m.ID != "" {
			out = append(out, m)
		}
	}
	return out
}

func (a *api) browse(ctx context.Context, u identity, r *http.Request) (any, error) {
	if r.Method != http.MethodGet {
		return nil, invalid
	}
	if !a.allow("music:"+u.uid, 60) {
		return nil, tooManyRequests
	}
	if r.URL.Path == "/music/search" {
		q := r.URL.Query()
		text, kind, limit := strings.Join(strings.Fields(q.Get("q")), " "), q.Get("type"), 20
		if s := q.Get("limit"); s != "" {
			var err error
			if limit, err = strconv.Atoi(s); err != nil || limit < 1 || limit > 40 {
				return nil, invalid
			}
		}
		if text == "" && kind != "indie" || utf8.RuneCountInString(text) > 100 || kind != "songs" && kind != "albums" && kind != "artists" && kind != "indie" {
			return nil, invalid
		}
		return a.music.search(ctx, text, kind, limit)
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/music/albums/"); ok && musicID.MatchString(id) {
		return a.music.album(ctx, id)
	}
	if id, ok := strings.CutPrefix(r.URL.Path, "/music/artists/"); ok && musicID.MatchString(id) {
		return a.music.artist(ctx, id)
	}
	return nil, invalid
}

// pick looks up what a member asked to play. The app sends IDs only, so nobody
// can put an invented title or length into a room.
func (a *api) pick(ctx context.Context, track, album string) ([]music, error) {
	if track != "" && album != "" {
		return nil, invalid
	}
	found := []music{}
	switch {
	case track != "":
		if !playableID(track) {
			return nil, invalid
		}
		m, err := a.music.track(ctx, track)
		if err != nil {
			return nil, err
		}
		found = append(found, m)
	case album != "":
		if !musicID.MatchString(album) {
			return nil, invalid
		}
		m, err := a.music.album(ctx, album)
		if err != nil {
			return nil, err
		}
		found = m.Tracks
	default:
		return nil, nil
	}
	out := []music{}
	for _, m := range found {
		if m.Playable && playableID(m.ID) {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil, invalid
	}
	return out, nil
}
