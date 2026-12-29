package taste

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// photoStore keeps image bytes outside MongoDB. Without one, photos stay in
// the photos collection.
type photoStore interface {
	Put(ctx context.Context, key string, data []byte, mimeType string) error
	Get(ctx context.Context, key string, limit int64) ([]byte, error)
	Link(ctx context.Context, key string, ttl time.Duration) (string, error)
	DownloadLink(ctx context.Context, key, name string, ttl time.Duration) (string, error)
	DeleteFile(ctx context.Context, key string) error
}

// How long a photo link works. The app asks for a new one after 10 minutes.
const linkTTL = 15 * time.Minute

// Objects are checked this long after an upload starts or a photo is removed.
// It must exceed the time any request or upload can still be running.
const checkDelay = 10 * time.Minute

// Names are random and unrelated to the photo ID. The bucket policy must keep
// tunescene/ private: a link contains the name, and only its signature expires.
func objectKey() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "tunescene/photos/" + hex.EncodeToString(b[:]) + ".jpg", nil
}

// checkLater schedules an object to be deleted unless a photo uses it by then.
func (a *api) checkLater(ctx context.Context, key string) error {
	_, err := a.c("photo_checks").UpdateOne(ctx, filter{"_id": key}, filter{"$set": filter{"due": time.Now().Add(checkDelay)}}, options.Update().SetUpsert(true))
	return err
}

// upload stores an image and returns its key. The check is recorded first and
// outside any transaction, so an upload whose request fails is cleaned up.
func (a *api) upload(data []byte) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	key, err := objectKey()
	if err != nil {
		return "", err
	}
	if err = a.checkLater(ctx, key); err != nil {
		return "", err
	}
	return key, a.photos.Put(ctx, key, data, "image/jpeg")
}

// place fills in where the image lives. If storage is unavailable the image
// stays in MongoDB and movePhotos retries later.
func (a *api) place(p photo, data []byte) photo {
	if a.photos != nil {
		key, err := a.upload(data)
		if err == nil {
			p.Key = key
			return p
		}
		log.Print("Photo storage unavailable. Keeping the photo in MongoDB for now.")
	}
	p.JPEG = data
	return p
}

// removePhotos deletes matching photos and schedules their objects for removal.
func (a *api) removePhotos(ctx context.Context, f filter) error {
	rows, err := a.c("photos").Find(ctx, f, options.Find().SetProjection(filter{"jpeg": 0}))
	if err != nil {
		return err
	}
	var found []photo
	if err = rows.All(ctx, &found); err != nil {
		return err
	}
	for _, p := range found {
		if p.Key != "" {
			if err = a.checkLater(ctx, p.Key); err != nil {
				return err
			}
		}
	}
	_, err = a.c("photos").DeleteMany(ctx, f)
	return err
}

func (a *api) readPhoto(ctx context.Context, p photo) ([]byte, error) {
	if p.Key == "" {
		return p.JPEG, nil
	}
	if a.photos == nil {
		return nil, errors.New("photo storage is not configured")
	}
	return a.photos.Get(ctx, p.Key, maxJPEG)
}

// movePhotos copies images still in MongoDB to the store, and drops the
// original only after reading back an identical copy.
func (a *api) movePhotos(ctx context.Context) error {
	waiting := filter{"key": filter{"$exists": false}}
	for {
		var p photo
		err := a.c("photos").FindOne(ctx, waiting).Decode(&p)
		if err == mongo.ErrNoDocuments {
			return nil
		}
		if err != nil {
			return err
		}
		key, err := a.upload(p.JPEG)
		if err != nil {
			return err
		}
		saved, err := a.photos.Get(ctx, key, maxJPEG)
		if err != nil {
			return err
		}
		if !bytes.Equal(saved, p.JPEG) {
			return errors.New("stored photo does not match")
		}
		if _, err = a.c("photos").UpdateOne(ctx, filter{"_id": p.ID, "key": filter{"$exists": false}}, filter{"$set": filter{"key": key}, "$unset": filter{"jpeg": ""}}); err != nil {
			return err
		}
	}
}

// cleanPhotos deletes due objects that no photo refers to.
func (a *api) cleanPhotos(ctx context.Context, now time.Time) error {
	rows, err := a.c("photo_checks").Find(ctx, filter{"due": filter{"$lte": now}}, options.Find().SetLimit(100))
	if err != nil {
		return err
	}
	var due []struct {
		ID string `bson:"_id"`
	}
	if err = rows.All(ctx, &due); err != nil {
		return err
	}
	for _, d := range due {
		used, err := a.c("photos").CountDocuments(ctx, filter{"key": d.ID})
		if err != nil {
			return err
		}
		if used == 0 {
			used, err = a.c("events").CountDocuments(ctx, filter{"attachment.key": d.ID})
			if err != nil {
				return err
			}
		}
		if used == 0 {
			used, err = a.c("attachment_uploads").CountDocuments(ctx, filter{"file.key": d.ID, "used": false, "expires": filter{"$gt": now.Add(-time.Minute)}})
			if err != nil {
				return err
			}
		}
		if used != 0 && strings.HasPrefix(d.ID, "tunescene/attachments/") {
			// A still-staged file needs another check after it expires.
			if count, e := a.c("attachment_uploads").CountDocuments(ctx, filter{"file.key": d.ID, "used": false}); e != nil {
				return e
			} else if count != 0 {
				if e = a.checkLater(ctx, d.ID); e != nil {
					return e
				}
				continue
			}
		}
		if used == 0 {
			if err = a.photos.DeleteFile(ctx, d.ID); err != nil {
				return err
			}
		}
		// Keep the check if it was scheduled again meanwhile.
		if _, err = a.c("photo_checks").DeleteOne(ctx, filter{"_id": d.ID, "due": filter{"$lte": now}}); err != nil {
			return err
		}
	}
	_, err = a.c("attachment_uploads").DeleteMany(ctx, filter{"expires": filter{"$lt": now.Add(-time.Minute)}})
	return err
}

func (a *api) photoLoop() {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		err := a.prepare(ctx)
		if err == nil {
			err = errors.Join(a.movePhotos(ctx), a.cleanPhotos(ctx, time.Now()))
		}
		cancel()
		if err != nil {
			log.Print("Photo storage maintenance failed. It will be retried.")
		}
		time.Sleep(time.Minute)
	}
}
