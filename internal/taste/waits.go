package taste

import (
	"context"
	"fmt"
	"hash/fnv"
	"net/http"
	"strconv"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
)

// Phones ask what is new and the answer waits until something is. It is as
// quick as a socket and works behind proxies that refuse one.
const (
	// Well under roomHere, because asking is also how a member stays present.
	roomHold    = 8 * time.Second
	changesHold = 12 * time.Second
)

// held is a room another member just saved, or nil to read it again.
type held chan *room

func (a *api) watchRoom(id string) (held, func()) {
	ch := make(held, 1)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.watchers == nil {
		a.watchers = map[string]map[held]bool{}
	}
	if a.watchers[id] == nil {
		a.watchers[id] = map[held]bool{}
	}
	a.watchers[id][ch] = true
	return ch, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.watchers[id], ch)
		if len(a.watchers[id]) == 0 {
			delete(a.watchers, id)
		}
	}
}

// tellRoom answers everybody waiting on a room. Only the latest state matters.
// Nobody may change x afterwards.
func (a *api) tellRoom(id string, x *room) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for ch := range a.watchers[id] {
		select {
		case old := <-ch:
			// Two saves can arrive here in the wrong order.
			if x != nil && old != nil && old.Rev > x.Rev {
				ch <- old
				continue
			}
		default:
		}
		ch <- x
	}
}

// tag names what the members can see of a room, to tell when it has changed.
func (r *room) tag(now int64) string {
	h := fnv.New64a()
	fmt.Fprint(h, r.ID, " ", r.Version, " ", r.states(now), " ", r.newest())
	return strconv.FormatUint(h.Sum64(), 36)
}

// waitRoom answers at once when the room is not as the member last saw it, and
// otherwise as soon as it changes.
func (a *api) waitRoom(ctx context.Context, uid, id, seen string) (*roomView, error) {
	if seen == "" {
		return a.pollRoom(ctx, uid, id)
	}
	// Watching first, so nothing is missed while reading.
	news, stop := a.watchRoom(id)
	defer stop()
	me, x, err := a.loadRoom(ctx, uid, id)
	if err != nil {
		return nil, err
	}
	out, err := a.changeLoadedRoom(ctx, me, id, x, func(*room, int64) error { return nil })
	if err != nil || out.Tag != seen {
		return out, err
	}
	timer := time.NewTimer(out.hold())
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return out, nil
	case x := <-news:
		if x == nil {
			return a.pollRoom(ctx, uid, id)
		}
		if x.member(me.ID) == nil {
			return nil, mongo.ErrNoDocuments
		}
		return a.showRoom(ctx, me, x, a.millis(), false)
	}
}

// hold is how long an unchanged room may keep somebody waiting. The next song
// starts by itself, so not beyond the end of this one.
func (v *roomView) hold() time.Duration {
	if v.Status == "playing" {
		for _, e := range v.Queue {
			if e.ID == v.Current && e.Track.Duration > 0 {
				left := time.Duration((e.Track.Duration-v.Position)*1000-float64(v.Now-v.At)) * time.Millisecond
				return max(0, min(roomHold, left+50*time.Millisecond))
			}
		}
	}
	return roomHold
}

// listener also marks the member online until it is stopped. Goodbye means the
// app closed it on purpose, rather than being cut off.
func (a *api) listener(uid string) (chan bool, func(goodbye bool)) {
	ch := make(chan bool, 1)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.listeners == nil {
		a.listeners = map[string]map[chan bool]bool{}
	}
	if a.listeners[uid] == nil {
		a.listeners[uid] = map[chan bool]bool{}
	}
	a.listeners[uid][ch] = true
	if len(a.listeners[uid]) == 1 {
		a.arrived(uid)
	}
	return ch, func(goodbye bool) {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.listeners[uid], ch)
		if len(a.listeners[uid]) == 0 {
			delete(a.listeners, uid)
			a.left(uid, goodbye)
		}
	}
}

// Marks from before a restart never match.
var started = strconv.FormatInt(time.Now().UnixNano(), 36)

func (a *api) mark(uid string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return started + "." + strconv.FormatInt(a.signals[uid], 36)
}

// changes is /live for a phone that cannot open one: it answers when there is
// something new for this member, or after a while. With friends in the address
// it also says who is online, and answers when that changes.
func (a *api) changes(r *http.Request, uid string) any {
	news, stop := a.listener(uid)
	q := r.URL.Query()
	goodbye := false
	bye, over := a.untilBye(uid, q.Get("app"))
	defer func() {
		goodbye = over() || goodbye
		stop(goodbye)
	}()
	var friends map[string]bool
	var moves chan bool
	look := func() {}
	if q.Has("friends") {
		f, unfollow := a.follow(uid)
		defer unfollow()
		<-f.news
		moves = f.news
		look = func() {
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			defer cancel()
			if now, err := a.statuses(ctx, f); err == nil {
				friends = now
			}
		}
		look()
	}
	if a.mark(uid) == q.Get("seen") && (friends == nil || presenceTag(friends) == q.Get("friends")) {
		timer := time.NewTimer(changesHold)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
		case <-timer.C:
		case <-news:
		case <-moves:
		case goodbye = <-bye:
		}
		look()
	}
	out := map[string]any{"Mark": a.mark(uid)}
	if friends != nil {
		out["Online"], out["Friends"] = friends, presenceTag(friends)
	}
	return out
}
