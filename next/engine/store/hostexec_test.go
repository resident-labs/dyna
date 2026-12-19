package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/resident-labs/dyna/box"
	"github.com/resident-labs/dyna/contract"
)

func TestLostHostexecRunsAreStoppedBySweepAfterTheirGrace(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1000, 0)
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.CreateRoom(ctx, "room", "room", now); err != nil {
		t.Fatal(err)
	}
	who := contract.Principal{Kind: contract.PrincipalSession, Session: "session"}
	grant := contract.Grant{ID: "grant", Kind: contract.GrantHostExec, Room: "room", To: who, By: contract.Principal{Kind: contract.PrincipalOwner}, Created: now, Hosts: []contract.HostName{"host"}}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		if err := s.InsertGrant(tx, grant); err != nil {
			return err
		}
		for _, id := range []contract.OpID{"running", "finished"} {
			record := StoredOperation{Operation: contract.Operation{ID: id, Kind: "hostexec.run", Room: "room", By: who, Class: contract.ClassAuto, State: contract.OpApproved, Created: now, Expires: now.Add(time.Hour)}, Args: json.RawMessage(`{}`)}
			if err := s.InsertOperation(tx, record, contract.Event{}, nil); err != nil {
				return err
			}
			if _, err := tx.Exec("INSERT INTO hostexec_runs(op,grant_id,host,scope,started_at,timeout_ms) VALUES(?,?,?,?,?,?)", id, grant.ID, "host", string(id), now.UnixMilli(), 600000); err != nil {
				return err
			}
		}
		_, err := tx.Exec("UPDATE hostexec_runs SET ended_at=?,stopped='revoked' WHERE op='finished'", now.UnixMilli())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	recovered := now.Add(time.Minute)
	if _, err = s.FinishHostexec(ctx, "running", recovered, 0, HostexecLost); err != nil {
		t.Fatal(err)
	}
	var stopped string
	var ended sql.NullInt64
	if err = s.Read().QueryRow("SELECT stopped,ended_at FROM hostexec_runs WHERE op='running'").Scan(&stopped, &ended); err != nil || stopped != "lost" || ended.Valid {
		t.Fatalf("running %q %+v: %v", stopped, ended, err)
	}
	if err = s.Read().QueryRow("SELECT stopped,ended_at FROM hostexec_runs WHERE op='finished'").Scan(&stopped, &ended); err != nil || stopped != "revoked" || !ended.Valid || ended.Int64 != now.UnixMilli() {
		t.Fatalf("finished %q %+v: %v", stopped, ended, err)
	}
	runs, err := s.HostexecStops(ctx, recovered)
	if err != nil || len(runs) != 1 || runs[0].Op != "running" {
		t.Fatalf("stop sweep %+v: %v", runs, err)
	}
	if err = s.CompleteHostexecStop(ctx, "running", recovered.Add(29*time.Second)); err != nil {
		t.Fatal(err)
	}
	runs, err = s.HostexecStops(ctx, recovered.Add(29*time.Second))
	if err != nil || len(runs) != 1 {
		t.Fatalf("early stop: %+v %v", runs, err)
	}
	if err = s.CompleteHostexecStop(ctx, "running", recovered.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	runs, err = s.HostexecStops(ctx, recovered.Add(30*time.Second))
	if err != nil || len(runs) != 0 {
		t.Fatalf("completed stop: %+v %v", runs, err)
	}
	if err = s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE hostexec_runs SET ended_at=NULL WHERE op='running'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	runs, err = s.HostexecStops(ctx, recovered.Add(640*time.Second))
	if err != nil || len(runs) != 0 {
		t.Fatalf("expired stop: %+v %v", runs, err)
	}
	if err = s.Read().QueryRow("SELECT ended_at FROM hostexec_runs WHERE op='running'").Scan(&ended); err != nil || !ended.Valid {
		t.Fatalf("deadline: %+v %v", ended, err)
	}
}

