package visual

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
)

// DevTools responses have different result shapes by method. The output target
// must therefore accept the concrete pointer passed by each caller.
type command struct {
	ID        int    `json:"id"`
	Method    string `json:"method"`
	Params    params `json:"params"`
	SessionID string `json:"sessionId"`
}
type header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}
type clip struct {
	X      int     `json:"x"`
	Y      int     `json:"y"`
	Width  int     `json:"width"`
	Height int     `json:"height"`
	Scale  float64 `json:"scale"`
}
type mediaFeature struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}
type params struct {
	URL                   string         `json:"url,omitempty"`
	TargetID              string         `json:"targetId,omitempty"`
	Flatten               bool           `json:"flatten,omitempty"`
	Width                 int            `json:"width,omitempty"`
	Height                int            `json:"height,omitempty"`
	DeviceScaleFactor     int            `json:"deviceScaleFactor,omitempty"`
	Mobile                *bool          `json:"mobile,omitempty"`
	RequestID             string         `json:"requestId,omitempty"`
	ResponseCode          int            `json:"responseCode,omitempty"`
	ResponseHeaders       []header       `json:"responseHeaders,omitempty"`
	Body                  string         `json:"body,omitempty"`
	Expression            string         `json:"expression,omitempty"`
	ReturnByValue         bool           `json:"returnByValue,omitempty"`
	AwaitPromise          bool           `json:"awaitPromise,omitempty"`
	Format                string         `json:"format,omitempty"`
	CaptureBeyondViewport bool           `json:"captureBeyondViewport,omitempty"`
	Clip                  *clip          `json:"clip,omitempty"`
	Features              []mediaFeature `json:"features,omitempty"`
}

type message struct {
	ID        int                       `json:"id"`
	SessionID string                    `json:"sessionId"`
	Method    string                    `json:"method"`
	Params    json.RawMessage           `json:"params"`
	Result    json.RawMessage           `json:"result"`
	Error     *struct{ Message string } `json:"error"`
}
type client struct {
	input          *os.File
	messages       chan message
	readError      chan error
	stderr         *errorTail
	id             int
	session        string
	doc            []byte
	loaded         bool
	documentServed bool
	console        []string
}

func (c *client) read(ctx context.Context, input *os.File) {
	r := bufio.NewReader(input)
	for {
		b, err := r.ReadBytes(0)
		if err != nil {
			c.readError <- c.startError(err)
			return
		}
		var m message
		if err = json.Unmarshal(b[:len(b)-1], &m); err != nil {
			c.readError <- c.startError(err)
			return
		}
		select {
		case c.messages <- m:
		case <-ctx.Done():
			return
		}
	}
}
func (c *client) send(method string, p params) (int, error) {
	c.id++
	b, err := json.Marshal(command{ID: c.id, Method: method, Params: p, SessionID: c.session})
	if err != nil {
		return 0, err
	}
	_, err = c.input.Write(append(b, 0))
	return c.id, err
}

// startError adds the last line Chromium wrote to stderr, so a browser that
// exits at start names its own cause instead of only reporting EOF.
func (c *client) startError(err error) error {
	if tail := c.stderr.last(); tail != "" {
		return fmt.Errorf("%w: %s", err, tail)
	}
	return err
}

// errorTail keeps the end of what Chromium wrote to stderr.
type errorTail struct {
	mu   sync.Mutex
	text string
}

// Write keeps the last 8 KiB, so a chatty browser cannot grow the buffer.
func (t *errorTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.text += string(p)
	if len(t.text) > 8<<10 {
		t.text = t.text[len(t.text)-(8<<10):]
	}
	return len(p), nil
}

// last returns the last non-empty line written.
func (t *errorTail) last() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := strings.Split(t.text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(lines[i]); s != "" {
			return s
		}
	}
	return ""
}

func (c *client) next(ctx context.Context) (message, error) {
	select {
	case m := <-c.messages:
		return m, nil
	case err := <-c.readError:
		return message{}, err
	case <-ctx.Done():
		return message{}, ctx.Err()
	}
}

// out is a pointer to a method-specific result; DevTools methods return
// different JSON shapes, so json.Unmarshal needs a generic destination.
func (c *client) call(ctx context.Context, method string, p params, out any) error {
	id, err := c.send(method, p)
	if err != nil {
		return err
	}
	for {
		m, err := c.next(ctx)
		if err != nil {
			return err
		}
		if m.ID == id {
			if m.Error != nil {
				return fmt.Errorf("%s: %s", method, m.Error.Message)
			}
			if out != nil {
				return json.Unmarshal(m.Result, out)
			}
			return nil
		}
		if m.Method != "" {
			if err := c.event(m); err != nil {
				return err
			}
		}
	}
}
func (c *client) event(m message) error {
	if m.SessionID != "" && m.SessionID != c.session {
		return nil
	}
	switch m.Method {
	case "Page.loadEventFired":
		c.loaded = c.documentServed
	case "Fetch.requestPaused":
		var p struct {
			RequestID    string
			ResourceType string
			Request      struct{ URL string }
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return err
		}
		if p.Request.URL == "https://visual.invalid/" && p.ResourceType == "Document" && !c.documentServed {
			c.documentServed = true
			_, err := c.send("Fetch.fulfillRequest", params{RequestID: p.RequestID, ResponseCode: 200, ResponseHeaders: []header{{"Content-Type", "text/html; charset=utf-8"}, {"Content-Security-Policy", CSP}}, Body: base64.StdEncoding.EncodeToString(c.doc)})
			return err
		}
		_, err := c.send("Fetch.continueRequest", params{RequestID: p.RequestID})
		return err
	case "Runtime.consoleAPICalled":
		var p struct {
			Type string
			Args []struct {
				Value       json.RawMessage
				Description string
			}
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return err
		}

		var parts []string
		for _, a := range p.Args {
			if a.Value != nil {
				var value string
				if json.Unmarshal(a.Value, &value) != nil {
					value = string(a.Value)
				}
				parts = append(parts, value)
			} else {
				parts = append(parts, a.Description)
			}
		}
		c.console = append(c.console, p.Type+": "+strings.Join(parts, " "))
	case "Runtime.exceptionThrown":
		var p struct {
			ExceptionDetails struct {
				Text      string
				Exception struct{ Description string }
			}
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return err
		}
		s := p.ExceptionDetails.Exception.Description
		if s == "" {
			s = p.ExceptionDetails.Text
		}
		c.console = append(c.console, "exception: "+s)
	}
	return nil
}

// out is a pointer to a script-specific value; scripts return different JSON
// shapes, so json.Unmarshal needs a generic destination.
func (c *client) evaluate(ctx context.Context, script string, out any) error {
	var r struct {
		Result           struct{ Value json.RawMessage }
		ExceptionDetails json.RawMessage
	}
	if err := c.call(ctx, "Runtime.evaluate", params{Expression: script, ReturnByValue: true, AwaitPromise: true}, &r); err != nil {
		return err
	}
	if len(r.ExceptionDetails) > 0 {
		return fmt.Errorf("evaluation failed: %s", r.ExceptionDetails)
	}
	return json.Unmarshal(r.Result.Value, out)
}
