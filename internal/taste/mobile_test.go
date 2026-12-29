package taste

import (
	"context"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestMissingDatabase(t *testing.T) {
	t.Setenv("MONGO_URI", "")
	h := Mount(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(202) }), "/v2/api")
	for path, code := range map[string]int{"/social/me": 503, "/social/ready": 503, "/login": 202} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/v2/api"+path, nil))
		if w.Code != code {
			t.Fatal(path, w.Code)
		}
	}
}

// The test binary alone exposes this ephemeral loopback server. The mobile test
// runner drives the actual HTTP routes, database and socket through it.
func TestMobileUI(t *testing.T) {
	root := os.Getenv("SOCIAL_UI_ROOT")
	if root == "" {
		t.Skip("requires sibling mobile app")
	}
	// Both Jest projects use the same fixed account IDs.
	for _, platform := range []string{"android", "ios"} {
		t.Run(platform, func(t *testing.T) {
			runMobileUI(t, root, platform)
		})
	}
}

func runMobileUI(t *testing.T, root, platform string) {
	db := testDatabase(t)
	testUser := regexp.MustCompile("^qa[0-9]{2}$")
	a := &api{db: db, weights: [5]float64{35, 35, 15, 10, 5}, verify: func(_ context.Context, s string) (identity, error) {
		if !testUser.MatchString(s) {
			return identity{}, denied
		}
		return identity{s, true}, nil
	}}
	a.spotify = testSpotifyClient(t)
	a.music = &testCatalogue{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Header().Set("X-Social-API", "1"); a.ServeHTTP(w, r) }))
	defer server.Close()
	cmd := exec.Command("node", filepath.Join("node_modules", "jest", "bin", "jest.js"), "--runInBand", "--config", "jest.config.cjs", "--selectProjects", platform)
	// Limits a run to one file while working on it.
	if only := os.Getenv("SOCIAL_UI_ONLY"); only != "" {
		cmd.Args = append(cmd.Args, "--", only)
	}
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "SOCIAL_UI_URL="+server.URL, "EXPO_NO_DOTENV=1")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}
func testDatabase(t *testing.T) *mongo.Database {
	return testDatabaseWithOptions(t, options.Client())
}

func testDatabaseWithOptions(t *testing.T, opts *options.ClientOptions) *mongo.Database {
	uri := os.Getenv("SOCIAL_TEST_MONGO")
	if uri == "" {
		t.Skip("set SOCIAL_TEST_MONGO to a local replica set")
	}
	if !strings.HasPrefix(uri, "mongodb://127.0.0.1:") {
		t.Fatal("only local MongoDB allowed")
	}
	ctx := context.Background()
	client, err := mongo.Connect(ctx, opts.ApplyURI(uri))
	if err != nil {
		t.Fatal(err)
	}
	db := client.Database("test_social_" + primitive.NewObjectID().Hex())
	t.Cleanup(func() {
		if err := db.Drop(ctx); err != nil {
			t.Error(err)
		}
		client.Disconnect(ctx)
	})
	return db
}
