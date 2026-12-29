package service

import (
	"context"
	"encoding/json"
	"errors"
	microBroker "go-micro.dev/v4/broker"
	"log"
	"os"
	"regexp"
	"sync"
	"time"

	firebase "firebase.google.com/go"
	"github.com/gorilla/websocket"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"google.golang.org/api/option"
	"project-phoenix/v2/internal/enum"
	"project-phoenix/v2/internal/model"
	"project-phoenix/v2/internal/signin"
	"project-phoenix/v2/pkg/helper"
)

var chatUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var chatDenied = errors.New("chat denied")

type chatAuthorizer func(context.Context, string, string) (string, error)
type chatTokenVerifier func(context.Context, string) (string, error)
type chatRelationLookup func(context.Context, string, string) (string, error)

func composeChatAuthorizer(verify chatTokenVerifier, lookup chatRelationLookup) chatAuthorizer {
	return func(ctx context.Context, token, peer string) (string, error) {
		uid, err := verify(ctx, token)
		if err != nil {
			return "", err
		}
		return lookup(ctx, uid, peer)
	}
}

type chatSession struct {
	id, peer, room, token string
	done                  chan struct{}
	once                  sync.Once
	mu                    sync.Mutex
	lastStart, lastStop   time.Time
	checked               time.Time
}

func chatRoom(a, b string) string {
	if a > b {
		a, b = b, a
	}
	return "social-chat:" + a + ":" + b
}

