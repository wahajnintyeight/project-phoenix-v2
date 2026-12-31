package taste

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"image/jpeg"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	maxPhotos = 6
	maxJPEG   = 1 << 20
	maxSide   = 2048
)

type widget struct{ Kind, Title, Body string }

func validWidgets(items []widget) bool {
	if len(items) > 4 {
		return false
	}
	for i := range items {
		w := &items[i]
		switch w.Kind {
		case "song", "film", "prompt", "playlist", "quote", "show":
		default:
			return false
		}
		w.Title = strings.TrimSpace(w.Title)
		w.Body = strings.TrimSpace(w.Body)
		if w.Title == "" && w.Body == "" || utf8.RuneCountInString(w.Title) > 80 || utf8.RuneCountInString(w.Body) > 240 {
			return false
		}
	}
	return true
}

const maxCaption = 240

// validCaptions keeps captions only for photos that remain. A supplied map
// replaces the old one entirely; blank entries clear a caption.
func validCaptions(photos []string, current, supplied map[string]string) (map[string]string, bool) {
	source := current
	if supplied != nil {
		source = supplied
	}
	out := map[string]string{}
	for id, text := range source {
		if !slices.Contains(photos, id) {
			if supplied != nil {
				return nil, false
			}
			continue
		}
		text = strings.TrimSpace(text)
		if utf8.RuneCountInString(text) > maxCaption {
			return nil, false
		}
		if text != "" {
			out[id] = text
		}
	}
	return out, true
}

type photo struct {
	ID    string `bson:"_id"`
	Owner string
	// Where the image is: an object key, or the bytes when it is in MongoDB.
	Key  string `bson:",omitempty"`
	JPEG []byte `bson:",omitempty"`
}

// Decode dimensions first to bound memory. Re-encoding drops camera location,
// EXIF thumbnails, comments and bytes appended after the image.
func cleanJPEG(raw []byte) ([]byte, error) {
	if len(raw) == 0 || len(raw) > maxJPEG {
		return nil, invalid
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > maxSide || cfg.Height > maxSide {
		return nil, invalid
	}
	src, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, invalid
	}
	var out bytes.Buffer
	for _, quality := range []int{88, 74, 58, 42} {
		out.Reset()
		if err = jpeg.Encode(&out, src, &jpeg.Options{Quality: quality}); err != nil {
			return nil, invalid
		}
		if out.Len() <= maxJPEG {
			return out.Bytes(), nil
		}
	}
	return nil, invalid
}

func (a *api) updatePhotos(ctx context.Context, p profile, r *http.Request) (profile, error) {
	if r.Method == http.MethodPost {
		if len(p.Photos) >= maxPhotos {
			return p, invalid
		}
		var request struct{ JPEG []byte }
		if !read(r, &request) {
			return p, invalid
		}
		data, err := cleanJPEG(request.JPEG)
		if err != nil {
			return p, err
		}
		var key [16]byte
		if _, err = rand.Read(key[:]); err != nil {
			return p, err
		}
		id := hex.EncodeToString(key[:])
		if _, err = a.c("photos").InsertOne(ctx, a.place(photo{ID: id, Owner: p.ID}, data)); err != nil {
			return p, err
		}
		p.Photos = append(p.Photos, id)
	} else {
		var request struct {
			Photos   []string
			Captions map[string]string
		}
		if !read(r, &request) || request.Photos == nil || len(request.Photos) > maxPhotos {
			return p, invalid
		}
		for i, id := range request.Photos {
			if !slices.Contains(p.Photos, id) || slices.Contains(request.Photos[:i], id) {
				return p, invalid
			}
		}
		if err := a.removePhotos(ctx, filter{"owner": p.ID, "_id": filter{"$nin": request.Photos}}); err != nil {
			return p, err
		}
		p.Photos = request.Photos
		captions, ok := validCaptions(p.Photos, p.Captions, request.Captions)
		if !ok {
			return p, invalid
		}
		p.Captions = captions
	}
	res, err := a.c("profiles").UpdateOne(ctx, filter{"_id": p.ID}, filter{"$set": filter{"data.photos": p.Photos, "data.captions": p.Captions}})
	if err == nil && res.MatchedCount != 1 {
		err = mongo.ErrNoDocuments
	}
	return p, err
}

