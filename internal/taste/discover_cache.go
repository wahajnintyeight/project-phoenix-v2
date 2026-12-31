package taste

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"project-phoenix/v2/internal/cache"
)

const (
	discoverKept = time.Minute
	// Far longer than any page is kept, so a version never restarts while a page
	// made under the old one is still around.
	versionKept = 24 * time.Hour
	// Redis has to beat the database to be worth asking.
	discoverWait = 150 * time.Millisecond
)

// shelf is the little of Redis that Discover needs.
type shelf interface {
	// get returns "" for each key that is missing.
	get(ctx context.Context, keys ...string) ([]string, error)
	put(ctx context.Context, key, value string, kept time.Duration) error
	bump(ctx context.Context, kept time.Duration, keys ...string) error
}

// discoverCache keeps pages of Discover for a minute. Each page is stored under
// the versions of its reader and of all profiles, so raising a version makes
// the pages made before it unreachable at once.
type discoverCache struct {
	shelf shelf
	// Unix nanoseconds until which Redis is left alone after a failure.
	paused atomic.Int64
}

func newDiscoverCache() *discoverCache {
	r := cache.GetInstance()
	if r == nil {
		return nil
	}
	client, ok := r.GetClient().(*redis.Client)
	if !ok || client == nil {
		return nil
	}
	return &discoverCache{shelf: redisShelf{client}}
}

func hashed(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "social:discover:" + hex.EncodeToString(sum[:])
}

const everyone = "social:discover:everyone"

func readerVersion(uid string) string { return hashed("reader", uid) }

// failed leaves Redis alone for longer than a page lives. If the failure lost a
// version change, the pages it should have hidden are gone by then.
func (d *discoverCache) failed(err error) {
	d.paused.Store(time.Now().Add(discoverKept + 5*time.Second).UnixNano())
	log.Print("Discover cache paused: ", err)
}

// find returns a stored page, and the key to store a fresh one under. The key
// is taken before the database is read, so a change made meanwhile wins. An
// empty key means the page must not be stored.
func (d *discoverCache) find(ctx context.Context, uid string, r *http.Request) (json.RawMessage, string) {
	q := r.URL.Query()
	if d == nil || r.Method != http.MethodGet || r.URL.Path != "/people" || strings.TrimSpace(q.Get("q")) != "" || time.Now().UnixNano() < d.paused.Load() {
		return nil, ""
	}
	ctx, cancel := context.WithTimeout(ctx, discoverWait)
	defer cancel()
	versions, err := d.shelf.get(ctx, everyone, readerVersion(uid))
	if err != nil {
		d.failed(err)
		return nil, ""
	}
	key := hashed("page", uid, strings.Join(countries(q["country"]), "\x01"), q.Get("after"), versions[0], versions[1])
	found, err := d.shelf.get(ctx, key)
	if err != nil {
		d.failed(err)
		return nil, ""
	}
	if found[0] == "" {
		return nil, key
	}
	return json.RawMessage(found[0]), key
}

func (d *discoverCache) keep(ctx context.Context, key string, result any) {
	if d == nil || key == "" {
		return
	}
	data, err := json.Marshal(result)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, discoverWait)
	defer cancel()
	if err = d.shelf.put(ctx, key, string(data), discoverKept); err != nil {
		d.failed(err)
	}
}

// changed hides pages that a finished request made out of date. peer is the
// login of the other member, when the action reached them.
func (d *discoverCache) changed(r *http.Request, kind, uid, peer string) {
	if d == nil {
		return
	}
	keys := []string{}
	switch r.URL.Path {
	case "/me", "/photos", "/spotify":
		// Anyone may have this profile on a page.
		keys = append(keys, everyone)
	case "/action":
		switch kind {
		case "connect", "pass", "block", "undo":
			keys = append(keys, readerVersion(uid))
			if peer != "" {
				keys = append(keys, readerVersion(peer))
			}
		case "unblock":
			// The other member's login is not known here.
			keys = append(keys, everyone)
		}
	}
	if len(keys) == 0 {
		return
	}
	// The change is saved, so this goes ahead even if the caller has left.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), discoverWait)
	defer cancel()
	if err := d.shelf.bump(ctx, versionKept, keys...); err != nil {
		d.failed(err)
	}
}

type redisShelf struct{ client *redis.Client }

func (s redisShelf) get(ctx context.Context, keys ...string) ([]string, error) {
	found, err := s.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	out := make([]string, len(keys))
	for i, v := range found {
		out[i], _ = v.(string)
	}
	return out, nil
}
func (s redisShelf) put(ctx context.Context, key, value string, kept time.Duration) error {
	return s.client.Set(ctx, key, value, kept).Err()
}
func (s redisShelf) bump(ctx context.Context, kept time.Duration, keys ...string) error {
	_, err := s.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
		for _, k := range keys {
			p.Incr(ctx, k)
			p.Expire(ctx, k, kept)
		}
		return nil
	})
	return err
}
