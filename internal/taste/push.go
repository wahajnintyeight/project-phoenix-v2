package taste

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"time"
)

var pushToken = regexp.MustCompile(`^(Expo|Exponent)PushToken\[[a-zA-Z0-9_-]{8,180}\]$`)

func enqueue(tx *sql.Tx, sender, owner, kind string) {
	// Preserve the primary transaction if the notification queue is unavailable.
	if _, e := tx.Exec("SAVEPOINT notify_job"); e != nil {
		return
	}
	if _, e := tx.Exec(`INSERT INTO social.push_jobs(sender,owner,token,kind)
 SELECT $1,owner,token,$3 FROM social.devices WHERE owner=$2`, sender, owner, kind); e != nil {
		tx.Exec("ROLLBACK TO SAVEPOINT notify_job")
	}
	tx.Exec("RELEASE SAVEPOINT notify_job")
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
	var id int64
	var token, kind string
	var ok bool
	var attempts int
	err := a.db.QueryRow(`UPDATE social.push_jobs j SET due=now()+interval '2 minutes',attempts=attempts+1
 WHERE id=(SELECT id FROM social.push_jobs WHERE due<=now() ORDER BY due LIMIT 1 FOR UPDATE SKIP LOCKED)
 RETURNING j.id,j.token,j.kind,j.attempts,
 EXISTS(SELECT FROM social.devices WHERE token=j.token AND owner=j.owner)
 AND EXISTS(SELECT FROM social.actions WHERE actor=j.sender AND peer=j.owner AND kind='connect')
 AND NOT EXISTS(SELECT FROM social.actions WHERE actor=j.owner AND peer=j.sender AND kind='block')`).Scan(&id, &token, &kind, &attempts, &ok)
	if err != nil {
		return false
	}
	if ok && attempts <= 4 {
		payload, _ := json.Marshal(map[string]any{"to": token, "body": "You have new activity.", "data": map[string]any{"kind": kind, "id": id}, "channelId": "activity"})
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
			a.db.Exec("DELETE FROM social.devices WHERE token=$1", token)
		} else if ticket.Data.Status != "ok" {
			return false
		}
	}
	_, err = a.db.Exec("DELETE FROM social.push_jobs WHERE id=$1", id)
	return err == nil
}
