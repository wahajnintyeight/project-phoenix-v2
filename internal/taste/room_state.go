package taste

// The rules of a listening room. Everything here works on a room in memory with
// the time passed in, in milliseconds, so it can be tested without a clock.

const (
	roomHere     = 15_000  // Polls come every 2 s, so this allows for a poor connection.
	roomHostGone = 30_000  // Then somebody else becomes host.
	roomEmpty    = 600_000 // Then the room closes.
	roomMembers  = 10
	roomQueue    = 200
	roomNonces   = 100
	roomMoments  = 200
)

type roomMember struct {
	ID string
	// Joined is 0 while invited, and again after leaving. Since is when this
	// stretch of being here began.
	Joined, Seen, Since int64
}
type roomEntry struct {
	ID, By string
	Track  music
}

// roomMoment is something said about one point in a song.
type roomMoment struct {
	ID, By, Entry, Body string
	At                  float64
}
type room struct {
	ID       string `bson:"_id"`
	Host     string
	Members  []roomMember
	Queue    []roomEntry
	Current  string
	Status   string
	Position float64
	// At is when Position was true.
	At int64
	// Version counts changes to playback, queue and host. Rev counts every save.
	Version, Rev int64
	// Last is when anybody was last here.
	Last   int64
	Nonces []string
	// Moments do not count as a change of Version, or remarks would keep getting
	// in the way of the host.
	Moments []roomMoment
}
type command struct {
	Command, Nonce, Entry, Track, Album string
	Version                             int64
	Position                            *float64
	To                                  *int
}

func (r *room) member(id string) *roomMember {
	for i := range r.Members {
		if r.Members[i].ID == id {
			return &r.Members[i]
		}
	}
	return nil
}
func (r *room) index(entry string) int {
	for i, e := range r.Queue {
		if e.ID == entry {
			return i
		}
	}
	return -1
}
func (m roomMember) state(now int64) string {
	if m.Joined == 0 {
		return "invited"
	}
	if now-m.Seen < roomHere {
		return "here"
	}
	return "away"
}
func (r *room) position(now int64) float64 {
	at := r.Position
	if r.Status == "playing" {
		at += float64(max(0, now-r.At)) / 1000
	}
	if i := r.index(r.Current); i >= 0 && r.Queue[i].Track.Duration > 0 {
		at = min(at, r.Queue[i].Track.Duration)
	}
	return at
}

// touch records that a member is looking at the room. It reports whether that
// is worth saving, so a poll every 2 s is not a write every 2 s.
func (r *room) touch(id string, now int64) bool {
	m := r.member(id)
	if m == nil || m.Joined == 0 {
		return false
	}
	here := m.state(now) == "here"
	if here && now-m.Seen < 5_000 {
		return false
	}
	if !here {
		m.Since = now
	}
	m.Seen, r.Last = now, now
	return true
}
func (r *room) join(id string, now int64) {
	if m := r.member(id); m != nil && m.Joined == 0 {
		m.Joined, m.Seen, m.Since, r.Last = now, now, now, now
	}
}
func (r *room) leave(id string, now int64) {
	m := r.member(id)
	if m == nil || m.Joined == 0 {
		return
	}
	r.Last = now
	m.Joined, m.Seen, m.Since = 0, 0, 0
	r.settle(now)
	if !r.occupied(now) && r.Status == "playing" {
		// Nobody is left to hear it.
		r.set(r.Current, "paused", r.position(now), now)
	}
}

// drop removes a member for good, after a block or a deleted account.
func (r *room) drop(id string, now int64) {
	r.leave(id, now)
	for i := range r.Members {
		if r.Members[i].ID == id {
			r.Members = append(r.Members[:i], r.Members[i+1:]...)
			break
		}
	}
	for i := range r.Queue {
		if r.Queue[i].By == id {
			r.Queue[i].By = ""
		}
	}
	r.forget(func(m roomMoment) bool { return m.By == id })
}

// mark pins a remark to a point in a song. Anyone in the room may.
func (r *room) mark(by, nonce string, m roomMoment) error {
	if who := r.member(by); who == nil || who.Joined == 0 {
		return denied
	}
	if r.used(by + nonce) {
		return nil
	}
	i := r.index(m.Entry)
	if i < 0 || !(m.At >= 0) || m.At > 86_400 {
		return invalid
	}
	if length := r.Queue[i].Track.Duration; length > 0 {
		m.At = min(m.At, length)
	}
	m.ID, m.By = newID(), by
	r.Moments = append(r.Moments, m)
	r.Moments = r.Moments[max(0, len(r.Moments)-roomMoments):]
	r.remember(by + nonce)
	return nil
}
func (r *room) forget(gone func(roomMoment) bool) {
	kept := []roomMoment{}
	for _, m := range r.Moments {
		if !gone(m) {
			kept = append(kept, m)
		}
	}
	r.Moments = kept
}

// newest tells one state of the remarks from another.
func (r *room) newest() string {
	if len(r.Moments) == 0 {
		return ""
	}
	return r.Moments[len(r.Moments)-1].ID
}
func (r *room) occupied(now int64) bool {
	for _, m := range r.Members {
		if m.state(now) == "here" {
			return true
		}
	}
	return false
}
func (r *room) closed(now int64) bool { return now-r.Last >= roomEmpty }
func (r *room) set(entry, status string, position float64, now int64) {
	r.Current, r.Status, r.Position, r.At = entry, status, position, now
	r.Version++
}

