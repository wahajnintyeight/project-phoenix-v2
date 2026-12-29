package taste

import (
	"bytes"
	"context"
	"encoding/json"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"net/http"
	"os"
	"regexp"
	"time"
)

var pushToken = regexp.MustCompile(`^(Expo|Exponent)PushToken\[[a-zA-Z0-9_-]{8,180}\]$`)

func (a *api) enqueue(ctx context.Context, sender, owner, kind string, seq int64) error {
	rows, err := a.c("devices").Find(ctx, filter{"owner": owner})
	if err != nil {
		return err
	}
	defer rows.Close(ctx)
	for rows.Next(ctx) {
		var d filter
		if err = rows.Decode(&d); err != nil {
			return err
		}
		if _, err = a.c("push_jobs").InsertOne(ctx, filter{"owner": owner, "sender": sender, "token": d["_id"], "kind": kind, "seq": seq, "due": time.Now(), "attempts": 0}); err != nil {
			return err
		}
	}
	return rows.Err()
}
func (a *api) pushLoop() {
	client := &http.Client{Timeout: 6 * time.Second}
	for range time.Tick(2 * time.Second) {
		for i := 0; i < 20; i++ {
			if !a.deliver(client) {
				break
			}
		}
	}
}
func (a *api) deliver(client *http.Client) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	var job struct {
		ID   primitive.ObjectID `bson:"_id"`
		Push pushJob            `bson:",inline"`
	}
	err := a.c("push_jobs").FindOneAndUpdate(ctx, filter{"due": filter{"$lte": time.Now()}}, filter{"$set": filter{"due": time.Now().Add(2 * time.Minute)}, "$inc": filter{"attempts": 1}}, options.FindOneAndUpdate().SetReturnDocument(options.After)).Decode(&job)
	if err != nil {
		return false
	}
	id, token, kind, attempts := job.ID, job.Push.Token, job.Push.Kind, job.Push.Attempts
	err = a.c("devices").FindOne(ctx, filter{"_id": token, "owner": job.Push.Owner}).Err()
	if err != nil && err != mongo.ErrNoDocuments {
		return false
	}
	rels, e := a.relations(ctx, job.Push.Sender, job.Push.Owner)
	if e != nil {
		return false
	}
	rel := rels[job.Push.Owner]
	ok := err == nil && rel.out == "connect" && !rel.blocked()
	title, body := "", ""
	if ok && attempts <= 4 {
		if title, body, e = a.pushText(ctx, job.Push); e != nil {
			return false
		}
	}
	if title != "" {
		// Android holds back normal priority while a phone sleeps, and may close the
		// app before it can show the notification.
		payload, _ := json.Marshal(map[string]any{"to": token, "title": title, "body": body, "data": map[string]any{"kind": kind, "id": id, "peer": job.Push.Sender}, "channelId": "activity", "priority": "high"})
		req, _ := http.NewRequest("POST", "https://exp.host/--/api/v2/push/send", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		if key := os.Getenv("EXPO_ACCESS_TOKEN"); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res, e := client.Do(req)
		if e != nil {
			return false
		}
		defer res.Body.Close()
		var ticket struct {
			Data struct {
				Status  string
				Details struct{ Error string }
			}
		}
		if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&ticket) != nil {
			return false
		}
		if ticket.Data.Details.Error == "DeviceNotRegistered" {
			a.c("devices").DeleteOne(ctx, filter{"_id": token, "owner": job.Push.Owner})
		} else if ticket.Data.Status != "ok" {
			return false
		}
	}
	_, err = a.c("push_jobs").DeleteOne(ctx, filter{"_id": id})
	return err == nil
}
