package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/resident-labs/dyna/contract"
)

// runningSum hashes the binary this process runs, which stays readable after a deploy replaces the file. The engine compares it
// with its own. A container's environment could not carry it: a stopped box starts again with the environment it was made with.
func runningSum() (string, error) {
	file, err := os.Open("/proc/self/exe")
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// Channel reads typed messages and reconnects after a broken socket. Each connection reports binary, which is how an engine
// that restarted learns it, since a running box does not say hello again.
func (c *Client) Channel(ctx context.Context, binary string, handle func(contract.BoxMessage) error, connected func(bool)) error {
	var delay backoff
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://dyna/v1/box/channel?binary="+url.QueryEscape(binary), nil)
		if err != nil {
			return err
		}
		if c.codemode || c.computeReady != nil {
			req.Header.Set(contract.CodemodeHeader, "on")
		}
		if c.computeReady != nil {
			req.Header.Set(contract.AgentCodemodeHeader, "on")
			if err := c.computeReady(); err != nil {
				req.Header.Set(contract.ComputeFailureHeader, url.QueryEscape(err.Error()))
				req.Header.Set(contract.ComputeWorkspaceHeader, c.workspace)
			} else {
				req.Header.Set(contract.ComputeReadyHeader, contract.ComputeReadyValue)
			}
		}
		resp, err := c.http.Do(req)
		if err == nil {
			if resp.StatusCode != http.StatusOK {
				defer resp.Body.Close()
				return refusal("box channel", resp)
			}
			if c.channelOpened != nil {
				if err := c.channelOpened(resp.Header); err != nil {
					resp.Body.Close()
					return err
				}
			}
			delay = backoff{}
			connected(true)
			if err := c.readChannel(ctx, resp, handle); err != nil {
				return err
			}
			connected(false)
		}
		if !delay.wait(ctx) {
			return ctx.Err()
		}
	}
}

func (c *Client) readChannel(ctx context.Context, resp *http.Response, handle func(contract.BoxMessage) error) error {
	defer resp.Body.Close()
	if key := resp.Header.Get(contract.ComputeRecoveryHeader); key != "" && c.computeReady != nil {
		probe, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			for {
				select {
				case <-probe.Done():
					return
				case <-tick.C:
					if c.computeReady() != nil {
						continue
					}
					_, err := c.postWithHeaders(probe, "box/channel/ready", nil, map[string]string{contract.ComputeRecoveryHeader: key})
					var refused apiError
					if err == nil || errors.As(err, &refused) {
						return
					}
				}
			}
		}()
	}
	// HTTP/2 stream resets aren't net.Errors. Distinguish an interrupted
	// body from a malformed message at the read boundary instead.
	decoder := json.NewDecoder(readerFunc(func(p []byte) (int, error) {
		n, err := resp.Body.Read(p)
		if err != nil && err != io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return n, err
	}))
	for {
		var msg contract.BoxMessage
		if err := decoder.Decode(&msg); errors.Is(err, contract.ErrUnknownBoxMessage) {
			log.Printf("box channel: %v; skipped", err)
			continue
		} else if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				return err
			}
			break
		}
		if err := handle(msg); err != nil {
			if errors.Is(err, errTurnSettling) {
				break
			}
			return err
		}
	}
	return nil
}
