package engine

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/api"
	"github.com/resident-labs/dyna/engine/model"
)

func (r *gateRig) idleActivation(ctx context.Context, account contract.AccountID) (contract.AccountsActivateResponse, *contract.Error) {
	return r.actions.AccountsActivate(ctx, owner, contract.AccountsActivateRequest{Account: account, Confirm: true, WhenIdle: true})
}

// Reach the quiet hint, then race the final check while dispatch is deferred.
func (r *gateRig) atIdleHint(fn func()) {
	list := r.actions.credentials
	reads := 0
	r.actions.credentials = func(ctx context.Context) ([]model.Credential, error) {
		reads++
		if reads == 3 {
			fn()
		}
		return list(ctx)
	}
}

func TestIdleActivationReleasesPendingInput(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprint("held=", held), func(t *testing.T) {
			profiles := gateProfiles
			if held {
				profiles = strings.Replace(profiles, "claude-opus", "unlisted", 2)
			}
			r := newGateRig(t, profiles)
			s := r.actions.service
			r.runtimes.failStart = held
			wakeSession(t, s, r.ctx, "r", "s1")
			kicked := make(chan struct{}, 1)
			r.st.SetWake(func(ids []contract.SessionID, _ []contract.Event) {
				if slices.Contains(ids, "s1") {
					select {
					case kicked <- struct{}{}:
					default:
					}
				}
			})
			dispatch := func() contract.TurnID {
				event, err := s.engineEvent("r", contract.TurnStarted{})
				if err != nil {
					t.Fatal(err)
				}
				d, err := s.dispatchConversation(r.ctx, "s1", "turn", event, false, false, "")
				if err != nil {
					t.Fatal(err)
				}
				return d.Turn
			}
			r.atIdleHint(func() {
				if dispatch() != "" {
					t.Fatal("new affected turn escaped")
				}
				if !held {
					// The hint saw no agent; the writer must catch one starting now.
					sqlExec(t, r.st, `INSERT INTO agents(id,session,turn,name,state,started_at) VALUES('agent','s3','','worker','running',0)`)
				}
			})
			out, p := r.idleActivation(r.ctx, "a")
			if p == nil {
				t.Fatal("unexpected success")
			}
			if held {
				if out.Activation == nil || out.Activation.State != contract.ProviderHeld || strings.Contains(p.Message, "not started") {
					t.Fatalf("wanted durable hold: %+v %v", out, p)
				}
			} else if !strings.Contains(p.Message, "activation not started: idle wait timed out") || len(r.runtimes.calls) != 0 {
				t.Fatal(p)
			}
			select {
			case <-kicked:
			default:
				t.Fatal("no release wake")
			}
			if dispatch() != "" {
				t.Fatal("pending input escaped onto a legacy box after release")
			}
		})
	}
}

