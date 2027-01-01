package taste

import (
	"context"
	"log"
	"math"
	"time"

	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	rarityAge = 10 * time.Minute
	// Enough people to tell a common pick from a rare one.
	raritySample = 20000
)

// rarity is how much sharing each pick says: the fewer members who made it, the
// more. The key is the field and the normalised pick.
type rarity map[[2]string]float64

// of is 1 for a pick not counted yet.
func (r rarity) of(field, pick string) float64 {
	if w, ok := r[[2]string{field, pick}]; ok {
		return w
	}
	return 1
}

// weigh is inverse user frequency over the public taste of these members.
func weigh(people []profile) rarity {
	picked := map[[2]string]int{}
	for _, p := range people {
		for field, list := range public(p).Tags {
			if fields[field] != 0 {
				continue
			}
			seen := map[string]bool{}
			for _, v := range list {
				if s := normal(v); !seen[s] {
					seen[s] = true
					picked[[2]string{field, s}]++
				}
			}
		}
	}
	out := rarity{}
	for k, n := range picked {
		out[k] = math.Log(1 + float64(len(people))/float64(n))
	}
	return out
}

// picks returns the rarity of music picks, counted again every few minutes. All
// screens use the same counts, so a person's score is the same on each. When
// counting fails, the last counts stand.
func (a *api) picks(ctx context.Context) rarity {
	a.rarityMu.Lock()
	defer a.rarityMu.Unlock()
	if time.Since(a.rarityAt) < rarityAge {
		return a.rare
	}
	find := options.Find().SetProjection(filter{"data.tags": 1, "data.hidden": 1}).SetLimit(raritySample)
	rows, err := a.c("profiles").Find(ctx, filter{"data.visible": true}, find)
	var found []member
	if err == nil {
		err = rows.All(ctx, &found)
	}
	if err != nil {
		log.Print("Could not count music picks: ", err)
		return a.rare
	}
	people := make([]profile, len(found))
	for i, m := range found {
		people[i] = m.Data
	}
	a.rare, a.rarityAt = weigh(people), time.Now()
	return a.rare
}
