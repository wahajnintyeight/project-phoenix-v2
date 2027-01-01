package taste

import "testing"

func TestTidyPicks(t *testing.T) {
	good := "https://lh3.googleusercontent.com/x=w600-h600"
	tags := map[string][]string{"artists": {"Mitski"}, "songs": {"Nobody"}}
	got := tidyPicks([]musicPick{
		{"artists", "UC1", "mitski", "", good},
		{"artists", "UC1", "Mitski", "", good},
		{"songs", "abcdefghijk", "Nobody", "Mitski", "https://evil.example/track.png"},
		{"songs", "abcdefghijk", "Removed", "Mitski", good},
		{"movies", "x", "Mitski", "", good},
	}, tags)
	if len(got) != 2 || got[0].Artwork != good || got[1].Name != "Nobody" || got[1].Artwork != "" {
		t.Fatal(got)
	}
	for link, want := range map[string]bool{
		good: true, "https://i.ytimg.com/vi/a/b.jpg": true, "https://yt3.ggpht.com/a": true,
		"http://i.ytimg.com/a": false, "https://ytimg.com.evil.example/a": false, "https://evil.example/?a=.ytimg.com": false,
		"https://a@i.ytimg.com/a": false, "https://evilytimg.com/a": false, "": false,
	} {
		if coverAllowed(link) != want {
			t.Error(link)
		}
	}
}

func TestSameTitleByOthersIsNotShared(t *testing.T) {
	hello := func(by string) profile {
		p := profile{Tags: map[string][]string{"songs": {"Hello"}}}
		if by != "" {
			p.Music = []musicPick{{"songs", "abcdefghijk", "Hello", by, ""}}
		}
		return p
	}
	for _, c := range []struct {
		a, b string
		want int
	}{{"Adele", "Lionel Richie", 0}, {"Adele", "adele", 1}, {"Adele", "", 1}, {"", "", 1}, {"Adele", "Adele, Guest", 1}} {
		score, shared := match(hello(c.a), hello(c.b), nil)
		if len(shared) != c.want || (score > 0) != (c.want > 0) {
			t.Error(c, score, shared)
		}
	}
}

// Covers must not give away a list its owner hides.
func TestHiddenMusicHidesItsCovers(t *testing.T) {
	p := public(profile{Hidden: []string{"artists"}, Tags: map[string][]string{"artists": {"Mitski"}, "songs": {"Nobody"}}, Music: []musicPick{{"artists", "UC1", "Mitski", "", ""}, {"songs", "abcdefghijk", "Nobody", "Mitski", ""}}})
	if len(p.Music) != 1 || p.Music[0].Kind != "songs" {
		t.Fatal(p.Music)
	}
}
