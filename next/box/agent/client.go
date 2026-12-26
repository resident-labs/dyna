package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
)

const outgoingLimit = 64 << 20

type outgoing struct {
	turn   contract.TurnID
	method contract.Method
	body   []byte
	result chan response
}
type response struct {
	body []byte
	err  error
}

type apiError struct {
	httpStatus int
	status     string
	code       contract.ErrorCode
	message    string // the engine's reason, which may be empty
}

func (e apiError) Error() string {
	if e.message == "" {
		return e.status
	}
	return e.status + ": " + e.message
}

// refusal is the error of a call the engine refused, and it carries the engine's reason. The queue does not retry one.
func refusal(call string, resp *http.Response) apiError {
	problem := contract.ReadError(resp.Body)
	return apiError{httpStatus: resp.StatusCode, status: call + ": " + resp.Status, code: problem.Code, message: problem.Message}
}

// Client owns the box socket and a bounded outgoing buffer.
type Client struct {
	shellJobs    func() ([]contract.ShellJobID, []contract.ShellJobID)
	workspace    string
	mcpInvoke    func(ctx context.Context, auth contract.MCPAuthorizeRequest, req contract.MCPInvokeRequest) (contract.MCPInvokeResponse, *contract.Error)
	mcpRead      func(ctx context.Context, auth contract.MCPAuthorizeRequest, req contract.MCPReadRequest) (contract.MCPReadResponse, *contract.Error)
	mcpCatalog   func(ctx context.Context, auth contract.MCPAuthorizeRequest, req contract.MCPCatalogRequest) (contract.MCPCatalogResponse, *contract.Error)
	computeReady func() error
	codemode     bool // the runtime this client serves has exec
	// channelOpened sees the engine's headers on each channel before any message is read. Its error ends the channel.
	channelOpened func(http.Header) error
	http          *http.Client
	mu            sync.Mutex
	size          int
	space         chan struct{}
	queue         chan outgoing
}

func NewClient(socket string) *Client {
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	return newClient(&http.Client{Transport: transport})
}

func newClient(client *http.Client) *Client {
	return &Client{shellJobs: func() ([]contract.ShellJobID, []contract.ShellJobID) { return nil, nil }, http: client, space: make(chan struct{}), queue: make(chan outgoing, 128)}
}

// backoff spaces attempts to reach the engine: half a second at first, doubling to ten seconds. The call queue, the channel
// and the model route all wait this way.
type backoff struct{ delay time.Duration }

// wait sleeps for the next delay, and reports false when ctx ends first.
func (b *backoff) wait(ctx context.Context) bool { return b.waitOr(ctx, nil) }

func (b *backoff) waitOr(ctx context.Context, wake <-chan struct{}) bool {
	if b.delay == 0 {
		b.delay = 500 * time.Millisecond
	}
	timer := time.NewTimer(b.delay)
	defer timer.Stop()
	b.delay = min(2*b.delay, 10*time.Second)
	select {
	case <-timer.C:
		return true
	case <-wake:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

// Run sends queued requests in order. A disconnect does not end a running turn.
func (c *Client) Run(ctx context.Context) {
	for {
		select {
		case item := <-c.queue:
			var delay backoff
			for {
				body, err := postPinned(ctx, c.http, item.method, item.body, item.turn)
				var rejected apiError
				if err == nil || errors.As(err, &rejected) || ctx.Err() != nil {
					item.result <- response{body, err}
					c.mu.Lock()
					c.size -= len(item.body)
					close(c.space)
					c.space = make(chan struct{})
					c.mu.Unlock()
					break
				}
				delay.wait(ctx)
			}
		case <-ctx.Done():
			return
		}
	}
}

// restoreSkills asks the engine to resolve this session's completed skill reads
// at a compaction boundary. The runtime cannot name a skill or supply its text.
func (c *Client) restoreSkills(ctx context.Context) ([]contract.ContextSection, error) {
	body, err := c.post(ctx, "runtime/skills", nil)
	if err != nil {
		return nil, err
	}
	var result contract.ComputeContextResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, err
	}
	return result.Sections, nil
}

func (c *Client) post(ctx context.Context, method contract.Method, body []byte) ([]byte, error) {
	return postPinned(ctx, c.http, method, body, "")
}

func (c *Client) postWithHeaders(ctx context.Context, method contract.Method, body []byte, headers map[string]string) ([]byte, error) {
	return postPinnedHeaders(ctx, c.http, method, body, "", headers)
}

func postPinned(ctx context.Context, client *http.Client, method contract.Method, body []byte, turn contract.TurnID) ([]byte, error) {
	return postPinnedHeaders(ctx, client, method, body, turn, nil)
}

func postPinnedHeaders(ctx context.Context, client *http.Client, method contract.Method, body []byte, turn contract.TurnID, headers map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dyna/v1/"+string(method), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if turn != "" {
		req.Header.Set(contract.TurnHeader, string(turn))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, refusal("box API "+string(method), resp)
	}
	return io.ReadAll(io.LimitReader(resp.Body, outgoingLimit))
}

