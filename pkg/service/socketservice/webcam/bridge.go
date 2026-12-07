// Package webcam consumes the personal "webcam.frames" / "webcam.control"
// queues (published by the separate broadcast-activity/capturer project)
// over a direct amqp091-go connection -- independent of go-micro's durable
// topic/exchange broker used elsewhere in this service, since frame
// delivery here is intentionally non-durable, TTL'd and capped (nothing is
// ever persisted to disk; a frame nobody consumes in time is just dropped).
//
// Unlike a polling HTTP bridge, Connect takes an onFrame callback that fires
// the instant a frame is delivered, so socket-service can push it straight
// out over the websocket with no added latency.
package webcam

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	framesTTLMillis = 2000
	framesMaxLength = 4
	controlMaxLen   = 20
)

// Bridge owns the RabbitMQ connection for the webcam frames/control queues.
type Bridge struct {
	conn    *amqp.Connection
	channel *amqp.Channel

	controlQueue string
}

// Connect dials RabbitMQ, declares the two dedicated queues, and starts
// consuming frames, invoking onFrame for each one as it arrives.
func Connect(amqpURL, framesQueue, controlQueue string, onFrame func([]byte)) (*Bridge, error) {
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

	b := &Bridge{conn: conn, channel: ch, controlQueue: controlQueue}

	msgs, err := ch.Consume(framesQueue, "", true, false, false, false, nil)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("webcam: consume frames: %w", err)
	}
	go func() {
		for m := range msgs {
			onFrame(m.Body)
		}
	}()

	return b, nil
}

// PublishControl sends a pause/resume command to the capturer.
func (b *Bridge) PublishControl(action string) error {
	body, err := json.Marshal(map[string]string{"action": action})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return b.channel.PublishWithContext(ctx, "", b.controlQueue, false, false, amqp.Publishing{
		ContentType:  "application/json",
		DeliveryMode: amqp.Transient,
		Timestamp:    time.Now(),
		Body:         body,
	})
}

func (b *Bridge) Close() {
	if b.channel != nil {
		b.channel.Close()
	}
	if b.conn != nil {
		b.conn.Close()
	}
}
