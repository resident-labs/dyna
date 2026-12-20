// Package visual prepares HTML attachments and previews them in Chromium.
package visual

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

type Result struct {
	PNG           []byte
	ContentHeight int
	Console       []string
}

// Preview renders one page at the requested width, independently of posting.
func Preview(ctx context.Context, doc []byte, width int, theme string) (Result, error) {
	if width < 1 || width > 4096 {
		return Result{}, fmt.Errorf("width must be between 1 and 4096")
	}
	if theme != "dark" && theme != "light" {
		return Result{}, fmt.Errorf("theme must be dark or light")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	b, err := launchBrowser(ctx)
	if err != nil {
		return Result{}, err
	}
	defer b.close(ctx)
	c := b.c
	c.doc = PrepareHTML(doc)
	var target struct{ TargetID string }
	if err = c.call(ctx, "Target.createTarget", params{URL: "about:blank"}, &target); err != nil {
		return Result{}, err
	}
	var attached struct{ SessionID string }
	if err = c.call(ctx, "Target.attachToTarget", params{TargetID: target.TargetID, Flatten: true}, &attached); err != nil {
		return Result{}, err
	}
	c.session = attached.SessionID
	mobile := false
	for _, step := range []struct {
		method string
		p      params
	}{
		{"Page.enable", params{}},
		{"Runtime.enable", params{}},
		{"Fetch.enable", params{}},
		{"Emulation.setEmulatedMedia", params{Features: []mediaFeature{{Name: "prefers-color-scheme", Value: theme}}}},
		{"Emulation.setDeviceMetricsOverride", params{Width: width, Height: 800, DeviceScaleFactor: 1, Mobile: &mobile}},
		{"Page.navigate", params{URL: "https://visual.invalid/#" + theme}},
	} {
		if err := c.call(ctx, step.method, step.p, nil); err != nil {
			return Result{}, err
		}
	}
	for !c.loaded {
		m, err := c.next(ctx)
		if err != nil {
			return Result{}, err
		}
		if err = c.event(m); err != nil {
			return Result{}, err
		}
	}
	var result Result
	if err = c.evaluate(ctx, `(async()=>{await document.fonts.ready;await new Promise(r=>requestAnimationFrame(()=>requestAnimationFrame(r)));return Math.ceil(window.dyna.contentHeight)})()`, &result.ContentHeight); err != nil {
		return Result{}, err
	}
	// Bound Chromium's bitmap allocation even for a page with extreme dimensions.
	height := min(max(1, result.ContentHeight), 16384, 32000000/width)
	var shot struct{ Data []byte }
	if err = c.call(ctx, "Page.captureScreenshot", params{Format: "png", CaptureBeyondViewport: true, Clip: &clip{Width: width, Height: height, Scale: 1}}, &shot); err != nil {
		return Result{}, err
	}
	result.PNG = shot.Data
	result.Console = c.console
	if height < result.ContentHeight {
		result.Console = append(result.Console, fmt.Sprintf("Screenshot cropped to %d px", height))
	}
	return result, nil
}

// browser is one temporary Chromium process.
type browser struct {
	c                       *client
	cmd                     *exec.Cmd
	exited                  chan struct{}
	dir                     string
	readParent, writeParent *os.File
}

// launchBrowser starts Chromium. ctx bounds the browser's whole life.
func launchBrowser(ctx context.Context) (*browser, error) {
	binary, err := exec.LookPath("chromium")
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("no Chromium browser found for preview")
	}
	if err != nil {
		return nil, err
	}
	dir, err := browserTempDir(browserTempBases())
	if err != nil {
		return nil, err
	}
	readChild, writeParent, err := os.Pipe()
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	defer readChild.Close()
	readParent, writeChild, err := os.Pipe()
	if err != nil {
		readChild.Close()
		writeParent.Close()
		os.RemoveAll(dir)
		return nil, err
	}
	defer writeChild.Close()
	args := []string{"--headless", "--remote-debugging-pipe", "--no-first-run", "--no-default-browser-check", "--disable-gpu", "--hide-scrollbars", "--mute-audio", "--disable-background-networking", "--disable-component-update", "--disable-sync", "--disable-extensions", "--disable-features=Translate,MediaRouter", "--user-data-dir=" + filepath.Join(dir, "profile")}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = browserEnv(dir)
	cmd.ExtraFiles = []*os.File{readChild, writeChild}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	stderr := &errorTail{}
	cmd.Stderr = stderr
	b := &browser{cmd: cmd, exited: make(chan struct{}), dir: dir, readParent: readParent, writeParent: writeParent}
	if err := cmd.Start(); err != nil {
		b.release()
		return nil, err
	}
	go func() { _ = cmd.Wait(); close(b.exited) }()
	b.c = &client{input: writeParent, messages: make(chan message, 64), readError: make(chan error, 1), stderr: stderr}
	go b.c.read(ctx, readParent)
	return b, nil
}

// release closes the parent ends of the pipes and removes the profile.
func (b *browser) release() {
	b.readParent.Close()
	b.writeParent.Close()
	os.RemoveAll(b.dir)
}

func (b *browser) close(ctx context.Context) {
	// Closing cleanly lets Chromium reap its renderers before the browser exits.
	if ctx.Err() == nil {
		b.c.session = ""
		_, _ = b.c.send("Browser.close", params{})
		select {
		case <-b.exited:
		case <-time.After(250 * time.Millisecond):
		}
	}
	_ = syscall.Kill(-b.cmd.Process.Pid, syscall.SIGKILL)
	<-b.exited
	b.release()
}
