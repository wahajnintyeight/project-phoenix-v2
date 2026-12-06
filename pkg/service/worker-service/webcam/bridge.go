// Package webcam consumes the personal "webcam.frames" / "webcam.control"
// queues (published by the separate broadcast-activity/capturer project,
// https://github.com/... local path: D:\E - Drive\Programming\broadcast-activity)
// and exposes them over HTTP so worker-service can serve the live feed.
//
// This talks to RabbitMQ directly over amqp091-go, independent of go-micro's
// topic/exchange broker abstraction used elsewhere in this service: frame
// delivery here is non-durable, TTL'd and capped (nothing is ever persisted
// to disk — a frame nobody consumes in time is simply dropped), which isn't
// how the rest of worker-service's durable task queues behave, so it's kept
// as its own connection/channel rather than forced through SubscribeTopics.
package webcam

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	framesTTLMillis = 2000
	framesMaxLength = 4
	controlMaxLen   = 20
	staleAfter      = 3 * time.Second
)

// Bridge owns the RabbitMQ connection for the webcam frames/control queues
// and keeps only the single latest frame in memory.
type Bridge struct {
	conn    *amqp.Connection
	channel *amqp.Channel

	framesQueue  string
	controlQueue string

	mu          sync.RWMutex
	latest      []byte
	lastFrameAt time.Time
	lastCommand string
}

// Connect dials RabbitMQ (reusing the same connection string this project
// already builds in internal/broker.ReturnRabbitMQConnString) and declares
// the two dedicated queues. framesQueue/controlQueue let this stay separate
// from this project's own "process-*"/"capture-*" queues.
func Connect(amqpURL, framesQueue, controlQueue string) (*Bridge, error) {
	conn, err := amqp.Dial(amqpURL)
	if err != nil {
		return nil, fmt.Errorf("webcam: amqp dial: %w", err)
	}
	ch, err := conn.Channel()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("webcam: amqp channel: %w", err)
	}

	if _, err := ch.QueueDeclare(framesQueue, false, false, false, false, amqp.Table{
		"x-message-ttl": int32(framesTTLMillis),
		"x-max-length":  int32(framesMaxLength),
		"x-overflow":    "drop-head",
	}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("webcam: declare frames queue: %w", err)
	}
	if _, err := ch.QueueDeclare(controlQueue, false, false, false, false, amqp.Table{
		"x-max-length": int32(controlMaxLen),
	}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("webcam: declare control queue: %w", err)
	}

	b := &Bridge{conn: conn, channel: ch, framesQueue: framesQueue, controlQueue: controlQueue}

	msgs, err := ch.Consume(framesQueue, "", true, false, false, false, nil)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("webcam: consume frames: %w", err)
	}
	go b.consumeFrames(msgs)

	return b, nil
}

func (b *Bridge) consumeFrames(msgs <-chan amqp.Delivery) {
	for m := range msgs {
		b.mu.Lock()
		b.latest = m.Body
		b.lastFrameAt = time.Now()
		b.mu.Unlock()
	}
}

func (b *Bridge) LatestFrame() ([]byte, time.Time) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.latest, b.lastFrameAt
}

type Status struct {
	State          string `json:"state"`
	LastFrameAgeMs int64  `json:"lastFrameAgeMs"`
	LastCommand    string `json:"lastCommand"`
}

func (b *Bridge) Status() Status {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.lastFrameAt.IsZero() {
		return Status{State: "no_signal", LastCommand: b.lastCommand}
	}
	age := time.Since(b.lastFrameAt)
	state := "live"
	if age > staleAfter {
		state = "paused_or_disconnected"
	}
	return Status{State: state, LastFrameAgeMs: age.Milliseconds(), LastCommand: b.lastCommand}
}

func (b *Bridge) PublishControl(action string) error {
	body, err := json.Marshal(map[string]string{"action": action})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := b.channel.PublishWithContext(ctx, "", b.controlQueue, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Transient,
		Timestamp:    time.Now(),
		Body:         body,
	}); err != nil {
		return err
	}
	b.mu.Lock()
	b.lastCommand = action
	b.mu.Unlock()
	return nil
}

func (b *Bridge) Close() {
	if b.channel != nil {
		b.channel.Close()
	}
	if b.conn != nil {
		b.conn.Close()
	}
}

// --- HTTP handlers, mountable on any mux.Router/http.ServeMux ---

// RequireToken wraps a handler so it 401s unless the caller presents
// token either as "Authorization: Bearer <token>" or "?token=<token>"
// (the latter so an <img> tag, which can't set headers, still works).
func RequireToken(token string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.URL.Query().Get("token")
		if got == "" {
			auth := r.Header.Get("Authorization")
			const prefix = "Bearer "
			if strings.HasPrefix(auth, prefix) {
				got = strings.TrimPrefix(auth, prefix)
			}
		}
		if token == "" || got != token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// HandleStream serves the live feed as multipart/x-mixed-replace MJPEG.
func (b *Bridge) HandleStream(w http.ResponseWriter, r *http.Request) {
	const boundary = "webcamframe"
	w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary="+boundary)
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	w.Header().Set("Pragma", "no-cache")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	var lastSent time.Time
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			frame, at := b.LatestFrame()
			if frame == nil || at.Equal(lastSent) {
				continue
			}
			lastSent = at
			fmt.Fprintf(w, "--%s\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", boundary, len(frame))
			if _, err := w.Write(frame); err != nil {
				return
			}
			fmt.Fprint(w, "\r\n")
			flusher.Flush()
		}
	}
}

// HandleStatus reports live/paused state as JSON.
func (b *Bridge) HandleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(b.Status())
}

// HandleControl accepts {"action":"pause"|"resume"} and republishes it to
// the capturer via the control queue.
func (b *Bridge) HandleControl(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if body.Action != "pause" && body.Action != "resume" {
		http.Error(w, `action must be "pause" or "resume"`, http.StatusBadRequest)
		return
	}
	if err := b.PublishControl(body.Action); err != nil {
		http.Error(w, "failed to publish control: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"ok": "true", "action": body.Action})
}
