package taste

import "regexp"

// One emoji and nothing else: a flag, a keycap, or a picture with its optional
// colour, skin tone and joined parts. The app offers a fixed choice; this only
// keeps words out of a field that is drawn as a picture.
var oneEmoji = regexp.MustCompile(`^(?:` +
	`[\x{1F1E6}-\x{1F1FF}]{2}` +
	`|[0-9#*]\x{FE0F}?\x{20E3}` +
	`|\x{1F3F4}[\x{E0020}-\x{E007E}]{1,8}\x{E007F}` +
	`|` + picture + `(?:\x{200D}` + picture + `){0,4}` +
	`)$`)

const picture = `[\x{00A9}\x{00AE}\x{203C}\x{2049}\x{2122}\x{2139}\x{2194}-\x{21AA}\x{231A}-\x{23FF}\x{25AA}-\x{27BF}\x{2934}\x{2935}\x{2B05}-\x{2B55}\x{3030}\x{303D}\x{3297}\x{3299}\x{1F004}\x{1F0CF}\x{1F170}-\x{1F19A}\x{1F201}-\x{1F251}\x{1F300}-\x{1F3FA}\x{1F400}-\x{1FAFF}]\x{FE0F}?[\x{1F3FB}-\x{1F3FF}]?`

func reactionAllowed(s string) bool {
	return len(s) <= 64 && oneEmoji.MatchString(s)
}
