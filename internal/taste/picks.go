package taste

import (
	"net/url"
	"strings"
)

// musicPick is what the catalogue says about one of a member's artists, songs or
// albums. Tags decide what they like. This adds the cover and who it is by.
type musicPick struct{ Kind, ID, Name, By, Artwork string }

// Covers load on other people's phones, so they may only come from where the
// catalogue keeps them. Elsewhere, a member could see who opens their profile.
var coverHosts = []string{".googleusercontent.com", ".ytimg.com", ".ggpht.com"}

func coverAllowed(link string) bool {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.User != nil || len(link) > 400 {
		return false
	}
	for _, host := range coverHosts {
		if strings.HasSuffix(u.Host, host) {
			return true
		}
	}
	return false
}

// tidyPicks keeps one pick for each music tag the member has, and drops covers
// from unknown places. Picks without a tag are left from an older choice.
func tidyPicks(picks []musicPick, tags map[string][]string) []musicPick {
	wanted := map[[2]string]bool{}
	for _, kind := range []string{"artists", "songs", "albums"} {
		for _, name := range tags[kind] {
			wanted[[2]string{kind, normal(name)}] = true
		}
	}
	out := []musicPick{}
	for _, m := range picks {
		key := [2]string{m.Kind, normal(m.Name)}
		if !wanted[key] || len(m.By) > 300 || !musicID.MatchString(m.ID) {
			continue
		}
		delete(wanted, key)
		if !coverAllowed(m.Artwork) {
			m.Artwork = ""
		}
		out = append(out, m)
	}
	return out
}

// makers tells who made each of a member's songs and albums, where known.
func makers(p profile) map[[2]string]string {
	out := map[[2]string]string{}
	for _, m := range p.Music {
		if m.By != "" && m.Kind != "artists" {
			out[[2]string{m.Kind, normal(m.Name)}] = normal(m.By)
		}
	}
	return out
}

// sameMaker is whether two picks with one title can be the same work. One that
// was typed by hand has no maker, and gets the benefit of the doubt. A guest may
// be credited on only one of them.
func sameMaker(a, b string) bool {
	return a == "" || b == "" || strings.Contains(a, b) || strings.Contains(b, a)
}