// settle brings the room up to now: songs that have run out give way to the
// next, and a host who has gone gives way to whoever has been here longest.
func (r *room) settle(now int64) {
	for r.Status == "playing" {
		i := r.index(r.Current)
		if i < 0 {
			break
		}
		length := r.Queue[i].Track.Duration
		finished := r.At + int64((length-r.Position)*1000)
		if length <= 0 || now < finished {
			break
		}
		// From the moment it ran out, so a late poll does not delay the next song.
		r.after(i, finished)
	}
	if m := r.member(r.Host); m != nil && m.Joined != 0 && now-m.Seen < roomHostGone {
		return
	}
	next := (*roomMember)(nil)
	for i := range r.Members {
		m := &r.Members[i]
		if m.ID != r.Host && m.state(now) == "here" && (next == nil || m.Since < next.Since) {
			next = m
		}
	}
	if next != nil {
		r.Host = next.ID
		r.Version++
	}
}
func (r *room) after(i int, now int64) {
	if i+1 < len(r.Queue) {
		r.set(r.Queue[i+1].ID, "playing", 0, now)
	} else {
		r.set(r.Queue[i].ID, "ended", r.Queue[i].Track.Duration, now)
	}
}
func (r *room) used(nonce string) bool {
	for _, n := range r.Nonces {
		if n == nonce {
			return true
		}
	}
	return false
}

// add puts songs at the end, and starts the first when nothing is playing.
func (r *room) add(by string, songs []music, now int64) error {
	space := roomQueue - len(r.Queue)
	if len(songs) == 0 || space <= 0 {
		return invalid
	}
	songs = songs[:min(space, len(songs))]
	first := len(r.Queue)
	for _, m := range songs {
		r.Queue = append(r.Queue, roomEntry{newID(), by, m})
	}
	if r.Status == "ended" {
		r.set(r.Queue[first].ID, "playing", 0, now)
	} else {
		r.Version++
	}
	return nil
}

// apply carries out one command from a member who is in the room. The caller
// has already settled it. Nothing changes when it returns an error.
func (r *room) apply(by string, c command, songs []music, now int64) error {
	if m := r.member(by); m == nil || m.Joined == 0 {
		return denied
	}
	if r.used(by + c.Nonce) {
		return nil
	}
	i := r.index(r.Current)
	if c.Command == "ended" {
		// Only a hint, because a video can be a little shorter than its listing.
		// The version is not checked: every phone sends this at about the same time.
		if r.Status != "playing" || c.Entry != r.Current || i < 0 {
			return nil
		}
		length := r.Queue[i].Track.Duration
		if length > 0 && length-r.position(now) > 3 || length <= 0 && by != r.Host {
			return nil
		}
		r.after(i, now)
		r.remember(by + c.Nonce)
		return nil
	}
	if by != r.Host {
		return denied
	}
	if c.Version != r.Version {
		return conflict
	}
	if err := r.control(by, c, songs, i, now); err != nil {
		return err
	}
	r.remember(by + c.Nonce)
	return nil
}
func (r *room) remember(nonce string) {
	r.Nonces = append(r.Nonces, nonce)
	r.Nonces = r.Nonces[max(0, len(r.Nonces)-roomNonces):]
}
func (r *room) control(by string, c command, songs []music, i int, now int64) error {
	if c.Command == "add" {
		return r.add(by, songs, now)
	}
	// Everything else needs something in the queue.
	if i < 0 {
		return invalid
	}
	at := r.position(now)
	target := r.index(c.Entry)
	switch c.Command {
	case "play":
		if r.Status == "ended" {
			at = 0
		}
		r.set(r.Current, "playing", at, now)
	case "pause":
		if r.Status != "ended" {
			r.set(r.Current, "paused", at, now)
		}
	case "seek":
		if c.Position == nil || *c.Position < 0 || *c.Position > 86_400 {
			return invalid
		}
		at = *c.Position
		if length := r.Queue[i].Track.Duration; length > 0 {
			at = min(at, length)
		}
		status := r.Status
		if status == "ended" {
			status = "playing"
		}
		r.set(r.Current, status, at, now)
	case "next":
		if i+1 < len(r.Queue) {
			r.set(r.Queue[i+1].ID, "playing", 0, now)
		} else {
			r.after(i, now)
		}
	case "previous":
		// Like every other player: back to the start first, then the one before.
		if at <= 3 && i > 0 {
			i--
		}
		r.set(r.Queue[i].ID, "playing", 0, now)
	case "select":
		if target < 0 {
			return invalid
		}
		r.set(c.Entry, "playing", 0, now)
	case "remove":
		if target < 0 {
			return invalid
		}
		r.Queue = append(r.Queue[:target:target], r.Queue[target+1:]...)
		r.forget(func(m roomMoment) bool { return m.Entry == c.Entry })
		switch {
		case target != i:
			r.Version++
		case target < len(r.Queue):
			status := r.Status
			if status == "ended" {
				status = "paused"
			}
			r.set(r.Queue[target].ID, status, 0, now)
		case target > 0:
			r.set(r.Queue[target-1].ID, "ended", r.Queue[target-1].Track.Duration, now)
		default:
			r.set("", "ended", 0, now)
		}
	case "move":
		if target < 0 || c.To == nil || *c.To < 0 || *c.To >= len(r.Queue) {
			return invalid
		}
		moved := r.Queue[target]
		rest := append(append([]roomEntry{}, r.Queue[:target]...), r.Queue[target+1:]...)
		r.Queue = append(append(append([]roomEntry{}, rest[:*c.To]...), moved), rest[*c.To:]...)
		r.Version++
	default:
		return invalid
	}
	return nil
}
