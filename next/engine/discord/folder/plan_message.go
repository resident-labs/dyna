package folder

import (
	"maps"
	"reflect"
	"slices"
)

// Live messages are supplied by the ownership record, never by reading history.
// The filename is the stable record key; ID is the existing Discord message.
func planMessages(plan *Plan, desired, current Entry) {
	for _, name := range slices.Sorted(maps.Keys(desired.Messages)) {
		message := desired.Messages[name]
		before, exists := current.Messages[name]
		id := before.ID
		message.ID, before.ID = "", ""
		message.Source, before.Source = Source{}, Source{}
		if exists && reflect.DeepEqual(message, before) {
			plan.Unchanged++
			continue
		}
		operation := Create
		if exists {
			operation = EditMessage
		}
		plan.Changes = append(plan.Changes, Change{Kind: MessageKind, Operation: operation, Name: desired.Path + "/" + name, ID: id, Target: entryID(current), Before: before, After: message})
	}
}
