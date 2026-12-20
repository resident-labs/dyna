package pig

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/agent"
	"github.com/MichaelKinsy/PiG/ai"
	"github.com/MichaelKinsy/PiG/coding/extension"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/harness"
	"github.com/resident-labs/dyna/harness/pig/pigtest"
)

// Lines of a session file as PiG writes them.
const (
	recordedUser     = `{"type":"message","id":"a","message":{"role":"user","content":[{"type":"text","text":"go"}],"timestamp":1,"deliveryId":"9"}}`
	recordedEarlier  = `{"type":"message","id":"0","message":{"role":"user","content":[{"type":"text","text":"before"}],"timestamp":1,"deliveryId":"8"}}`
	recordedOld      = `{"type":"message","id":"1","message":{"role":"assistant","content":[{"type":"text","text":"old answer"}],"api":"anthropic-messages","provider":"anthropic","model":"m","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":2,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}},"stopReason":"stop","timestamp":1}}`
	recordedAnswer   = `{"type":"message","id":"b","message":{"role":"assistant","content":[{"type":"text","text":"answer"}],"api":"anthropic-messages","provider":"anthropic","model":"m","usage":{"input":3,"output":4,"cacheRead":0,"cacheWrite":0,"totalTokens":7,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}},"stopReason":"stop","timestamp":2}}`
	recordedNarrated = `{"type":"message","id":"c","message":{"role":"assistant","content":[{"type":"text","text":"Sending."},{"type":"toolCall","id":"t1","name":"mcp__dyna__post","arguments":{}}],"api":"anthropic-messages","provider":"anthropic","model":"m","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":2,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}},"stopReason":"toolUse","timestamp":2}}`
	recordedTwoCalls = `{"type":"message","id":"c","message":{"role":"assistant","content":[{"type":"toolCall","id":"t1","name":"mcp__dyna__post","arguments":{}},{"type":"toolCall","id":"t2","name":"bash","arguments":{}}],"api":"anthropic-messages","provider":"anthropic","model":"m","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":2,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}},"stopReason":"toolUse","timestamp":2}}`
	recordedEnd      = `{"type":"message","id":"d","message":{"role":"toolResult","toolCallId":"t1","toolName":"mcp__dyna__post","content":[{"type":"text","text":"ok"}],"details":{"server":"dyna","tool":"post","endPost":"post_a"},"isError":false,"timestamp":3}}`
	recordedFailed   = `{"type":"message","id":"d","message":{"role":"toolResult","toolCallId":"t1","toolName":"mcp__dyna__post","content":[{"type":"text","text":"no"}],"details":{"server":"dyna","tool":"post","endPost":"post_a"},"isError":true,"timestamp":3}}`
	recordedPlain    = `{"type":"message","id":"e","message":{"role":"toolResult","toolCallId":"t2","toolName":"bash","content":[{"type":"text","text":"ok"}],"details":{},"isError":false,"timestamp":3}}`
	recordedSteer    = `{"type":"message","id":"f","message":{"role":"user","content":[{"type":"text","text":"more"}],"timestamp":4,"deliveryId":"10"}}`
	// recordedLabelled is an answer that carries the delivery member of the turn's input, as only a user message should.
	recordedLabelled = `{"type":"message","id":"g","message":{"role":"assistant","content":[{"type":"text","text":"answer"}],"api":"anthropic-messages","provider":"anthropic","model":"m","usage":{"input":1,"output":1,"cacheRead":0,"cacheWrite":0,"totalTokens":2,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}},"stopReason":"stop","timestamp":2,"deliveryId":"9"}}`
)

func recoverLines(t *testing.T, lines ...string) (contract.TurnEnded, bool) {
	t.Helper()
	return recoverFrom(t, 9, lines...)
}

// recoverFrom recovers the turn whose first input is the delivery first.
func recoverFrom(t *testing.T, first contract.DeliverySeq, lines ...string) (contract.TurnEnded, bool) {
	t.Helper()
	result, done, err := recoverTurn(strings.NewReader(strings.Join(lines, "\n")+"\n"), "turn_a", first)
	if err != nil {
		t.Fatal(err)
	}
	return result, done
}

func TestRecoveryOfAnAnsweredTurn(t *testing.T) {
	result, done := recoverLines(t, recordedEarlier, recordedOld, recordedUser, recordedAnswer)
	if !done || result.Outcome != contract.TurnCompleted || result.Final != "answer" || result.Usage.InputTokens != 3 || result.Usage.OutputTokens != 4 {
		t.Fatalf("done=%v result=%+v", done, result)
	}
}

func TestRecoveryOfATurnEndedByPost(t *testing.T) {
	result, done := recoverLines(t, recordedUser, recordedNarrated, recordedEnd)
	if !done || result.Final != "" || !reflect.DeepEqual(result.EndPosts, []contract.EventID{"post_a"}) {
		t.Fatalf("done=%v result=%+v", done, result)
	}
}

