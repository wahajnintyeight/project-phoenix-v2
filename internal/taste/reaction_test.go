package taste

import "testing"

func TestReactionAllowed(t *testing.T) {
	for _, s := range []string{"❤️", "👍", "😂", "😮", "😢", "🔥", "🎉", "👍🏽", "👩‍🎤", "🏳️‍🌈", "🇮🇹", "✨", "☕", "1️⃣", "💯", "🕺"} {
		if !reactionAllowed(s) {
			t.Error("refused", s)
		}
	}
	for _, s := range []string{"", "bad", "1", "a👍", "👍👍", "👍 ", "🇮", "\u200d", "\ufe0f", "👍\u200d", "<b>", "é"} {
		if reactionAllowed(s) {
			t.Errorf("allowed %q", s)
		}
	}
}
