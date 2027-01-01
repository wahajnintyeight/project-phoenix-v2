package taste

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

var uuid = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

type action struct {
	Peer, Kind, Body, Nonce, Room string
	Target, ReplyTo               int64
	Attachment                    string `bson:"attachmentid,omitempty"`
}
type person struct {
	profile
	Relation string
	// A link to the main photo, only in lists. See addPhotos.
	Photo string `json:",omitempty"`
}
type page struct {
	People []person
	Next   string
}
type member struct {
	ID      string `bson:"_id"`
	UID     string
	Data    profile
	Country string
}
type edge struct{ Actor, Peer, Kind string }
type filter = bson.M

func (a *api) c(name string) *mongo.Collection { return a.db.Collection("social_" + name) }
func (a *api) prepare(ctx context.Context) error {
	a.indexMu.Lock()
	defer a.indexMu.Unlock()
	if a.prepared {
		return nil
	}

	for name, models := range map[string][]mongo.IndexModel{
		"profiles":           {{Keys: bson.D{{Key: "data.photos", Value: 1}}}, {Keys: bson.D{{Key: "uid", Value: 1}}, Options: options.Index().SetUnique(true)}, {Keys: bson.D{{Key: "data.handle", Value: 1}}, Options: options.Index().SetUnique(true)}, {Keys: bson.D{{Key: "data.visible", Value: 1}, {Key: "country", Value: 1}}}},
		"actions":            {{Keys: bson.D{{Key: "actor", Value: 1}, {Key: "peer", Value: 1}}, Options: options.Index().SetUnique(true)}, {Keys: bson.D{{Key: "peer", Value: 1}}}},
		"events":             {{Keys: bson.D{{Key: "sender", Value: 1}, {Key: "nonce", Value: 1}}, Options: options.Index().SetUnique(true)}, {Keys: bson.D{{Key: "sender", Value: 1}, {Key: "room", Value: 1}}, Options: options.Index().SetUnique(true).SetPartialFilterExpression(bson.D{{Key: "kind", Value: "pick"}})}, {Keys: bson.D{{Key: "sender", Value: 1}, {Key: "seq", Value: -1}}}, {Keys: bson.D{{Key: "peer", Value: 1}, {Key: "seq", Value: -1}}}, {Keys: bson.D{{Key: "room", Value: 1}}}, {Keys: bson.D{{Key: "attachment.key", Value: 1}}}},
		"devices":            {{Keys: bson.D{{Key: "owner", Value: 1}}}},
		"photos":             {{Keys: bson.D{{Key: "owner", Value: 1}}}, {Keys: bson.D{{Key: "key", Value: 1}}}},
		"photo_checks":       {{Keys: bson.D{{Key: "due", Value: 1}}}},
		"attachment_uploads": {{Keys: bson.D{{Key: "expires", Value: 1}}}, {Keys: bson.D{{Key: "file.key", Value: 1}}}},
		"reports":            {{Keys: bson.D{{Key: "reporter", Value: 1}, {Key: "subject", Value: 1}}, Options: options.Index().SetUnique(true)}},
		"push_jobs":          {{Keys: bson.D{{Key: "due", Value: 1}}}},
		"undos":              {{Keys: bson.D{{Key: "expires", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0)}},
		"rooms":              {{Keys: bson.D{{Key: "members.id", Value: 1}}}, {Keys: bson.D{{Key: "expires", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0)}},
	} {
		if name == "events" {
			models = append(models,
				mongo.IndexModel{Keys: bson.D{{Key: "seq", Value: 1}}},
				mongo.IndexModel{Keys: bson.D{{Key: "peer", Value: 1}, {Key: "sender", Value: 1}, {Key: "seq", Value: -1}}},
			)
		}
		if _, e := a.c(name).Indexes().CreateMany(ctx, models); e != nil {
			return e
		}
	}
	if _, e := a.c("counters").UpdateOne(ctx, filter{"_id": "seq"}, filter{"$setOnInsert": filter{"value": int64(0)}}, options.Update().SetUpsert(true)); e != nil {
		return e
	}
	if a.logins != nil {
		if e := a.logins.Prepare(ctx); e != nil {
			return e
		}
	}
	a.prepared = true
	return nil
}
func (a *api) route(ctx context.Context, u identity, r *http.Request) (any, string, error) {
	path := r.Method + " " + r.URL.Path
	if path == "GET /catalog/music/search" {
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		market := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("market")))
		if utf8.RuneCountInString(q) < 2 || utf8.RuneCountInString(q) > 100 || !spotifyMarket.MatchString(market) {
			return nil, "", invalid
		}
		if !a.allow("spotify:"+u.uid, 40) {
			return nil, "", tooManyRequests
		}
		if a.spotify == nil {
			return nil, "", spotifyNotConfigured
		}
		items, err := a.spotify.search(ctx, q, market)
		return items, "", err
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/photos/") {
		image, err := a.getPhoto(ctx, u.uid, strings.TrimPrefix(r.URL.Path, "/photos/"), r.URL.Query().Get("link") == "1")
		return image, "", err
	}
	var m member
	var rels map[string]relation
	var err error
	switch path {
	case "GET /people", "GET /connections", "GET /requests", "GET /blocked", "GET /chats", "GET /events":
		m, rels, err = a.loadRelations(ctx, u.uid)
	default:
		err = a.c("profiles").FindOne(ctx, filter{"uid": u.uid}).Decode(&m)
	}
	if err != nil && err != mongo.ErrNoDocuments {
		return nil, "", err
	}
	if path == "PUT /me" {
		var p profile
		if !read(r, &p) || !p.valid(time.Now().UTC()) {
			return nil, "", invalid
		}
		if err == mongo.ErrNoDocuments {
			b := make([]byte, 16)
			if _, err = rand.Read(b); err != nil {
				return nil, "", err
			}
			b[6] = b[6]&15 | 64
			b[8] = b[8]&63 | 128
			m.ID = fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
			m.UID = u.uid
		} else if p.DOB != m.Data.DOB {
			return nil, "", invalid
		}
		p.ID = m.ID
		// Only the photo and Spotify endpoints may change these.
		p.Photos = append([]string{}, m.Data.Photos...)
		p.Spotify = m.Data.Spotify
		p.Captions = m.Data.Captions
		// Apps that do not know about preferences leave them out.
		if p.Preferences == nil {
			p.Preferences = m.Data.Preferences
		}
		// Apps that do not know about covers leave them out.
		if p.Music == nil {
			p.Music = m.Data.Music
		}
		p.Music = tidyPicks(p.Music, p.Tags)
		if p.Widgets == nil {
			p.Widgets = []widget{}
		}
		p.Score = 0
		p.Shared = nil
		if p.Tags == nil {
			p.Tags = map[string][]string{}
		}
		m.Data = p
		m.Country = strings.ToLower(strings.TrimSpace(p.Country))
		_, err = a.c("profiles").ReplaceOne(ctx, filter{"_id": m.ID}, m, options.Replace().SetUpsert(true))
		return p, "", err
	}
	if err == mongo.ErrNoDocuments && path == "GET /me" {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	q := r.URL.Query()
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/attachments/") {
		seq, err := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/attachments/"), 10, 64)
		if err != nil || seq < 1 {
			return nil, "", invalid
		}
		file, err := a.attachmentLink(ctx, m.ID, seq)
		return file, "", err
	}
	switch path {
	case "GET /spotify":
		start, err := a.spotify.start(q.Get("state"))
		return start, "", err
	case "POST /spotify", "DELETE /spotify":
		saved, err := a.connectSpotify(ctx, m, r)
		return saved, "", err
	case "POST /photos", "PUT /photos":
		result, err := a.updatePhotos(ctx, m.Data, r)
		return result, "", err
	case "GET /me":
		return m.Data, "", nil
	case "DELETE /me":
		if !u.recent {
			return nil, "", denied
		}
		return true, "", a.erase(ctx, m.ID)
	case "PUT /device", "DELETE /device":
		var d struct{ Token string }
		if !read(r, &d) || !pushToken.MatchString(d.Token) {
			return nil, "", invalid
		}
		if r.Method == "PUT" {
			_, err = a.c("devices").UpdateOne(ctx, filter{"_id": d.Token}, filter{"$set": filter{"owner": m.ID}}, options.Update().SetUpsert(true))
		} else {
			_, err = a.c("devices").DeleteOne(ctx, filter{"_id": d.Token, "owner": m.ID})
		}
		return true, "", err
	case "GET /people", "GET /connections":
		// Slows down anyone guessing usernames.
		if q.Get("q") != "" && !a.allow("find:"+u.uid, 30) {
			return nil, "", tooManyRequests
		}
		out, e := a.list(ctx, m.Data, rels, r)
		return out, "", e
	case "GET /requests", "GET /blocked":
		out, e := a.waiting(ctx, m.Data, rels, path == "GET /blocked")
		return out, "", e
	case "GET /undos":
		_, left, e := a.readUndos(ctx, m.ID)
		return left, "", e
	case "GET /chats":
		out, e := a.chats(ctx, m.Data, rels)
		return out, "", e
	case "GET /events", "GET /export":
		out, e := a.history(ctx, m.ID, rels, q.Get("peer"), q.Get("before"), path == "GET /export")
		return out, "", e
	case "POST /action":
		var x action
		if !read(r, &x) || !uuid.MatchString(x.Peer) || x.Peer == m.ID || len(x.Body) > 2000 {
			return nil, "", invalid
		}
		return a.act(ctx, m.ID, x)
	}
	return nil, "", invalid
}
func either(id, k1, k2 string) filter { return filter{"$or": []filter{{k1: id}, {k2: id}}} }
func (a *api) erase(ctx context.Context, id string) error {
	if err := a.leaveRooms(ctx, id); err != nil {
		return err
	}
	if err := a.removeAttachmentObjects(ctx, id); err != nil {
		return err
	}
	if err := a.removePhotos(ctx, filter{"owner": id}); err != nil {
		return err
	}
	for name, f := range map[string]filter{"attachment_uploads": either(id, "owner", "peer"), "profiles": {"_id": id}, "actions": either(id, "actor", "peer"), "devices": {"owner": id}, "undos": {"_id": id}, "push_jobs": either(id, "owner", "sender"), "events": either(id, "sender", "peer"), "reports": either(id, "reporter", "subject")} {
		if _, err := a.c(name).DeleteMany(ctx, f); err != nil {
			return err
		}
	}
	return nil
}

