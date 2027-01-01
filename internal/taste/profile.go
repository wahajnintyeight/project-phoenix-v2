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
	// Covers and makers for the artists, songs and albums in Tags.
	Music []musicPick `json:",omitempty" bson:",omitempty"`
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
	if p.Music != nil {
		p.Music = tidyPicks(p.Music, p.Tags)
	}
	p.Hidden = nil
	delete(p.Tags, "watched")
	delete(p.Tags, "watchlist")
	return p
}

// tasteFields are what two members can share, music first.
var tasteFields = []string{"artists", "songs", "albums", "genres", "movies", "shows", "directors", "actors", "film genres", "curious about"}

// match scores how close two members' music taste is, from 0 to 100, and lists
// everything they both picked. rare says how telling each pick is; without it
// all picks count the same.
func match(a, b profile, rare rarity) (int, []string) {
	var hits, mine, theirs float64
	shared := []string{}
	madeA, madeB := makers(a), makers(b)
	for _, k := range tasteFields {
		// Only music counts towards the score.
		music := fields[k] == 0
		// Plenty of people like Pop. Far fewer like the same artist.
		worth := 1.0
		if k == "genres" {
			worth = 1.0 / 3
		}
		set := map[string]bool{}
		for _, v := range a.Tags[k] {
			s := normal(v)
			if !set[s] && music {
				mine += worth * rare.of(k, s)
			}
			set[s] = true
		}
		seen := map[string]bool{}
		for _, v := range b.Tags[k] {
			s := normal(v)
			if seen[s] {
				continue
			}
			seen[s] = true
			if music {
				theirs += worth * rare.of(k, s)
			}
			key := [2]string{k, s}
			if set[s] && sameMaker(madeA[key], madeB[key]) {
				shared = append(shared, v)
				if music {
					hits += worth * rare.of(k, s)
				}
			}
		}
	}
	if mine == 0 || theirs == 0 {
		return 0, shared
	}
	// A long list does not bury what is shared the way a plain ratio would.
	// The extra one holds back short lists: sharing both of two artists says
	// less than sharing ten of ten.
	return int(math.Round(100 * hits / (math.Sqrt(mine*theirs) + 1))), shared
}

func normal(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
