package taste

import (
	"context"
	"encoding/json"
	"hash/fnv"
	"strconv"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// Who has the app open. Apps keep /live or /changes going only while they are
// in front, so those connections are the answer. Nothing is stored, and only
// this process knows, like the signals.

// An app that says goodbye is offline at once. One that just vanishes gets
// this long to come back, and the gap between two /changes is not leaving.
const onlineGrace = 8 * time.Second

// fan is a connection that is told when its member's friends come and go.
type fan struct {
	uid string
	// Something may have changed. Never blocks whoever says so.
	news chan bool
	// The rest is guarded by api.mu.
	friends map[string]string // profile ID by uid
	stale   bool              // read friends again first
}

func (f *fan) poke() {
	select {
	case f.news <- true:
	default:
	}
}

// follow starts with news, so the first look is the full picture.
func (a *api) follow(uid string) (*fan, func()) {
	f := &fan{uid: uid, news: make(chan bool, 1), stale: true}
	f.poke()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fans == nil {
		a.fans = map[*fan]bool{}
	}
	a.fans[f] = true
	return f, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.fans, f)
	}
}

// moved tells friends that a member came or went. Callers hold a.mu.
func (a *api) moved(uid string) {
	for f := range a.fans {
		if _, ok := f.friends[uid]; ok {
			f.poke()
		}
	}
}

// refriend makes these members' connections read their friends again.
func (a *api) refriend(uids ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for f := range a.fans {
		for _, uid := range uids {
			if f.uid == uid {
				f.stale = true
				f.poke()
			}
		}
	}
}

// arrived and left follow a member's first and last connection. Callers hold
// a.mu.
func (a *api) arrived(uid string) {
	_, back := a.gone[uid]
	delete(a.gone, uid)
	if !back {
		a.moved(uid)
	}
}

func (a *api) left(uid string, goodbye bool) {
	if goodbye {
		a.moved(uid)
		return
	}
	if a.gone == nil {
		a.gone = map[string]time.Time{}
	}
	at := time.Now()
	a.gone[uid] = at
	time.AfterFunc(onlineGrace, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		// Back, or gone again since. That has its own timer.
		if a.gone[uid] != at {
			return
		}
		delete(a.gone, uid)
		a.moved(uid)
	})
}

// untilBye lets the app behind a /changes end it with a goodbye. It names
// itself, so another phone of the same member stays online.
func (a *api) untilBye(uid, app string) (chan bool, func() bool) {
	bye := make(chan bool, 1)
	if app == "" {
		return bye, func() bool { return false }
	}
	key := uid + " " + app
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.byes == nil {
		a.byes = map[string]chan bool{}
	}
	a.byes[key] = bye
	// Whether it was said after the answer was on its way.
	return bye, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.byes[key] == bye {
			delete(a.byes, key)
		}
		return len(bye) > 0
	}
}

// away is an app without /live saying goodbye as it is put away.
func (a *api) away(uid, app string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if bye := a.byes[uid+" "+app]; bye != nil {
		select {
		case bye <- true:
		default:
		}
		return
	}
	// Between two questions.
	if _, back := a.gone[uid]; back && len(a.listeners[uid]) == 0 {
		delete(a.gone, uid)
		a.moved(uid)
	}
}

// here tells whether a member is online. Callers hold a.mu.
func (a *api) here(uid string) bool {
	_, back := a.gone[uid]
	return back || len(a.listeners[uid]) > 0
}

func (a *api) online(uid string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.here(uid)
}

// statuses says which of a member's friends are online, by profile ID. Only a
// change of friends touches the database.
func (a *api) statuses(ctx context.Context, f *fan) (map[string]bool, error) {
	a.mu.Lock()
	stale := f.stale
	f.stale = false
	a.mu.Unlock()
	if stale {
		friends, err := a.friendUIDs(ctx, f.uid)
		a.mu.Lock()
		if err != nil {
			f.stale = true
			a.mu.Unlock()
			return nil, err
		}
		f.friends = friends
		a.mu.Unlock()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make(map[string]bool, len(f.friends))
	for uid, id := range f.friends {
		out[id] = a.here(uid)
	}
	return out, nil
}

func (a *api) friendUIDs(ctx context.Context, uid string) (map[string]string, error) {
	out := map[string]string{}
	_, rels, err := a.loadRelations(ctx, uid)
	if err == mongo.ErrNoDocuments {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for id, r := range rels {
		if r.friends() {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := a.c("profiles").Find(ctx, filter{"_id": filter{"$in": ids}}, options.Find().SetProjection(filter{"uid": 1}))
	if err != nil {
		return nil, err
	}
	var found []member
	if err = rows.All(ctx, &found); err != nil {
		return nil, err
	}
	for _, m := range found {
		out[m.UID] = m.ID
	}
	return out, nil
}

// presence is what /live sends: everyone first, then only what changed.
type presence struct{ Online map[string]bool }

func (p *presence) changed(now map[string]bool) (presence, bool) {
	first := p.Online == nil
	diff := map[string]bool{}
	for id, on := range now {
		if was, ok := p.Online[id]; !ok || was != on {
			diff[id] = on
		}
	}
	p.Online = now
	return presence{diff}, first || len(diff) > 0
}

// presenceTag names a picture, to tell when it has changed.
func presenceTag(now map[string]bool) string {
	b, _ := json.Marshal(now) // sorted by key
	h := fnv.New64a()
	h.Write(b)
	return strconv.FormatUint(h.Sum64(), 36)
}
