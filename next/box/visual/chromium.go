// Package visual prepares HTML attachments and optionally previews them in Chromium.
package visual

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type Result struct {
	PNG           []byte
	ContentHeight int
	Console       []string
}

// Preview uses one fresh, headless page. Chromium talks over inherited file
// descriptors so neither the document nor DevTools needs a listening port.
func Preview(ctx context.Context, doc []byte, width int, theme string) (Result, error) {
	if width < 1 || width > 4096 {
		return Result{}, errors.New("width must be between 1 and 4096")
	}
	if theme != "dark" && theme != "light" {
		return Result{}, errors.New("theme must be dark or light")
	}
	binary, err := exec.LookPath("chromium")
	if err != nil {
		return Result{}, fmt.Errorf("Chromium preview unavailable: %w", err)
	}
	dir, err := browserTempDir(browserTempBases())
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	input, send, err := os.Pipe()
	if err != nil {
		return Result{}, err
	}
	defer send.Close()
	receive, output, err := os.Pipe()
	if err != nil {
		input.Close()
		return Result{}, err
	}
	defer receive.Close()
	cmd := exec.CommandContext(ctx, binary, "--headless", "--remote-debugging-pipe", "--no-first-run", "--hide-scrollbars", "--mute-audio", "--disable-background-networking", "--user-data-dir="+filepath.Join(dir, "profile"))
	cmd.Env = browserEnv(dir)
	cmd.ExtraFiles = []*os.File{input, output}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	err = cmd.Start()
	input.Close()
	output.Close()
	if err != nil {
		return Result{}, err
	}
	defer func() {
		// Give the browser a chance to reap its renderers before the deadline.
		_, _ = send.WriteString(`{"id":100,"method":"Browser.close"}` + "\x00")
		timer := time.AfterFunc(500*time.Millisecond, cancel)
		defer timer.Stop()
		_ = cmd.Wait()
	}()
	result, err := capture(bufio.NewReader(receive), send, doc, width, theme)
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	return result, err
}

// Only these DevTools events and return fields participate in one capture.
type response struct {
	ID     int
	Method string
	Error  *struct{ Message string }
	Result struct {
		TargetID, SessionID string
		Result              struct{ Value int }
		ExceptionDetails    json.RawMessage
		Data                []byte
	}
	Params struct {
		RequestID, Type string
		Args            []struct {
			Value       json.RawMessage
			Description string
		}
		ExceptionDetails struct {
			Text      string
			Exception struct{ Description string }
		}
	}
}

// Send a single command at a time, collecting page events between replies.
// Intercept only the synthetic top-level document. CDNs load normally.
func capture(reader *bufio.Reader, writer *os.File, doc []byte, width int, theme string) (Result, error) {
	var result Result
	var session string
	var id int
	var loaded, served bool
	type fields map[string]any
	send := func(method string, params fields) error {
		id++
		data, err := json.Marshal(fields{"id": id, "sessionId": session, "method": method, "params": params})
		if err != nil {
			return err
		}
		_, err = writer.Write(append(data, 0))
		return err
	}
	call := func(method string, params fields) (response, error) {
		if err := send(method, params); err != nil {
			return response{}, err
		}
		requested := id
		for {
			data, err := reader.ReadBytes(0)
			if err != nil {
				return response{}, fmt.Errorf("Chromium %s: %w", method, err)
			}
			var m response
			if err := json.Unmarshal(data[:len(data)-1], &m); err != nil {
				return m, err
			}
			if m.Error != nil {
				return m, fmt.Errorf("Chromium %s: %s", method, m.Error.Message)
			}
			switch m.Method {
			case "Fetch.requestPaused":
				served = true
				err = send("Fetch.fulfillRequest", fields{"requestId": m.Params.RequestID, "responseCode": 200, "responseHeaders": []fields{{"name": "Content-Type", "value": "text/html; charset=utf-8"}, {"name": "Content-Security-Policy", "value": CSP}}, "body": PrepareHTML(doc)})
				if err != nil {
					return m, err
				}
			case "Page.loadEventFired":
				loaded = served
			case "Runtime.consoleAPICalled":
				var parts []string
				for _, a := range m.Params.Args {
					text := a.Description
					if a.Value != nil && json.Unmarshal(a.Value, &text) != nil {
						text = string(a.Value)
					}
					parts = append(parts, text)
				}
				result.Console = append(result.Console, m.Params.Type+": "+strings.Join(parts, " "))
			case "Runtime.exceptionThrown":
				detail := m.Params.ExceptionDetails
				text := detail.Exception.Description
				if text == "" {
					text = detail.Text
				}
				result.Console = append(result.Console, "exception: "+text)
			}
			if method == "Page.navigate" && loaded || method != "Page.navigate" && m.ID == requested {
				return m, nil
			}
		}
	}
	target, err := call("Target.createTarget", fields{"url": "about:blank"})
	if err != nil {
		return result, err
	}
	attached, err := call("Target.attachToTarget", fields{"targetId": target.Result.TargetID, "flatten": true})
	if err != nil {
		return result, err
	}
	session = attached.Result.SessionID
	const url = "https://visual.invalid/"
	for _, step := range []struct {
		method string
		params fields
	}{
		{"Page.enable", fields{}}, {"Runtime.enable", fields{}},
		{"Fetch.enable", fields{"patterns": []fields{{"urlPattern": url, "resourceType": "Document"}}}},
		{"Emulation.setEmulatedMedia", fields{"features": []fields{{"name": "prefers-color-scheme", "value": theme}}}},
		{"Emulation.setDeviceMetricsOverride", fields{"width": width, "height": 800, "deviceScaleFactor": 1, "mobile": false}},
		{"Page.navigate", fields{"url": url + "#" + theme}},
	} {
		if _, err := call(step.method, step.params); err != nil {
			return result, err
		}
	}
	measured, err := call("Runtime.evaluate", fields{"expression": `(async()=>{await document.fonts.ready;await new Promise(r=>requestAnimationFrame(()=>requestAnimationFrame(r)));return window.dyna.contentHeight})()`, "awaitPromise": true, "returnByValue": true})
	if err != nil {
		return result, err
	}
	if measured.Result.ExceptionDetails != nil {
		return result, fmt.Errorf("measure visual: %s", measured.Result.ExceptionDetails)
	}
	result.ContentHeight = measured.Result.Result.Value
	// Bound bitmap allocation for very long documents.
	height := min(max(1, result.ContentHeight), 16384, 32000000/width)
	shot, err := call("Page.captureScreenshot", fields{"format": "png", "captureBeyondViewport": true, "clip": fields{"x": 0, "y": 0, "width": width, "height": height, "scale": 1}})
	if err != nil {
		return result, err
	}
	result.PNG = shot.Result.Data
	if height < result.ContentHeight {
		result.Console = append(result.Console, fmt.Sprintf("Screenshot cropped to %d px", height))
	}
	return result, nil
}
