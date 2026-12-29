package taste

import (
	"context"
	"project-phoenix/v2/internal/broker"
	"project-phoenix/v2/internal/enum"
	"time"
)

type chatNotice struct{ UID, Peer string }

func (a *api) queueChatNotice(uid, peer string) {
	if a.notices == nil || !uuid.MatchString(peer) {
		return
	}
	select {
	case a.notices <- chatNotice{uid, peer}:
	default:
	}
}
func (a *api) chatNoticeLoop() {
	for notice := range a.notices {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var sender member
		err := a.c("profiles").FindOne(ctx, filter{"uid": notice.UID}).Decode(&sender)
		cancel()
		if err == nil && uuid.MatchString(sender.ID) {
			a.publishChatChange(sender.ID, notice.Peer)
		}
	}
}

func publishChatChange(first, second string) {
	broker.CreateBroker(enum.RABBITMQ).PublishMessage(map[string]interface{}{"first": first, "second": second}, "social-gateway", "social-chat-changed")
}
