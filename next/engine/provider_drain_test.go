package engine

import (
	"encoding/json"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// A session with a live Claude turn and a z.ai agent, beside another session's
// z.ai turn. The workflow declares Gemini too, so its parent appears in the
// Antigravity activation preview.
func mixedWorkflow(t *testing.T, r *gateRig) {
	t.Helper()
	sqlExec(t, r.st, `DELETE FROM accounts WHERE id='o'`) // unambiguous glm route
	for _, account := range []contract.AccountID{"a", "z"} {
		if _, p := r.activate(account); p != nil {
			t.Fatal(p)
		}
	}
	if err := r.st.NoteBoxHello(r.ctx, "b1", contract.BoxHelloRequest{ComputeOnly: true, Workspace: "ws", Conversations: true}, ""); err != nil {
		t.Fatal(err)
	}
	r.postForDispatch("initial")
	if d := r.dispatchRefresh("s1", "t", false, ""); d.Turn != "t" || d.Conversation.Activation.Provider != contract.ProviderAnthropic {
		t.Fatal(d)
	}
	a := r.runtimes.names[contract.ProviderZAI]
	raw, err := json.Marshal(store.ConversationBinding{Harness: contract.HarnessPig, Activation: a})
	if err != nil {
		t.Fatal(err)
	}
	sqlExec(t, r.st, `INSERT INTO wf_runs(id,room,session,name,description,script,version,args,profiles,inbox,state,started_at) VALUES('w','r','s1','mixed','','',1,'{}','["gem","glm"]',0,'running',1)`)
	sqlExec(t, r.st, `INSERT INTO agents(id,session,turn,name,state,started_at,run,node) VALUES('agent','s1','','worker','running',1,'w','n')`)
	sqlExec(t, r.st, `INSERT INTO agent_conversations(session,name,agent,generation,binding,workspace,provider) VALUES('s1','worker','agent','gen',?,'ws',?)`, raw, a.Provider)
	sqlExec(t, r.st, `INSERT INTO turns(id,session,started_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,started_seq) VALUES('other','s3',1,'','',0,0,0,0,0)`)
	sqlExec(t, r.st, `INSERT INTO session_conversations(session,turn,generation,binding,recovery,workspace) VALUES('s3','other','other',?,'','ws')`, raw)
}

func TestSwitchIgnoresOtherProvidersInMixedWorkflow(t *testing.T) {
	for _, mode := range []string{"manual", "quota"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, id, binary, now := agyQuotaRig(t)
				mixedWorkflow(t, r)
				const target = "agy_other"
				if mode == "quota" {
					writeFile(t, binary+".source.spent", "")
					sqlExec(t, r.st, `INSERT INTO agy_limits(account,until,denied_at) VALUES(?,?,?)`, id, now.Add(time.Hour).UnixMilli(), now.UnixMilli())
				}
				start := time.Now()
				if mode == "manual" {
					out, p := r.activate(target)
					if p != nil || !slices.ContainsFunc(out.Sessions, func(s contract.ActivationSession) bool {
						return s.Session == "s1" && slices.Contains(s.Workflows, "gem")
					}) {
						t.Fatal(out.Sessions, p)
					}
				} else if err := r.actions.checkQuota(r.ctx); err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed != 0 || r.agyRow().Account != target {
					t.Fatalf("switch took %s with no source work: %v", elapsed, r.runtimes.calls)
				}
			})
		})
	}
}

// Only the source's own turn, or one whose route is unknown, holds the switch.
// Other providers' turns and agents run on after it ends.
func TestSwitchDrainsOnlyBoundWork(t *testing.T) {
	for name, holder := range map[string]contract.TurnID{"source": "t", "unknown": "legacy"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _, _, _ := agyQuotaRig(t)
				mixedWorkflow(t, r)
				// The parent changed profile after dispatch. No session in the
				// preview can tell us this turn still needs Claude.
				sqlExec(t, r.st, `UPDATE sessions SET profile='glm' WHERE id='s1'`)
				if holder == "legacy" {
					// A pre-cutover PiG turn in another room could use any proxy account.
					sqlExec(t, r.st, `UPDATE turns SET ended_at=1 WHERE id='t'`)
					sqlExec(t, r.st, `INSERT INTO turns(id,session,started_at,outcome,model,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,started_seq) VALUES('legacy','s2',1,'','',0,0,0,0,0)`)
					sqlExec(t, r.st, `INSERT INTO session_conversations(session,turn,generation,binding,recovery,workspace) VALUES('s2','legacy','',?,'','')`,
						`{"Harness":"pig","Activation":{"Provider":"","Account":"","Generation":0}}`)
				}
				start := time.Now()
				done := make(chan *contract.Error, 1)
				go func() { _, p := r.activate("b"); done <- p }()
				synctest.Wait()
				if len(done) != 0 || slices.Contains(r.runtimes.calls, "stop a") {
					t.Fatal("stopped Claude under a running turn", r.runtimes.calls)
				}
				sqlExec(t, r.st, `UPDATE turns SET ended_at=1 WHERE id=?`, holder)
				if p := <-done; p != nil || time.Since(start) != r.actions.switchPoll {
					t.Fatal("z.ai work extended the drain", time.Since(start), p)
				}
				if n, err := r.st.ProviderWork(r.ctx, contract.ProviderZAI); err != nil || n != 2 {
					t.Fatal("lost the z.ai work", n, err)
				}
			})
		})
	}
}

func TestProviderWorkKeepsUnknownDispatches(t *testing.T) {
	r, _, _, _ := agyQuotaRig(t)
	mixedWorkflow(t, r)
	check := func(provider contract.AccountProvider, want int) {
		t.Helper()
		if n, err := r.st.ProviderWork(r.ctx, provider); err != nil || n != want {
			t.Fatalf("%s work = %d, want %d: %v", provider, n, want, err)
		}
	}
	// A stale conversation in the same session cannot identify the running
	// dispatch. With no grant, the unbound agent could be a legacy worker.
	sqlExec(t, r.st, `UPDATE session_conversations SET turn='previous' WHERE session='s1'`)
	sqlExec(t, r.st, `UPDATE agent_conversations SET agent='previous'`)
	check(contract.ProviderAgy, 2)
	sqlExec(t, r.st, `UPDATE session_conversations SET turn='t',binding='{' WHERE session='s1'`)
	sqlExec(t, r.st, `UPDATE agent_conversations SET agent='agent',binding='{"Activation":{"Provider":"zai"}}'`)
	check(contract.ProviderAgy, 2)
	// A complete local PiG binding rules out ACP, but not another proxy.
	sqlExec(t, r.st, `UPDATE session_conversations SET binding='{"Harness":"pig","Model":{"provider":"openai","id":"glm"},"Activation":{"Provider":"","Account":"","Generation":0}}' WHERE session='s1'`)
	check(contract.ProviderVibe, 1)
	check(contract.ProviderAnthropic, 2)
}
