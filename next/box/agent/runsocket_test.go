package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box/post"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/tools"
	"github.com/resident-labs/dyna/harness/testutil"
)

// The shell can upload a file and post to the parent, but cannot pick a sender or a recipient.
func TestAgentSocketAllowsOnlyPostAndReads(t *testing.T) {
	var read, change contract.Method
	for _, row := range tools.Methods() {
		switch {
		case row.Access == tools.UserAccess && row.Scope == contract.ScopeRead && read == "":
			read = row.Method
		case row.Access == tools.UserAccess && row.Scope != contract.ScopeRead && row.Method != contract.MethodPost && change == "":
			change = row.Method
		}
	}
	ctx := t.Context()
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/files":
			data, err := io.ReadAll(r.Body)
			if err != nil || string(data) != "notes" || r.URL.Query().Get("name") != "notes.md" {
				t.Errorf("upload %s: %s, %v", r.URL, data, err)
			}
			fmt.Fprint(w, `{"name":"notes.md"}`)
			return
		case "/v1/" + string(read):
		case "/v1/" + string(contract.MethodAgentPost):
			var req contract.AgentPostRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID != "first" || req.Text != "halfway" || req.Data != `{"n":1}` || len(req.Attachments) != 1 || req.Attachments[0].Name != "notes.md" {
				t.Errorf("post %+v, %v", req, err)
			}
		default:
			t.Errorf("unexpected call %s", r.URL)
		}
		fmt.Fprint(w, `{}`)
	})
	go client.Run(ctx)
	socket, err := client.agentSocket(ctx, t.TempDir(), "first")
	if err != nil {
		t.Fatal(err)
	}
	cli := NewClient(socket)
	file := filepath.Join(t.TempDir(), "notes.md")
	writeFile(t, file, "notes")
	attachment, err := post.UploadHTTP(ctx, cli.http, "", file)
	if err != nil || attachment.Name != "notes.md" {
		t.Fatalf("upload %+v, %v", attachment, err)
	}
	if _, err := cli.post(ctx, contract.MethodPost, []byte(`{"id":"other","text":"halfway","data":"{\"n\":1}","attachments":[{"name":"notes.md"}]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.post(ctx, read, []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	for _, method := range []contract.Method{contract.MethodPost, change, contract.MethodAgentPost, contract.MethodWorkflow2Post} {
		_, err := cli.post(ctx, method, []byte(`{"text":"hi","mentions":["root"]}`))
		var refused apiError
		if !errors.As(err, &refused) || refused.code != contract.ErrForbidden {
			t.Fatalf("%s: %v", method, err)
		}
	}
}

// Ending one turn unlinks just its socket. A shell left behind cannot post as a later turn.
func TestAgentSocketsFollowTheirTurns(t *testing.T) {
	client := fileClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req contract.AgentPostRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || r.URL.Path != "/v1/"+string(contract.MethodAgentPost) || string(req.ID) != req.Text {
			t.Errorf("%s: %+v, %v", r.URL.Path, req, err)
		}
		fmt.Fprint(w, `{}`)
	})
	go client.Run(t.Context())
	dir := t.TempDir()
	first, cancel := context.WithCancel(t.Context())
	defer cancel()
	a, err := client.agentSocket(first, dir, "one")
	if err != nil {
		t.Fatal(err)
	}
	b, err := client.agentSocket(t.Context(), dir, "two")
	if err != nil || a == b {
		t.Fatalf("sockets %s and %s, %v", a, b, err)
	}
	send := func(path, text string) error {
		_, err := NewClient(path).post(t.Context(), contract.MethodPost, []byte(`{"text":"`+text+`"}`))
		return err
	}
	if err := send(a, "one"); err != nil {
		t.Fatal(err)
	}
	cancel()
	testutil.Eventually(t, 5*time.Second, "first socket gone", func() bool {
		_, err := os.Stat(a)
		return os.IsNotExist(err)
	})
	if err := send(a, "one"); err == nil {
		t.Fatal("a closed turn could still post")
	}
	if err := send(b, "two"); err != nil {
		t.Fatal(err)
	}
}
