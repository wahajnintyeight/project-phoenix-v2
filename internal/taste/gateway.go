package taste

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	firebase "firebase.google.com/go"
	"firebase.google.com/go/auth"
	"github.com/gorilla/websocket"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"google.golang.org/api/option"
	"project-phoenix/v2/internal/aws"
	"project-phoenix/v2/internal/db"
	"project-phoenix/v2/internal/signin"
)

type identity struct {
	uid    string
	recent bool
}
type api struct {
	db      *mongo.Database
	spotify *spotifyClient
	photos  photoStore
	music   catalogue
	clock   func() int64
	// verify checks a login here. confirm also asks Google whether it was
	// cancelled, which takes a network call.
	verify, confirm   func(context.Context, string) (identity, error)
	logins            *signin.Logins
	rarityMu          sync.Mutex
	rare              rarity
	rarityAt          time.Time
	mu                sync.Mutex
	listeners         map[string]map[chan bool]bool
	gone              map[string]time.Time // cut off, but may be back
	fans              map[*fan]bool
	byes              map[string]chan bool // by uid and app
	signals           map[string]int64
	watchers          map[string]map[held]bool
	counts            map[string]int
	minute            int64
	stored            map[string]string
	indexMu           sync.Mutex
	prepared          bool
	notices           chan chatNotice
	publishChatChange func(string, string)
	discover          *discoverCache
}