func TestRecoveryContinuesAnUnfinishedTurn(t *testing.T) {
	for name, lines := range map[string][]string{
		"not started":      {recordedEarlier, recordedOld},
		"no answer yet":    {recordedUser},
		"tool running":     {recordedUser, recordedNarrated},
		"sibling tool":     {recordedUser, recordedTwoCalls, recordedEnd, recordedPlain},
		"failed post":      {recordedUser, recordedNarrated, recordedFailed},
		"steered":          {recordedUser, recordedNarrated, recordedEnd, recordedSteer},
		"answer then more": {recordedUser, recordedAnswer, recordedSteer},
		"broken line":      {recordedUser, recordedAnswer[:40]},
		"labelled answer":  {recordedLabelled},
	} {
		t.Run(name, func(t *testing.T) {
			if _, done := recoverLines(t, lines...); done {
				t.Fatal("finished")
			}
		})
	}
}

// Every input of a turn is recorded with its delivery, so the runner knows which ones the session already read.
func TestTheSessionFileRecordsEachDelivery(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "both"}})
	h := open(t, model)
	if done, err := h.Delivered(context.Background(), 1); err != nil || done {
		t.Fatalf("before the turn: %v %v", done, err)
	}
	start(t, h, "first", "second")
	for seq, want := range map[contract.DeliverySeq]bool{1: true, 2: true, 3: false} {
		if done, err := h.Delivered(context.Background(), seq); err != nil || done != want {
			t.Errorf("delivery %d: %v %v", seq, done, err)
		}
	}
	for _, message := range model.Requests()[0].Messages {
		if strings.Contains(string(message), "deliveryId") {
			t.Fatalf("the model was sent %s", message)
		}
	}
	result, done, err := h.Recover("turn_a", []contract.TurnInput{{Delivery: 1}})
	if err != nil || !done || result.Final != "both" {
		t.Fatalf("recover: %+v %v %v", result, done, err)
	}
}

// A box agent that stopped during a tool call left its turn in the session file. The new one finishes that turn without
// running the call again or sending its input twice.
func TestContinueFinishesATurnLeftRunning(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Tool: "hang", Input: `{}`}}, []pigtest.Block{{Text: "recovered"}})
	c := config(t, model, "")
	running := make(chan struct{})
	c.Extensions = []extension.InlineExtension{extension.NamedInlineExtension{Name: "test-hang", Factory: func(api extension.API) error {
		api.RegisterTool(extension.ToolDefinition{
			Name: "hang", Label: "hang", Description: "Never returns.", Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
			Execute: func(ctx context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
				close(running)
				<-ctx.Done()
				return extension.AgentToolResult{}, ctx.Err()
			},
		})
		return nil
	}}}
	stopped, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stopped.Close() })
	go func() {
		_, _ = stopped.Start(context.Background(), "turn_a", []contract.TurnInput{{Delivery: 9, Text: "go"}}, func() {})
	}()
	<-running
	c.Extensions = nil
	h, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, done, err := h.Recover("turn_a", []contract.TurnInput{{Delivery: 9}}); err != nil || done {
		t.Fatalf("recover: %v %v", done, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	started := false
	result, err := h.Continue(ctx, "turn_a", func() { started = true })
	if err != nil || !started || result.Final != "recovered" {
		t.Fatalf("continue: %+v %v started=%v", result, err, started)
	}
	requests := model.Requests()
	sent := requests[len(requests)-1].Messages
	if len(requests) != 2 || len(sent) != 3 || !strings.Contains(string(sent[2]), "interrupted: the session restarted") {
		t.Fatalf("%d requests; the last sent %s", len(requests), sent)
	}
}

func TestModelRetryContinuesAfterSystemCheckpoint(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "recovered"}})
	c := config(t, model, "")
	c.Model.ID = "tools-model"
	h, err := Open(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	appendMessage := func(m agent.AgentMessage) {
		t.Helper()
		if _, err := h.session.SessionManager().AppendMessage(m); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range []string{recordedUser, recordedTwoCalls, recordedFailed, recordedPlain} {
		var entry recorded
		var m agent.AgentMessage
		if err := json.Unmarshal([]byte(raw), &entry); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(entry.Message, &m); err != nil {
			t.Fatal(err)
		}
		appendMessage(m)
	}
	// Tool search can leave a system checkpoint after its result. Omitting the
	// failed model request must expose the pending result, not end recovery.
	appendMessage(agent.AgentMessage{System: &ai.SystemMessage{Content: ai.SystemText("tool setup"), Timestamp: 4}})
	appendMessage(agent.AgentMessage{Assistant: &agent.AssistantMessage{Role: agent.RoleAssistant, API: "anthropic-messages", Provider: "anthropic", ModelID: c.Model.ID, StopReason: ai.StopReasonError, ErrorMessage: "model unavailable", Timestamp: 5}})
	h.session.RefreshContext()
	input := contract.TurnInput{Delivery: 9, Text: "go"}
	if result, done, err := h.Recover("retry", []contract.TurnInput{input}); err != nil || done || result.Cause != contract.CauseModelFailed {
		t.Fatalf("recover: %+v, done=%v, err=%v", result, done, err)
	}
	started := false
	result, err := h.Continue(t.Context(), "retry", func() { started = true })
	if err != nil || !started || result.Outcome != contract.TurnCompleted || result.Final != "recovered" {
		t.Fatalf("continue: %+v, started=%v, err=%v", result, started, err)
	}
	requests := model.Requests()
	if len(requests) != 1 {
		t.Fatalf("got %d requests, want 1", len(requests))
	}
	body, err := json.Marshal(requests[0].Messages)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(body), `"text":"go"`) != 1 || strings.Count(string(body), `"type":"tool_result"`) != 2 || strings.Contains(string(body), "model unavailable") {
		t.Fatalf("retried with the wrong messages: %s", body)
	}
}

