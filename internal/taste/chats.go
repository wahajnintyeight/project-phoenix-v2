package taste

import (
	"context"
	"sort"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// One row of the inbox.
type chat struct {
	Person person
	// Null until something has been said.
	Last *event
	// Counted up to 100.
	Unread int64
	// Has the app open. Only friends are ever told.
	Online bool
}

// chats lists every friend, newest conversation first and silent ones last.
func (a *api) chats(ctx context.Context, me profile, rels map[string]relation) ([]chat, error) {
	out := []chat{}
	me = public(me)
	friends := []string{}
	for id, r := range rels {
		if r.friends() {
			friends = append(friends, id)
		}
	}
	if len(friends) == 0 {
		return out, nil
	}
	var members []member
	var latest []chatActivity
	var shown []filter
	var seen map[string]int64
	if err := readTogether(ctx, func() error {
		rows, err := a.c("profiles").Find(ctx, filter{"_id": filter{"$in": friends}})
		if err != nil {
			return err
		}
		return rows.All(ctx, &members)
	}, func() error {
		var err error
		latest, shown, err = a.chatPreviews(ctx, me.ID, friends)
		return err
	}, func() error {
		var err error
		seen, err = a.chatReads(ctx, me.ID)
		return err
	}); err != nil {
		return out, err
	}
	found := map[string]chat{}
	unread := make([]func() error, 0, 4)
	counts := make([]int64, len(latest))
	for i := range latest {
		l := latest[i]
		since := max(seen[l.ID], l.Said)
		if l.Last.Seq > since {
			unread = append(unread, func() error {
				var err error
				counts[i], err = a.c("events").CountDocuments(ctx, filter{"sender": l.ID, "peer": me.ID, "seq": filter{"$gt": since}, "$or": shown}, options.Count().SetLimit(100))
				return err
			})
			if len(unread) == cap(unread) {
				if err := readTogether(ctx, unread...); err != nil {
					return out, err
				}
				unread = unread[:0]
			}
		}
	}
	if err := readTogether(ctx, unread...); err != nil {
		return out, err
	}
	for i := range latest {
		l := &latest[i]
		found[l.ID] = chat{Last: &l.Last, Unread: counts[i]}
	}
	rare := a.picks(ctx)
	now := time.Now()
	for _, m := range members {
		row := found[m.ID]
		row.Person = describe(me, m, rels[m.ID], rare)
		row.Online = a.online(m.UID, now)
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool {
		x, y := out[i], out[j]
		if x.Last == nil || y.Last == nil {
			return x.Last != nil && y.Last == nil || x.Last == nil && y.Last == nil && x.Person.Name < y.Person.Name
		}
		return x.Last.Seq > y.Last.Seq
	})
	people := make([]*person, len(out))
	for i := range out {
		people[i] = &out[i].Person
	}
	a.addPhotos(ctx, people)
	return out, nil
}

type chatActivity struct {
	ID   string `bson:"_id"`
	Last event
	// The newest thing this member said, which means they saw what came before.
	Said int64
}

func (a *api) chatPreviews(ctx context.Context, id string, friends []string) ([]chatActivity, []filter, error) {
	// The viewer must have picked before they can see a friend's swap pick.
	mine, err := a.c("events").Distinct(ctx, "room", filter{"sender": id, "kind": "pick"})
	if err != nil {
		return nil, nil, err
	}
	shown := []filter{{"kind": filter{"$nin": []string{"read", "pick", "message-reaction", "message-delete"}}}, {"kind": "pick", "sender": id}, {"kind": "pick", "room": filter{"$in": mine}}}
	rows, err := a.c("events").Aggregate(ctx, []filter{
		{"$match": filter{"$and": []filter{
			{"$or": []filter{{"sender": id, "peer": filter{"$in": friends}}, {"peer": id, "sender": filter{"$in": friends}}}},
			{"$or": shown},
		}}},
		{"$sort": bson.D{{Key: "seq", Value: -1}}},
		{"$group": filter{
			"_id":  filter{"$cond": []any{filter{"$eq": []any{"$sender", id}}, "$peer", "$sender"}},
			"last": filter{"$first": "$$ROOT"},
			"said": filter{"$max": filter{"$cond": []any{filter{"$eq": []any{"$sender", id}}, "$seq", 0}}},
		}},
	})
	if err != nil {
		return nil, nil, err
	}
	var latest []chatActivity
	err = rows.All(ctx, &latest)
	return latest, shown, err
}

func (a *api) chatReads(ctx context.Context, id string) (map[string]int64, error) {
	rows, err := a.c("events").Aggregate(ctx, []filter{
		{"$match": filter{"sender": id, "kind": "read"}},
		{"$group": filter{"_id": "$peer", "upto": filter{"$max": filter{"$convert": filter{"input": "$body", "to": "long", "onError": 0, "onNull": 0}}}}},
	})
	if err != nil {
		return nil, err
	}
	var reads []struct {
		ID   string `bson:"_id"`
		Upto int64
	}
	if err := rows.All(ctx, &reads); err != nil {
		return nil, err
	}
	seen := map[string]int64{}
	for _, r := range reads {
		seen[r.ID] = r.Upto
	}
	return seen, nil
}