func makeChatAuthorizer() (chatAuthorizer, error) {
	uri, name, key := os.Getenv("MONGO_URI"), os.Getenv("MONGO_DB_NAME"), os.Getenv("FIREBASE_AUTH_KEY_PATH")
	if uri == "" || name == "" || key == "" {
		return nil, chatDenied
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	app, err := firebase.NewApp(ctx, nil, option.WithCredentialsFile(key))
	if err != nil {
		return nil, err
	}
	auth, err := app.Auth(ctx)
	if err != nil {
		return nil, err
	}
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(uri))
	if err != nil {
		return nil, err
	}
	database := client.Database(name)
	logins := signin.NewLogins(database)
	verify := func(ctx context.Context, token string) (string, error) {
		if signin.Own(token) {
			uid, _, err := logins.Check(ctx, token)
			return uid, err
		}
		t, err := auth.VerifyIDTokenAndCheckRevoked(ctx, token)
		if err != nil || !signin.Allowed(t) {
			return "", chatDenied
		}
		return t.UID, nil
	}
	lookup := func(ctx context.Context, uid, peer string) (string, error) {
		if !chatUUID.MatchString(peer) {
			return "", chatDenied
		}
		var err error
		var member struct {
			ID string `bson:"_id"`
		}
		if err = database.Collection("social_profiles").FindOne(ctx, bson.M{"uid": uid}).Decode(&member); err != nil || member.ID == peer {
			return "", chatDenied
		}
		if err = database.Collection("social_profiles").FindOne(ctx, bson.M{"_id": peer}).Err(); err != nil {
			return "", chatDenied
		}
		rows, err := database.Collection("social_actions").Find(ctx, bson.M{"$or": []bson.M{{"actor": member.ID, "peer": peer}, {"actor": peer, "peer": member.ID}}})
		if err != nil {
			return "", err
		}
		defer rows.Close(ctx)
		seen := map[string]bool{}
		for rows.Next(ctx) {
			var edge struct{ Actor, Kind string }
			if err = rows.Decode(&edge); err != nil {
				return "", err
			}
			if edge.Kind != "connect" {
				return "", chatDenied
			}
			seen[edge.Actor] = true
		}
		if err = rows.Err(); err != nil {
			return "", err
		}
		if !seen[member.ID] || !seen[peer] {
			return "", chatDenied
		}
		return member.ID, nil
	}
	return composeChatAuthorizer(verify, lookup), nil
}
func (ss *SocketService) authorizer() chatAuthorizer {
	ss.chatInit.Do(func() {
		if ss.chatAuth == nil {
			if ss.chatVerify != nil && ss.chatLookup != nil {
				ss.chatAuth = composeChatAuthorizer(ss.chatVerify, ss.chatLookup)
			} else {
				var err error
				if ss.chatAuth, err = makeChatAuthorizer(); err != nil {
					log.Println("Chat rooms are off. Check the Firebase and MongoDB settings:", err)
				}
			}
		}
	})
	return ss.chatAuth
}
func (ss *SocketService) chatJoin(conn *websocket.Conn, raw map[string]interface{}) {
	var request model.ChatRoomJoin
	if err := helper.InterfaceToStruct(raw["data"], &request); err != nil {
		return
	}
	token, peer := request.Token, request.Peer
	fail := func() {
		ss.writeChatJSON(conn, map[string]interface{}{"action": string(enum.ChatJoinResult), "data": map[string]interface{}{"ok": false}})
	}
	verify := ss.authorizer()
	if verify == nil || token == "" || !chatUUID.MatchString(peer) {
		fail()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	id, err := verify(ctx, token, peer)
	cancel()
	if err != nil || !chatUUID.MatchString(id) || id == peer {
		fail()
		return
	}
	ss.leaveChat(conn)
	session := &chatSession{id: id, peer: peer, room: chatRoom(id, peer), token: token, done: make(chan struct{}), checked: time.Now()}
	ss.chatMu.Lock()
	if ss.chats == nil {
		ss.chats = map[*websocket.Conn]*chatSession{}
	}
	ss.chats[conn] = session
	ss.chatMu.Unlock()
	ss.JoinRoom(session.room, conn)
	conn.SetReadLimit(4096)
	conn.SetReadDeadline(time.Now().Add(time.Minute))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(time.Minute)) })
	ss.writeChatJSON(conn, map[string]interface{}{"action": string(enum.ChatJoinResult), "data": map[string]interface{}{"ok": true}})
	go ss.watchChat(conn, session)
}
func (ss *SocketService) leaveChat(conn *websocket.Conn) {
	ss.chatMu.Lock()
	s := ss.chats[conn]
	delete(ss.chats, conn)
	ss.chatMu.Unlock()
	if s != nil {
		s.once.Do(func() { close(s.done) })
		ss.RemoveClient(s.room, conn)
	}
}
func (ss *SocketService) checkChat(s *chatSession) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, err := ss.authorizer()(ctx, s.token, s.peer)
	if err != nil || id != s.id {
		return false
	}
	s.mu.Lock()
	s.checked = time.Now()
	s.mu.Unlock()
	return true
}
func (ss *SocketService) watchChat(conn *websocket.Conn, s *chatSession) {
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	check := time.NewTicker(30 * time.Second)
	defer check.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-check.C:
			if !ss.checkChat(s) {
				conn.Close()
				return
			}
		case <-ping.C:
			if conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)) != nil {
				conn.Close()
				return
			}
		}
	}
}
func (ss *SocketService) chatTyping(conn *websocket.Conn, raw map[string]interface{}) {
	ss.chatMu.Lock()
	s := ss.chats[conn]
	ss.chatMu.Unlock()
	if s == nil {
		return
	}
	data, _ := raw["data"].(map[string]interface{})
	typing, ok := data["typing"].(bool)
	if !ok {
		return
	}
	s.mu.Lock()
	now := time.Now()
	if typing {
		if now.Sub(s.lastStart) < time.Second {
			s.mu.Unlock()
			return
		}
		s.lastStart = now
	} else {
		if now.Sub(s.lastStop) < 100*time.Millisecond {
			s.mu.Unlock()
			return
		}
		s.lastStop = now
	}
	// Checking asks Firebase, which is too slow and costly for every keystroke.
	fresh := now.Sub(s.checked) < 40*time.Second
	s.mu.Unlock()
	if !fresh && !ss.checkChat(s) {
		conn.Close()
		return
	}
	ss.chatMu.Lock()
	recipients := []*websocket.Conn{}
	for c, other := range ss.chats {
		if other.room == s.room && other.id == s.peer {
			recipients = append(recipients, c)
		}
	}
	ss.chatMu.Unlock()
	for _, c := range recipients {
		ss.writeChatJSON(c, map[string]interface{}{"action": string(enum.ChatTyping), "data": map[string]interface{}{"sender": s.id, "typing": typing}})
	}
}
func (ss *SocketService) HandleChatChanged(p microBroker.Event) error {
	var change model.ChatChange
	if err := json.Unmarshal(p.Message().Body, &change); err != nil {
		return err
	}
	if !chatUUID.MatchString(change.First) || !chatUUID.MatchString(change.Second) || change.First == change.Second {
		return nil
	}
	room := chatRoom(change.First, change.Second)
	ss.chatMu.Lock()
	targets := map[*websocket.Conn]*chatSession{}
	for c, s := range ss.chats {
		if s.room == room {
			targets[c] = s
		}
	}
	ss.chatMu.Unlock()
	for c, s := range targets {
		if !ss.checkChat(s) {
			ss.leaveChat(c)
			c.Close()
		}
	}
	ss.Broadcast(room, map[string]interface{}{"action": string(enum.ChatChanged)}, nil)
	return nil
}

func (ss *SocketService) writeChatJSON(conn *websocket.Conn, data interface{}) {
	lock := connWriteLock(conn)
	lock.Lock()
	defer lock.Unlock()
	conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	err := conn.WriteJSON(data)
	conn.SetWriteDeadline(time.Time{})
	if err != nil {
		conn.Close()
	}
}
