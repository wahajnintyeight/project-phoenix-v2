package taste

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	firebase "firebase.google.com/go"
	"fmt"
	"github.com/gorilla/websocket"
	"google.golang.org/api/option"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type identity struct {
	uid    string
	recent bool
}
type api struct {
	db        *sql.DB
	verify    func(context.Context, string) (identity, error)
	weights   [5]float64
	mu        sync.Mutex
	listeners map[string]map[chan bool]bool
	counts    map[string]int
	minute    int64
}

func Mount(next http.Handler, prefix string) http.Handler {
	dsn := os.Getenv("SOCIAL_DATABASE_URL")
	route := prefix + "/social"
	var h *api
	if dsn != "" {
		var err error
		h, err = newAPI(dsn)
		if err != nil {
			log.Print("Social gateway unavailable. Check configuration.")
		} else if os.Getenv("SOCIAL_PUSH") == "true" {
			go h.pushLoop()
		}
	}
	social := http.StripPrefix(route, h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, route+"/") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Social-API", "1")
		if h == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == route+"/ready" {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if _, err := h.db.ExecContext(ctx, `SELECT 1 FROM social.profiles, social.actions, social.events, social.devices, social.push_jobs, social.reports LIMIT 0`); err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		social.ServeHTTP(w, r)
	})
}
func newAPI(dsn string) (*api, error) {
	ctx := context.Background()
	app, e := firebase.NewApp(ctx, nil, option.WithCredentialsFile(os.Getenv("FIREBASE_AUTH_KEY_PATH")))
	if e != nil {
		return nil, e
	}
	auth, e := app.Auth(ctx)
	if e != nil {
		return nil, e
	}
	db, e := sql.Open("postgres", dsn)
	if e != nil {
		return nil, e
	}
	db.SetMaxOpenConns(12)
	a := &api{db: db, weights: [5]float64{35, 35, 15, 10, 5}}
	if raw := os.Getenv("SOCIAL_WEIGHTS"); raw != "" {
		var w []float64
		if json.Unmarshal([]byte(raw), &w) != nil || len(w) != 5 {
			return nil, invalid
		}
		for i, n := range w {
			if n < 0 || n > 100 {
				return nil, invalid
			}
			a.weights[i] = n
		}
	}
	a.verify = func(ctx context.Context, token string) (identity, error) {
		t, e := auth.VerifyIDTokenAndCheckRevoked(ctx, token)
		if e != nil || t == nil || t.UID == "" || (t.Firebase.SignInProvider != "google.com" && t.Firebase.SignInProvider != "apple.com") {
			return identity{}, denied
		}
		return identity{t.UID, time.Now().Unix()-t.AuthTime < 300}, nil
	}
	return a, nil
}

var invalid = errors.New("invalid")
var denied = errors.New("forbidden")
var conflict = errors.New("unavailable")

func (a *api) allow(key string, max int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	minute := time.Now().Unix() / 60
	if a.counts == nil || minute != a.minute {
		a.counts = map[string]int{}
		a.minute = minute
	}
	a.counts[key]++
	return a.counts[key] <= max
}
func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		w.WriteHeader(401)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	user, e := a.verify(ctx, token)
	if e != nil {
		w.WriteHeader(401)
		return
	}
	if !a.allow(user.uid, 150) {
		w.WriteHeader(429)
		return
	}
	if r.URL.Path == "/live" && r.Method == "GET" {
		a.live(w, r, user.uid, token)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32768)
	tx, e := a.db.BeginTx(ctx, nil)
	if e != nil {
		w.WriteHeader(503)
		return
	}
	defer tx.Rollback()
	result, peer, e := a.route(tx, user, r)
	if e == nil {
		e = tx.Commit()
	}
	if e != nil {
		code := 503
		switch e {
		case invalid:
			code = 400
		case denied:
			code = 403
		case conflict:
			code = 409
		case sql.ErrNoRows:
			code = 404
		}
		w.WriteHeader(code)
		return
	}
	if r.Method != "GET" {
		a.signal(user.uid)
		if peer != "" {
			a.signal(peer)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}
func read(r *http.Request, v any) bool {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}
func (a *api) signal(uid string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for ch := range a.listeners[uid] {
		select {
		case ch <- true:
		default:
		}
	}
}
func (a *api) live(w http.ResponseWriter, r *http.Request, uid, token string) {
	c, e := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if e != nil {
		return
	}
	defer c.Close()
	ch := make(chan bool, 1)
	a.mu.Lock()
	if a.listeners == nil {
		a.listeners = map[string]map[chan bool]bool{}
	}
	if a.listeners[uid] == nil {
		a.listeners[uid] = map[chan bool]bool{}
	}
	a.listeners[uid][ch] = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.listeners[uid], ch)
		if len(a.listeners[uid]) == 0 {
			delete(a.listeners, uid)
		}
		a.mu.Unlock()
	}()
	done := make(chan bool)
	go func() {
		defer close(done)
		c.SetReadLimit(256)
		c.SetReadDeadline(time.Now().Add(time.Minute))
		c.SetPongHandler(func(string) error { return c.SetReadDeadline(time.Now().Add(time.Minute)) })
		for {
			if _, _, e := c.ReadMessage(); e != nil {
				return
			}
		}
	}()
	tick := time.NewTicker(25 * time.Second)
	defer tick.Stop()
	check := time.NewTicker(4 * time.Minute)
	defer check.Stop()
	for {
		select {
		case <-done:
			return
		case <-check.C:
			if _, e := a.verify(r.Context(), token); e != nil {
				return
			}
		case <-tick.C:
			if c.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)) != nil {
				return
			}
		case <-ch:
			c.SetWriteDeadline(time.Now().Add(4 * time.Second))
			if c.WriteJSON("sync") != nil {
				return
			}
		}
	}
}
func pairID(x, y string) string {
	if x > y {
		x, y = y, x
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(x+y)))
}
