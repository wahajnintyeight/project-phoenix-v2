package taste

import (
	"context"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type event struct {
	Seq                                   int64
	Sender, Peer, Kind, Body, Room, Nonce string
	Created                               time.Time
}

func (a *api) act(ctx context.Context, id string, x action) (any, string, error) {

	// Touch both profile documents in stable order so a concurrent block,
	// profile change or deletion forces the transaction to retry.
	first, second := id, x.Peer
	if first > second {
		first, second = second, first
	}
	for _, key := range []string{first, second} {
		result, e := a.c("profiles").UpdateOne(ctx, filter{"_id": key}, filter{"$inc": filter{"revision": 1}})
		if e != nil {
			return nil, "", e
		}
		if result.MatchedCount == 0 {
			return nil, "", mongo.ErrNoDocuments
		}
	}
	var peer member
	if err := a.c("profiles").FindOne(ctx, filter{"_id": x.Peer}).Decode(&peer); err != nil {
		return nil, "", err
	}
	x.Body = strings.TrimSpace(x.Body)
	if x.Kind == "report" {
		if x.Body == "" {
			return nil, "", invalid
		}
		_, err := a.c("reports").UpdateOne(ctx, filter{"reporter": id, "subject": x.Peer}, filter{"$setOnInsert": filter{"reason": x.Body, "created": time.Now(), "reviewed": false}}, options.Update().SetUpsert(true))
		return true, "", err
	}
	rels, err := a.relations(ctx, id, x.Peer)
	if err != nil {
		return nil, "", err
	}
	v := rels[x.Peer]
	if x.Kind == "undo" {
		_, err = a.c("actions").DeleteOne(ctx, edge{id, x.Peer, "pass"})
		return true, "", err
	}
	if x.Kind == "unblock" {
		// Only lifts this member's own block, and does not restore the connection.
		_, err = a.c("actions").DeleteOne(ctx, edge{id, x.Peer, "block"})
		return true, "", err
	}
	if x.Kind != "block" && v.blocked() {
		return nil, "", denied
	}
	switch x.Kind {
	case "connect", "pass", "block":
		if x.Kind != "block" && (!peer.Data.Visible || v.friends() && x.Kind == "pass") {
			return nil, "", denied
		}
		_, err = a.c("actions").ReplaceOne(ctx, filter{"actor": id, "peer": x.Peer}, edge{id, x.Peer, x.Kind}, options.Replace().SetUpsert(true))
		if err == nil && x.Kind != "connect" {
			_, err = a.c("actions").DeleteOne(ctx, edge{x.Peer, id, "connect"})
		}
		if err == nil && x.Kind == "connect" && v.out != "connect" {
			kind := "request"
			if v.in == "connect" {
				kind = "friends"
			}
			err = a.enqueue(ctx, id, x.Peer, kind, 0)
		}
		return true, peer.UID, err
	}
	if !v.friends() {
		return nil, "", denied
	}
	if !uuid.MatchString(x.Nonce) {
		return nil, "", invalid
	}
	var old action
	err = a.c("events").FindOne(ctx, filter{"sender": id, "nonce": x.Nonce}).Decode(&old)
	if err == nil {
		if old != x {
			return nil, "", conflict
		}
		return true, "", nil
	}
	if err != mongo.ErrNoDocuments {
		return nil, "", err
	}
	switch x.Kind {
	case "message", "read":
		if x.Room != "" || x.Body == "" {
			return nil, "", invalid
		}
		if x.Kind == "read" {
			seq, e := strconv.ParseInt(x.Body, 10, 64)
			if e != nil {
				return nil, "", invalid
			}
			var target event
			e = a.c("events").FindOne(ctx, filter{"seq": seq, "peer": id, "sender": x.Peer, "kind": filter{"$ne": "read"}}).Decode(&target)
			if e == mongo.ErrNoDocuments {
				return nil, "", invalid
			}
			if e != nil {
				return nil, "", e
			}
			// A pick can only be acknowledged once it has been revealed to the reader.
			if target.Kind == "pick" {
				shown, e := a.concealPicks(ctx, id, []event{target})
				if e != nil {
					return nil, "", e
				}
				if len(shown) == 0 {
					return nil, "", invalid
				}
			}
		}
	case "invite":
		if x.Room != x.Nonce || (x.Body != "Music" && x.Body != "Movies" && x.Body != "Mixed") {
			return nil, "", invalid
		}
	case "join", "recommend", "react", "finish", "pick":
		if !uuid.MatchString(x.Room) {
			return nil, "", invalid
		}
		rows, e := a.c("events").Find(ctx, filter{"room": x.Room, "kind": filter{"$in": []string{"invite", "join", "finish"}}, "$or": []filter{{"sender": id, "peer": x.Peer}, {"sender": x.Peer, "peer": id}}})
		if e != nil {
			return nil, "", e
		}
		var states []event
		if e = rows.All(ctx, &states); e != nil {
			return nil, "", e
		}
		host := ""
		joined, ended := false, false
		for _, s := range states {
			switch s.Kind {
			case "invite":
				host = s.Sender
			case "join":
				joined = true
			case "finish":
				ended = true
			}
		}
		if host == "" {
			return nil, "", mongo.ErrNoDocuments
		}
		if ended || x.Kind == "join" && (joined || host == id) || x.Kind != "join" && !joined || ((x.Kind == "recommend" || x.Kind == "react" || x.Kind == "pick") && x.Body == "") {
			return nil, "", denied
		}
		if x.Kind == "pick" {
			// Blind swap: one secret title per member per room, at most 100 characters.
			if utf8.RuneCountInString(x.Body) > 100 {
				return nil, "", invalid
			}
			if e = a.c("events").FindOne(ctx, filter{"sender": id, "room": x.Room, "kind": "pick"}).Err(); e == nil {
				return nil, "", conflict
			} else if e != mongo.ErrNoDocuments {
				return nil, "", e
			}
		}
	default:
		return nil, "", invalid
	}
	var seq struct{ Value int64 }
	err = a.c("counters").FindOneAndUpdate(ctx, filter{"_id": "seq"}, filter{"$inc": filter{"value": 1}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&seq)
	if err != nil {
		return nil, "", err
	}
	_, err = a.c("events").InsertOne(ctx, event{seq.Value, id, x.Peer, x.Kind, x.Body, x.Room, x.Nonce, time.Now().UTC()})
	if err == nil && x.Kind != "read" {
		err = a.enqueue(ctx, id, x.Peer, x.Kind, seq.Value)
	}
	return true, peer.UID, err
}

func (a *api) history(ctx context.Context, id, peer, before string, export bool) ([]event, error) {
	if peer != "" && !uuid.MatchString(peer) {
		return nil, invalid
	}
	f := filter{"sender": id}
	if export {
		if peer != "" {
			f["peer"] = peer
		}
	} else {
		rels, err := a.relations(ctx, id, peer)
		if err != nil {
			return nil, err
		}
		friends := []string{}
		for other, r := range rels {
			if r.friends() {
				friends = append(friends, other)
			}
		}
		f = filter{"$or": []filter{{"sender": id, "peer": filter{"$in": friends}}, {"peer": id, "sender": filter{"$in": friends}}}}
	}
	if before != "" {
		v, e := strconv.ParseInt(before, 10, 64)
		if e != nil || v < 1 {
			return nil, invalid
		}
		f["seq"] = filter{"$lt": v}
	}
	rows, err := a.c("events").Find(ctx, f, options.Find().SetSort(bson.D{{Key: "seq", Value: -1}}).SetLimit(100))
	if err != nil {
		return nil, err
	}
	out := []event{}
	if err = rows.All(ctx, &out); err != nil || export {
		return out, err
	}
	return a.concealPicks(ctx, id, out)
}

// A friend's swap pick stays hidden until the viewer has made their own pick
// in the same room, so neither side can wait and copy.
func (a *api) concealPicks(ctx context.Context, id string, rows []event) ([]event, error) {
	rooms := []string{}
	for _, e := range rows {
		if e.Kind == "pick" && e.Sender != id {
			rooms = append(rooms, e.Room)
		}
	}
	if len(rooms) == 0 {
		return rows, nil
	}
	mine, err := a.c("events").Distinct(ctx, "room", filter{"sender": id, "kind": "pick", "room": filter{"$in": rooms}})
	if err != nil {
		return nil, err
	}
	revealed := map[string]bool{}
	for _, r := range mine {
		if s, ok := r.(string); ok {
			revealed[s] = true
		}
	}
	out := rows[:0]
	for _, e := range rows {
		if e.Kind != "pick" || e.Sender == id || revealed[e.Room] {
			out = append(out, e)
		}
	}
	return out, nil
}
