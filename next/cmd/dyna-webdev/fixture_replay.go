package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine"
	"github.com/resident-labs/dyna/engine/store"
)

// replayLog is a room's log as `room log` prints it: its events and the names of the sessions they mention.
type replayLog struct {
	Names  map[contract.SessionID]string `json:"names"`
	Events []struct {
		ID   contract.EventID   `json:"id"`
		At   time.Time          `json:"at"`
		Room contract.RoomID    `json:"room"`
		From contract.Principal `json:"from"`
		Type contract.EventType `json:"type"`
		Body json.RawMessage    `json:"body"`
	} `json:"events"`
}

// seedReplay copies a real room's log into a new room, so the feed can be compared on real work. Each session it names
// is started under the new room's root with its real name and parent, and the events keep their order and spacing, moved
// to end now.
func seedReplay(ctx context.Context, s *engine.Service, st *store.Store, path string) {
	data, err := os.ReadFile(path)
	fatal(err)
	var log replayLog
	fatal(json.Unmarshal(data, &log))
	if len(log.Events) == 0 {
		fatal(fmt.Errorf("%s has no events", path))
	}
	owner := contract.Principal{Kind: contract.PrincipalOwner}
	created, problem := s.RoomCreate(ctx, owner, contract.RoomCreateRequest{Name: "replay", RootProfile: "fake"})
	if problem != nil {
		fatal(fmt.Errorf("create replay room: %s", problem.Message))
	}
	tree, err := st.RoomTree(ctx, created.Room)
	fatal(err)
	parents := map[contract.SessionID]contract.SessionID{}
	for _, event := range log.Events {
		if event.Type == "session.started" {
			var body contract.SessionStarted
			if json.Unmarshal(event.Body, &body) == nil && body.Parent != "" {
				parents[body.Session] = body.Parent
			}
		}
	}
	ids := map[string]string{string(log.Events[0].Room): string(created.Room)}
	var start func(contract.SessionID) contract.SessionID
	start = func(real contract.SessionID) contract.SessionID {
		if mapped, ok := ids[string(real)]; ok {
			return contract.SessionID(mapped)
		}
		if log.Names[real] == "root" {
			ids[string(real)] = string(tree.Root())
			return tree.Root()
		}
		parent := tree.Root()
		if p, ok := parents[real]; ok {
			parent = start(p)
		}
		started, problem := s.SessionStart(ctx, owner, contract.SessionStartRequest{Room: created.Room, Name: log.Names[real], Parent: parent, Profile: "fake"})
		if problem != nil {
			fatal(fmt.Errorf("start %s: %s", log.Names[real], problem.Message))
		}
		ids[string(real)] = string(started.Session)
		return started.Session
	}
	names := make([]contract.SessionID, 0, len(log.Names))
	for id := range log.Names {
		names = append(names, id)
	}
	slices.Sort(names)
	for _, id := range names {
		start(id)
	}
	pairs := make([]string, 0, 2*len(ids))
	for real, mapped := range ids {
		pairs = append(pairs, real, mapped)
	}
	swap := strings.NewReplacer(pairs...)
	shift := time.Since(log.Events[len(log.Events)-1].At) - time.Minute
	for _, event := range log.Events {
		body, err := contract.DecodeEventBody(event.Type, []byte(swap.Replace(string(event.Body))))
		if err != nil {
			continue // a type this build does not know
		}
		var from contract.Principal
		fatal(json.Unmarshal([]byte(swap.Replace(string(mustJSON(event.From)))), &from))
		fatal(st.RecordEvent(ctx, contract.Event{ID: event.ID, Time: event.At.Add(shift), Room: created.Room, From: from, Body: body}))
	}
}

func mustJSON(v any) []byte {
	data, err := json.Marshal(v)
	fatal(err)
	return data
}