// A host-exec run holds its host until it ends, and every run ends once its time is up, including one no runner will finish,
// as when a restarted engine found its grant gone and stopped it.
func TestAHostexecRunHoldsItsHostUntilItsTimeIsUp(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1000, 0)
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.CreateRoom(ctx, "room", "room", now); err != nil {
		t.Fatal(err)
	}
	if err = s.AddHost(ctx, box.Host{Name: "host", SSH: "user@host", State: box.HostReady}); err != nil {
		t.Fatal(err)
	}
	who := contract.Principal{Kind: contract.PrincipalSession, Session: "session"}
	grant := contract.Grant{ID: "grant", Kind: contract.GrantHostExec, Room: "room", To: who, By: contract.Principal{Kind: contract.PrincipalOwner}, Created: now, Hosts: []contract.HostName{"host"}}
	err = s.Write(ctx, func(tx *sql.Tx) error {
		if err := s.InsertGrant(tx, grant); err != nil {
			return err
		}
		record := StoredOperation{Operation: contract.Operation{ID: "stale", Kind: "hostexec.run", Room: "room", By: who, Class: contract.ClassAuto, State: contract.OpApproved, Created: now, Expires: now.Add(time.Hour)}, Args: json.RawMessage(`{}`)}
		if err := s.InsertOperation(tx, record, contract.Event{}, nil); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO hostexec_runs(op,grant_id,host,scope,started_at,timeout_ms) VALUES('stale',?,'host','stale',?,600000)", grant.ID, now.UnixMilli())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.StopHostexecRun(ctx, "stale"); err != nil || !ok {
		t.Fatalf("stop: %v %v", ok, err)
	}
	var held *HostHeldError
	if err := s.RemoveHost(ctx, "host"); !errors.As(err, &held) || err.Error() != "host host still holds host-exec run stale" {
		t.Fatalf("removed a host a run is on: %v", err)
	}
	if runs, err := s.HostexecStops(ctx, now.Add(639*time.Second)); err != nil || len(runs) != 1 {
		t.Fatalf("a run within its time: %+v %v", runs, err)
	}
	if runs, err := s.HostexecStops(ctx, now.Add(640*time.Second)); err != nil || len(runs) != 0 {
		t.Fatalf("a run past its time: %+v %v", runs, err)
	}
	if err := s.RemoveHost(ctx, "host"); err != nil {
		t.Fatal(err)
	}
}

