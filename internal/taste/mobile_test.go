package taste

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
)

func TestMissingDatabase(t *testing.T) {
	t.Setenv("SOCIAL_DATABASE_URL", "")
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
	dsn := os.Getenv("SOCIAL_TEST_DSN")
	if root == "" || dsn == "" {
		t.Skip("requires sibling mobile project and disposable database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	run := func(file string) {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(string(b)); err != nil {
			t.Fatal(err)
		}
	}
	run("up.sql")
	defer run("down.sql")
	testUser := regexp.MustCompile("^qa[0-9]{2}$")
	a := &api{db: db, weights: [5]float64{35, 35, 15, 10, 5}, verify: func(_ context.Context, s string) (identity, error) {
		if !testUser.MatchString(s) {
			return identity{}, denied
		}
		return identity{s, true}, nil
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Header().Set("X-Social-API", "1"); a.ServeHTTP(w, r) }))
	defer server.Close()
	cmd := exec.Command("node", filepath.Join("node_modules", "jest", "bin", "jest.js"), "--runInBand", "--config", "jest.config.cjs")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "SOCIAL_UI_URL="+server.URL)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}
