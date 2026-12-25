package contract

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// TodoSteps and TodoWords keep a list short enough to read along with every message.
	TodoSteps = 12
	TodoWords = 50

	MethodTodoSet Method = "todo.set"
)

type TodoState string

const (
	TodoOpen    TodoState = "open"
	TodoDoing   TodoState = "doing"
	TodoDone    TodoState = "done"
	TodoWaiting TodoState = "waiting"
)

// TodoStep is one step of an agent's list. For says what a waiting step waits for. Since is when the step reached its
// state, which the engine keeps.
type TodoStep struct {
	Text  string    `json:"text"`
	State TodoState `json:"state"`
	For   string    `json:"for,omitempty"`
	Since time.Time `json:"since,omitzero"`
}

// ForUser reports a step that waits for the user.
func (s TodoStep) ForUser() bool {
	return s.State == TodoWaiting && slices.ContainsFunc(strings.Fields(s.For), func(word string) bool {
		return strings.EqualFold(strings.TrimRight(word, ".,;:!?"), "@user")
	})
}

// TodoSetRequest replaces the calling session's whole list. An empty one clears it.
type TodoSetRequest struct {
	Steps []TodoStep `json:"steps"`
}
type TodoSetResponse struct{}

// TodoChanged records a session's whole list, so the app follows it. No agent is told.
type TodoChanged struct {
	Session SessionID  `json:"session"`
	Steps   []TodoStep `json:"steps"`
}

func (TodoChanged) EventType() EventType { return "todo.changed" }
func (TodoChanged) isEventBody()         {}

// CheckTodo tidies a list and says what to change in it, or nothing.
func CheckTodo(steps []TodoStep) string {
	if len(steps) > TodoSteps {
		return fmt.Sprintf("a list has at most %d steps, and this has %d; put small steps together or leave out finished ones", TodoSteps, len(steps))
	}
	for i := range steps {
		s := &steps[i]
		s.Text, s.For = strings.Join(strings.Fields(s.Text), " "), strings.Join(strings.Fields(s.For), " ")
		switch {
		case s.Text == "":
			return fmt.Sprintf("step %d has no text", i+1)
		case len(strings.Fields(s.Text)) > TodoWords || len(strings.Fields(s.For)) > TodoWords:
			return fmt.Sprintf("step %d is longer than %d words; shorten it", i+1, TodoWords)
		}
		switch s.State {
		case TodoOpen, TodoDoing, TodoDone:
			s.For = ""
		case TodoWaiting:
			if s.For == "" {
				return fmt.Sprintf("step %d is waiting; say in for what it waits for", i+1)
			}
		default:
			return fmt.Sprintf("the state of step %d must be open, doing, done or waiting", i+1)
		}
	}
	return ""
}
