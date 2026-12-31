package taste

import (
	"math"
	"regexp"
	"strings"
	"time"
)

type profile struct {
	ID, Name, Handle, DOB, Bio, Country, City, Prompt string
	Visible                                           bool
	Hidden                                            []string
	Tags                                              map[string][]string
	Score                                             int
	Shared                                            []string
	Photos                                            []string
	Widgets                                           []widget
	Spotify                                           *spotifyTaste
	Captions                                          map[string]string
	// Private. Missing until the member saves some.
	Preferences *preferences `json:",omitempty" bson:",omitempty"`
}

// preferences are who a member wants to see in Discover.
type preferences struct {
	// Empty means everywhere.
	Country string
}

func (p *preferences) valid() bool {
	return p == nil || len(p.Country) <= 100
}

var fields = map[string]int{"artists": 0, "songs": 0, "albums": 0, "genres": 0, "movies": 1, "shows": 1, "directors": 1, "actors": 1, "film genres": 1, "curious about": 2, "intentions": 3, "languages": 4, "watched": -1, "watchlist": -1}
var handle = regexp.MustCompile("^[a-z0-9_]{3,24}$")

func (p *profile) valid(now time.Time) bool {
	p.Handle = strings.ToLower(strings.TrimSpace(p.Handle))
	p.Name = strings.TrimSpace(p.Name)
	dob, e := time.Parse("2006-01-02", p.DOB)
	if e != nil || dob.AddDate(18, 0, 0).After(now) || dob.Year() < 1900 || !handle.MatchString(p.Handle) || p.Name == "" || len(p.Name) > 100 || len(p.Bio) > 800 || len(p.Prompt) > 500 || len(p.Country)+len(p.City) > 160 {
		return false
	}
	if len(p.Hidden) > len(fields) || !validWidgets(p.Widgets) || !p.Preferences.valid() {
		return false
	}
	for _, k := range p.Hidden {
		if _, ok := fields[k]; !ok {
			return false
		}
	}
	for k, v := range p.Tags {
		if _, ok := fields[k]; !ok || len(v) > 60 {
			return false
		}
		for _, s := range v {
			if strings.TrimSpace(s) == "" || len(s) > 120 {
				return false
			}
		}
	}
	return true
}
func public(p profile) profile {
	p.DOB = ""
	p.Preferences = nil
	for _, k := range p.Hidden {
		delete(p.Tags, k)
	}
	p.Hidden = nil
	delete(p.Tags, "watched")
	delete(p.Tags, "watchlist")
	return p
}

// tasteFields count towards a match, the most telling first. Speaking the same
// language or wanting the same thing from the app is not shared taste.
var tasteFields = []string{"artists", "songs", "albums", "movies", "shows", "directors", "actors", "genres", "film genres", "curious about"}

func match(a, b profile, weights [3]float64) (int, []string) {
	var hits, mine, theirs [3]float64
	shared := []string{}
	for _, k := range tasteFields {
		x, y, i := a.Tags[k], b.Tags[k], fields[k]
		// Plenty of people like Drama. Far fewer like the same director.
		worth := 1.0
		if k == "genres" || k == "film genres" || k == "curious about" {
			worth = 1.0 / 3
		}
		set := map[string]bool{}
		for _, v := range x {
			set[strings.ToLower(strings.TrimSpace(v))] = true
		}
		seen := map[string]bool{}
		for _, v := range y {
			s := strings.ToLower(strings.TrimSpace(v))
			if seen[s] {
				continue
			}
			seen[s] = true
			if set[s] {
				hits[i] += worth
				shared = append(shared, v)
			}
		}
		mine[i] += worth * float64(len(set))
		theirs[i] += worth * float64(len(seen))
	}
	var score, den float64
	for i := range hits {
		if mine[i] > 0 && theirs[i] > 0 {
			// A long list does not bury what is shared the way a plain ratio would.
			// The extra one holds back short lists: sharing both of two artists says
			// less than sharing ten of ten.
			score += weights[i] * hits[i] / (math.Sqrt(mine[i]*theirs[i]) + 1)
			den += weights[i]
		}
	}
	if den == 0 {
		return 0, shared
	}
	return int(math.Round(100 * score / den)), shared
}
