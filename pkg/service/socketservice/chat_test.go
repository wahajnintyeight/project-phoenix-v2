package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	microBroker "go-micro.dev/v4/broker"
)

const idA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
const idB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
const idC = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"

type fakeEvent struct{ msg *microBroker.Message }

func (e fakeEvent) Topic() string                 { return "social-chat-changed" }
func (e fakeEvent) Message() *microBroker.Message { return e.msg }
func (e fakeEvent) Ack() error                    { return nil }
func (e fakeEvent) Error() error                  { return nil }
func TestChatRooms(t *testing.T) {
	var blocked atomic.Bool
	ss := &SocketService{
		chatVerify: func(_ context.Context, token string) (string, error) {
			if token == "alice" || token == "bob" {
				return token, nil
			}
			return "", errors.New("bad token")
		},
		chatLookup: func(_ context.Context, uid, peer string) (string, error) {
			if blocked.Load() {
				return "", errors.New("blocked")
			}
			if uid == "alice" && peer == idB {
				return idA, nil
			}
			if uid == "bob" && peer == idA {
				return idB, nil
			}
			return "", errors.New("not friends")
		},
	}
	server := httptest.NewServer(http.HandlerFunc(ss.HandleConnections))
	defer server.Close()
	dial := func() *websocket.Conn {
		t.Helper()
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	join := func(c *websocket.Conn, token, peer string, want bool) {
		t.Helper()
		if err := c.WriteJSON(map[string]interface{}{"action": "joinChatRoom", "data": map[string]interface{}{"token": token, "peer": peer}}); err != nil {
			t.Fatal(err)
		}
		var result struct {
			Action string
			Data   struct{ OK bool }
		}
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		if err := c.ReadJSON(&result); err != nil || result.Action != "chatJoinResult" || result.Data.OK != want {
			t.Fatal(result, err)
		}
	}
	bad := dial()
	join(bad, "bad", idA, false)
	join(bad, "alice", idC, false)
	a := dial()
	join(a, "alice", idB, true)
	b := dial()
	join(b, "bob", idA, true)
	anotherA := dial()
	join(anotherA, "alice", idB, true)
	if err := a.WriteJSON(map[string]interface{}{"action": "chatTyping", "data": map[string]interface{}{"typing": true}}); err != nil {
		t.Fatal(err)
	}
	var received struct {
		Action string
		Data   struct {
			Sender string
			Typing bool
		}
	}
	b.SetReadDeadline(time.Now().Add(3 * time.Second))
	if err := b.ReadJSON(&received); err != nil || received.Action != "chatTyping" || received.Data.Sender != idA || !received.Data.Typing {
		t.Fatal(received, err)
	}
	if err := a.WriteJSON(map[string]interface{}{"action": "chatTyping", "data": map[string]interface{}{"typing": false}}); err != nil {
		t.Fatal(err)
	}
	b.SetReadDeadline(time.Now().Add(3 * time.Second))
	if err := b.ReadJSON(&received); err != nil || received.Data.Typing {
		t.Fatal("stop dropped", received, err)
	}
	anotherA.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, _, err := anotherA.ReadMessage(); err == nil {
		t.Fatal("typing echoed to sender's other connection")
	}
	payload, _ := json.Marshal(map[string]string{"first": idA, "second": idB})
	if err := ss.HandleChatChanged(fakeEvent{&microBroker.Message{Body: payload}}); err != nil {
		t.Fatal(err)
	}
	b.SetReadDeadline(time.Now().Add(3 * time.Second))
	var changed map[string]interface{}
	if err := b.ReadJSON(&changed); err != nil || changed["action"] != "chatChanged" {
		t.Fatal(changed, err)
	}
	blocked.Store(true)
	if err := ss.HandleChatChanged(fakeEvent{&microBroker.Message{Body: payload}}); err != nil {
		t.Fatal(err)
	}
	b.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := b.ReadMessage(); err == nil {
		t.Fatal("blocked connection remained open")
	}
}
func TestClipboardRoomStillBroadcasts(t *testing.T) {
	ss := &SocketService{}
	server := httptest.NewServer(http.HandlerFunc(ss.HandleConnections))
	defer server.Close()
	dial := func() *websocket.Conn {
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	a, b := dial(), dial()
	msg := map[string]interface{}{"action": "joinClipRoom", "data": map[string]interface{}{"code": "test", "isAnonymous": true}}
	a.WriteJSON(msg)
	b.WriteJSON(msg)
	deadline := time.Now().Add(3 * time.Second)
	for {
		roomsMu.RLock()
		room := rooms["room-test"]
		n := 0
		if room != nil {
			room.mu.Lock()
			n = len(room.clients)
			room.mu.Unlock()
		}
		roomsMu.RUnlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("clipboard join timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ss.Broadcast("room-test", map[string]interface{}{"action": "test"}, nil)
	for _, c := range []*websocket.Conn{a, b} {
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		var got map[string]interface{}
		if err := c.ReadJSON(&got); err != nil || got["action"] != "test" {
			t.Fatal(got, err)
		}
	}
}