func Mount(next http.Handler, prefix string) http.Handler {
	dsn := os.Getenv("MONGO_URI")
	route := prefix + "/social"
	var h *api
	if dsn != "" && os.Getenv("MONGO_DB_NAME") != "" && os.Getenv("SOCIAL_ENABLED") != "false" {
		var err error
		h, err = newAPI(dsn)
		if err != nil {
			log.Print("Social gateway unavailable. Check configuration.")
		} else {
			go h.pushLoop()
			if h.photos != nil {
				go h.photoLoop()
			}
		}
	}
	photos := "mongo"
	if h != nil && h.photos != nil {
		photos = "s3"
	}
	social := http.StripPrefix(route, h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, route+"/") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Social-API", "1")
		w.Header().Set("X-Social-Storage", "mongo")
		w.Header().Set("X-Social-Photos", photos)
		w.Header().Set("X-Social-Features", "profile-photos, profile-widgets, photo-captions, blind-swap, listening-rooms")
		if h == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == route+"/ready" {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if err := h.db.RunCommand(ctx, bson.M{"ping": 1}).Err(); err != nil {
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
	logins, e := app.Auth(ctx)
	if e != nil {
		return nil, e
	}
	pool, e := db.NewMongoDB(dsn, os.Getenv("MONGO_DB_NAME"))
	if e != nil {
		return nil, e
	}
	database := pool.Client.Database(os.Getenv("MONGO_DB_NAME"))
	a := &api{db: database, notices: make(chan chatNotice, 128), spotify: newSpotifyClient(), music: newMusicService()}
	a.publishChatChange = publishChatChange
	a.discover = newDiscoverCache()
	go a.chatNoticeLoop()
	if store, _, e := aws.NewS3ServiceFromEnv(); e == nil {
		a.photos = store
	} else {
		log.Print("S3 is not configured. Social photos stay in MongoDB.")
	}
	a.logins = signin.NewLogins(database)
	a.verify = a.verifier(logins.VerifyIDToken)
	a.confirm = a.verifier(logins.VerifyIDTokenAndCheckRevoked)
	return a, nil
}

func (a *api) verifier(check func(context.Context, string) (*auth.Token, error)) func(context.Context, string) (identity, error) {
	return func(ctx context.Context, token string) (identity, error) {
		if signin.Own(token) {
			uid, at, e := a.logins.Check(ctx, token)
			return identity{uid, time.Since(at) < 5*time.Minute}, e
		}
		t, e := check(ctx, token)
		if e != nil || !signin.Allowed(t) {
			return identity{}, denied
		}
		return identity{t.UID, time.Now().Unix()-t.AuthTime < 300}, nil
	}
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
	arrived, limited := time.Now(), 12*time.Second
	if roomPoll(r) {
		limited += roomHold
	}
	ctx, cancel := context.WithTimeout(r.Context(), limited)
	defer cancel()
	verify := a.verify
	if r.Method == http.MethodDelete && r.URL.Path == "/me" && a.confirm != nil {
		// Deleting an account cannot be undone. Everything else accepts a
		// cancelled Google login until its token expires, within an hour.
		verify = a.confirm
	}
	user, e := verify(ctx, token)
	if e != nil {
		// A database that cannot answer has not refused anyone.
		if signin.Own(token) && e != signin.ErrUnknown {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(401)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == "/logout" {
		if a.logins != nil && signin.Own(token) {
			if a.logins.End(ctx, token) != nil {
				w.WriteHeader(503)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	key, most := user.uid, 150
	if roomPoll(r) {
		key, most = "poll:"+user.uid, 150
	} else if r.URL.Path == "/changes" {
		key, most = "changes:"+user.uid, 150
	}
	if !a.allow(key, most) {
		w.WriteHeader(429)
		return
	}
	if r.URL.Path == "/attachments" && r.Method == "POST" {
		if err := a.prepare(ctx); err != nil {
			w.WriteHeader(503)
			return
		}
		a.uploadAttachment(w, r.WithContext(ctx), user)
		return
	}
	if r.URL.Path == "/live" && r.Method == "GET" {
		a.live(w, r, user.uid, token)
		return
	}
	if r.URL.Path == "/changes" && r.Method == "GET" {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(a.changes(r, user.uid))
		return
	}
	if r.URL.Path == "/away" && r.Method == "POST" {
		a.away(user.uid, r.URL.Query().Get("app"))
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "true")
		return
	}
	limit := int64(32768)
	if r.Method == http.MethodPut && r.URL.Path == "/me" {
		limit = 131072 // full lists of picks, each with a cover
	}
	if r.Method == http.MethodPost && r.URL.Path == "/photos" {
		limit = 1400000 // 1 MiB JPEG encoded as base64 plus the JSON envelope
		if !a.allow("upload:"+user.uid, 20) {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	var result any
	var peer string
	var notice action
	if listening(r.URL.Path) {
		result, e = a.listen(ctx, user, r)
	} else if r.Method == "GET" || r.URL.Path == "/spotify" {
		page, key := a.discover.find(ctx, user.uid, r)
		if page != nil {
			result = page
		} else if result, peer, e = a.route(ctx, user, r); e == nil {
			a.discover.keep(ctx, key, result)
		}
	} else {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		if err = a.prepare(ctx); err != nil {
			w.WriteHeader(503)
			return
		}
		if r.Method == "POST" && r.URL.Path == "/action" {
			_ = json.Unmarshal(data, &notice)
		}
		session, err := a.db.Client().StartSession()
		if err != nil {
			w.WriteHeader(503)
			return
		}
		defer session.EndSession(ctx)
		result, e = session.WithTransaction(ctx, func(sc mongo.SessionContext) (any, error) {
			r.Body = io.NopCloser(bytes.NewReader(data))
			var reply any
			var err error
			reply, peer, err = a.route(sc, user, r)
			return reply, err
		})
		if mongo.IsDuplicateKeyError(e) {
			e = conflict
		}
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
		case mongo.ErrNoDocuments:
			code = 404
		case tooManyRequests:
			code = http.StatusTooManyRequests
		}
		var provider *spotifyProviderError
		if errors.As(e, &provider) {
			code = http.StatusBadGateway
			if provider.status == http.StatusTooManyRequests {
				code = http.StatusTooManyRequests
				if provider.retryAfter != "" {
					w.Header().Set("Retry-After", provider.retryAfter)
				}
			}
		}
		w.WriteHeader(code)
		return
	}
	if r.Method != "GET" {
		// Before anyone is told to refetch.
		a.discover.changed(r, notice.Kind, user.uid, peer)
		switch notice.Kind {
		case "message", "read", "message-reaction", "message-delete", "block", "pass":
			a.queueChatNotice(user.uid, notice.Peer)
		}
		switch notice.Kind {
		case "connect", "pass", "block":
			a.refriend(user.uid, peer)
		}
		a.signal(user.uid)
		if peer != "" {
			a.signal(peer)
		}
	}
	if v, ok := result.(*roomView); ok && v != nil {
		v.Now, v.Held = a.millis(), time.Since(arrived).Milliseconds()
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
	if a.signals == nil {
		a.signals = map[string]int64{}
	}
	a.signals[uid]++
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
	ch, stop := a.listener(uid)
	goodbye := false
	defer func() { stop(goodbye) }()
	// Apps from before this expect nothing but "sync".
	var moves chan bool
	var friends *fan
	var told presence
	if r.URL.Query().Has("friends") {
		f, unfollow := a.follow(uid)
		defer unfollow()
		friends, moves = f, f.news
	}
	done := make(chan bool, 1)
	// A phone that lost its network says nothing, so it is missed by this.
	const silence = 25 * time.Second
	go func() {
		c.SetReadLimit(256)
		c.SetReadDeadline(time.Now().Add(silence))
		c.SetPongHandler(func(string) error { return c.SetReadDeadline(time.Now().Add(silence)) })
		for {
			if _, _, e := c.ReadMessage(); e != nil {
				done <- websocket.IsCloseError(e, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived)
				return
			}
		}
	}()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	check := time.NewTicker(4 * time.Minute)
	defer check.Stop()
	// Nobody waits for this one, so it can ask Google.
	verify := a.confirm
	if verify == nil {
		verify = a.verify
	}
	for {
		select {
		case goodbye = <-done:
			return
		case <-moves:
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			now, e := a.statuses(ctx, friends)
			cancel()
			if e != nil {
				return // The app connects again and gets the full picture.
			}
			if news, any := told.changed(now); any {
				c.SetWriteDeadline(time.Now().Add(4 * time.Second))
				if c.WriteJSON(news) != nil {
					return
				}
			}
		case <-check.C:
			if _, e := verify(r.Context(), token); e != nil {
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
