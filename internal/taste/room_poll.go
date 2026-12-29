package taste

import (
	"context"
	"sync"

	"go.mongodb.org/mongo-driver/mongo"
)

func (a *api) pollRoom(ctx context.Context, uid, id string) (*roomView, error) {
	me, x, err := a.loadRoom(ctx, uid, id)
	if err != nil {
		return nil, err
	}
	return a.changeLoadedRoom(ctx, me, id, x, func(*room, int64) error { return nil })
}

// loadRoom reads a member and one of their rooms in a single trip.
func (a *api) loadRoom(ctx context.Context, uid, id string) (member, *room, error) {
	rows, err := a.c("profiles").Aggregate(ctx, []filter{
		{"$match": filter{"uid": uid}},
		{"$lookup": filter{
			"from":     a.c("rooms").Name(),
			"pipeline": []filter{{"$match": filter{"_id": id}}},
			"as":       "rooms",
		}},
	})
	if err != nil {
		return member{}, nil, err
	}
	var found []struct {
		Member member `bson:",inline"`
		Rooms  []room
	}
	if err := rows.All(ctx, &found); err != nil {
		return member{}, nil, err
	}
	if len(found) == 0 || len(found[0].Rooms) == 0 {
		return member{}, nil, mongo.ErrNoDocuments
	}
	me, x := found[0].Member, &found[0].Rooms[0]
	if x.member(me.ID) == nil {
		return member{}, nil, mongo.ErrNoDocuments
	}
	return me, x, nil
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
