package taste

import (
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/lib/pq"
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
	if len(p.Hidden) > len(fields) {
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
func save(tx *sql.Tx, uid string, p profile) (any, error) {
	if !p.valid(time.Now().UTC()) {
		return nil, invalid
	}
	dob := p.DOB
	p.ID = ""
	p.DOB = ""
	p.Shared = nil
	p.Score = 0
	b, _ := json.Marshal(p)
	err := tx.QueryRow(`INSERT INTO social.profiles(uid,handle,dob,data,visible) VALUES($1,$2,$3,$4,$5)
 ON CONFLICT(uid) DO UPDATE SET handle=excluded.handle,data=excluded.data,visible=excluded.visible
 WHERE social.profiles.dob=excluded.dob RETURNING id`, uid, p.Handle, dob, b, p.Visible).Scan(&p.ID)
	var pe *pq.Error
	if errors.As(err, &pe) && pe.Code == "23505" {
		return nil, conflict
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalid
	}
	p.DOB = dob
	return p, err
}
func public(p profile) profile {
	p.DOB = ""
	for _, k := range p.Hidden {
		delete(p.Tags, k)
	}
	p.Hidden = nil
	delete(p.Tags, "watched")
	delete(p.Tags, "watchlist")
	return p
}
func match(a, b profile, weights [5]float64) (int, []string) {
	var hits, total [5]int
	shared := []string{}
	for _, k := range []string{"artists", "songs", "albums", "genres", "movies", "shows", "directors", "actors", "film genres", "curious about", "intentions", "languages"} {
		x, y := a.Tags[k], b.Tags[k]
		if len(x) == 0 || len(y) == 0 {
			continue
		}
		i := fields[k]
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
				hits[i]++
				shared = append(shared, v)
			} else {
				total[i]++
			}
		}
		total[i] += len(set)
	}
	var score, den float64
	for i, n := range total {
		if n > 0 {
			score += weights[i] * float64(hits[i]) / float64(n)
			den += weights[i]
		}
	}
	if den == 0 {
		return 0, shared
	}
	return int(math.Round(100 * score / den)), shared
}