// getPhoto returns a temporary link when the client accepts one and the image is
// in the photo store. Otherwise it returns the image itself.
func (a *api) getPhoto(ctx context.Context, uid, id string, link bool) (map[string]string, error) {
	if len(id) != 32 {
		return nil, invalid
	}
	if _, err := hex.DecodeString(id); err != nil {
		return nil, invalid
	}
	var viewer, owner member
	var img photo
	if err := readTogether(ctx, func() error {
		return a.c("profiles").FindOne(ctx, filter{"uid": uid}, options.FindOne().SetProjection(filter{"_id": 1})).Decode(&viewer)
	}, func() error {
		// Check membership against the current profile even for previously issued IDs.
		return a.c("profiles").FindOne(ctx, filter{"data.photos": id}, options.FindOne().SetProjection(filter{"_id": 1, "data.visible": 1})).Decode(&owner)
	}, func() error {
		return a.c("photos").FindOne(ctx, filter{"_id": id}).Decode(&img)
	}); err != nil {
		return nil, err
	}
	if img.Owner != owner.ID {
		return nil, mongo.ErrNoDocuments
	}
	if owner.ID != viewer.ID {
		relationships, err := a.relations(ctx, viewer.ID, owner.ID)
		if err != nil {
			return nil, err
		}
		relation := relationships[owner.ID]
		if relation.blocked() || (!owner.Data.Visible && !relation.friends()) {
			return nil, mongo.ErrNoDocuments
		}
	}
	if link && img.Key != "" && a.photos != nil {
		url, err := a.photos.Link(ctx, img.Key, linkTTL)
		if err != nil {
			return nil, err
		}
		return map[string]string{"URL": url}, nil
	}
	data, err := a.readPhoto(ctx, img)
	if err != nil {
		return nil, err
	}
	return map[string]string{"JPEG": base64.StdEncoding.EncodeToString(data)}, nil
}

// addPhotos links the main photo of people in a list, so the app need not ask
// for each one. Anyone left out here is still served by getPhoto.
func (a *api) addPhotos(ctx context.Context, people []*person) {
	if a.photos == nil {
		return
	}
	shown := map[string]*person{}
	ids := []string{}
	for _, p := range people {
		// The same people may see it as in getPhoto. Blocked ones have no photos.
		if len(p.Photos) > 0 && (p.Visible || p.Relation == "friends") {
			shown[p.Photos[0]] = p
			ids = append(ids, p.Photos[0])
		}
	}
	keys, err := a.photoKeys(ctx, ids)
	if err != nil {
		return
	}
	for id, key := range keys {
		if url, err := a.photos.Link(ctx, key, linkTTL); err == nil {
			shown[id].Photo = url
		}
	}
}

// photoKeys finds where photos are stored. That never changes once a photo is
// in the store, so it is remembered. Photos still in MongoDB are left out.
func (a *api) photoKeys(ctx context.Context, ids []string) (map[string]string, error) {
	keys := map[string]string{}
	missing := []string{}
	a.mu.Lock()
	for _, id := range ids {
		if key := a.stored[id]; key != "" {
			keys[id] = key
		} else {
			missing = append(missing, id)
		}
	}
	a.mu.Unlock()
	if len(missing) == 0 {
		return keys, nil
	}
	rows, err := a.c("photos").Find(ctx, filter{"_id": filter{"$in": missing}, "key": filter{"$gt": ""}}, options.Find().SetProjection(filter{"key": 1}))
	if err != nil {
		return nil, err
	}
	var found []photo
	if err = rows.All(ctx, &found); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stored == nil || len(a.stored) > 20000 {
		a.stored = map[string]string{}
	}
	for _, p := range found {
		keys[p.ID] = p.Key
		a.stored[p.ID] = p.Key
	}
	return keys, nil
}
