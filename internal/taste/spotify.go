package taste

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const spotifySearchLimit = 6

var (
	spotifyMarket        = regexp.MustCompile(`^[A-Z]{2}$`)
	spotifyNotConfigured = errors.New("spotify credentials are not configured")
	tooManyRequests      = errors.New("too many requests")
)

type spotifyProviderError struct {
	status     int
	retryAfter string
}

func (e *spotifyProviderError) Error() string { return "Spotify request failed" }

type spotifyClient struct {
	clientID     string
	clientSecret string
	tokenURL     string
	searchURL    string
	authorizeURL string
	topURL       string
	redirect     string
	http         *http.Client
	mu           sync.Mutex
	token        string
	tokenUntil   time.Time
}

func newSpotifyClient() *spotifyClient {
	return &spotifyClient{
		clientID:     strings.TrimSpace(os.Getenv("SPOTIFY_CLIENT_ID")),
		clientSecret: strings.TrimSpace(os.Getenv("SPOTIFY_CLIENT_SECRET")),
		tokenURL:     "https://accounts.spotify.com/api/token",
		searchURL:    "https://api.spotify.com/v1/search",
		authorizeURL: "https://accounts.spotify.com/authorize",
		topURL:       "https://api.spotify.com/v1/me/top",
		redirect:     strings.TrimSpace(os.Getenv("SPOTIFY_REDIRECT_URI")),
		http:         &http.Client{Timeout: 7 * time.Second},
	}
}

type spotifyItem struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Name       string `json:"name"`
	Subtitle   string `json:"subtitle"`
	SpotifyURL string `json:"spotifyUrl"`
}

type spotifyImage struct {
	URL string `json:"url"`
}

type spotifyArtist struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Images       []spotifyImage    `json:"images"`
	ExternalURLs map[string]string `json:"external_urls"`
}

type spotifyAlbum struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Artists      []spotifyArtist   `json:"artists"`
	Images       []spotifyImage    `json:"images"`
	ExternalURLs map[string]string `json:"external_urls"`
}

type spotifyTrack struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Artists      []spotifyArtist   `json:"artists"`
	Album        spotifyAlbum      `json:"album"`
	ExternalURLs map[string]string `json:"external_urls"`
}

type spotifyResults struct {
	Artists struct {
		Items []spotifyArtist `json:"items"`
	} `json:"artists"`
	Tracks struct {
		Items []spotifyTrack `json:"items"`
	} `json:"tracks"`
	Albums struct {
		Items []spotifyAlbum `json:"items"`
	} `json:"albums"`
}

type spotifyToken struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

func (s *spotifyClient) accessToken(ctx context.Context) (string, error) {
	if s == nil || s.clientID == "" || s.clientSecret == "" {
		return "", spotifyNotConfigured
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != "" && time.Now().Before(s.tokenUntil) {
		return s.token, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, strings.NewReader("grant_type=client_credentials"))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(s.clientID, s.clientSecret)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.http.Do(req)
	if err != nil {
		return "", &spotifyProviderError{status: http.StatusBadGateway}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", &spotifyProviderError{status: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After")}
	}
	var token spotifyToken
	if json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(&token) != nil || token.AccessToken == "" || token.ExpiresIn <= 0 {
		return "", &spotifyProviderError{status: http.StatusBadGateway}
	}
	s.token = token.AccessToken
	lifetime := time.Duration(token.ExpiresIn)*time.Second - time.Minute
	if lifetime < time.Second {
		lifetime = time.Second
	}
	s.tokenUntil = time.Now().Add(lifetime)
	return s.token, nil
}

func (s *spotifyClient) search(ctx context.Context, query, market string) ([]spotifyItem, error) {
	token, err := s.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(s.searchURL)
	if err != nil {
		return nil, &spotifyProviderError{status: http.StatusBadGateway}
	}
	params := u.Query()
	params.Set("q", query)
	params.Set("type", "artist,track,album")
	params.Set("market", market)
	params.Set("limit", "6")
	u.RawQuery = params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, &spotifyProviderError{status: http.StatusBadGateway}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, &spotifyProviderError{status: http.StatusBadGateway}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, &spotifyProviderError{status: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After")}
	}
	var found spotifyResults
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&found) != nil {
		return nil, &spotifyProviderError{status: http.StatusBadGateway}
	}
	items := make([]spotifyItem, 0, spotifySearchLimit*3)
	for _, artist := range found.Artists.Items {
		if artist.ID != "" && artist.Name != "" {
			items = append(items, spotifyItem{ID: artist.ID, Type: "artist", Name: artist.Name, Subtitle: "Artist", SpotifyURL: artist.ExternalURLs["spotify"]})
		}
	}
	for _, track := range found.Tracks.Items {
		if track.ID != "" && track.Name != "" {
			items = append(items, spotifyItem{ID: track.ID, Type: "track", Name: track.Name, Subtitle: artistsLabel(track.Artists), SpotifyURL: track.ExternalURLs["spotify"]})
		}
	}
	for _, album := range found.Albums.Items {
		if album.ID != "" && album.Name != "" {
			items = append(items, spotifyItem{ID: album.ID, Type: "album", Name: album.Name, Subtitle: artistsLabel(album.Artists), SpotifyURL: album.ExternalURLs["spotify"]})
		}
	}
	return items, nil
}

func artistsLabel(artists []spotifyArtist) string {
	names := make([]string, 0, len(artists))
	for _, artist := range artists {
		if artist.Name != "" {
			names = append(names, artist.Name)
		}
	}
	return strings.Join(names, ", ")
}
