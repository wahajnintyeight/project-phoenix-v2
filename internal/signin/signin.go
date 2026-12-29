// Package signin decides which accounts count as Tunescene members.
package signin

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"firebase.google.com/go/auth"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	// Project is the project-type header the app sends.
	Project = "tunescene"
	// Collection keeps a member's logins. The API's own login records last two
	// hours, which suits a web page and not a phone.
	Collection = "social_logins"
	// Lasting is how long an unused login stays good. Using it renews it.
	Lasting = 60 * 24 * time.Hour
	// How long a login is trusted before asking the database again.
	trusted = time.Minute
)

// ErrUnknown means the token is not a login this server knows.
var ErrUnknown = errors.New("unknown login")

// Allowed accepts Google and Apple accounts from Firebase.
func Allowed(t *auth.Token) bool {
	return t != nil && t.UID != "" && (t.Firebase.SignInProvider == "google.com" || t.Firebase.SignInProvider == "apple.com")
}

// Own tells the API's login tokens from Firebase's by how they are signed. It
// only picks who checks the token; it proves nothing.
func Own(token string) bool {
	head, _, ok := strings.Cut(token, ".")
	raw, err := base64.RawURLEncoding.DecodeString(head)
	var h struct{ Alg string }
	return ok && err == nil && json.Unmarshal(raw, &h) == nil && h.Alg == "HS256"
}

func key(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Record is what a login stores. Only a hash of the token is kept.
func Record(token, user string, now time.Time) bson.M {
	return bson.M{"_id": key(token), "user": user, "at": now, "until": now.Add(Lasting)}
}

type login struct {
	User      string
	At, Until time.Time
	checked   time.Time
}

// Logins checks the tokens the API's login gave out.
type Logins struct {
	rows  *mongo.Collection
	mu    sync.Mutex
	known map[string]login
	now   func() time.Time
}

func NewLogins(db *mongo.Database) *Logins {
	return &Logins{rows: db.Collection(Collection), known: map[string]login{}, now: time.Now}
}

// Prepare lets the database clear out logins that ran out.
func (l *Logins) Prepare(ctx context.Context) error {
	_, err := l.rows.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "until", Value: 1}}, Options: options.Index().SetExpireAfterSeconds(0)})
	return err
}

// Check returns whose login it is and when they signed in.
func (l *Logins) Check(ctx context.Context, token string) (string, time.Time, error) {
	id, now := key(token), l.now()
	l.mu.Lock()
	x, ok := l.known[id]
	l.mu.Unlock()
	if !ok || now.Sub(x.checked) >= trusted {
		x = login{}
		err := l.rows.FindOne(ctx, bson.M{"_id": id}).Decode(&x)
		if err == mongo.ErrNoDocuments {
			err = ErrUnknown
		}
		if err != nil {
			l.forget(id)
			return "", time.Time{}, err
		}
		if x.Until.Sub(now) > 0 && x.Until.Sub(now) < Lasting/2 {
			x.Until = now.Add(Lasting)
			if _, err := l.rows.UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": bson.M{"until": x.Until}}); err != nil {
				return "", time.Time{}, err
			}
		}
		x.checked = now
		l.mu.Lock()
		if len(l.known) >= 10000 {
			l.known = map[string]login{}
		}
		l.known[id] = x
		l.mu.Unlock()
	}
	if x.User == "" || !now.Before(x.Until) {
		return "", time.Time{}, ErrUnknown
	}
	// Kept apart from Firebase's IDs, which never hold a colon.
	return "phoenix:" + x.User, x.At, nil
}

// End signs one login out.
func (l *Logins) End(ctx context.Context, token string) error {
	id := key(token)
	_, err := l.rows.DeleteOne(ctx, bson.M{"_id": id})
	l.forget(id)
	return err
}

func (l *Logins) forget(id string) {
	l.mu.Lock()
	delete(l.known, id)
	l.mu.Unlock()
}