func TestRunningHostJobsRestoresOnlyTheSessionsReplayableRuns(t *testing.T) {
	s := responsibilityStore(t)
	ctx := t.Context()
	now := time.Unix(1234, 0).UTC()
	who := contract.Principal{Kind: contract.PrincipalSession, Session: "s"}
	grant := contract.Grant{ID: "grant", Kind: contract.GrantHostExec, Room: "r", To: who, By: contract.Principal{Kind: contract.PrincipalOwner}, Created: now, Hosts: []contract.HostName{"host"}}
	if err := s.CreateGrant(ctx, grant); err != nil {
		t.Fatal(err)
	}
	for _, id := range []contract.OpID{"later", "legacy", "current", "ended", "stopped", "no-key", "other", "settled"} {
		args := contract.HostexecRunArgs{Room: "r", Grant: "grant", Host: "host", Argv: []string{"bash", "-c", "echo one && echo two"}, Cwd: "src", Timeout: 90000, Description: "my job", Job: "job_123456789abc"}
		op := contract.Operation{ID: id, Kind: args.OpKind(), Room: "r", By: who, Class: contract.ClassAuto, State: contract.OpRunning, Created: now}
		switch id {
		case "legacy":
			args.Job, args.Description, args.Argv = "", "", []string{"git", "status"}
		case "later":
			op.Created, args.Job = now.Add(time.Minute), "job_abc123456789"
		case "other":
			op.By.Session = "other"
		case "settled":
			op.State = contract.OpDone
		}
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Write(ctx, func(tx *sql.Tx) error {
			if err := s.InsertOperation(tx, StoredOperation{Operation: op, Args: raw}, contract.Event{}, nil); err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO hostexec_runs(op,grant_id,host,scope,started_at,timeout_ms) VALUES(?,'grant','host','scope',?,90000)`, id, op.Created.UnixMilli()); err != nil {
				return err
			}
			if id == "no-key" {
				return nil
			}
			return s.InsertOperationReplay(tx, op.By, "client-"+string(id), id, now)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.writer.Exec(`UPDATE hostexec_runs SET stopped='stopped' WHERE op='stopped'; UPDATE hostexec_runs SET ended_at=1 WHERE op='ended'`); err != nil {
		t.Fatal(err)
	}
	jobs, err := s.RunningHostJobs(ctx, "s")
	if err != nil || len(jobs) != 3 {
		t.Fatalf("active jobs: %+v, %v", jobs, err)
	}
	want := contract.BoxHostJob{Job: "job_123456789abc", ClientID: "client-current", Host: "host", Command: "echo one && echo two", Description: "my job", Cwd: "src", Timeout: 90, Started: now}
	if jobs[0] != want || jobs[1].Command != "git status" || jobs[1].ClientID != "client-legacy" || !regexp.MustCompile(`^job_[0-9a-f]{12}$`).MatchString(string(jobs[1].Job)) || jobs[2].Job != "job_abc123456789" {
		t.Fatalf("restored jobs: %+v", jobs)
	}
	if again, err := s.RunningHostJobs(ctx, "s"); err != nil || !slices.Equal(jobs, again) {
		t.Fatalf("unstable handles: %+v, %v", again, err)
	}
}

func TestNoteBoxHelloCountsRestoredHostJobsAndPreservesLocalJobsOnRetry(t *testing.T) {
	s := responsibilityStore(t)
	ctx := t.Context()
	jobs := []contract.BoxHostJob{{Job: "job_123456789abc"}, {Job: "job_abcdef012345"}}
	hello := func(workspace string, want int) {
		t.Helper()
		if err := s.NoteBoxHello(ctx, "b", contract.BoxHelloRequest{Workspace: workspace, HostJobs: true}, "", jobs...); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := s.Read().QueryRow("SELECT shell_jobs FROM sessions WHERE id='s'").Scan(&n); err != nil || n != want {
			t.Fatalf("workspace %s: jobs=%d, want %d, %v", workspace, n, want, err)
		}
	}
	hello("first", 2) // a previous box could have cleared the count entirely
	if _, err := s.writer.Exec(`UPDATE sessions SET shell_jobs=3 WHERE id='s'`); err != nil {
		t.Fatal(err)
	}
	hello("first", 3) // retry must not erase a newly launched local job
	hello("next", 2)
	// The first hello response never reached compute. The retry no longer
	// includes the run which finished in the meantime.
	jobs = jobs[:1]
	hello("next", 1)
	hello("next", 1)
	jobs = nil
	hello("next", 0)
}

func TestNewWorkspaceDoesNotRestoreTheLastTurnsLocalJobs(t *testing.T) {
	s := responsibilityStore(t)
	ctx := t.Context()
	if _, err := s.writer.Exec(addHostJob + `; UPDATE sessions SET shell_jobs=2 WHERE id='s';
INSERT INTO events(id,room,at,from_kind,from_id,type,body) VALUES('e','r',0,'session','s','turn.ended','{"jobs":["job_a","job_local"],"hostJobs":["job_a"]}')`); err != nil {
		t.Fatal(err)
	}
	if held, err := s.Responsibilities(ctx, "s"); err != nil || !held.RunsInBox() {
		t.Fatalf("local job missing before restart: %+v, %v", held, err)
	}
	if err := s.NoteBoxHello(ctx, "b", contract.BoxHelloRequest{Workspace: "new", HostJobs: true}, "", contract.BoxHostJob{Job: "job_a"}); err != nil {
		t.Fatal(err)
	}
	if held, err := s.Responsibilities(ctx, "s"); err != nil || held.RunsInBox() || held.Count(contract.ResponsibilityHostJob) != 1 {
		t.Fatalf("a previous workspace's local job still blocks refresh: %+v, %v", held, err)
	}
}

func TestWorkspaceWithoutRestoredJobsRetiresThePreviousSnapshot(t *testing.T) {
	for _, jobs := range []string{`["host", "local"]`, `null`} {
		s := responsibilityStore(t)
		if _, err := s.writer.Exec(`INSERT INTO events(id,room,at,from_kind,from_id,type,body)
 VALUES('e','r',0,'session','s','turn.ended',json_object('jobs',json(?),'hostJobs',json_array('host')))`, jobs); err != nil {
			t.Fatal(err)
		}
		if err := s.NoteBoxHello(t.Context(), "b", contract.BoxHelloRequest{Workspace: "new", HostJobs: true}, ""); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := s.Read().QueryRow("SELECT COUNT(*) FROM shell_jobs WHERE session='s'").Scan(&n); err != nil || (jobs == "null" && n != 0) || (jobs != "null" && n != 2) {
			t.Fatalf("previous jobs %s: retired %d: %v", jobs, n, err)
		}
	}
}
