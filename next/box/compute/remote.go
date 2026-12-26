package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// remoteAnswerLimit bounds what a remote call reads back: the files a prompt shows come to 52 MiB, which base64 makes 70.
const remoteAnswerLimit = 80 << 20

// Remote is the compute of a harness that runs outside the session's box: every call goes over the conversation's link to
// the engine, which checks it against the conversation's binding and hands it to the box. It names no box, folder or rights;
// the engine adds them.
type Remote struct {
	link *http.Client
	// OnTaskCompleted hears an engine-verified task.done that a tool call's answer carries.
	OnTaskCompleted func(contract.TurnID)
}

// NewRemote returns the compute reached over link, the conversation's client to the engine.
func NewRemote(link *http.Client) *Remote { return &Remote{link: link} }

// Only a missing reply can be recovered. An HTTP refusal is an answer.
type lostAnswer struct{ error }

// Call pins the first attempt to its connection so a replacement that arrives
// while we read the response also wakes us. The box joins the same turn and
// call ID. A workflow post may run in the engine instead, so never replay it.
func (r *Remote) Call(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
	client := *r.link
	var replaced <-chan struct{}
	if links, ok := client.Transport.(interface {
		CurrentLink() (http.RoundTripper, <-chan struct{})
	}); ok && (contract.ToolScope{}).Allows(req.Tool) {
		client.Transport, replaced = links.CurrentLink()
	}
	var result contract.ToolResult
	respHeaders, err := postWithHeaders(ctx, &client, "/v1/tool.call", req.Turn, req, &result)
	if _, lost := err.(lostAnswer); lost && replaced != nil {
		original := err
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(2 * time.Minute):
			err = errors.New("no replacement connection within two minutes")
		case <-replaced:
			if err = ctx.Err(); err == nil {
				result = contract.ToolResult{}
				respHeaders, err = postWithHeaders(ctx, r.link, "/v1/tool.call", req.Turn, req, &result)
			}
		}
		// A refusal on the new link says nothing about the original effect.
		if err != nil {
			err = fmt.Errorf("%w; recovery failed: %v", original, err)
		}
	}
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	if respHeaders != nil {
		result.TaskCompleted = contract.TurnID(respHeaders.Get(contract.TaskCompletedHeader))
		if r.OnTaskCompleted != nil && result.TaskCompleted != "" {
			r.OnTaskCompleted(result.TaskCompleted)
		}
	}
	return result
}

// StepAside moves the box's foreground commands to the background for a message the harness took for the turn.
func (r *Remote) StepAside(ctx context.Context, turn contract.TurnID, sender contract.Interrupt) error {
	return r.post(ctx, "/v1/tool.step_aside", turn, sender, &struct{}{})
}

// ReadFiles reads the files a prompt of the turn shows, leaving out each one compute does not have.
func (r *Remote) ReadFiles(ctx context.Context, turn contract.TurnID, paths []string) (map[string][]byte, error) {
	var files contract.ComputeFilesResponse
	err := r.post(ctx, "/v1/compute.files", turn, contract.ComputeFilesRequest{Paths: paths}, &files)
	return files.Files, err
}

// Attach stores an input's files in the box, where the tools read them.
func (r *Remote) Attach(ctx context.Context, turn contract.TurnID, input contract.TurnInput) (contract.TurnInput, error) {
	var stored contract.TurnInput
	if err := r.post(ctx, "/v1/compute.attach", turn, input, &stored); err != nil {
		return input, err
	}
	return stored, nil
}

// Context reads the compute checkout's prompt sections for the turn: its AGENTS.md files, the box's skills and its folder.
func (r *Remote) Context(ctx context.Context, turn contract.TurnID) ([]contract.ContextSection, error) {
	var answer contract.ComputeContextResponse
	err := r.post(ctx, "/v1/compute.context", turn, struct{}{}, &answer)
	return answer.Sections, err
}

// post sends one call pinned to the turn and decodes its answer. A refusal comes back as its message, a lost answer as an
// unknown outcome.
func (r *Remote) post(ctx context.Context, path string, turn contract.TurnID, body, answer any) error {
	_, err := postWithHeaders(ctx, r.link, path, turn, body, answer)
	return err
}

func postWithHeaders(ctx context.Context, client *http.Client, path string, turn contract.TurnID, body any, answer any) (http.Header, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dyna"+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(contract.TurnHeader, string(turn))
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, lostAnswer{fmt.Errorf("the engine connection failed during this call, so its outcome is unknown: %w", err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		problem := contract.ReadError(resp.Body)
		if problem.Message == "" {
			problem.Message = resp.Status
		}
		return nil, errors.New(problem.Message)
	}
	bodyLimit := &io.LimitedReader{R: resp.Body, N: remoteAnswerLimit}
	if err := json.NewDecoder(bodyLimit).Decode(answer); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if bodyLimit.N == 0 {
			return nil, errors.New("the answer exceeded the size limit, so its outcome is unknown")
		}
		switch err.(type) {
		case *json.SyntaxError, *json.UnmarshalTypeError:
			return nil, fmt.Errorf("the answer to this call was malformed, so its outcome is unknown: %w", err)
		}
		return nil, lostAnswer{fmt.Errorf("the answer to this call was cut off, so its outcome is unknown: %w", err)}
	}
	return resp.Header, nil
}
