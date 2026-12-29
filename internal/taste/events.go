package taste

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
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
	Target, ReplyTo                       int64             `bson:",omitempty" json:",omitempty"`
	Deleted                               bool              `bson:",omitempty" json:",omitempty"`
	Reactions                             map[string]string `bson:",omitempty" json:",omitempty"`
	Quote                                 *quote            `bson:"-" json:",omitempty"`
	Fingerprint                           string            `json:"-"`
	AttachmentID                          string            `bson:"attachmentid,omitempty" json:"-"`
	Attachment                            *attachment       `bson:",omitempty" json:",omitempty"`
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
	if x.Kind != "message" && x.Attachment != "" || x.Kind != "message" && x.ReplyTo != 0 || x.Kind != "message-reaction" && x.Kind != "message-delete" && x.Target != 0 {
		return nil, "", invalid
	}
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
		var saved struct{ Fingerprint string }
		if e := a.c("events").FindOne(ctx, filter{"sender": id, "nonce": x.Nonce}).Decode(&saved); e != nil {
			return nil, "", e
		}
		if saved.Fingerprint != "" && saved.Fingerprint != actionFingerprint(x) || saved.Fingerprint == "" && old != x {
			return nil, "", conflict
		}
		return true, "", nil
	}
	if err != mongo.ErrNoDocuments {
		return nil, "", err
	}
	switch x.Kind {
	case "message-reaction", "message-delete":
		if x.Room != "" || x.ReplyTo != 0 || x.Target < 1 {
			return nil, "", invalid
		}
		var target event
		e := a.c("events").FindOne(ctx, filter{"seq": x.Target, "kind": "message", "$or": []filter{{"sender": id, "peer": x.Peer}, {"sender": x.Peer, "peer": id}}}).Decode(&target)
		if e != nil {
			return nil, "", e
		}
		if target.Deleted {
			return nil, "", denied
		}
		if x.Kind == "message-delete" {
			if target.Sender != id || x.Body != "" {
				return nil, "", denied
			}
			fingerprint := target.Fingerprint
			if fingerprint == "" {
				fingerprint = actionFingerprint(action{Peer: target.Peer, Kind: target.Kind, Body: target.Body, Nonce: target.Nonce, Room: target.Room, Target: target.Target, ReplyTo: target.ReplyTo})
			}
			if target.Attachment != nil {
				if err = a.checkLater(ctx, target.Attachment.Key); err != nil {
					return nil, "", err
				}
			}
			_, err = a.c("events").UpdateOne(ctx, filter{"seq": x.Target}, filter{"$set": filter{"body": "Message deleted", "deleted": true, "fingerprint": fingerprint}, "$unset": filter{"reactions": "", "attachment": ""}})
			if err == nil {
				_, err = a.c("push_jobs").DeleteMany(ctx, filter{"seq": x.Target})
			}
		} else {
			if !reactionAllowed(x.Body) {
				return nil, "", invalid
			}
			field := "reactions." + id
			update := filter{"$set": filter{field: x.Body}}
			if target.Reactions[id] == x.Body {
				update = filter{"$unset": filter{field: ""}}
			}
			_, err = a.c("events").UpdateOne(ctx, filter{"seq": x.Target}, update)
		}
		if err != nil {
			return nil, "", err
		}
	case "message", "read":
		if x.Room != "" || (x.Body == "" && (x.Kind != "message" || x.Attachment == "")) || x.Target != 0 || (x.Kind == "read" && x.ReplyTo != 0) {
			return nil, "", invalid
		}
		if x.Kind == "message" && x.ReplyTo != 0 {
			var target event
			e := a.c("events").FindOne(ctx, filter{"seq": x.ReplyTo, "kind": "message", "$or": []filter{{"sender": id, "peer": x.Peer}, {"sender": x.Peer, "peer": id}}}).Decode(&target)
			if e != nil {
				return nil, "", e
			}
			if target.Deleted {
				return nil, "", denied
			}
		}
		if x.Kind == "read" {
			seq, e := strconv.ParseInt(x.Body, 10, 64)
			if e != nil {
				return nil, "", invalid
			}
			var target event
			e = a.c("events").FindOne(ctx, filter{"seq": seq, "peer": id, "sender": x.Peer, "kind": filter{"$nin": []string{"read", "message-reaction", "message-delete"}}}).Decode(&target)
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
	var file *attachment
	if x.Attachment != "" {
		var stage stagedAttachment
		e := a.c("attachment_uploads").FindOne(ctx, filter{"_id": x.Attachment, "owner": id, "peer": x.Peer, "used": false, "expires": filter{"$gt": time.Now()}}).Decode(&stage)
		if e != nil {
			return nil, "", e
		}
		result, e := a.c("attachment_uploads").UpdateOne(ctx, filter{"_id": x.Attachment, "used": false, "expires": filter{"$gt": time.Now()}}, filter{"$set": filter{"used": true}})
		if e != nil {
			return nil, "", e
		}
		if result.MatchedCount != 1 {
			return nil, "", conflict
		}
		file = &stage.File
	}
	var seq struct{ Value int64 }
	err = a.c("counters").FindOneAndUpdate(ctx, filter{"_id": "seq"}, filter{"$inc": filter{"value": 1}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&seq)
	if err != nil {
		return nil, "", err
	}
	_, err = a.c("events").InsertOne(ctx, event{Seq: seq.Value, Sender: id, Peer: x.Peer, Kind: x.Kind, Body: x.Body, Room: x.Room, Nonce: x.Nonce, Created: time.Now().UTC(), Target: x.Target, ReplyTo: x.ReplyTo, Fingerprint: actionFingerprint(x), AttachmentID: x.Attachment, Attachment: file})
	if err == nil && x.Kind != "read" && x.Kind != "message-reaction" && x.Kind != "message-delete" {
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
	f["kind"] = filter{"$nin": []string{"message-reaction", "message-delete"}}
	rows, err := a.c("events").Find(ctx, f, options.Find().SetSort(bson.D{{Key: "seq", Value: -1}}).SetLimit(100))
	if err != nil {
		return nil, err
	}
	out := []event{}
	if err = rows.All(ctx, &out); err != nil {
		return nil, err
	}
	if export {
		if err = a.populateQuotes(ctx, out); err != nil {
			return nil, err
		}
		return out, nil
	}
	if err = a.populateQuotes(ctx, out); err != nil {
		return nil, err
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

type quote struct {
	Seq          int64
	Sender, Body string
	Deleted      bool
	Attachment   *attachment `json:",omitempty"`
}

func actionFingerprint(x action) string {
	b, _ := json.Marshal(x)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func reactionAllowed(s string) bool {
	switch s {
	case "❤️", "👍", "😂", "😮", "😢", "🔥":
		return true
	}
	return false
}
func (a *api) populateQuotes(ctx context.Context, events []event) error {
	seqs := make([]int64, 0, len(events))
	for _, e := range events {
		if e.ReplyTo != 0 {
			seqs = append(seqs, e.ReplyTo)
		}
	}
	if len(seqs) == 0 {
		return nil
	}
	rows, err := a.c("events").Find(ctx, filter{"seq": filter{"$in": seqs}, "kind": "message"})
	if err != nil {
		return err
	}
	var targets []event
	if err := rows.All(ctx, &targets); err != nil {
		return err
	}
	type thread struct {
		seq           int64
		first, second string
	}
	quotes := make(map[thread]*quote, len(targets))
	for _, target := range targets {
		key := thread{target.Seq, min(target.Sender, target.Peer), max(target.Sender, target.Peer)}
		quotes[key] = &quote{Seq: target.Seq, Sender: target.Sender, Body: target.Body, Deleted: target.Deleted, Attachment: target.Attachment}
	}
	for i := range events {
		e := &events[i]
		if e.ReplyTo != 0 {
			e.Quote = quotes[thread{e.ReplyTo, min(e.Sender, e.Peer), max(e.Sender, e.Peer)}]
		}
	}
	return nil
}
