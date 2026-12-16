package provider

import (
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SmokeWorker is a loopback fixture for the operator's provider-smoke command.
// Its first native file is a random value that must survive a strict resume.
func SmokeWorker(ctx context.Context, client *http.Client) error {
	home := os.Getenv("HOME")
	sessions := filepath.Join(home, "sessions")
	file := filepath.Join(sessions, "fixture.jsonl")
	if !Resuming(ctx) {
		if err := os.Mkdir(sessions, 0700); err != nil {
			return err
		}
		for path, body := range map[string]string{
			file: rand.Text(),
			filepath.Join(sessions, "conversation.json"): `{"Owner":{"Session":"session","Generation":"first","Harness":"pig","Provider":"openai","Model":"fixture"},"File":"fixture.jsonl"}`,
			filepath.Join(home, "handoff-gen"):           `{"gen":"first","status":"accepted","bound":true}`,
		} {
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				return err
			}
		}
	}
	native, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	identity := string(native) + " " + home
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
