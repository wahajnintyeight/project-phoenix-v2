package taste

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var uuid = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

type action struct{ Peer, Kind, Body, Nonce, Room string }
type person struct {
	profile
	Relation string
}
type page struct {
	People []person
	Next   string
}

func (a *api) route(tx *sql.Tx, u identity, r *http.Request) (any, string, error) {
	path := r.Method + " " + r.URL.Path
	if path == "PUT /me" {
		var p profile
		if !read(r, &p) {
			return nil, "", invalid
		}
		out, e := save(tx, u.uid, p)
		return out, "", e
	}
	var me profile
	var b []byte
	var id string
	var dob time.Time
	e := tx.QueryRow("SELECT id,data,dob FROM social.profiles WHERE uid=$1", u.uid).Scan(&id, &b, &dob)
	if e == sql.ErrNoRows && path == "GET /me" {
		return nil, "", nil
	}
	if e != nil {
		return nil, "", e
	}
	if e = json.Unmarshal(b, &me); e != nil {
		return nil, "", e
	}
	me.ID = id
	me.DOB = dob.Format("2006-01-02")
	q := r.URL.Query()
	switch path {
	case "PUT /device", "DELETE /device":
		var device struct{ Token string }
		if !read(r, &device) || !pushToken.MatchString(device.Token) {
			return nil, "", invalid
		}
		if r.Method == "PUT" {
			_, e = tx.Exec("INSERT INTO social.devices(token,owner) VALUES($1,$2) ON CONFLICT(token) DO UPDATE SET owner=excluded.owner", device.Token, id)
		} else {
			_, e = tx.Exec("DELETE FROM social.devices WHERE token=$1 AND owner=$2", device.Token, id)
		}
		return true, "", e
	case "GET /me":
		return me, "", nil
	case "DELETE /me":
		if !u.recent {
			return nil, "", denied
		}
		_, e = tx.Exec("DELETE FROM social.profiles WHERE id=$1", id)
		return true, "", e
	case "GET /people", "GET /connections":
		out, e := a.list(tx, me, r)
		return out, "", e
	case "GET /events", "GET /export":
		out, e := history(tx, id, q.Get("peer"), q.Get("before"), path == "GET /export")
		return out, "", e
	case "POST /action":
		var x action
		if !read(r, &x) || !uuid.MatchString(x.Peer) || x.Peer == id || len(x.Body) > 2000 {
			return nil, "", invalid
		}
		return act(tx, id, x)
	}
	return nil, "", invalid
}
func (a *api) list(tx *sql.Tx, me profile, r *http.Request) (page, error) {
	q := r.URL.Query()
	cursor := q.Get("after")
	out := page{People: []person{}}
	if cursor != "" && !uuid.MatchString(cursor) {
		return out, invalid
	}
	me = public(me)
	contacts := r.URL.Path == "/connections"
	rows, e := tx.Query(`SELECT p.id,p.data,coalesce(x.kind,''),coalesce(y.kind,'') FROM social.profiles p
 LEFT JOIN social.actions x ON x.actor=$1 AND x.peer=p.id
 LEFT JOIN social.actions y ON y.peer=$1 AND y.actor=p.id
 WHERE p.id<>$1 AND p.id>coalesce(nullif($2,'')::uuid,'00000000-0000-0000-0000-000000000000')
 AND coalesce(x.kind,'')<>'block' AND coalesce(y.kind,'')<>'block'
 AND (($3 AND (x.kind='connect' OR y.kind='connect') AND (p.visible OR (x.kind='connect' AND y.kind='connect')))
 OR (NOT $3 AND p.visible AND x.kind IS NULL AND ($4='' OR lower(p.data->>'Country')=lower($4))))
 ORDER BY p.id LIMIT 31`, me.ID, cursor, contacts, q.Get("country"))
	if e != nil {
		return out, e
	}
	defer rows.Close()
	for rows.Next() {
		if len(out.People) == 30 {
			out.Next = out.People[29].ID
			break
		}
		var id, x, y string
		var b []byte
		var p profile
		if e = rows.Scan(&id, &b, &x, &y); e != nil {
			return out, e
		}
		if e = json.Unmarshal(b, &p); e != nil {
			return out, e
		}
		p = public(p)
		p.ID = id
		p.Score, p.Shared = match(me, p, a.weights)
		rel := "new"
		if x == "connect" && y == "connect" {
			rel = "friends"
		} else if x == "connect" {
			rel = "sent"
		} else if y == "connect" {
			rel = "incoming"
		}
		out.People = append(out.People, person{p, rel})
	}
	sort.SliceStable(out.People, func(i, j int) bool { return out.People[i].Score > out.People[j].Score })
	return out, rows.Err()
}
func act(tx *sql.Tx, id string, x action) (any, string, error) {
	var uid, left, right string
	var visible bool
	if _, e := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended($1,0))", pairID(id, x.Peer)); e != nil {
		return nil, "", e
	}
	e := tx.QueryRow(`SELECT p.uid,p.visible,coalesce(a.kind,''),coalesce(b.kind,'') FROM social.profiles p
 LEFT JOIN social.actions a ON a.actor=$1 AND a.peer=p.id
 LEFT JOIN social.actions b ON b.peer=$1 AND b.actor=p.id WHERE p.id=$2`, id, x.Peer).Scan(&uid, &visible, &left, &right)
	if e != nil {
		return nil, "", e
	}
	x.Body = strings.TrimSpace(x.Body)
	if x.Kind == "report" {
		if x.Body == "" {
			return nil, "", invalid
		}
		_, e = tx.Exec("INSERT INTO social.reports(reporter,subject,reason) VALUES($1,$2,$3) ON CONFLICT DO NOTHING", id, x.Peer, x.Body)
		return true, "", e
	}
	if x.Kind == "undo" {
		_, e = tx.Exec("DELETE FROM social.actions WHERE actor=$1 AND peer=$2 AND kind='pass'", id, x.Peer)
		return true, "", e
	}
	if x.Kind != "block" && (left == "block" || right == "block") {
		return nil, "", denied
	}
	switch x.Kind {
	case "connect", "pass", "block":
		if x.Kind != "block" && (!visible || left == "connect" && right == "connect" && x.Kind == "pass") {
			return nil, "", denied
		}
		_, e = tx.Exec("INSERT INTO social.actions(actor,peer,kind) VALUES($1,$2,$3) ON CONFLICT(actor,peer) DO UPDATE SET kind=excluded.kind", id, x.Peer, x.Kind)
		if e == nil && (x.Kind == "pass" || x.Kind == "block") {
			_, e = tx.Exec("DELETE FROM social.actions WHERE actor=$2 AND peer=$1 AND kind='connect'", id, x.Peer)
		}
		if e == nil && x.Kind == "connect" && left != "connect" {
			kind := "request"
			if right == "connect" {
				kind = "friends"
			}
			enqueue(tx, id, x.Peer, kind)
		}
		return true, uid, e
	}
	if left != "connect" || right != "connect" {
		return nil, "", denied
	}
	if !uuid.MatchString(x.Nonce) {
		return nil, "", invalid
	}
	var old action
	e = tx.QueryRow("SELECT peer,kind,body,coalesce(room::text,'') FROM social.events WHERE sender=$1 AND nonce=$2", id, x.Nonce).Scan(&old.Peer, &old.Kind, &old.Body, &old.Room)
	if e == nil {
		if old.Peer != x.Peer || old.Kind != x.Kind || old.Body != x.Body || old.Room != x.Room {
			return nil, "", conflict
		}
		return true, "", nil
	}
	if e != sql.ErrNoRows {
		return nil, "", e
	}
	switch x.Kind {
	case "message", "read":
		if x.Room != "" || x.Body == "" {
			return nil, "", invalid
		}
		if x.Kind == "read" {
			seq, err := strconv.ParseInt(x.Body, 10, 64)
			if err != nil {
				return nil, "", invalid
			}
			var valid bool
			if e = tx.QueryRow("SELECT EXISTS(SELECT FROM social.events WHERE seq=$1 AND sender=$2 AND peer=$3 AND kind<>'read')", seq, x.Peer, id).Scan(&valid); e != nil {
				return nil, "", e
			}
			if !valid {
				return nil, "", invalid
			}
		}
	case "invite":
		if x.Room != x.Nonce || (x.Body != "Music" && x.Body != "Movies" && x.Body != "Mixed") {
			return nil, "", invalid
		}
	case "join", "recommend", "react", "finish":
		if !uuid.MatchString(x.Room) {
			return nil, "", invalid
		}
		var host string
		var joined, ended bool
		e = tx.QueryRow(`SELECT sender,
 EXISTS(SELECT FROM social.events WHERE room=$1 AND kind='join' AND ((sender=$2 AND peer=$3) OR (peer=$2 AND sender=$3))),
 EXISTS(SELECT FROM social.events WHERE room=$1 AND kind='finish' AND ((sender=$2 AND peer=$3) OR (peer=$2 AND sender=$3)))
 FROM social.events WHERE room=$1 AND kind='invite' AND ((sender=$2 AND peer=$3) OR (peer=$2 AND sender=$3))`, x.Room, id, x.Peer).Scan(&host, &joined, &ended)
		if e != nil {
			return nil, "", e
		}
		if ended || x.Kind == "join" && (joined || host == id) || x.Kind != "join" && !joined || ((x.Kind == "recommend" || x.Kind == "react") && x.Body == "") {
			return nil, "", denied
		}
	default:
		return nil, "", invalid
	}
	_, e = tx.Exec("INSERT INTO social.events(sender,peer,kind,body,nonce,room) VALUES($1,$2,$3,$4,$5,nullif($6,'')::uuid)", id, x.Peer, x.Kind, x.Body, x.Nonce, x.Room)
	if e == nil && x.Kind != "read" {
		enqueue(tx, id, x.Peer, x.Kind)
	}
	return true, uid, e
}