func TestIdleActivationOwnerDisconnectOrShutdown(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprint("shutdown=", shutdown), func(t *testing.T) {
			r := newGateRig(t, gateProfiles)
			r.actions.switchWait = 10 * time.Second
			engine, stop := context.WithCancel(t.Context())
			defer stop()
			r.actions.service.runtime.ctx = engine
			service := newBoxService(r.actions.service)
			service.AccountActions = r.actions
			// Keep owner.sock below the Unix path limit even under CI’s long TMPDIR.
			dir, err := os.MkdirTemp("", "idle-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			sockets := api.NewSockets(api.New(service, nil), dir, uint32(os.Getuid()), nil)
			if err := sockets.OpenOwner(); err != nil {
				t.Fatal(err)
			}
			defer sockets.Close()
			conn, err := net.Dial("unix", filepath.Join(dir, "owner.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			wakeSession(t, r.actions.service, r.ctx, "r", "s1")
			woke := make(chan struct{}, 1)
			r.st.SetWake(func(ids []contract.SessionID, _ []contract.Event) {
				if slices.Contains(ids, "s1") {
					select {
					case woke <- struct{}{}:
					default:
					}
				}
			})
			flight := make(chan func(), 1)
			r.atIdleHint(func() {
				_, done, err := r.actions.countIDs(r.ctx, []string{"pa"})
				if err != nil {
					t.Error(err)
					return
				}
				flight <- done
			})
			body := `{"account":"a","confirm":true,"whenIdle":true}`
			if _, err := fmt.Fprintf(conn, "POST /v1/accounts.activate HTTP/1.1\r\nHost: dyna\r\nContent-Length: %d\r\n\r\n%s", len(body), body); err != nil {
				t.Fatal(err)
			}
			select {
			case done := <-flight:
				if shutdown {
					stop()
					done()
				} else {
					conn.Close()
					defer done()
				}
			case <-time.After(3 * time.Second):
				t.Fatal("wait never reached final preflight")
			}
			select {
			case <-woke:
			case <-time.After(3 * time.Second):
				t.Fatal("wait survived disconnect or shutdown")
			}
			if snap, err := r.st.ProviderActivations(r.ctx); err != nil || snap.Revision != 0 {
				t.Fatalf("late Begin: %+v %v", snap, err)
			}
		})
	}
}

func TestIdleActivationOnlyFirstPiG(t *testing.T) {
	r, id, _ := newAgyGateRig(t)
	if _, p := r.idleActivation(r.ctx, id); p == nil || p.Code != contract.ErrInvalid {
		t.Fatal(p)
	}
	if _, p := r.actions.AccountsActivate(r.ctx, owner, contract.AccountsActivateRequest{Account: "a", WhenIdle: true}); p == nil || p.Code != contract.ErrInvalid {
		t.Fatal(p)
	}
	if _, p := r.actions.AccountsActivate(r.ctx, contract.Principal{Kind: contract.PrincipalSession}, contract.AccountsActivateRequest{Account: "a", WhenIdle: true, Confirm: true}); p == nil || p.Code != contract.ErrForbidden {
		t.Fatal(p)
	}
	r.atIdleHint(func() {
		if _, p := r.activate("b"); p != nil {
			t.Fatal(p)
		}
	})
	if _, p := r.idleActivation(r.ctx, "a"); p == nil || p.Code != contract.ErrConflict {
		t.Fatal(p)
	}
	if _, p := r.idleActivation(r.ctx, "a"); p == nil || p.Code != contract.ErrConflict {
		t.Fatal(p)
	}
	if !slices.Equal(r.runtimes.calls, []string{"start b"}) {
		t.Fatal(r.runtimes.calls)
	}
}

func TestIdleActivationCommitsBeforeDisconnect(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.runtimes.probe = func(string) { cancel() }
	out, p := r.idleActivation(ctx, "a")
	if p != nil || out.Activation == nil || out.Activation.State != contract.ProviderActive {
		t.Fatalf("lost durable switch: %+v %v", out, p)
	}
}

func TestIdleActivationRejectsChangedRoutes(t *testing.T) {
	for _, change := range []string{"catalog", "binding", "sign-out"} {
		t.Run(change, func(t *testing.T) {
			r := newGateRig(t, gateProfiles)
			list := r.actions.credentials
			reads := 0
			r.actions.credentials = func(ctx context.Context) ([]model.Credential, error) {
				reads++
				credentials, err := list(ctx)
				if reads >= 3 {
					switch change {
					case "catalog":
						credentials[0].Models = append(credentials[0].Models, "new-model")
					case "binding":
						if reads == 4 {
							sqlExec(t, r.st, `UPDATE accounts SET provider='another' WHERE id='a'`)
						}
					case "sign-out":
						credentials = credentials[1:]
					}
				}
				return credentials, err
			}
			if _, p := r.idleActivation(r.ctx, "a"); p == nil || !strings.Contains(p.Message, "activation not started") {
				t.Fatal(p)
			}
			if snap, err := r.st.ProviderActivations(r.ctx); err != nil || snap.Revision != 0 {
				t.Fatalf("unexpected Begin: %+v %v", snap, err)
			}
		})
	}
}

func TestIdleActivationRetriesAfterRacingGrant(t *testing.T) {
	r := newGateRig(t, gateProfiles)
	r.actions.switchWait = 3 * time.Second
	var settled <-chan struct{}
	r.atIdleHint(func() {
		ctx, done, err := r.actions.countIDs(r.ctx, []string{"pa"})
		if err != nil {
			t.Fatal(err)
		}
		end := make(chan struct{})
		settled = end
		go func() {
			select {
			case <-ctx.Done():
				t.Error("flight canceled instead of allowed to finish")
			case <-time.After(50 * time.Millisecond):
			}
			close(end)
			done()
		}()
	})
	r.runtimes.probe = func(string) {
		select {
		case <-settled:
		default:
			t.Fatal("started before flight settled")
		}
	}
	if _, p := r.idleActivation(r.ctx, "a"); p != nil {
		t.Fatal(p)
	}
}
