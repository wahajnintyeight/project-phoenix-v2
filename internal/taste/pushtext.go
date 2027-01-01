package taste

import (
	"context"
	"go.mongodb.org/mongo-driver/mongo"
	"strings"
)

// Long enough for an expanded notification, well inside the 4 KB push limit.
const previewRunes = 180

type pushJob struct {
	Token, Owner, Sender, Kind string
	Seq                        int64
	Attempts                   int
}

func preview(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > previewRunes {
		return strings.TrimSpace(string(r[:previewRunes-1])) + "…"
	}
	return s
}

// bothLike names up to two picks that both members show publicly.
func bothLike(a, b profile) string {
	_, shared := match(public(a), public(b), nil)
	switch len(shared) {
	case 0:
		return ""
	case 1:
		return " You both like " + preview(shared[0]) + "."
	}
	return " You both like " + preview(shared[0]) + " and " + preview(shared[1]) + "."
}

// pushText says who did what. An empty title means there is nothing left to
// announce, such as a request from someone who has since hidden their profile.
// The text is read at delivery, so the queue never holds a copy of a message.
func (a *api) pushText(ctx context.Context, job pushJob) (title, body string, err error) {
	var from, to member
	for id, m := range map[string]*member{job.Sender: &from, job.Owner: &to} {
		if err = a.c("profiles").FindOne(ctx, filter{"_id": id}).Decode(m); err == mongo.ErrNoDocuments {
			return "", "", nil
		} else if err != nil {
			return "", "", err
		}
	}
	title = preview(from.Data.Name)
	switch job.Kind {
	case "request":
		if !from.Data.Visible {
			return "", "", nil
		}
		return title, "Wants to connect with you." + bothLike(to.Data, from.Data), nil
	case "friends":
		return title, "It’s a match!" + bothLike(to.Data, from.Data), nil
	}
	var e event
	err = a.c("events").FindOne(ctx, filter{"seq": job.Seq, "sender": job.Sender, "peer": job.Owner}).Decode(&e)
	if err == mongo.ErrNoDocuments {
		// Queued by a version that did not record the event.
		return title, "Sent you something new.", nil
	}
	if err != nil {
		return "", "", err
	}
	if e.Deleted {
		return "", "", nil
	}
	session := "session"
	if e.Kind == "join" || e.Kind == "finish" {
		var invite event
		err = a.c("events").FindOne(ctx, filter{"room": e.Room, "kind": "invite"}).Decode(&invite)
		if err != nil && err != mongo.ErrNoDocuments {
			return "", "", err
		}
		if invite.Body != "" {
			session = invite.Body + " session"
		}
	}
	switch e.Kind {
	case "message":
		body = preview(e.Body)
		if e.Attachment != nil {
			if strings.HasPrefix(e.Attachment.Type, "image/") {
				body = "Sent a photo."
			} else {
				body = "Sent a file."
			}
			if e.Body != "" {
				body = strings.TrimSuffix(body, ".") + ": " + preview(e.Body)
			}
		}
	case "listen":
		body = "Wants to listen to music with you."
		if e.Body != "" {
			body = "Wants to listen to " + preview(e.Body) + " with you."
		}
	case "invite":
		body = "Invited you to a " + e.Body + " session."
	case "join":
		body = "Joined your " + session + "."
	case "finish":
		body = "Ended your " + session + "."
	case "recommend":
		body = "Recommended: " + preview(e.Body)
	case "react":
		body = "Reacted " + preview(e.Body) + " in your session."
	case "pick":
		// The title stays secret here, even once both have picked.
		err = a.c("events").FindOne(ctx, filter{"sender": job.Owner, "room": e.Room, "kind": "pick"}).Err()
		if err != nil && err != mongo.ErrNoDocuments {
			return "", "", err
		}
		body = "Locked in a secret pick. Make yours to see both."
		if err == nil {
			body = "Both blind picks are in. Open to see them."
		}
	default:
		body = "Sent you something new."
	}
	return title, body, nil
}
