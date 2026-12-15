package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/resident-labs/dyna/box/dynamcp"
	"github.com/resident-labs/dyna/contract"
)

// remoteAnswerLimit bounds what a remote call reads back: the files a prompt shows come to 52 MiB, which base64 makes 70.
const remoteAnswerLimit = 80 << 20

// Remote is the compute of a harness that runs outside the session's box: every call goes over the conversation's link to
// the engine, which checks it against the conversation's binding and hands it to the box. It names no box, folder or rights;
// the engine adds them.
type Remote struct {
	link *http.Client
}

// NewRemote returns the compute reached over link, the conversation's client to the engine.
func NewRemote(link *http.Client) *Remote { return &Remote{link: link} }

// Call runs a workspace tool call in the box. A call whose answer did not come back says its outcome is unknown; sending
// it again with the same turn and call is safe, as the box runs it once.
func (r *Remote) Call(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
	var result contract.ToolResult
	var headers map[string]string
	if req.CanEndTurn {
		headers = map[string]string{contract.CanEndTurnHeader: "1"}
	}
	respHeaders, err := r.postWithHeaders(ctx, "/v1/tool.call", req.Turn, req, headers, &result)
	if err != nil {
		return contract.ToolResult{Error: err.Error()}
	}
	if respHeaders != nil {
		result.EndPosts = contract.ParseEndPosts(respHeaders.Get(contract.EndPostsHeader))
		result.TaskCompleted = contract.TurnID(respHeaders.Get(contract.TaskCompletedHeader))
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

// Dyna is the Dyna server of a harness that runs outside the box: each call is a tool call named mcp__dyna__<tool> in the
// turn turn names, which the box runs once through its own Dyna server. A call the box did not answer says why, its
// outcome unknown when the answer was lost; it is never sent again.
func (r *Remote) Dyna(discord bool, turn func() contract.TurnID) (*dynamcp.Server, error) {
	return dynamcp.NewRemote(func(ctx context.Context, req contract.ToolRequest) contract.ToolResult {
		req.Turn = turn()
		return r.Call(ctx, req)
	}, discord)
}

// post sends one call pinned to the turn and decodes its answer. A refusal comes back as its message, a lost answer as an
// unknown outcome.
func (r *Remote) post(ctx context.Context, path string, turn contract.TurnID, body, answer any) error {
	_, err := r.postWithHeaders(ctx, path, turn, body, nil, answer)
	return err
}

func (r *Remote) postWithHeaders(ctx context.Context, path string, turn contract.TurnID, body any, extra map[string]string, answer any) (http.Header, error) {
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
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := r.link.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("the engine connection failed during this call, so its outcome is unknown: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		problem := contract.ReadError(resp.Body)
		if problem.Message == "" {
			problem.Message = resp.Status
		}
		return nil, errors.New(problem.Message)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, remoteAnswerLimit)).Decode(answer); err != nil {
		return nil, fmt.Errorf("the answer to this call was cut off, so its outcome is unknown: %w", err)
	}
	return resp.Header, nil
}
