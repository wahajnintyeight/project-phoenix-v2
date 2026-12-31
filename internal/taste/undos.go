package taste

import (
	"context"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// A member may take back this many passes in any 24 hours.
const (
	undoLimit  = 2
	undoWindow = 24 * time.Hour
)

// Next is when the earliest used undo comes back. Missing if none is used.
type undos struct {
	Left int
	Next *time.Time `json:",omitempty"`
}
type undoLog struct {
	ID   string `bson:"_id"`
	Used []time.Time
	// MongoDB removes the record once every undo in it has come back.
	Expires time.Time
}

// countUndos drops uses that have come back. used is oldest first.
func countUndos(used []time.Time, now time.Time) ([]time.Time, undos) {
	recent := []time.Time{}
	for _, at := range used {
		if now.Before(at.Add(undoWindow)) {
			recent = append(recent, at)
		}
	}
	left := undos{Left: max(0, undoLimit-len(recent))}
	if len(recent) > 0 {
		next := recent[0].Add(undoWindow).UTC()
		left.Next = &next
	}
	return recent, left
}
func (a *api) readUndos(ctx context.Context, id string) ([]time.Time, undos, error) {
	var saved undoLog
	err := a.c("undos").FindOne(ctx, filter{"_id": id}).Decode(&saved)
	if err != nil && err != mongo.ErrNoDocuments {
		return nil, undos{}, err
	}
	recent, left := countUndos(saved.Used, time.UnixMilli(a.millis()))
	return recent, left, nil
}

// undo takes back a pass. It runs in the transaction of act, so two at once
// cannot both use the last one, and a refused one leaves the pass in place.
func (a *api) undo(ctx context.Context, id, peer string) (undos, error) {
	recent, left, err := a.readUndos(ctx, id)
	if err != nil {
		return undos{}, err
	}
	gone, err := a.c("actions").DeleteOne(ctx, edge{id, peer, "pass"})
	// A repeated request finds no pass, and costs nothing.
	if err != nil || gone.DeletedCount == 0 {
		return left, err
	}
	if left.Left == 0 {
		return undos{}, tooManyRequests
	}
	now := time.UnixMilli(a.millis()).UTC()
	recent, left = countUndos(append(recent, now), now)
	_, err = a.c("undos").ReplaceOne(ctx, filter{"_id": id}, undoLog{id, recent, now.Add(undoWindow)}, options.Replace().SetUpsert(true))
	return left, err
}