type relation struct{ out, in string }

func (r relation) friends() bool { return r.out == "connect" && r.in == "connect" }
func (r relation) blocked() bool { return r.out == "block" || r.in == "block" }
func (a *api) relations(ctx context.Context, id, peer string) (map[string]relation, error) {
	f := either(id, "actor", "peer")
	if peer != "" {
		f = filter{"$or": []filter{{"actor": id, "peer": peer}, {"actor": peer, "peer": id}}}
	}
	return a.readRelations(ctx, id, f)
}

func (a *api) readRelations(ctx context.Context, id string, f filter) (map[string]relation, error) {
	rows, err := a.c("actions").Find(ctx, f)
	if err != nil {
		return nil, err
	}
	var edges []edge
	if err = rows.All(ctx, &edges); err != nil {
		return nil, err
	}
	return relate(id, edges), nil
}

// loadRelations reads a member and everyone they are connected to in one trip.
func (a *api) loadRelations(ctx context.Context, uid string) (member, map[string]relation, error) {
	from := a.c("actions").Name()
	rows, err := a.c("profiles").Aggregate(ctx, []filter{
		{"$match": filter{"uid": uid}},
		{"$lookup": filter{"from": from, "localField": "_id", "foreignField": "actor", "as": "made"}},
		{"$lookup": filter{"from": from, "localField": "_id", "foreignField": "peer", "as": "received"}},
	})
	if err != nil {
		return member{}, nil, err
	}
	var found []struct {
		Member         member `bson:",inline"`
		Made, Received []edge
	}
	if err = rows.All(ctx, &found); err != nil {
		return member{}, nil, err
	}
	if len(found) == 0 {
		return member{}, nil, mongo.ErrNoDocuments
	}
	x := found[0]
	return x.Member, relate(x.Member.ID, append(x.Made, x.Received...)), nil
}

