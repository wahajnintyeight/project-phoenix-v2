package signin

import (
	"testing"

	"firebase.google.com/go/auth"
)

func TestAllowed(t *testing.T) {
	for _, c := range []struct {
		name, uid, provider string
		verified            any
		want                bool
	}{
		{"google", "u", "google.com", nil, true},
		{"apple", "u", "apple.com", nil, true},
		{"confirmed email", "u", "password", true, true},
		{"unconfirmed email", "u", "password", false, false},
		{"email without the claim", "u", "password", nil, false},
		{"claim of the wrong type", "u", "password", "true", false},
		{"no user", "", "google.com", true, false},
		{"anonymous", "u", "anonymous", true, false},
		{"custom token", "u", "custom", true, false},
		{"no provider", "u", "", true, false},
	} {
		token := &auth.Token{UID: c.uid, Claims: map[string]any{}}
		token.Firebase.SignInProvider = c.provider
		if c.verified != nil {
			token.Claims["email_verified"] = c.verified
		}
		if got := Allowed(token); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	if Allowed(nil) {
		t.Error("a missing token was accepted")
	}
}