// A turn is found by its own first input: another delivery's answered turn is not it.
func TestRecoveryFindsTheTurnByItsFirstInput(t *testing.T) {
	if _, done := recoverFrom(t, 10, recordedUser, recordedAnswer); done {
		t.Fatal("the turn of delivery 9 finished the turn of delivery 10")
	}
	if result, done := recoverFrom(t, 10, recordedUser, recordedAnswer, recordedSteer, recordedAnswer); !done || result.Final != "answer" {
		t.Fatalf("done=%v result=%+v", done, result)
	}
}

func TestClosingAnswerLeavesQueuedInputsForTheNextTurn(t *testing.T) {
	inputs := []contract.TurnInput{{Delivery: 3, Text: "late steer"}, {Delivery: 4, Text: "late follow"}}
	model := pigtest.NewModel([]pigtest.Block{{Text: "first answer"}}, []pigtest.Block{{Text: "second answer"}})
	var h *Harness
	model.BeforeResponse = func(n int) {
		if n == 1 {
			if err := errors.Join(h.Steer(t.Context(), inputs[0]), h.FollowUp(t.Context(), inputs[1])); err != nil {
				t.Error(err)
			}
		}
	}
	h = open(t, model)
	if got := start(t, h, "first", "batched"); got.Final != "first answer" || len(model.Requests()) != 1 {
		t.Fatalf("first turn: %+v, requests: %d", got, len(model.Requests()))
	}
	for id, want := range map[contract.DeliverySeq]bool{1: true, 2: true, 3: false, 4: false} {
		if got, err := h.Delivered(t.Context(), id); err != nil || got != want {
			t.Errorf("delivery %d: %v %v", id, got, err)
		}
	}
	got, err := h.Start(t.Context(), "turn_b", inputs, func() {})
	if err != nil || got.Final != "second answer" || len(model.Requests()) != 2 {
		t.Fatalf("next turn: %+v, requests: %d, err: %v", got, len(model.Requests()), err)
	}
	body, _ := json.Marshal(model.Requests()[1].Messages)
	for _, input := range inputs {
		if strings.Count(string(body), input.Text) != 1 {
			t.Errorf("want %q exactly once in %s", input.Text, body)
		}
	}
}

func TestWorkflowSteerAndFollowUpRecordTheirDeliveries(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Tool: "queue", Input: `{}`}}, []pigtest.Block{{Text: "steered"}}, []pigtest.Block{{Text: "followed"}})
	c := config(t, model, "")
	c.Workflow = true
	var h *Harness
	c.Extensions = []extension.InlineExtension{extension.NamedInlineExtension{Name: "test-queue", Factory: func(api extension.API) error {
		api.RegisterTool(extension.ToolDefinition{
			Name: "queue", Label: "queue", Description: "Queues two inputs.", Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
			Execute: func(ctx context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
				return extension.AgentToolResult{}, errors.Join(h.Steer(ctx, contract.TurnInput{Delivery: 5, Text: "steer"}), h.FollowUp(ctx, contract.TurnInput{Delivery: 6, Text: "follow"}))
			},
		})
		return nil
	}}}
	h, err := Open(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	start(t, h, "go")
	for _, seq := range []contract.DeliverySeq{5, 6} {
		if done, err := h.Delivered(context.Background(), seq); err != nil || !done {
			t.Errorf("delivery %d: %v %v", seq, done, err)
		}
	}
}

