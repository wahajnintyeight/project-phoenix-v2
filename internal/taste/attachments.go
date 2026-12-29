package taste

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const maxAttachment = 10 << 20
const attachmentLifetime = 5 * time.Minute

type attachment struct {
	ID   string
	Name string
	Type string
	Size int64
	Key  string `json:"-"`
}
type stagedAttachment struct {
	ID                string `bson:"_id"`
	Owner, Peer, Hash string
	File              attachment
	Expires           time.Time
	Used              bool
}

func cleanAttachment(raw []byte) ([]byte, string, error) {
	if len(raw) == 0 || len(raw) > maxAttachment {
		return nil, "", invalid
	}
	kind := http.DetectContentType(raw)
	if kind == "application/pdf" {
		return raw, kind, nil
	}
	if kind != "image/jpeg" && kind != "image/png" {
		return nil, "", invalid
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 8192 || cfg.Height > 8192 || int64(cfg.Width)*int64(cfg.Height) > 24_000_000 {
		return nil, "", invalid
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, "", invalid
	}
	var out bytes.Buffer
	if kind == "image/jpeg" {
		err = jpeg.Encode(&out, img, &jpeg.Options{Quality: 88})
	} else {
		err = png.Encode(&out, img)
	}
	if err != nil || out.Len() > maxAttachment {
		return nil, "", invalid
	}
	return out.Bytes(), kind, nil
}
func attachmentName(s string) bool {
	if s == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > 120 || strings.ContainsAny(s, "/\\") {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
func attachmentKey() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "tunescene/attachments/" + hex.EncodeToString(b[:]), nil
}

// The object upload and its cleanup record are outside MongoDB transactions.
func (a *api) uploadAttachment(w http.ResponseWriter, r *http.Request, u identity) {
	ctx := r.Context()
	fail := func(code int) { w.WriteHeader(code) }
	if a.photos == nil {
		fail(503)
		return
	}
	peer, nonce := r.Header.Get("X-Chat-Peer"), r.Header.Get("X-Upload-Nonce")
	// Headers only carry ASCII, so the name arrives percent-encoded.
	name, err := url.PathUnescape(r.Header.Get("X-File-Name"))
	name = strings.TrimSpace(name)
	if err != nil || !uuid.MatchString(peer) || !uuid.MatchString(nonce) || !attachmentName(name) {
		fail(400)
		return
	}
	if !a.allow("attachment:"+u.uid, 20) {
		fail(429)
		return
	}
	var me member
	if err := a.c("profiles").FindOne(ctx, filter{"uid": u.uid}).Decode(&me); err != nil {
		fail(403)
		return
	}
	if peer == me.ID {
		fail(400)
		return
	}
	rels, err := a.relations(ctx, me.ID, peer)
	if err != nil {
		fail(503)
		return
	}
	if !rels[peer].friends() {
		fail(403)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxAttachment+1))
	if err != nil || len(data) > maxAttachment {
		fail(400)
		return
	}
	// A phone on a slow network can use up the request's own time limit sending
	// the file, so storing it gets a fresh one.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	cleaned, kind, err := cleanAttachment(data)
	if err != nil {
		fail(400)
		return
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(data))
	id := me.ID + ":" + nonce
	var prior stagedAttachment
	err = a.c("attachment_uploads").FindOne(ctx, filter{"_id": id}).Decode(&prior)
	if err == nil {
		if prior.Peer != peer || prior.Hash != hash || prior.File.Name != name {
			fail(409)
			return
		}
		if prior.Expires.Before(time.Now()) && !prior.Used {
			fail(409)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(prior.File)
		return
	}
	if err != mongo.ErrNoDocuments {
		fail(503)
		return
	}
	key, err := attachmentKey()
	if err != nil {
		fail(503)
		return
	}
	if err = a.checkLater(ctx, key); err != nil {
		fail(503)
		return
	}
	if err = a.photos.Put(ctx, key, cleaned, kind); err != nil {
		fail(503)
		return
	}
	stage := stagedAttachment{ID: id, Owner: me.ID, Peer: peer, Hash: hash, Expires: time.Now().Add(attachmentLifetime), File: attachment{ID: id, Name: name, Type: kind, Size: int64(len(cleaned)), Key: key}}
	_, err = a.c("attachment_uploads").InsertOne(ctx, stage)
	if mongo.IsDuplicateKeyError(err) {
		if e := a.c("attachment_uploads").FindOne(ctx, filter{"_id": id}).Decode(&prior); e == nil && prior.Peer == peer && prior.Hash == hash && prior.File.Name == name {
			stage = prior
			err = nil
		} else {
			fail(409)
			return
		}
	}
	if err != nil {
		fail(503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(stage.File)
}
func (a *api) attachmentLink(ctx context.Context, viewer string, seq int64) (any, error) {
	var e event
	if err := a.c("events").FindOne(ctx, filter{"seq": seq, "kind": "message", "$or": []filter{{"sender": viewer}, {"peer": viewer}}}).Decode(&e); err != nil {
		return nil, err
	}
	if e.Deleted || e.Attachment == nil || a.photos == nil {
		return nil, mongo.ErrNoDocuments
	}
	other := e.Sender
	if other == viewer {
		other = e.Peer
	}
	rels, err := a.relations(ctx, viewer, other)
	if err != nil {
		return nil, err
	}
	if !rels[other].friends() {
		return nil, denied
	}
	var link string
	if strings.HasPrefix(e.Attachment.Type, "image/") {
		link, err = a.photos.Link(ctx, e.Attachment.Key, linkTTL)
	} else {
		link, err = a.photos.DownloadLink(ctx, e.Attachment.Key, e.Attachment.Name, linkTTL)
	}
	if err != nil {
		return nil, err
	}
	return map[string]string{"URL": link}, nil
}
func (a *api) removeAttachmentObjects(ctx context.Context, id string) error {
	uploads, err := a.c("attachment_uploads").Find(ctx, either(id, "owner", "peer"))
	if err != nil {
		return err
	}
	var stages []stagedAttachment
	if err = uploads.All(ctx, &stages); err != nil {
		return err
	}
	for _, stage := range stages {
		if err = a.checkLater(ctx, stage.File.Key); err != nil {
			return err
		}
	}
	rows, err := a.c("events").Find(ctx, either(id, "sender", "peer"), options.Find().SetProjection(filter{"attachment": 1}))
	if err != nil {
		return err
	}
	var found []event
	if err = rows.All(ctx, &found); err != nil {
		return err
	}
	for _, e := range found {
		if e.Attachment != nil {
			if err = a.checkLater(ctx, e.Attachment.Key); err != nil {
				return err
			}
		}
	}
	return nil
}
