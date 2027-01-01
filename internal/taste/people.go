package taste

import (
	"context"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// describe is what one member may see of another. Pass the viewer through
// public first, so taste they hide does not count as shared.
func describe(me profile, m member, v relation, rare rarity) person {
	p := public(m.Data)
	p.Score, p.Shared = match(me, p, rare)
	rel := "new"
	if v.friends() {
		rel = "friends"
	} else if v.out == "connect" {
		rel = "sent"
	} else if v.in == "connect" {
		rel = "incoming"
	}
	return person{profile: p, Relation: rel}
}

// waiting lists the people who asked to connect, or the ones this member has
// blocked. A blocked profile gives only a name, enough to undo it.
func (a *api) waiting(ctx context.Context, me profile, rels map[string]relation, blocked bool) ([]person, error) {
	out := []person{}
	me = public(me)
	ids := []string{}
	for id, v := range rels {
		if blocked && v.out == "block" || !blocked && !v.blocked() && v.in == "connect" && v.out != "connect" {
			ids = append(ids, id)
		}
	}
	f := filter{"_id": filter{"$in": ids}}
	if !blocked {
		f["data.visible"] = true
	}
	rows, err := a.c("profiles").Find(ctx, f, options.Find().SetSort(filter{"data.name": 1}).SetLimit(100))
	if err != nil {
		return out, err
	}
	var members []member
	if err = rows.All(ctx, &members); err != nil {
		return out, err
	}
	rare := a.picks(ctx)
	for _, m := range members {
		if blocked {
			out = append(out, person{profile: profile{ID: m.ID, Name: m.Data.Name, Handle: m.Data.Handle}, Relation: "blocked"})
		} else {
			out = append(out, describe(me, m, rels[m.ID], rare))
		}
	}
	shown := make([]*person, len(out))
	for i := range out {
		shown[i] = &out[i]
	}
	a.addPhotos(ctx, shown)
	return out, nil
}
