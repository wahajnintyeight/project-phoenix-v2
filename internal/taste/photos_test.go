package taste

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http/httptest"
	"strings"
	"testing"
)

func samplePhoto(t *testing.T, n int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			img.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 4), uint8(n), 255})
		}
	}
	var b bytes.Buffer
	if e := jpeg.Encode(&b, img, nil); e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}
func TestImageAndWidgetLimits(t *testing.T) {
	if _, e := cleanJPEG([]byte("not an image")); e != invalid {
		t.Fatal("unexpected format")
	}
	if _, e := cleanJPEG(make([]byte, maxJPEG+1)); e != invalid {
		t.Fatal("size limit")
	}
	var big bytes.Buffer
	if err := jpeg.Encode(&big, image.NewGray(image.Rect(0, 0, maxSide+1, 1)), nil); err != nil {
		t.Fatal(err)
	}
	if _, e := cleanJPEG(big.Bytes()); e != invalid {
		t.Fatal("dimensions")
	}
	for _, invalidSet := range [][]widget{{{"unknown", "test", ""}}, {{"show", " ", ""}}, {{"prompt", "A", strings.Repeat("x", 241)}}, make([]widget, 5)} {
		if validWidgets(invalidSet) {
			t.Fatal("bad widget accepted")
		}
	}
}
func TestProfilePhotos(t *testing.T) {
	database := testDatabase(t)
	a := &api{db: database, verify: func(_ context.Context, s string) (identity, error) { return identity{s, true}, nil }}
	request := func(uid, method, path string, body any) (int, []byte) {
		data, _ := json.Marshal(body)
		r := httptest.NewRequest(method, path, bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer "+uid)
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		return w.Code, w.Body.Bytes()
	}
	call := func(uid, method, path string, body any, status int) []byte {
		t.Helper()
		code, data := request(uid, method, path, body)
		if code != status {
			t.Fatalf("%s %s %s want %d got %d", uid, method, path, status, code)
		}
		return data
	}
	parse := func(b []byte) profile {
		var p profile
		if err := json.Unmarshal(b, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	create := func(name string) profile {
		return parse(call(name, "PUT", "/me", profile{Name: name, Handle: name, DOB: "1995-01-01", Visible: true, Photos: []string{"injected"}, Widgets: []widget{{"film", "Favorite", "Arrival"}}}, 200))
	}
	me, other := create("ari"), create("tala")
	if len(me.Photos) != 0 {
		t.Fatal("profile injected references")
	}
	call("ari", "POST", "/photos", map[string]string{"JPEG": "invalid"}, 400)
	for i := 0; i < 5; i++ {
		me = parse(call("ari", "POST", "/photos", filter{"JPEG": append(samplePhoto(t, i), []byte("private metadata")...)}, 200))
	}
	results := make(chan int, 2)
	for i := 5; i <= 6; i++ {
		img := samplePhoto(t, i)
		go func() { code, _ := request("ari", "POST", "/photos", filter{"JPEG": img}); results <- code }()
	}
	c1, c2 := <-results, <-results
	if c1+c2 != 600 || c1 != 200 && c2 != 200 {
		t.Fatalf("sixth slot race %d %d", c1, c2)
	}
	me = parse(call("ari", "GET", "/me", nil, 200))
	if len(me.Photos) != 6 {
		t.Fatal("expected six photos")
	}
	first, last := me.Photos[0], me.Photos[5]
	path := "/photos/" + first
	var data map[string]string
	if err := json.Unmarshal(call("tala", "GET", path, nil, 200), &data); err != nil {
		t.Fatal(err)
	}
	raw, e := base64.StdEncoding.DecodeString(data["JPEG"])
	if e != nil || bytes.Contains(raw, []byte("private metadata")) {
		t.Fatal("bad sanitization")
	}
	if _, err := jpeg.Decode(bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	call("tala", "PUT", "/photos", filter{"Photos": []string{first}}, 400)
	call("ari", "PUT", "/photos", filter{"Photos": []string{first, first}}, 400)
	call("ari", "PUT", "/photos", filter{}, 400)
	me = parse(call("ari", "PUT", "/photos", filter{"Photos": []string{last, first}}, 200))
	if me.Photos[0] != last {
		t.Fatal("reorder failed")
	}
	me.Visible = false
	me.Photos = nil
	me = parse(call("ari", "PUT", "/me", me, 200))
	if len(me.Photos) != 2 || me.Widgets[0].Body != "Arrival" {
		t.Fatal("profile edit lost data")
	}
	call("tala", "GET", path, nil, 404)
	me.Visible = true
	call("ari", "PUT", "/me", me, 200)
	call("ari", "POST", "/action", action{Peer: other.ID, Kind: "connect"}, 200)
	call("tala", "POST", "/action", action{Peer: me.ID, Kind: "connect"}, 200)
	me.Visible = false
	call("ari", "PUT", "/me", me, 200)
	call("tala", "GET", path, nil, 200)
	if got := string(call("tala", "GET", "/connections", nil, 200)); !strings.Contains(got, fmt.Sprintf(`"Photos":["%s","%s"]`, last, first)) || !strings.Contains(got, "Arrival") {
		t.Fatal("connection profile fields missing")
	}
	call("ari", "POST", "/action", action{Peer: other.ID, Kind: "block"}, 200)
	call("tala", "GET", path, nil, 404)
	call("ari", "PUT", "/photos", filter{"Photos": []string{last}}, 200)
	call("ari", "GET", path, nil, 404)
	call("ari", "DELETE", "/me", nil, 200)
	if n, e := a.c("photos").CountDocuments(context.Background(), filter{}); e != nil || n != 0 {
		t.Fatal("orphan photos", n, e)
	}
}
