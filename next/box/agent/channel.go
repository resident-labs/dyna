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
		if c.computeReady != nil {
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
			delay = backoff{}
			connected(true)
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
				if err = decoder.Decode(&msg); errors.Is(err, contract.ErrUnknownBoxMessage) {
					log.Printf("box channel: %v; skipped", err)
					continue
				} else if err != nil {
					if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
						resp.Body.Close()
						return err
					}
					break
				}
				if err = handle(msg); err != nil {
					if errors.Is(err, errTurnSettling) {
						break
					}
					resp.Body.Close()
					return err
				}
			}
			resp.Body.Close()
			connected(false)
		}
		if !delay.wait(ctx) {
			return ctx.Err()
		}
	}
}