func relate(id string, edges []edge) map[string]relation {
	result := map[string]relation{}
	for _, e := range edges {
		other := e.Peer
		if e.Actor != id {
			other = e.Actor
		}
		r := result[other]
		if e.Actor == id {
			r.out = e.Kind
		} else {
			r.in = e.Kind
		}
		result[other] = r
	}
	return result
}
func (a *api) list(ctx context.Context, me profile, rels map[string]relation, r *http.Request) (page, error) {
	out := page{People: []person{}}
	q := r.URL.Query()
	after := q.Get("after")
	me = public(me)
	text := strings.TrimSpace(q.Get("q"))
	discover := r.URL.Path == "/people" && text == ""
	if !discover && after != "" && !uuid.MatchString(after) {
		return out, invalid
	}
	exclude := []string{me.ID}
	contacts := []string{}
	friends := []string{}
	for id, v := range rels {
		// A username also finds friends and people already asked or passed.
		if v.blocked() || text == "" && v.out != "" {
			exclude = append(exclude, id)
		}
		if !v.blocked() && (v.out == "connect" || v.in == "connect") {
			contacts = append(contacts, id)
		}
		if v.friends() {
			friends = append(friends, id)
		}
	}
	if discover {
		return a.ranked(ctx, me, rels, exclude, countries(q["country"]), after)
	}
	f := filter{"_id": filter{"$gt": after, "$nin": exclude}, "data.visible": true}
	if r.URL.Path == "/connections" {
		f = filter{"_id": filter{"$gt": after, "$in": contacts}, "$or": []filter{{"data.visible": true}, {"_id": filter{"$in": friends}}}}
	} else {
		if utf8.RuneCountInString(text) > 80 {
			return out, invalid
		}
		// Only a whole username finds someone, wherever they live.
		name := strings.ToLower(strings.TrimPrefix(text, "@"))
		if !handle.MatchString(name) {
			return out, nil
		}
		f["data.handle"] = name
	}
	rows, err := a.c("profiles").Find(ctx, f, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetLimit(31))
	if err != nil {
		return out, err
	}
	defer rows.Close(ctx)
	rare := a.picks(ctx)
	for rows.Next(ctx) {
		if len(out.People) == 30 {
			out.Next = out.People[29].ID
			break
		}
		var m member
		if err = rows.Decode(&m); err != nil {
			return out, err
		}
		out.People = append(out.People, describe(me, m, rels[m.ID], rare))
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	sort.SliceStable(out.People, func(i, j int) bool { return out.People[i].Score > out.People[j].Score })
	shown := make([]*person, len(out.People))
	for i := range out.People {
		shown[i] = &out.People[i]
	}
	a.addPhotos(ctx, shown)
	return out, nil
}
