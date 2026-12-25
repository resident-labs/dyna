package engine

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/box/shell"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/approve"
)

// Replace the shell server, keeping the real hostexec operation, replay key and
// delivery store. Gate the host at either side of the replay waiter's admission.
func TestHostJobReattachesAfterWorkspaceRestart(t *testing.T) {
	for _, mode := range []string{"waiting", "ended before replay", "host removed before replay", "ended before Wait", "stop"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, _, root, ctx := setupRoot(t)
				who := contract.Principal{Kind: contract.PrincipalSession, Session: root}
				runner := newStoppableHostexec()
				s.SetHostexecRunner(runner)
				entry := s.HostexecRunEntry()
				resume := make(chan struct{})
				if mode == "ended before Wait" {
					// SubmitWithClientID read a running operation, but the engine
					// commits op.ran before Wait can register the new caller.
					decode := entry.Decode
					entry.Decode = func(data json.RawMessage) (contract.OpArgs, error) {
						<-resume
						return decode(data)
					}
				}
				if err := s.ConfigureOperations(ctx, map[contract.OpKind]approve.Entry{"hostexec.run": entry}, time.Hour); err != nil {
					t.Fatal(err)
				}
				var notices []contract.ShellJobEndedRequest
				var notified bool
				cfg := shell.Config{After: time.After,
					Host: func(call context.Context, r shell.Run, out io.Writer) (int, bool, *contract.Error) {
						res, problem := s.HostexecRun(call, who, contract.HostexecRunRequest{Job: r.Job, Host: r.Host, Command: r.Command, Description: r.Description, Cwd: r.Cwd, Timeout: contract.DurationMS(r.Timeout) * 1000, ClientID: r.ClientID})
						if problem != nil {
							return 0, false, problem
						}
						if res.Operation.Result == nil {
							return 0, false, &contract.Error{Code: contract.ErrUnavailable}
						}
						notified = res.Notified
						io.WriteString(out, res.Operation.Result.Output)
						return res.Operation.Result.ExitCode, res.Notified, nil
					},
					HostStop: func(call context.Context, key string) error {
						if _, problem := s.HostexecStop(call, who, contract.HostexecStopRequest{ClientID: key}); problem != nil {
							t.Error(problem)
						}
						return nil
					},
					Report: func(req contract.ShellJobEndedRequest) error {
						notices = append(notices, req)
						if _, problem := s.ShellJobEnded(ctx, who, req); problem != nil {
							t.Error(problem)
						}
						return nil
					},
				}
				hello := func(workspace string, capable bool) []contract.BoxHostJob {
					t.Helper()
					res, problem := s.BoxHello(ctx, who, contract.BoxHelloRequest{Workspace: workspace, HostJobs: capable})
					if problem != nil {
						t.Fatal(problem)
					}
					return res.HostJobs
				}
				hello("original", true)
				first := shell.New(cfg)
				run := shell.Run{Host: "host", Command: "make test", Description: "run tests", Cwd: "src", Timeout: 1200}
				removed := mode == "host removed before replay"
				if removed {
					run.Host = "retiring"
					if err := s.store.AddHost(ctx, box.Host{Name: run.Host, State: box.HostReady, CPUs: 4, MemBytes: 8 * box.GiB, DiskBytes: 100 * box.GiB, CheckedAt: s.now()}); err != nil {
						t.Fatal(err)
					}
				}
				started, err := first.Run(ctx, run)
				if err != nil || !started.Running {
					t.Fatalf("initial job: %+v, %v", started, err)
				}
				first.Close()
				synctest.Wait()
				if jobs := hello("legacy", false); len(jobs) != 0 {
					t.Fatalf("older box got host jobs: %+v", jobs)
				}
				jobs := hello("replacement", true)
				if len(jobs) != 1 || jobs[0].Job != started.Job || jobs[0].ClientID == "" || jobs[0].Description != run.Description || jobs[0].Command != run.Command || jobs[0].Cwd != run.Cwd || jobs[0].Timeout != run.Timeout || !jobs[0].Started.Equal(s.now()) {
					t.Fatalf("replacement jobs: %+v", jobs)
				}
				if n := rows(t, s.store, "SELECT shell_jobs FROM sessions WHERE id=?", root); n != 1 {
					t.Fatalf("restored count %d", n)
				}
				if mode == "ended before replay" || removed {
					close(runner.release)
					synctest.Wait()
					if removed {
						if err := s.store.RemoveHost(ctx, run.Host); err != nil {
							t.Fatal(err)
						}
					}
				}
				next := shell.New(cfg)
				defer next.Close()
				next.RestoreHostJobs(jobs)
				synctest.Wait()
				listed, err := next.Job(context.Background(), shell.JobCall{Action: "list"})
				if err != nil || len(listed.(shell.Jobs).Jobs) != 1 || listed.(shell.Jobs).Jobs[0].Job != started.Job {
					t.Fatalf("list: %+v, %v", listed, err)
				}
				switch mode {
				case "waiting":
					close(runner.release)
				case "ended before Wait":
					close(runner.release)
					synctest.Wait()
					close(resume)
				case "stop":
					if _, err := next.Job(context.Background(), shell.JobCall{Action: "stop", Job: started.Job}); err != nil {
						t.Fatal(err)
					}
				}
				synctest.Wait()
				late := removed || mode == "ended before replay" || mode == "ended before Wait"
				if notified != late || len(notices) != 1 || notices[0].Job != started.Job || notices[0].Silent != (mode == "stop" || late) {
					t.Fatalf("notified=%v notices=%+v", notified, notices)
				}
				view := next.View(true)
				if len(view) != 1 || view[0].Running || view[0].Job != started.Job || view[0].Host != run.Host {
					t.Fatalf("view: %+v", view)
				}
				if mode == "stop" {
					if len(runner.stops) != 1 || view[0].End.Kind != contract.ShellJobStopped {
						t.Fatalf("host stop: %+v", view)
					}
				} else {
					result, err := next.Job(context.Background(), shell.JobCall{Action: "output", Job: started.Job})
					if err != nil || result.(shell.Result).Output != "finished\n" || view[0].Text != "finished\n" || view[0].ExitCode != 0 {
						t.Fatalf("output: %+v, %v; view %+v", result, err, view)
					}
				}
				opWakes := opRanWakes(t, s, root)
				jobWakes := rows(t, s.store, `SELECT count(*) FROM deliveries d JOIN events e ON e.seq=d.seq WHERE d.to_id=? AND d.wake=1 AND e.type='shell.job.ended'`, root)
				if (opWakes == 1) != late || (jobWakes == 1) != (mode == "waiting") || opWakes+jobWakes > 1 {
					t.Fatalf("op.ran wakes=%d shell.job.ended wakes=%d", opWakes, jobWakes)
				}
				if n := rows(t, s.store, "SELECT shell_jobs FROM sessions WHERE id=?", root); n != 0 {
					t.Fatalf("count after end: %d", n)
				}
				if n := rows(t, s.store, "SELECT count(*) FROM hostexec_runs"); n != 1 {
					t.Fatalf("started %d commands", n)
				}
			})
		})
	}
}
