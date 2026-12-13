package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// SmokeWorker is a loopback fixture for the operator's provider-smoke command.
// Its only operation identifies this process to the host on the supplied link.
func SmokeWorker(ctx context.Context, client *http.Client) error {
	identity := fmt.Sprintf("%d %s", os.Getpid(), os.Getenv("HOME"))
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dyna/fixture", strings.NewReader(identity))
		if err != nil {
			return err
		}
		response, err := client.Do(req)
		if err == nil {
			io.Copy(io.Discard, response.Body)
			response.Body.Close()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(100 * time.Millisecond):
		}
	}
}