type event struct {
	Seq                                   int64
	Sender, Peer, Kind, Body, Room, Nonce string
	Created                               time.Time
}

func history(tx *sql.Tx, id, peer, before string, export bool) ([]event, error) {
	if peer != "" && !uuid.MatchString(peer) {
		return nil, invalid
	}
	var limit int64 = 1<<63 - 1
	if before != "" {
		v, e := strconv.ParseInt(before, 10, 64)
		if e != nil || v < 1 {
			return nil, invalid
		}
		limit = v
	}
	rows, e := tx.Query(`SELECT seq,sender,peer,kind,body,coalesce(room::text,''),nonce,created FROM social.events e
 WHERE seq<$3 AND ((sender=$1 AND ($2='' OR peer::text=$2)) OR (peer=$1 AND ($2='' OR sender::text=$2)))
 AND (($4 AND sender=$1) OR (NOT $4 AND
 EXISTS(SELECT FROM social.actions WHERE actor=e.sender AND peer=e.peer AND kind='connect')
 AND EXISTS(SELECT FROM social.actions WHERE actor=e.peer AND peer=e.sender AND kind='connect')))
 ORDER BY seq DESC LIMIT 100`, id, peer, limit, export)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []event{}
	for rows.Next() {
		var v event
		if e = rows.Scan(&v.Seq, &v.Sender, &v.Peer, &v.Kind, &v.Body, &v.Room, &v.Nonce, &v.Created); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
