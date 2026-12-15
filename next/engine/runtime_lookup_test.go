package engine

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/contract/private"
	"github.com/resident-labs/dyna/engine/providerhost"
)

// Only the initial lookup runs through the supervisor. A strict resume after
// a failed lookup would find no worker and orphan the untouched input.
type firstLookupWorker struct {
	fixtureRuntime
	attempts  atomic.Int64
	cancel    context.CancelFunc
	afterExec bool
}

func (f *firstLookupWorker) Serve(ctx context.Context, a private.Activation, id contract.SessionID, g string, h http.Handler) error {
	if f.attempts.Add(1) == 1 {
		if f.cancel != nil {
			f.cancel()
		}
		if f.afterExec {
			return providerhost.ErrDisconnected
		}
		return (&providerhost.Supervisor{}).Serve(ctx, a, id, g, h)
	}
	return f.fixtureRuntime.Serve(ctx, a, id, g, h)
}

func TestFirstTurnRecoversTransientInspect(t *testing.T) {
	for _, afterExec := range []bool{false, true} {
		name := "lookup"
		if afterExec {
			name = "exec-eof"
		}
		t.Run(name, func(t *testing.T) {
			s, room, _, owner := agySetup(t)
			s.now = time.Now
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			sid := startOn(t, s, room, "split", "other", "host")
			readySession(t, s, sid)
			caller := boxCaller(sid)
			activateTestModel(t, s)
			if hello, p := s.BoxHello(ctx, caller, contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}); p != nil || !hello.ComputeOnly {
				t.Fatalf("compute: %+v %v", hello, p)
			}
			host := &firstLookupWorker{afterExec: afterExec, fixtureRuntime: fixtureRuntime{messages: make(chan contract.BoxMessage), disconnect: make(chan struct{})}}
			s.SetRuntime(ctx, ctx, host, func(_ private.Conversation, m <-chan contract.BoxMessage, lost func()) http.Handler {
				return fixtureStream{messages: m, lost: lost}
			})
			compute, p := testChannel(t, s, ctx, caller)
			if p != nil {
				t.Fatal(p)
			}
			box := newComputeBox(t, s, sid, "compute")
			box.serve(ctx, compute)
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "podman"), []byte(`#!/bin/sh
[ "$1 $2" = "container exists" ] || exit 1
exit 125
`), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			if _, p := s.Post(ctx, owner, contract.PostRequest{Room: room, Text: "new work", Mentions: []string{"split"}}); p != nil {
				t.Fatal(p)
			}
			select {
			case msg := <-host.messages:
				next := msg.Body.(contract.TurnStart)
				if len(next.Inputs) != 1 || !strings.Contains(next.Inputs[0].Text, "new work") {
					t.Fatal(next.Inputs)
				}
				if afterExec {
					if host.resume.Load() != 1 || host.attempts.Load() != 1 {
						t.Fatal("recreated a possibly admitted worker")
					}
				} else if host.resume.Load() != 0 || host.attempts.Load() != 2 {
					t.Fatal("resumed a worker that could not exist")
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestCanceledFirstLinkRestoresOnlyUnopenedClaim(t *testing.T) {
	for _, afterExec := range []bool{false, true} {
		r := newGateRig(t, gateProfiles)
		s, ctx := r.actions.service, r.ctx
		if _, p := r.activate("a"); p != nil {
			t.Fatal(p)
		}
		if err := r.st.NoteBoxHello(ctx, "b1", contract.BoxHelloRequest{ComputeOnly: true, Workspace: "compute", Conversations: true}, ""); err != nil {
			t.Fatal(err)
		}
		r.postForDispatch("first")
		start, err := s.engineEvent("r", contract.TurnStarted{})
		if err != nil {
			t.Fatal(err)
		}
		d, err := s.dispatchConversation(contract.WithComputeCoreReady(ctx, true), "s1", "new", start, false, false, "")
		if err != nil {
			t.Fatal(err)
		}
		link, cancel := context.WithCancel(ctx)
		s.runtime.host = &firstLookupWorker{afterExec: afterExec, cancel: cancel}
		s.runtime.handler = func(private.Conversation, <-chan contract.BoxMessage, func()) http.Handler {
			return http.NotFoundHandler()
		}
		target := s.runtimeTarget(r.sessions["s1"], "", d.Conversation)
		err = target.serve(link, nil, new(runtimeAdmission))
		cancel()
		if err != context.Canceled {
			t.Fatal(err)
		}
		claim, err := r.st.ClaimWorker(ctx, target.binding, d.Turn)
		wantFresh := !afterExec
		if err != nil || claim.Fresh != wantFresh || (claim.Pending != "") != wantFresh {
			t.Fatalf("after exec=%v claim=%+v err=%v", afterExec, claim, err)
		}
	}
}
