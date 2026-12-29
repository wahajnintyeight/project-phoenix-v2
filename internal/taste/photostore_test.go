package taste

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joho/godotenv"
	"project-phoenix/v2/internal/aws"
)

type memoryStore struct {
	sync.Mutex
	files map[string][]byte
	down  bool
}

func (m *memoryStore) Put(_ context.Context, key string, data []byte, _ string) error {
	m.Lock()
	defer m.Unlock()
	if m.down {
		return errors.New("down")
	}
	m.files[key] = data
	return nil
}
func (m *memoryStore) Get(_ context.Context, key string, _ int64) ([]byte, error) {
	m.Lock()
	defer m.Unlock()
	if data, ok := m.files[key]; ok && !m.down {
		return data, nil
	}
	return nil, errors.New("missing")
}
func (m *memoryStore) Link(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://signed.test/" + key, nil
}
func (m *memoryStore) DownloadLink(_ context.Context, key, name string, _ time.Duration) (string, error) {
	return "https://signed.test/" + key + "?download=1", nil
}
func (m *memoryStore) DeleteFile(_ context.Context, key string) error {
	m.Lock()
	defer m.Unlock()
	delete(m.files, key)
	return nil
}

func TestPhotoStorage(t *testing.T) {
	ctx := context.Background()
	store := &memoryStore{files: map[string][]byte{}}
	a := &api{db: testDatabase(t), photos: store, verify: func(_ context.Context, s string) (identity, error) { return identity{s, true}, nil }}
	who := "ari"
	call := func(method, path string, body any, status int) []byte {
		t.Helper()
		data, _ := json.Marshal(body)
		r := httptest.NewRequest(method, path, bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer "+who)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s %s want %d got %d", method, path, status, w.Code)
		}
		return w.Body.Bytes()
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Reports how many photos hold bytes in MongoDB.
	inMongo := func() int64 {
		n, err := a.c("photos").CountDocuments(ctx, filter{"jpeg": filter{"$exists": true}})
		must(err)
		return n
	}
	later := time.Now().Add(checkDelay + time.Minute)
	call("PUT", "/me", profile{Name: "Ari", Handle: "ari", DOB: "1995-01-01", Visible: true}, 200)
	upload := func(n int) profile {
		t.Helper()
		var p profile
		must(json.Unmarshal(call("POST", "/photos", filter{"JPEG": samplePhoto(t, n)}, 200), &p))
		return p
	}
	p := upload(1)
	if len(store.files) != 1 || inMongo() != 0 {
		t.Fatal("photo not stored outside MongoDB")
	}
	for key := range store.files {
		if strings.Contains(key, p.Photos[0]) || strings.Contains(string(call("GET", "/me", nil, 200)), key) {
			t.Fatal("object key is exposed")
		}
		var reply map[string]string
		must(json.Unmarshal(call("GET", "/photos/"+p.Photos[0]+"?link=1", nil, 200), &reply))
		if reply["URL"] != "https://signed.test/"+key || reply["JPEG"] != "" {
			t.Fatal("expected only a link", reply)
		}
	}
	// Links are only issued to people who may see the photo.
	p.Visible = false
	call("PUT", "/me", p, 200)
	who = "tala"
	call("PUT", "/me", profile{Name: "Tala", Handle: "tala", DOB: "1995-01-01", Visible: true}, 200)
	call("GET", "/photos/"+p.Photos[0]+"?link=1", nil, 404)
	who = "ari"
	// A failing store keeps the upload in MongoDB, still readable.
	store.down = true
	p = upload(2)
	store.down = false
	if inMongo() != 1 {
		t.Fatal("upload lost while storage was down")
	}
	before := call("GET", "/photos/"+p.Photos[1], nil, 200)
	must(a.movePhotos(ctx))
	if inMongo() != 0 || len(store.files) != 2 || !bytes.Equal(before, call("GET", "/photos/"+p.Photos[1], nil, 200)) {
		t.Fatal("photo changed or stayed behind when moved")
	}
	// Photos in use survive cleanup, abandoned and removed ones do not.
	must(func() error { _, err := a.upload([]byte("abandoned")); return err }())
	must(a.cleanPhotos(ctx, time.Now()))
	if len(store.files) != 3 {
		t.Fatal("cleaned too early")
	}
	must(a.cleanPhotos(ctx, later))
	if len(store.files) != 2 {
		t.Fatal("wrong objects after cleanup", len(store.files))
	}
	call("PUT", "/photos", filter{"Photos": p.Photos[:1]}, 200)
	must(a.cleanPhotos(ctx, later))
	if len(store.files) != 1 {
		t.Fatal("removed photo kept")
	}
	call("GET", "/photos/"+p.Photos[0], nil, 200)
	call("DELETE", "/me", nil, 200)
	must(a.cleanPhotos(ctx, later))
	if len(store.files) != 0 {
		t.Fatal("deleted account left photos behind")
	}
}

// Round trip against the real bucket. Set SOCIAL_TEST_S3_ENV to an env file.
func TestPhotoBucket(t *testing.T) {
	file := os.Getenv("SOCIAL_TEST_S3_ENV")
	if file == "" {
		t.Skip("SOCIAL_TEST_S3_ENV is not set")
	}
	if err := godotenv.Load(file); err != nil {
		t.Fatal("env file not readable")
	}
	store, _, err := aws.NewS3ServiceFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	key, err := objectKey()
	if err != nil {
		t.Fatal(err)
	}
	want := samplePhoto(t, 1)
	if err = store.Put(ctx, key, want, "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	got, readErr := store.Get(ctx, key, maxJPEG)
	// The signed link opens the image. The same address without it must not.
	link, linkErr := store.Link(ctx, key, time.Minute)
	status := func(url string) int {
		r, err := http.Get(url)
		if err != nil {
			return 0
		}
		r.Body.Close()
		return r.StatusCode
	}
	bare, _, _ := strings.Cut(link, "?")
	signed, open := status(link), status(bare)
	if err = store.DeleteFile(ctx, key); err != nil {
		t.Fatal(err)
	}
	if readErr != nil || base64.StdEncoding.EncodeToString(got) != base64.StdEncoding.EncodeToString(want) {
		t.Fatal("round trip failed", readErr)
	}
	if linkErr != nil || signed != 200 || open != 403 {
		t.Fatalf("signed link %d, unsigned address %d (want 200 and 403)", signed, open)
	}
	if _, err = store.Get(ctx, key, maxJPEG); err == nil {
		t.Fatal("object still there after deletion")
	}
}
