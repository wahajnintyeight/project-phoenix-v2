package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"project-phoenix/v2/internal/signin"
)

// Create a session, register, log in, as the app does, through the real routes.
func TestMemberSignIn(t *testing.T) {
	// The service reads its settings from the top folder.
	t.Chdir("../../..")
	uri := os.Getenv("SOCIAL_TEST_MONGO")
	if !strings.HasPrefix(uri, "mongodb://127.0.0.1:") {
		t.Skip("set SOCIAL_TEST_MONGO to a local database")
	}
	// Sessions are kept in Redis, so signing in needs one too.
	redisPort, local := strings.CutPrefix(os.Getenv("SOCIAL_TEST_REDIS"), "127.0.0.1:")
	if !local {
		t.Skip("set SOCIAL_TEST_REDIS to a local Redis, such as 127.0.0.1:6379")
	}
	name := fmt.Sprintf("test_signin_%d", time.Now().UnixNano())
	for k, v := range map[string]string{"MONGO_URI": uri, "MONGO_DB_NAME": name, "REDIS_HOST": "127.0.0.1", "REDIS_PORT": redisPort, "REDIS_USER": "", "REDIS_PASSWORD": "", "JWT_KEY": "test", "SENTRY_DSN": ""} {
		t.Setenv(k, v)
	}
	ctx := context.Background()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database(name)
	defer db.Drop(ctx)
	s := &APIGatewayService{router: mux.NewRouter()}
	s.serviceConfig.EndpointPrefix = "/v2/api"
	s.registerRoutes()
	session := ""
	call := func(method, path, body string) (int, map[string]any) {
		r := httptest.NewRequest(method, "/v2/api"+path, strings.NewReader(body))
		r.Header.Set("project-type", signin.Project)
		if session != "" {
			r.Header.Set("sessionId", session)
		}
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, r)
		var out struct {
			Code   int
			Result any
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatal(path, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "$2a$") {
			t.Fatal("a password hash was sent back")
		}
		if id, ok := out.Result.(string); ok && path == "/createSession" {
			session = id
		}
		result, _ := out.Result.(map[string]any)
		return out.Code, result
	}
	if code, _ := call("PUT", "/createSession", ""); code != 1007 || session == "" {
		t.Fatal("no session", code)
	}
	const good = `{"email":"a@b.com","password":"long enough","confirmPassword":"long enough"}`
	for _, c := range []struct {
		path, body string
		code       int
	}{
		{"/register", `{"email":"nope","password":"long enough","confirmPassword":"long enough"}`, 1097},
		{"/register", `{"email":"a@b.com","password":"short","confirmPassword":"short"}`, 1014},
		{"/register", `{"email":"a@b.com","password":"long enough","confirmPassword":"different"}`, 1066},
		{"/register", `{"_id":"chosen",` + good[1:], 1015},
		{"/register", good, 1016},
		{"/login", `{"email":"a@b.com","password":"wrong one"}`, 1013},
		{"/login", `{"email":"no@b.com","password":"wrong one"}`, 1019},
	} {
		if code, _ := call("POST", c.path, c.body); code != c.code {
			t.Fatal(c.path, c.body, "gave", code, "want", c.code)
		}
	}
	if n, _ := db.Collection("users").CountDocuments(ctx, bson.M{"_id": "chosen"}); n != 0 {
		t.Fatal("a caller chose its own account ID")
	}
	code, one := call("POST", "/login", good)
	_, two := call("POST", "/login", good)
	first, _ := one["token"].(string)
	second, _ := two["token"].(string)
	id, _ := one["id"].(string)
	if code != 1001 || first == "" || id == "" || first == second {
		t.Fatal("bad login", code, one)
	}
	logins := signin.NewLogins(db)
	if err := logins.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	uid, at, err := logins.Check(ctx, first)
	if err != nil || uid != "phoenix:"+id || time.Since(at) > time.Minute || !signin.Own(first) {
		t.Fatal(uid, at, err)
	}
	if n, _ := db.Collection(signin.Collection).CountDocuments(ctx, bson.M{"_id": first}); n != 0 {
		t.Fatal("the token itself was stored")
	}
	if err := logins.End(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, _, err := logins.Check(ctx, first); err != signin.ErrUnknown {
		t.Fatal("still signed in", err)
	}
	if got, _, err := logins.Check(ctx, second); err != nil || got != uid {
		t.Fatal("signing out one phone ended the other", err)
	}
	if _, err := db.Collection(signin.Collection).UpdateMany(ctx, bson.M{}, bson.M{"$set": bson.M{"until": time.Now().Add(-time.Second)}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := signin.NewLogins(db).Check(ctx, second); err != signin.ErrUnknown {
		t.Fatal("an old login still works", err)
	}
	last := 0
	for range 12 {
		last, _ = call("POST", "/login", `{"email":"a@b.com","password":"guess"}`)
	}
	if last != 1096 {
		t.Fatal("guessing is not slowed", last)
	}
}

func TestOwn(t *testing.T) {
	for token, want := range map[string]bool{
		"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.x": true,
		"eyJhbGciOiJSUzI1NiJ9.e30.x":                 false,
		"":                                           false, "nonsense": false, "e30.e30.x": false,
	} {
		if signin.Own(token) != want {
			t.Error(token)
		}
	}
}
