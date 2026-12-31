package taste

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"firebase.google.com/go/auth"
)

// Asking Google on every request made each one slower. Only deleting the
// account is worth the wait.
func TestOnlyAccountDeletionAsksGoogle(t *testing.T) {
	for _, c := range []struct {
		method, path string
		asks         bool
	}{
		{"DELETE", "/me", true},
		{"GET", "/me", false},
		{"PUT", "/me", false},
		{"GET", "/chats", false},
		{"DELETE", "/device", false},
	} {
		var local, asked int
		// Refusing ends the request before it needs a database.
		a := &api{
			verify:  func(context.Context, string) (identity, error) { local++; return identity{}, denied },
			confirm: func(context.Context, string) (identity, error) { asked++; return identity{}, denied },
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(c.method, c.path, nil)
		r.Header.Set("Authorization", "Bearer token")
		a.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized || (asked == 1) != c.asks || local+asked != 1 {
			t.Errorf("%s %s: code %d, local %d, asked Google %d", c.method, c.path, w.Code, local, asked)
		}
	}
}

func TestVerifierAcceptsOnlyValidGoogleAndAppleLogins(t *testing.T) {
	a := &api{}
	run := func(provider string, at int64, err error) (identity, error) {
		return a.verifier(func(context.Context, string) (*auth.Token, error) {
			if err != nil {
				return nil, err
			}
			return &auth.Token{UID: "ari", AuthTime: at, Firebase: auth.FirebaseInfo{SignInProvider: provider}}, nil
		})(context.Background(), "token")
	}
	now := time.Now().Unix()
	if u, err := run("google.com", now, nil); err != nil || u != (identity{"ari", true}) {
		t.Error("new Google login", u, err)
	}
	if u, err := run("apple.com", now-600, nil); err != nil || u != (identity{"ari", false}) {
		t.Error("older Apple login", u, err)
	}
	if u, err := run("password", now, nil); err != denied || u != (identity{}) {
		t.Error("other provider", u, err)
	}
	if u, err := run("google.com", now, errors.New("expired")); err != denied || u != (identity{}) {
		t.Error("expired token", u, err)
	}
}
