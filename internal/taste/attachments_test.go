package taste

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMessageAttachments(t *testing.T) {
	h := newSwapHarness(t)
	store := &memoryStore{files: map[string][]byte{}}
	h.a.photos = store
	ari, tala := h.member("ari"), h.member("tala")
	h.member("moe")
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "connect"}, 200)
	h.call("tala", "POST", "/action", action{Peer: ari.ID, Kind: "connect"}, 200)
	upload := func(data []byte, nonce string, code int) attachment {
		t.Helper()
		r := httptest.NewRequest("POST", "/attachments", bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer ari")
		r.Header.Set("X-Chat-Peer", tala.ID)
		r.Header.Set("X-Upload-Nonce", nonce)
		r.Header.Set("X-File-Name", "caf%C3%A9%20%F0%9F%8E%B5.pdf")
		w := httptest.NewRecorder()
		h.a.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("upload %d want %d", w.Code, code)
		}
		var file attachment
		json.Unmarshal(w.Body.Bytes(), &file)
		return file
	}
	nonce := "bbbbbbbb-0000-4000-8000-000000000001"
	upload([]byte("not a pdf"), nonce, 400)
	upload(make([]byte, maxAttachment+1), nonce, 400)
	data := []byte("%PDF-1.4\n1 0 obj\n%%EOF")
	file := upload(data, nonce, 200)
	if file.ID == "" || file.Type != "application/pdf" || file.Name != "café 🎵.pdf" {
		t.Fatal(file)
	}
	again := upload(data, nonce, 200)
	if again.ID != file.ID {
		t.Fatal(file, again)
	}
	message := action{Peer: tala.ID, Kind: "message", Nonce: "aaaaaaaa-0000-4000-8000-000000000001", Attachment: file.ID}
	h.call("ari", "POST", "/action", message, 200)
	h.call("ari", "POST", "/action", message, 200)
	events := h.events("tala", ari.ID)
	if len(events) != 1 || events[0].Attachment == nil {
		t.Fatal(events)
	}
	path := fmt.Sprintf("/attachments/%d", events[0].Seq)
	if got := string(h.call("tala", "GET", path, nil, 200)); !strings.Contains(got, "download=1") {
		t.Fatal(got)
	}
	h.call("moe", "GET", path, nil, 404)
	if _, text, err := h.a.pushText(context.Background(), pushJob{Owner: tala.ID, Sender: ari.ID, Kind: "message", Seq: events[0].Seq}); err != nil || text != "Sent a file." {
		t.Fatal(text, err)
	}
	if err := h.a.cleanPhotos(context.Background(), time.Now().Add(11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(store.files) != 1 {
		t.Fatal("live attachment removed")
	}
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "message-delete", Target: events[0].Seq, Nonce: "aaaaaaaa-0000-4000-8000-000000000002"}, 200)
	h.call("tala", "GET", path, nil, 404)
	if err := h.a.cleanPhotos(context.Background(), time.Now().Add(11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(store.files) != 0 {
		t.Fatal("deleted attachment retained")
	}
}
func TestAttachmentAbandonmentAndErasure(t *testing.T) {
	h := newSwapHarness(t)
	store := &memoryStore{files: map[string][]byte{}}
	h.a.photos = store
	ari, tala := h.member("ari"), h.member("tala")
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "connect"}, 200)
	h.call("tala", "POST", "/action", action{Peer: ari.ID, Kind: "connect"}, 200)
	upload := func(nonce string) attachment {
		t.Helper()
		r := httptest.NewRequest("POST", "/attachments", bytes.NewReader(samplePhoto(t, 1)))
		r.Header.Set("Authorization", "Bearer ari")
		r.Header.Set("X-Chat-Peer", tala.ID)
		r.Header.Set("X-Upload-Nonce", nonce)
		r.Header.Set("X-File-Name", "photo.jpg")
		w := httptest.NewRecorder()
		h.a.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		var file attachment
		json.Unmarshal(w.Body.Bytes(), &file)
		return file
	}
	upload("bbbbbbbb-0000-4000-8000-000000000001")
	if err := h.a.cleanPhotos(context.Background(), time.Now().Add(11*time.Minute)); err != nil || len(store.files) != 0 {
		t.Fatal(err, store.files)
	}
	file := upload("bbbbbbbb-0000-4000-8000-000000000002")
	h.call("ari", "POST", "/action", action{Peer: tala.ID, Kind: "message", Attachment: file.ID, Nonce: "aaaaaaaa-0000-4000-8000-000000000001"}, 200)
	events := h.events("tala", ari.ID)
	path := fmt.Sprintf("/attachments/%d", events[0].Seq)
	h.call("tala", "POST", "/action", action{Peer: ari.ID, Kind: "block"}, 200)
	h.call("tala", "GET", path, nil, 403)
	h.call("ari", "DELETE", "/me", nil, 200)
	if err := h.a.cleanPhotos(context.Background(), time.Now().Add(11*time.Minute)); err != nil || len(store.files) != 0 {
		t.Fatal(err, store.files)
	}
}