// callProblem words a tool call that failed on the box socket. An engine restart closes the socket mid-call,
// and the call may have taken effect before that.
func callProblem(err error) *contract.Error {
	message := err.Error()
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		message = "The engine connection closed during this call, so its result is unknown."
	}
	return &contract.Error{Code: contract.ErrUnavailable, Message: message}
}

// forward sends an agent tool call once. It does not queue or retry a creation.
func (c *Client) forward(ctx context.Context, method contract.Method, body []byte) ([]byte, *contract.Error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dyna/v1/"+string(method), bytes.NewReader(body))
	if err != nil {
		return nil, callProblem(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, callProblem(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, outgoingLimit))
	if err != nil {
		return nil, callProblem(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var problem contract.Error
		if err := json.Unmarshal(data, &problem); err != nil {
			return nil, &contract.Error{Code: contract.ErrUnavailable, Message: resp.Status}
		}
		return nil, &problem
	}
	return data, nil
}

// HostRun starts or rejoins a host command by client ID and writes its output as the run ends.
// Ending ctx ends only the call. HostStop stops the command. A problem after the engine took the
// command is the job's failure, not a refusal. Notified means the session already got the result.
func (c *Client) HostRun(ctx context.Context, r shell.Run, out io.Writer) (code int, notified bool, problem *contract.Error) {
	req := contract.HostexecRunRequest{Job: r.Job, Description: r.Description, Host: r.Host, Command: r.Command, Cwd: r.Cwd, Timeout: contract.DurationMS(r.Timeout) * 1000, ClientID: r.ClientID}
	body, err := json.Marshal(req)
	if err != nil {
		return 0, false, &contract.Error{Code: contract.ErrInvalid, Message: err.Error()}
	}
	// The run is the engine's and goes on without this call. A call the engine did not answer with a result (the connection
	// closed, the engine shutting down or away for a deploy) is asked again with the same client ID until it does.
	var answer contract.HostexecRunResponse
	for delay := (backoff{}); answer.Operation.Result == nil; {
		data, problem := c.forward(ctx, contract.MethodHostexecRun, body)
		if problem != nil && problem.Code != contract.ErrUnavailable {
			return 0, false, problem
		}
		if problem == nil {
			if err := json.Unmarshal(data, &answer); err != nil {
				fmt.Fprintln(out, "host run: invalid answer from the engine:", err)
				return 1, false, nil
			}
		}
		if answer.Operation.Result == nil && !delay.wait(ctx) {
			return 0, false, &contract.Error{Code: contract.ErrUnavailable, Message: ctx.Err().Error()}
		}
	}
	result := answer.Operation.Result
	_, _ = io.WriteString(out, result.Output)
	if result.OutputFile != "" {
		if err := c.file(ctx, result.OutputFile, out); err != nil {
			fmt.Fprintln(out, "host run: the rest of the output could not be read:", err)
		}
	}
	if result.Truncated {
		fmt.Fprintln(out, "[output truncated at 8 MiB]")
	}
	if result.OutFiles != "" {
		var tarball bytes.Buffer
		err := c.file(ctx, result.OutFiles, &tarball)
		if err == nil {
			err = extractHostOut(&tarball, hostOutRoot, string(answer.Operation.ID), out)
		}
		if err != nil {
			fmt.Fprintln(out, "host run: the files in $DYNA_OUT could not be copied back:", err)
		}
	}
	code = result.ExitCode
	if result.Error != "" {
		fmt.Fprintln(out, "host run:", result.Error)
		if code == 0 {
			code = 1
		}
	}
	return code, answer.Notified, nil
}

// HostStop asks the engine to stop the host run that HostRun started with that client ID.
func (c *Client) HostStop(ctx context.Context, clientID string) error {
	body, err := json.Marshal(contract.HostexecStopRequest{ClientID: clientID})
	if err != nil {
		return err
	}
	if _, problem := c.forward(ctx, contract.MethodHostexecStop, body); problem != nil {
		return fmt.Errorf("%s: %s", problem.Code, problem.Message)
	}
	return nil
}

func (c *Client) file(ctx context.Context, hash string, out io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://dyna/v1/files/"+hash, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return refusal("output file", resp)
	}
	_, err = io.Copy(out, resp.Body)
	return err
}

func (c *Client) call(ctx context.Context, method contract.Method, body []byte) ([]byte, error) {
	return c.callPinned(ctx, method, body, "")
}

func (c *Client) callPinned(ctx context.Context, method contract.Method, body []byte, turn contract.TurnID) ([]byte, error) {
	if len(body) > outgoingLimit {
		return nil, fmt.Errorf("box API request exceeds outgoing buffer")
	}
	for {
		c.mu.Lock()
		if c.size+len(body) <= outgoingLimit {
			c.size += len(body)
			c.mu.Unlock()
			break
		}
		space := c.space
		c.mu.Unlock()
		select {
		case <-space:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	item := outgoing{method: method, body: body, turn: turn, result: make(chan response, 1)}
	select {
	case c.queue <- item:
	case <-ctx.Done():
		c.mu.Lock()
		c.size -= len(body)
		close(c.space)
		c.space = make(chan struct{})
		c.mu.Unlock()
		return nil, ctx.Err()
	}
	select {
	case r := <-item.result:
		return r.body, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *Client) Hello(ctx context.Context, workspace string) (contract.BoxHelloResponse, error) {
	body, err := json.Marshal(contract.BoxHelloRequest{Workspace: workspace, HostJobs: true, Conversations: true, ComputeOnly: true, WaitForChannel: true, CanHandoff: true, LaunchGen: launchGen()})
	if err != nil {
		return contract.BoxHelloResponse{}, err
	}
	data, err := c.call(ctx, contract.MethodBoxHello, body)
	if err != nil {
		return contract.BoxHelloResponse{}, err
	}
	var result contract.BoxHelloResponse
	if err := json.Unmarshal(data, &result); err != nil {
		return contract.BoxHelloResponse{}, err
	}
	if result.Harness == contract.HarnessAgy || result.Agy != nil {
		return contract.BoxHelloResponse{}, errors.New("legacy agy is no longer supported in boxes")
	}
	return result, nil
}

func (c *Client) DiffSaved(ctx context.Context, result contract.DiffSavedRequest) error {
	_, err := request[contract.DiffSavedRequest, contract.DiffSavedResponse](ctx, c, contract.MethodDiffSaved, result)
	return err
}

func (c *Client) ShellJobEnded(ctx context.Context, req contract.ShellJobEndedRequest) error {
	_, err := request[contract.ShellJobEndedRequest, contract.ShellJobEndedResponse](ctx, c, contract.MethodShellJobEnded, req)
	return err
}

func (c *Client) ShellJobRunning(ctx context.Context, req contract.ShellJobRunningRequest) error {
	_, err := request[contract.ShellJobRunningRequest, contract.ShellJobRunningResponse](ctx, c, contract.MethodShellJobRunning, req)
	return err
}

// Notice tells the session and the owner what this box could not set up.
func (c *Client) Notice(ctx context.Context, text string) error {
	_, err := request[contract.BoxNoticeRequest, contract.BoxNoticeResponse](ctx, c, contract.MethodBoxNotice, contract.BoxNoticeRequest{Text: text})
	return err
}

// Pin the acknowledgment when the runner observes a delivery, not later when
// the queue can send it. A replay may find it before Runner.active is set.
func (c *Client) DeliveryDone(ctx context.Context, turn contract.TurnID, id contract.DeliverySeq) error {
	if turn == "" {
		return errTurnSettling
	}
	body, err := json.Marshal(contract.DeliveryDoneRequest{Delivery: id})
	if err != nil {
		return err
	}
	data, err := c.callPinned(ctx, contract.MethodDeliveryDone, body, turn)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &contract.DeliveryDoneResponse{})
}

// TodoSet replaces the session's list of steps.
func (c *Client) TodoSet(ctx context.Context, req contract.TodoSetRequest) (contract.TodoSetResponse, error) {
	return request[contract.TodoSetRequest, contract.TodoSetResponse](ctx, c, contract.MethodTodoSet, req)
}

func (c *Client) TranscriptAppend(ctx context.Context, req contract.TranscriptAppendRequest) (contract.TranscriptAppendResponse, error) {
	return request[contract.TranscriptAppendRequest, contract.TranscriptAppendResponse](ctx, c, contract.MethodTranscriptAppend, req)
}

func (c *Client) TurnOutput(ctx context.Context, result contract.TurnEnded) error {
	jobs, hostJobs := c.shellJobs()
	body, err := json.Marshal(contract.TurnOutputRequest{ShellJobs: len(jobs), Jobs: jobs, HostJobs: hostJobs, Turn: result.Turn, Outcome: result.Outcome, Error: result.Error, Cause: result.Cause, Final: result.Final, Data: result.Data, Model: result.Usage.Model, Usage: result.Usage, Unread: result.Unread, ModelRetryAfterSeconds: result.ModelRetryAfterSeconds, AgyModelQuotaUntil: result.AgyModelQuotaUntil})
	if err != nil {
		return err
	}
	_, err = c.call(ctx, contract.MethodTurnOutput, body)
	return err
}

// Compacted answers a Compact through the queue, so it waits out an engine restart.
func (c *Client) Compacted(ctx context.Context, answer contract.BoxCompactedRequest) error {
	_, err := request[contract.BoxCompactedRequest, contract.BoxCompactedResponse](ctx, c, contract.MethodBoxCompacted, answer)
	return err
}

// HandoffResult answers a HandoffAsk through the queue, so it waits out an engine restart.
func (c *Client) HandoffResult(ctx context.Context, answer contract.HandoffResultRequest) error {
	_, err := request[contract.HandoffResultRequest, contract.HandoffResultResponse](ctx, c, contract.MethodHandoffResult, answer)
	return err
}

// request sends one typed call through the queue, so it waits out an engine restart.
func request[Req, Res any](ctx context.Context, c *Client, method contract.Method, req Req) (Res, error) {
	var result Res
	body, err := json.Marshal(req)
	if err != nil {
		return result, err
	}
	data, err := c.call(ctx, method, body)
	if err != nil {
		return result, err
	}
	return result, json.Unmarshal(data, &result)
}

// ComputeAnswer answers a compute call, trying again until the engine takes or refuses it, so it waits out an engine restart.
// It goes beside the queue: no other request waits for it, and the files a prompt shows can be larger than the queue holds.
func (c *Client) ComputeAnswer(ctx context.Context, answer contract.ComputeAnswerRequest) error {
	body, err := json.Marshal(answer)
	if err != nil {
		return err
	}
	var headers map[string]string
	if answer.Tool != nil && answer.Tool.TaskCompleted != "" {
		headers = map[string]string{contract.TaskCompletedHeader: string(answer.Tool.TaskCompleted)}
	}
	_, err = c.postUntilAnsweredHeaders(ctx, contract.MethodComputeAnswer, body, headers)
	return err
}

// postUntilAnswered waits out a broken socket without occupying the outbox.
// An engine refusal is an answer too, even when its code is unavailable.
// Only for requests whose identity the engine checks before doing work.
func (c *Client) postUntilAnswered(ctx context.Context, method contract.Method, body []byte) ([]byte, error) {
	return c.postUntilAnsweredHeaders(ctx, method, body, nil)
}

func (c *Client) postUntilAnsweredHeaders(ctx context.Context, method contract.Method, body []byte, headers map[string]string) ([]byte, error) {
	for delay := (backoff{}); ; {
		data, err := c.postWithHeaders(ctx, method, body, headers)
		var rejected apiError
		if err == nil || errors.As(err, &rejected) || !delay.wait(ctx) {
			return data, err
		}
	}
}

// A dispatch can wait for a model. Leave the outbox free for its own calls.
// A retry rejoins the same provider attempt or collects its settled answer.
func (c *Client) AgentDispatch(ctx context.Context, req contract.AgentDispatchRequest) (contract.AgentDispatchResponse, error) {
	var out contract.AgentDispatchResponse
	body, err := json.Marshal(req)
	if err != nil {
		return out, err
	}
	data, err := c.postUntilAnswered(ctx, contract.MethodAgentDispatch, body)
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(data, &out)
}

func (c *Client) AgentControl(ctx context.Context, req contract.AgentControlRequest) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	// Controls have no receipt. Only a failed dial proves the engine
	// did not already receive this steer or stop.
	for delay := (backoff{}); ; {
		_, err := c.post(ctx, contract.MethodAgentControl, body)
		var op *net.OpError
		if !errors.As(err, &op) || op.Op != "dial" || !delay.wait(ctx) {
			return err
		}
	}
}

func (c *Client) AgentStarted(ctx context.Context, req contract.AgentStartedRequest) error {
	_, err := request[contract.AgentStartedRequest, contract.AgentStartedResponse](ctx, c, contract.MethodAgentStarted, req)
	return err
}

func (c *Client) AgentEnded(ctx context.Context, req contract.AgentEndedRequest) error {
	_, err := request[contract.AgentEndedRequest, contract.AgentEndedResponse](ctx, c, contract.MethodAgentEnded, req)
	return err
}

func (c *Client) AgentPost(ctx context.Context, req contract.AgentPostRequest) error {
	_, err := request[contract.AgentPostRequest, contract.AgentPostResponse](ctx, c, contract.MethodAgentPost, req)
	return err
}

func (c *Client) TranscriptFetch(ctx context.Context, req contract.TranscriptFetchRequest) (contract.TranscriptFetchResponse, error) {
	return request[contract.TranscriptFetchRequest, contract.TranscriptFetchResponse](ctx, c, contract.MethodTranscriptFetch, req)
}

func (c *Client) watchShell(ctx context.Context, jobs *shell.Server, generation uint64, ticker *time.Ticker) {
	defer ticker.Stop()
	reset := true
	for {
		view := jobs.View(reset)
		if len(view) != 0 {
			body, _ := json.Marshal(contract.ShellOutputRequest{Generation: generation, Jobs: view})
			_, err := c.call(ctx, contract.MethodShellOutput, body)
			reset = err != nil
		} else {
			reset = false
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// launchGen is the handoff generation the container was made for, which the engine puts in its environment; 0 when it has none.
func launchGen() int64 {
	gen, _ := strconv.ParseInt(os.Getenv("DYNA_LAUNCH_GEN"), 10, 64)
	return gen
}

func (c *Client) Workflow2NodeStart(ctx context.Context, req contract.Workflow2NodeStartRequest) (contract.Workflow2NodeStartResponse, error) {
	return request[contract.Workflow2NodeStartRequest, contract.Workflow2NodeStartResponse](ctx, c, contract.MethodWorkflow2NodeStart, req)
}

func (c *Client) Workflow2NodeEnd(ctx context.Context, req contract.Workflow2NodeEndRequest) error {
	_, err := request[contract.Workflow2NodeEndRequest, contract.Workflow2NodeEndResponse](ctx, c, contract.MethodWorkflow2NodeEnd, req)
	return err
}

func (c *Client) Workflow2Take(ctx context.Context, req contract.Workflow2TakeRequest) (contract.Workflow2TakeResponse, error) {
	return request[contract.Workflow2TakeRequest, contract.Workflow2TakeResponse](ctx, c, contract.MethodWorkflow2Take, req)
}

func (c *Client) Workflow2ItemEnd(ctx context.Context, req contract.Workflow2ItemEndRequest) error {
	_, err := request[contract.Workflow2ItemEndRequest, contract.Workflow2ItemEndResponse](ctx, c, contract.MethodWorkflow2ItemEnd, req)
	return err
}

func (c *Client) Workflow2List(ctx context.Context, req contract.Workflow2ListRequest) (contract.Workflow2ListResponse, error) {
	return request[contract.Workflow2ListRequest, contract.Workflow2ListResponse](ctx, c, contract.MethodWorkflow2List, req)
}

func (c *Client) Workflow2Post(ctx context.Context, req contract.Workflow2PostRequest) error {
	_, err := request[contract.Workflow2PostRequest, contract.Workflow2PostResponse](ctx, c, contract.MethodWorkflow2Post, req)
	return err
}

func (c *Client) Workflow2StatusLine(ctx context.Context, req contract.Workflow2StatusLineRequest) error {
	_, err := request[contract.Workflow2StatusLineRequest, contract.Workflow2StatusLineResponse](ctx, c, contract.MethodWorkflow2StatusLine, req)
	return err
}

func (c *Client) Workflow2Ended(ctx context.Context, req contract.Workflow2EndedRequest) error {
	_, err := request[contract.Workflow2EndedRequest, contract.Workflow2EndedResponse](ctx, c, contract.MethodWorkflow2Ended, req)
	return err
}
