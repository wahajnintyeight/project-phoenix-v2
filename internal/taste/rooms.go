package taste

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

type roomPerson struct {
	Person person
	State  string
}

// roomView is a room as one member sees it.
type roomView struct {
	ID, Host        string
	Members         []roomPerson
	Queue           []roomEntry
	Current, Status string
	Position        float64
	At, Now         int64
	Version         int64
	Moments         []roomMoment
	// Tag goes back with the next question, which waits until it is out of date.
	Tag string
	// Held is how long the server took over this reply, so a phone can tell that
	// from the time spent on the way. Now is when it left.
	Held int64
}

func newID() string {
	b := make([]byte, 16)
	// Never fails on a supported system, and Go stops the program if it does.
	rand.Read(b)
	b[6], b[8] = b[6]&15|64, b[8]&63|128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
func (a *api) millis() int64 {
	if a.clock != nil {
		return a.clock()
	}
	return time.Now().UnixMilli()
}

// listening reports whether a path belongs to the music catalogue or to rooms.
// They run outside the usual transaction, which may retry: a retry must not
// repeat a slow catalogue lookup, and a poll should not open one at all.
func listening(path string) bool {
	return strings.HasPrefix(path, "/music/") || path == "/rooms" || strings.HasPrefix(path, "/rooms/")
}

// roomPoll is the request an open room repeats. It has its own allowance, so
// listening never uses up the one for chatting.
func roomPoll(r *http.Request) bool {
	id, ok := strings.CutPrefix(r.URL.Path, "/rooms/")
	return ok && r.Method == http.MethodGet && uuid.MatchString(id)
}

func (a *api) listen(ctx context.Context, u identity, r *http.Request) (any, error) {
	if a.music == nil {
		return nil, &spotifyProviderError{status: http.StatusBadGateway}
	}
	if strings.HasPrefix(r.URL.Path, "/music/") {
		return a.browse(ctx, u, r)
	}
	if roomPoll(r) {
		return a.waitRoom(ctx, u.uid, strings.TrimPrefix(r.URL.Path, "/rooms/"), r.URL.Query().Get("seen"))
	}
	if r.Method == http.MethodPost {
		if err := a.prepare(ctx); err != nil {
			return nil, err
		}
	}
	id, verb, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/rooms/"), "/")
	var me member
	var first *room
	var err error
	if r.URL.Path != "/rooms" && uuid.MatchString(id) {
		me, first, err = a.loadRoom(ctx, u.uid, id)
	} else {
		err = a.c("profiles").FindOne(ctx, filter{"uid": u.uid}).Decode(&me)
	}
	if err != nil {
		return nil, err
	}
	if r.URL.Path == "/rooms" {
		switch r.Method {
		case http.MethodGet:
			return a.myRooms(ctx, me)
		case http.MethodPost:
			return a.openRoom(ctx, me, r)
		}
		return nil, invalid
	}
	if !uuid.MatchString(id) {
		return nil, invalid
	}
	switch r.Method + " " + verb {
	case "GET ":
		return a.changeLoadedRoom(ctx, me, id, first, func(*room, int64) error { return nil })
	case "POST join":
		return a.changeLoadedRoom(ctx, me, id, first, func(x *room, now int64) error { x.join(me.ID, now); x.settle(now); return nil })
	case "POST leave":
		return a.changeLoadedRoom(ctx, me, id, first, func(x *room, now int64) error { x.leave(me.ID, now); return nil })
	case "POST invite":
		return a.inviteToRoom(ctx, me, id, r)
	case "POST moments":
		var v struct {
			Entry, Body, Nonce string
			Position           float64
		}
		if !read(r, &v) || !uuid.MatchString(v.Nonce) || !uuid.MatchString(v.Entry) {
			return nil, invalid
		}
		v.Body = strings.Join(strings.Fields(v.Body), " ")
		if v.Body == "" || utf8.RuneCountInString(v.Body) > 120 {
			return nil, invalid
		}
		if !a.allow("moment:"+u.uid, 40) {
			return nil, tooManyRequests
		}
		return a.changeLoadedRoom(ctx, me, id, first, func(x *room, _ int64) error {
			return x.mark(me.ID, v.Nonce, roomMoment{Entry: v.Entry, Body: v.Body, At: v.Position})
		})
	case "POST commands":
		var c command
		if !read(r, &c) || !uuid.MatchString(c.Nonce) || c.Command != "add" && c.Track+c.Album != "" {
			return nil, invalid
		}
		var songs []music
		if c.Command == "add" {
			// Look first, so a refused command costs no catalogue lookup.
			x := first
			// The lookup is slow, so the room is read again after it.
			first = nil
			if !x.used(me.ID + c.Nonce) {
				if x.Host != me.ID {
					return nil, denied
				}
				var err error
				if songs, err = a.pick(ctx, c.Track, c.Album); err != nil {
					return nil, err
				}
			}
		}
		return a.changeLoadedRoom(ctx, me, id, first, func(x *room, now int64) error { return x.apply(me.ID, c, songs, now) })
	}
	return nil, invalid
}

func (a *api) atomically(ctx context.Context, f func(context.Context) error) error {
	session, err := a.db.Client().StartSession()
	if err != nil {
		return err
	}
	defer session.EndSession(ctx)
	_, err = session.WithTransaction(ctx, func(sc mongo.SessionContext) (any, error) { return nil, f(sc) })
	return err
}

// changeRoom loads a room, brings it up to date, makes one change and saves it.
// Two phones acting at once are kept apart by Rev: the slower one starts again.
func (a *api) changeRoom(ctx context.Context, me member, id string, f func(*room, int64) error) (*roomView, error) {
	return a.changeLoadedRoom(ctx, me, id, nil, f)
}

func (a *api) changeLoadedRoom(ctx context.Context, me member, id string, first *room, f func(*room, int64) error) (*roomView, error) {
	for try := 0; try < 8; try++ {
		var x room
		if first != nil {
			x = *first
			first = nil
		} else if err := a.c("rooms").FindOne(ctx, filter{"_id": id, "members.id": me.ID}).Decode(&x); err != nil {
			return nil, err
		}
		now := a.millis()
		if x.closed(now) {
			return nil, mongo.ErrNoDocuments
		}
		version, states, newest := x.Version, x.states(now), x.newest()
		save, err := a.unblock(ctx, &x, now)
		if err != nil {
			return nil, err
		}
		if x.member(me.ID) == nil {
			err = mongo.ErrNoDocuments
		} else {
			save = x.touch(me.ID, now) || save
			host := x.Host
			x.settle(now)
			err = f(&x, now)
			// A new host may have blocked somebody the last one had not.
			if x.Host != host {
				dropped, e := a.unblock(ctx, &x, now)
				if e != nil {
					return nil, e
				}
				save = dropped || save
				if x.member(me.ID) == nil {
					err = mongo.ErrNoDocuments
				}
			}
		}
		// What settling and presence changed is true whether or not the command was.
		changed := x.Version != version || x.states(now) != states || x.newest() != newest
		if save || changed {
			saved, e := a.saveRoom(ctx, &x, now)
			if e != nil {
				return nil, e
			}
			if !saved {
				continue
			}
			// Not before a transaction is through.
			if changed && mongo.SessionFromContext(ctx) == nil {
				a.tellRoom(id, &x)
			}
		}
		if err != nil {
			return nil, err
		}
		return a.showRoom(ctx, me, &x, now, changed)
	}
	return nil, conflict
}
func (r *room) states(now int64) string {
	s := ""
	for _, m := range r.Members {
		s += m.ID + m.state(now)
	}
	return s
}
func (a *api) saveRoom(ctx context.Context, x *room, now int64) (bool, error) {
	was := x.Rev
	x.Rev++
	done, err := a.c("rooms").ReplaceOne(ctx, filter{"_id": x.ID, "rev": was}, storedRoom{*x, time.UnixMilli(now).Add(time.Hour)})
	return err == nil && done.MatchedCount == 1, err
}

// storedRoom lets MongoDB clear away rooms that nobody has opened for an hour.
type storedRoom struct {
	Room    room `bson:",inline"`
	Expires time.Time
}

// unblock drops everyone on either side of a block with the host. Dropping can
// change the host, so it goes on until nobody is left to drop.
func (a *api) unblock(ctx context.Context, x *room, now int64) (bool, error) {
	any := false
	for {
		blocked, err := a.roomBlocks(ctx, x)
		if err != nil || len(blocked) == 0 {
			return any, err
		}
		any = true
		for _, id := range blocked {
			x.drop(id, now)
		}
	}
}

// roomBlocks lists the members on either side of a block with the host.
func (a *api) roomBlocks(ctx context.Context, x *room) ([]string, error) {
	ids := []string{}
	for _, m := range x.Members {
		if m.ID != x.Host {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := a.c("actions").Find(ctx, filter{"kind": "block", "$or": []filter{{"actor": x.Host, "peer": filter{"$in": ids}}, {"peer": x.Host, "actor": filter{"$in": ids}}}})
	if err != nil {
		return nil, err
	}
	var found []edge
	if err = rows.All(ctx, &found); err != nil {
		return nil, err
	}
	out := []string{}
	for _, e := range found {
		if e.Actor == x.Host {
			out = append(out, e.Peer)
		} else {
			out = append(out, e.Actor)
		}
	}
	return out, nil
}

// showRoom describes a room to one member. When it has changed, the others are
// told to look again.
func (a *api) showRoom(ctx context.Context, me member, x *room, now int64, changed bool) (*roomView, error) {
	ids := []string{}
	for _, m := range x.Members {
		ids = append(ids, m.ID)
	}
	var found []member
	var rels map[string]relation
	if err := readTogether(ctx, func() error {
		rows, err := a.c("profiles").Find(ctx, filter{"_id": filter{"$in": ids}})
		if err != nil {
			return err
		}
		return rows.All(ctx, &found)
	}, func() error {
		relevant := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			relevant[id] = struct{}{}
		}
		for _, entry := range x.Queue {
			relevant[entry.By] = struct{}{}
		}
		for _, moment := range x.Moments {
			relevant[moment.By] = struct{}{}
		}
		delete(relevant, me.ID)
		delete(relevant, "")
		if len(relevant) == 0 {
			return nil
		}
		peers := make([]string, 0, len(relevant))
		for id := range relevant {
			peers = append(peers, id)
		}
		var err error
		rels, err = a.readRelations(ctx, me.ID, filter{"$or": []filter{
			{"actor": me.ID, "peer": filter{"$in": peers}},
			{"peer": me.ID, "actor": filter{"$in": peers}},
		}})
		return err
	}); err != nil {
		return nil, err
	}
	people := map[string]member{}
	for _, m := range found {
		people[m.ID] = m
		if changed && m.ID != me.ID {
			a.signal(m.UID)
		}
	}
	viewer := public(me.Data)
	out := &roomView{ID: x.ID, Host: x.Host, Members: []roomPerson{}, Queue: []roomEntry{}, Current: x.Current, Status: x.Status, Position: x.Position, At: x.At, Now: now, Version: x.Version, Moments: []roomMoment{}, Tag: x.tag(now)}
	for _, e := range x.Queue {
		if rels[e.By].blocked() {
			e.By = ""
		}
		out.Queue = append(out.Queue, e)
	}
	for _, m := range x.Moments {
		if !rels[m.By].blocked() {
			out.Moments = append(out.Moments, m)
		}
	}
	for _, m := range x.Members {
		p, ok := people[m.ID]
		// Two guests may have blocked each other. Neither should see the other.
		if !ok || rels[m.ID].blocked() {
			continue
		}
		out.Members = append(out.Members, roomPerson{a.describe(viewer, p, rels[m.ID]), m.state(now)})
	}
	return out, nil
}

func (a *api) myRooms(ctx context.Context, me member) ([]*roomView, error) {
	out := []*roomView{}
	now := a.millis()
	rows, err := a.c("rooms").Find(ctx, filter{"members.id": me.ID, "last": filter{"$gt": now - roomEmpty}}, options.Find().SetSort(bson.D{{Key: "last", Value: -1}}).SetLimit(20))
	if err != nil {
		return nil, err
	}
	var found []room
	if err = rows.All(ctx, &found); err != nil {
		return nil, err
	}
	for i := range found {
		x := &found[i]
		// Shown as it is now. Only opening a room saves anything.
		x.settle(now)
		if _, err := a.unblock(ctx, x, now); err != nil {
			return nil, err
		}
		if x.member(me.ID) == nil {
			continue
		}
		view, err := a.showRoom(ctx, me, x, now, false)
		if err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return out, nil
}

func (a *api) openRoom(ctx context.Context, me member, r *http.Request) (*roomView, error) {
	var v struct{ Peer, Track, Album, Nonce string }
	if !read(r, &v) || !uuid.MatchString(v.Peer) || v.Peer == me.ID || !uuid.MatchString(v.Nonce) {
		return nil, invalid
	}
	if !a.allow("room:"+me.UID, 10) {
		return nil, tooManyRequests
	}
	look := func(*room, int64) error { return nil }
	again := func() (string, error) {
		var old event
		err := a.c("events").FindOne(ctx, filter{"sender": me.ID, "nonce": v.Nonce}).Decode(&old)
		if err == nil && (old.Kind != "listen" || old.Peer != v.Peer) {
			return "", conflict
		}
		return old.Room, err
	}
	if id, err := again(); err == nil {
		return a.changeRoom(ctx, me, id, look)
	} else if err != mongo.ErrNoDocuments {
		return nil, err
	}
	if rels, err := a.relations(ctx, me.ID, v.Peer); err != nil {
		return nil, err
	} else if !rels[v.Peer].friends() {
		return nil, denied
	}
	songs, err := a.pick(ctx, v.Track, v.Album)
	if err != nil {
		return nil, err
	}
	now := a.millis()
	x := room{ID: newID(), Host: me.ID, Members: []roomMember{{ID: me.ID, Joined: now, Seen: now, Since: now}, {ID: v.Peer}}, Queue: []roomEntry{}, Nonces: []string{}, Status: "ended", At: now, Last: now, Version: 1}
	title := ""
	if len(songs) > 0 {
		if err = x.add(me.ID, songs, now); err != nil {
			return nil, err
		}
		title = songs[0].Title
	}
	var uid string
	err = a.atomically(ctx, func(ctx context.Context) error {
		var err error
		if uid, err = a.tellListen(ctx, me.ID, v.Peer, x.ID, title, v.Nonce); err != nil {
			return err
		}
		_, err = a.c("rooms").InsertOne(ctx, storedRoom{x, time.UnixMilli(now).Add(time.Hour)})
		return err
	})
	if mongo.IsDuplicateKeyError(err) {
		// The same tap arrived twice at once.
		id, err := again()
		if err != nil {
			return nil, err
		}
		return a.changeRoom(ctx, me, id, look)
	}
	if err != nil {
		return nil, err
	}
	a.signal(uid)
	return a.showRoom(ctx, me, &x, now, false)
}

func (a *api) inviteToRoom(ctx context.Context, me member, id string, r *http.Request) (*roomView, error) {
	var v struct{ Peer string }
	if !read(r, &v) || !uuid.MatchString(v.Peer) || v.Peer == me.ID {
		return nil, invalid
	}
	var out *roomView
	uid := ""
	err := a.atomically(ctx, func(ctx context.Context) error {
		uid = ""
		var err error
		fresh, title := false, ""
		out, err = a.changeRoom(ctx, me, id, func(x *room, now int64) error {
			if m := x.member(me.ID); x.Host != me.ID || m.Joined == 0 {
				return denied
			}
			if x.member(v.Peer) != nil {
				return nil
			}
			if len(x.Members) >= roomMembers {
				return denied
			}
			fresh = true
			if i := x.index(x.Current); i >= 0 {
				title = x.Queue[i].Track.Title
			}
			x.Members = append(x.Members, roomMember{ID: v.Peer})
			return nil
		})
		if err != nil || !fresh {
			return err
		}
		uid, err = a.tellListen(ctx, me.ID, v.Peer, id, title, newID())
		return err
	})
	if err != nil {
		return nil, err
	}
	if uid != "" {
		a.signal(uid)
		a.tellRoom(id, nil)
	}
	return out, nil
}

// tellListen puts the invitation in the chat and queues its notification. It
// returns whom to signal. Run it in a transaction: like act, it touches both
// profiles so a block or a deleted account at the same moment wins.
func (a *api) tellListen(ctx context.Context, from, to, id, title, nonce string) (string, error) {
	first, second := min(from, to), max(from, to)
	for _, key := range []string{first, second} {
		done, err := a.c("profiles").UpdateOne(ctx, filter{"_id": key}, filter{"$inc": filter{"revision": 1}})
		if err != nil {
			return "", err
		}
		if done.MatchedCount == 0 {
			return "", mongo.ErrNoDocuments
		}
	}
	rels, err := a.relations(ctx, from, to)
	if err != nil {
		return "", err
	}
	if !rels[to].friends() {
		return "", denied
	}
	var peer member
	if err = a.c("profiles").FindOne(ctx, filter{"_id": to}).Decode(&peer); err != nil {
		return "", err
	}
	var seq struct{ Value int64 }
	err = a.c("counters").FindOneAndUpdate(ctx, filter{"_id": "seq"}, filter{"$inc": filter{"value": 1}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&seq)
	if err != nil {
		return "", err
	}
	if _, err = a.c("events").InsertOne(ctx, event{Seq: seq.Value, Sender: from, Peer: to, Kind: "listen", Body: title, Room: id, Nonce: nonce, Created: time.Now().UTC()}); err != nil {
		return "", err
	}
	return peer.UID, a.enqueue(ctx, from, to, "listen", seq.Value)
}

// leaveRooms takes a deleted account out of every room.
func (a *api) leaveRooms(ctx context.Context, id string) error {
	rows, err := a.c("rooms").Find(ctx, filter{"members.id": id})
	if err != nil {
		return err
	}
	var found []room
	if err = rows.All(ctx, &found); err != nil {
		return err
	}
	now := a.millis()
	for i := range found {
		x := &found[i]
		x.settle(now)
		x.drop(id, now)
		if len(x.Members) == 0 {
			_, err = a.c("rooms").DeleteOne(ctx, filter{"_id": x.ID})
		} else {
			var saved bool
			if saved, err = a.saveRoom(ctx, x, now); err == nil && !saved {
				err = conflict
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}
