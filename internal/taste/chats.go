package taste

import (
	"context"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
	"sort"
)

// One row of the inbox.
type chat struct {
	Person person
	// Null until something has been said.
	Last *event
	// Counted up to 100.
	Unread int64
}

// chats lists every friend, newest conversation first and silent ones last.
func (a *api) chats(ctx context.Context, me profile) ([]chat, error) {
	out := []chat{}
	me = public(me)
	rels, err := a.relations(ctx, me.ID, "")
	if err != nil {
		return out, err
	}
	friends := []string{}
	for id, r := range rels {
		if r.friends() {
			friends = append(friends, id)
		}
	}
	if len(friends) == 0 {
		return out, nil
	}
	rows, err := a.c("profiles").Find(ctx, filter{"_id": filter{"$in": friends}})
	if err != nil {
		return out, err
	}
	var members []member
	if err = rows.All(ctx, &members); err != nil {
		return out, err
	}
	// A friend's swap pick stays out of the preview and the count until this
	// member has made their own in that room, as in concealPicks.
	mine, err := a.c("events").Distinct(ctx, "room", filter{"sender": me.ID, "kind": "pick"})
	if err != nil {
		return out, err
	}
	shown := []filter{{"kind": filter{"$nin": []string{"read", "pick"}}}, {"kind": "pick", "sender": me.ID}, {"kind": "pick", "room": filter{"$in": mine}}}
	var latest []struct {
		ID   string `bson:"_id"`
		Last event
		// The newest thing this member said, which means they saw what came before.
		Said int64
	}
	rows, err = a.c("events").Aggregate(ctx, []filter{
		{"$match": filter{"$and": []filter{
			{"$or": []filter{{"sender": me.ID, "peer": filter{"$in": friends}}, {"peer": me.ID, "sender": filter{"$in": friends}}}},
			{"$or": shown},
		}}},
		{"$sort": bson.D{{Key: "seq", Value: -1}}},
		{"$group": filter{
			"_id":  filter{"$cond": []any{filter{"$eq": []any{"$sender", me.ID}}, "$peer", "$sender"}},
			"last": filter{"$first": "$$ROOT"},
			"said": filter{"$max": filter{"$cond": []any{filter{"$eq": []any{"$sender", me.ID}}, "$seq", 0}}},
		}},
	})
	if err != nil {
		return out, err
	}
	if err = rows.All(ctx, &latest); err != nil {
		return out, err
	}
	var reads []struct {
		ID   string `bson:"_id"`
		Upto int64
	}
	rows, err = a.c("events").Aggregate(ctx, []filter{
		{"$match": filter{"sender": me.ID, "kind": "read"}},
		{"$group": filter{"_id": "$peer", "upto": filter{"$max": filter{"$convert": filter{"input": "$body", "to": "long", "onError": 0, "onNull": 0}}}}},
	})
	if err != nil {
		return out, err
	}
	if err = rows.All(ctx, &reads); err != nil {
		return out, err
	}
	seen := map[string]int64{}
	for _, r := range reads {
		seen[r.ID] = r.Upto
	}
	found := map[string]chat{}
	for i := range latest {
		l := latest[i]
		row := chat{Last: &l.Last}
		since := max(seen[l.ID], l.Said)
		if l.Last.Seq > since {
			row.Unread, err = a.c("events").CountDocuments(ctx, filter{"sender": l.ID, "peer": me.ID, "seq": filter{"$gt": since}, "$or": shown}, options.Count().SetLimit(100))
			if err != nil {
				return out, err
			}
		}
		found[l.ID] = row
	}
	for _, m := range members {
		row := found[m.ID]
		p := public(m.Data)
		p.Score, p.Shared = match(me, p, a.weights)
		row.Person = person{p, "friends"}
		out = append(out, row)
	}
	sort.SliceStable(out, func(i, j int) bool {
		x, y := out[i], out[j]
		if x.Last == nil || y.Last == nil {
			return x.Last != nil && y.Last == nil || x.Last == nil && y.Last == nil && x.Person.Name < y.Person.Name
		}
		return x.Last.Seq > y.Last.Seq
	})
	return out, nil
}
