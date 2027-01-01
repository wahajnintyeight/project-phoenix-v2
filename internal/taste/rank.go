package taste

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	pageSize = 30
	// The app asks for one country under each of its spellings, such as USA.
	askedCountries = 20
)

// poolSize is how many people are ranked together. Reading everyone at once
// would not scale, so Discover goes through them in pools of this size.
var poolSize = 1000

var rankCursor = regexp.MustCompile(`^(\d{1,3})\.([0-9a-f-]{36})\.([0-9a-f-]{36})?\.([0-9a-f-]{36})?$`)

// place is where a page of Discover ended: after the person id, who scored
// score, in the pool of people from (exclusive) to (inclusive). An empty to is
// the last pool. Keeping the score means a reader's own swipes, which remove
// people from the pool, never move the place.
type place struct {
	score        int
	id, from, to string
}

func (p place) String() string {
	return strings.Join([]string{strconv.Itoa(p.score), p.id, p.from, p.to}, ".")
}

// readPlace also accepts a plain UUID, which starts the pool after that person.
func readPlace(s string) (place, bool) {
	if s == "" || uuid.MatchString(s) {
		return place{from: s}, true
	}
	m := rankCursor.FindStringSubmatch(s)
	if m == nil {
		return place{}, false
	}
	n, _ := strconv.Atoi(m[1])
	return place{n, m[2], m[3], m[4]}, true
}

type ranking struct {
	id    string
	score int
}

func (r ranking) before(o ranking) bool {
	return r.score > o.score || r.score == o.score && r.id < o.id
}

// pick returns the page of a pool that follows at, best first, and where the
// next page starts.
func pick(pool []ranking, at place) ([]ranking, string) {
	order := make([]ranking, 0, len(pool))
	for _, r := range pool {
		if at.id == "" || (ranking{at.id, at.score}).before(r) {
			order = append(order, r)
		}
	}
	sort.Slice(order, func(i, j int) bool { return order[i].before(order[j]) })
	if len(order) <= pageSize {
		return order, at.to
	}
	last := order[pageSize-1]
	return order[:pageSize], place{last.score, last.id, at.from, at.to}.String()
}

// countries reads the names asked for, lowercased, sorted and without repeats.
func countries(asked []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range asked {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// ranked returns the best matches first, across the whole pool and not just
// within a page. me must have been through public.
func (a *api) ranked(ctx context.Context, me profile, rels map[string]relation, exclude, from []string, after string) (page, error) {
	out := page{People: []person{}}
	at, ok := readPlace(after)
	if !ok || len(from) > askedCountries {
		return out, invalid
	}
	span := filter{"$gt": at.from, "$nin": exclude}
	find := options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}).SetProjection(filter{"data.tags": 1, "data.hidden": 1, "data.music.kind": 1, "data.music.id": 1, "data.music.name": 1, "data.music.by": 1})
	if at.to != "" {
		span["$lte"] = at.to
	} else if at.id == "" {
		// One more than fits tells whether another pool follows.
		find.SetLimit(int64(poolSize + 1))
	}
	f := filter{"_id": span, "data.visible": true}
	if len(from) > 0 {
		f["country"] = filter{"$in": from}
	}
	rows, err := a.c("profiles").Find(ctx, f, find)
	if err != nil {
		return out, err
	}
	var pool []member
	if err = rows.All(ctx, &pool); err != nil {
		return out, err
	}
	if at.id == "" && len(pool) > poolSize {
		pool = pool[:poolSize]
		at.to = pool[poolSize-1].ID
	}
	rare := a.picks(ctx)
	scored := make([]ranking, len(pool))
	for i, m := range pool {
		score, _ := match(me, public(m.Data), rare)
		scored[i] = ranking{m.ID, score}
	}
	order, next := pick(scored, at)
	out.Next = next
	if len(order) == 0 {
		return out, nil
	}
	ids := make([]string, len(order))
	for i, r := range order {
		ids[i] = r.id
	}
	// Someone may have hidden their profile since the pool was read.
	rows, err = a.c("profiles").Find(ctx, filter{"_id": filter{"$in": ids}, "data.visible": true})
	if err != nil {
		return out, err
	}
	var full []member
	if err = rows.All(ctx, &full); err != nil {
		return out, err
	}
	byID := map[string]member{}
	for _, m := range full {
		byID[m.ID] = m
	}
	shown := []*person{}
	for _, id := range ids {
		if m, ok := byID[id]; ok {
			out.People = append(out.People, describe(me, m, rels[id], rare))
		}
	}
	for i := range out.People {
		shown = append(shown, &out.People[i])
	}
	a.addPhotos(ctx, shown)
	return out, nil
}
