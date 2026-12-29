// Package signin decides which Firebase accounts count as Tunescene members.
package signin

import "firebase.google.com/go/auth"

// Allowed accepts Google and Apple accounts, and email accounts once the
// address is confirmed. Anyone can register an address they don't own, so an
// unconfirmed one must not reach other members.
func Allowed(t *auth.Token) bool {
	if t == nil || t.UID == "" {
		return false
	}
	switch t.Firebase.SignInProvider {
	case "google.com", "apple.com":
		return true
	case "password":
		verified, _ := t.Claims["email_verified"].(bool)
		return verified
	}
	return false
}