// Steers queued during one tool batch reach the next request together, though the session's settings file names no
// steering mode.
func TestSteersQueuedDuringAToolBatchReachTheModelTogether(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Tool: "queue", Input: `{}`}}, []pigtest.Block{{Text: "steered"}}, []pigtest.Block{{Text: "one at a time"}})
	var h *Harness
	h = open(t, model, extension.NamedInlineExtension{Name: "test-queue", Factory: func(api extension.API) error {
		api.RegisterTool(extension.ToolDefinition{
			Name: "queue", Label: "queue", Description: "Queues two steers.", Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
			Execute: func(ctx context.Context, _ string, _ json.RawMessage, _ extension.AgentToolUpdateCallback) (extension.AgentToolResult, error) {
				return extension.AgentToolResult{}, errors.Join(h.Steer(ctx, contract.TurnInput{Delivery: 5, Text: "first steer"}), h.Steer(ctx, contract.TurnInput{Delivery: 6, Text: "second steer"}))
			},
		})
		return nil
	}})
	start(t, h, "go")
	requests := model.Requests()
	if len(requests) != 2 {
		t.Fatalf("the steers took %d requests", len(requests)-1)
	}
	if body, _ := json.Marshal(requests[1].Messages); !strings.Contains(string(body), "first steer") || !strings.Contains(string(body), "second steer") {
		t.Fatalf("the request after the batch: %s", body)
	}
}

// A steer that reaches the session after its run's last check of the queue, as the turn returns, is read by no request.
// It is not recorded, so the box hands it back, and the session keeps nothing queued for a later turn, where it would
// arrive a second time and late.
func TestASteerTheTurnDidNotReadIsNotKept(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "first"}}, []pigtest.Block{{Text: "second"}})
	h := open(t, model)
	start(t, h, "go")
	if err := h.Steer(context.Background(), contract.TurnInput{Delivery: 7, Text: "late steer"}); !errors.Is(err, harness.ErrNoTurn) {
		t.Fatalf("a steer after the run: %v", err)
	}
	if err := h.FollowUp(context.Background(), contract.TurnInput{Delivery: 9, Text: "late follow-up"}); !errors.Is(err, harness.ErrNoTurn) {
		t.Fatalf("a follow-up after the run: %v", err)
	}
	if done, err := h.Delivered(context.Background(), 7); err != nil || done {
		t.Fatalf("the late steer is recorded: %v %v", done, err)
	}
	start(t, h, "next")
	if body, _ := json.Marshal(model.Requests()[1].Messages); strings.Contains(string(body), "late steer") {
		t.Fatalf("the next turn read the late steer from the queue")
	}
}

// Hold a steer between PiG's queue update and its actual enqueue. The closing listener
// must not block on that steer, but PiG must not poll the queues before it is cleared.
func TestClosingAnswerRacesWithSteer(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "answer"}})
	queued, release := make(chan struct{}), make(chan struct{})
	sent := make(chan error, 1)
	var h *Harness
	model.BeforeResponse = func(n int) {
		if n == 1 {
			go func() { sent <- h.Steer(t.Context(), contract.TurnInput{Delivery: 2, Text: "racing"}) }()
			<-queued
		}
	}
	h = open(t, model)
	defer h.session.Subscribe(func(event agent.AgentEvent) {
		switch e := event.(type) {
		case agent.QueueUpdateEvent:
			if len(e.Steering) == 1 && e.Steering[0] == "racing" {
				close(queued)
				<-release
			}
		case agent.MessageEndEvent:
			if e.Message.Assistant == nil || len(model.Requests()) != 1 {
				return
			}
			close(release)
			if err := <-sent; err != nil {
				t.Error(err)
			}
			late := contract.TurnInput{Delivery: 3, Text: "too late"}
			if err := h.Steer(t.Context(), late); !errors.Is(err, harness.ErrNoTurn) {
				t.Errorf("steer at message end: %v", err)
			}
			if err := h.FollowUp(t.Context(), late); !errors.Is(err, harness.ErrNoTurn) {
				t.Errorf("follow-up at message end: %v", err)
			}
		}
	})()
	if got := start(t, h, "go"); got.Final != "answer" || len(model.Requests()) != 1 {
		t.Fatalf("turn: %+v, requests: %d", got, len(model.Requests()))
	}
}

// ClearQueue drops what the session holds queued, so a steer queued during a run that no request read is gone.
func TestClearQueueDropsAQueuedSteer(t *testing.T) {
	model := pigtest.NewModel([]pigtest.Block{{Text: "first"}})
	h := open(t, model)
	var left int
	_, err := h.run(context.Background(), "turn_a", func(ctx context.Context) error {
		err := errors.Join(h.Steer(ctx, contract.TurnInput{Delivery: 8, Text: "queued"}), h.ClearQueue(ctx))
		left = h.session.PendingMessageCount()
		return err
	})
	if err != nil || left != 0 {
		t.Fatalf("%d left queued: %v", left, err)
	}
}
