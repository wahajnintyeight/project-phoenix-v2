package taste

import (
	"context"
	"sync"

	"go.mongodb.org/mongo-driver/mongo"
)

// Start from the authenticated profile and read the one room by primary key.
func (a *api) pollRoom(ctx context.Context, uid, id string) (*roomView, error) {
	rows, err := a.c("profiles").Aggregate(ctx, []filter{
		{"$match": filter{"uid": uid}},
		{"$lookup": filter{
			"from":     a.c("rooms").Name(),
			"pipeline": []filter{{"$match": filter{"_id": id}}},
			"as":       "rooms",
		}},
	})
	if err != nil {
		return nil, err
	}
	var found []struct {
		Member member `bson:",inline"`
		Rooms  []room
	}
	if err := rows.All(ctx, &found); err != nil {
		return nil, err
	}
	if len(found) == 0 || len(found[0].Rooms) == 0 {
		return nil, mongo.ErrNoDocuments
	}
	me, x := found[0].Member, &found[0].Rooms[0]
	if x.member(me.ID) == nil {
		return nil, mongo.ErrNoDocuments
	}
	return a.changeLoadedRoom(ctx, me, id, x, func(*room, int64) error { return nil })
}

// A Mongo session can only be used by one goroutine at a time.
func readTogether(ctx context.Context, reads ...func() error) error {
	if mongo.SessionFromContext(ctx) != nil {
		for _, read := range reads {
			if err := read(); err != nil {
				return err
			}
		}
		return nil
	}
	var wait sync.WaitGroup
	errs := make([]error, len(reads))
	for i, read := range reads {
		wait.Add(1)
		go func() {
			defer wait.Done()
			errs[i] = read()
		}()
	}
	wait.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}
