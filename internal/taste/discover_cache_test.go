package taste

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

type memoryShelf struct {
	values map[string]string
	broken bool
	calls  int
}

func (m *memoryShelf) check() error {
	m.calls++
	if m.broken {
		return errors.New("down")
	}
	return nil
}
func (m *memoryShelf) get(_ context.Context, keys ...string) ([]string, error) {
	out := []string{}
	for _, k := range keys {
		out = append(out, m.values[k])
	}
	return out, m.check()
}
func (m *memoryShelf) put(_ context.Context, key, value string, _ time.Duration) error {
	m.values[key] = value
	return m.check()
}
func (m *memoryShelf) bump(_ context.Context, _ time.Duration, keys ...string) error {
	for _, k := range keys {
		n, _ := strconv.Atoi(m.values[k])
		m.values[k] = strconv.Itoa(n + 1)
	}
	return m.check()
}

func TestDiscoverCache(t *testing.T) {
	ctx := context.Background()
	store := &memoryShelf{values: map[string]string{}}
	d := &discoverCache{shelf: store}
	get := func(path string) *http.Request { return httptest.NewRequest("GET", path, nil) }
	stored := func(uid, path string) bool {
		page, _ := d.find(ctx, uid, get(path))
		return page != nil
	}
	fill := func() {
		t.Helper()
		for _, uid := range []string{"ari", "tala", "moe"} {
			_, key := d.find(ctx, uid, get("/people"))
			d.keep(ctx, key, page{People: []person{}})
			if !stored(uid, "/people") {
				t.Fatal("a page was not kept for", uid)
			}
		}
	}
	fill()
	if stored("ari", "/people?country=Spain") || stored("ari", "/people?after=x") {
		t.Error("another page was answered with this one")
	}
	_, key := d.find(ctx, "ari", get("/people?country=Spain&country=Japan"))
	d.keep(ctx, key, page{})
	if !stored("ari", "/people?country=japan&country=spain") || stored("ari", "/people?country=Spain") {
		t.Error("a page was kept for the wrong countries")
	}
	// Looking someone up and other lists are never stored.
	for _, path := range []string{"/people?q=tala", "/connections", "/requests"} {
		if _, key := d.find(ctx, "ari", get(path)); key != "" {
			t.Error(path, "would be stored")
		}
	}
	after := func(path, kind, peer string, ari, tala, moe bool) {
		t.Helper()
		fill()
		d.changed(httptest.NewRequest("POST", path, nil), kind, "ari", peer)
		if stored("ari", "/people") != ari || stored("tala", "/people") != tala || stored("moe", "/people") != moe {
			t.Errorf("%s %s left the wrong pages", path, kind)
		}
	}
	after("/action", "block", "tala", false, false, true)
	after("/action", "connect", "tala", false, false, true)
	after("/action", "pass", "tala", false, false, true)
	after("/action", "undo", "", false, true, true)
	after("/action", "unblock", "", false, false, false)
	after("/me", "", "", false, false, false)
	after("/photos", "", "", false, false, false)
	after("/action", "message", "tala", true, true, true)
	after("/device", "", "", true, true, true)

	// A page read before a change must not be found after it.
	_, key = d.find(ctx, "ari", get("/people?after=late"))
	d.changed(httptest.NewRequest("POST", "/action", nil), "block", "tala", "ari")
	d.keep(ctx, key, page{})
	if stored("ari", "/people?after=late") {
		t.Error("a page older than a block was served")
	}

	// A failure leaves Redis alone rather than slowing every request.
	fill()
	store.broken = true
	d.changed(httptest.NewRequest("PUT", "/me", nil), "", "ari", "")
	store.broken = false
	calls := store.calls
	if stored("moe", "/people") || store.calls != calls {
		t.Error("Redis was used right after failing")
	}
	var off *discoverCache
	if page, key := off.find(ctx, "ari", get("/people")); page != nil || key != "" {
		t.Error("a missing cache answered")
	}
	off.keep(ctx, "", nil)
	off.changed(get("/me"), "", "ari", "")
}
