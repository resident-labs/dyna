package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestTaskCommands(t *testing.T) {
	var got string
	c := &socketClient{http: &http.Client{Transport: guidanceTransport(func(r *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		got = r.URL.Path + " " + string(body)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}}
	for _, tc := range []struct{ args, want string }{
		{"start --name lead --profile p --goal ship --done-when merged --client-id retry", `/v1/task.start {"clientId":"retry","name":"lead","profile":"p","goal":"ship","doneWhen":"merged"}`},
		{"start --room r --name lead --profile p --repo o/r --brief details --goal ship --done-when merged --client-id retry --size medium --host desktop --gpu 2 --compose ci --duration 45m", `/v1/task.start {"clientId":"retry","room":"r","name":"lead","repo":"o/r","profile":"p","goal":"ship","doneWhen":"merged","brief":"details","size":"medium","host":"desktop","gpu":2,"compose":"ci","duration":"45m"}`},
		{"start --name lead --profile p --goal check --done-when reported --client-id retry --duration 2m --ongoing --every 15m", `/v1/task.start {"clientId":"retry","name":"lead","profile":"p","goal":"check","doneWhen":"reported","duration":"2m","ongoing":true,"every":"15m"}`},
		{"resume ses_1 --room r --cycle 42", `/v1/task.resume {"room":"r","lead":"ses_1","cycle":42}`},
		{"list", `/v1/task.list {}`},
		{"list --room r --all", `/v1/task.list {"room":"r","all":true}`},
		{"cancel --room r ses_1", `/v1/task.cancel {"room":"r","lead":"ses_1"}`},
	} {
		cmd := taskCommand(func() *socketClient { return c })
		cmd.SetOut(io.Discard)
		cmd.SetArgs(strings.Fields(tc.args))
		if err := cmd.Execute(); err != nil || got != tc.want {
			t.Errorf("%s: got %s, %v; want %s", tc.args, got, err, tc.want)
		}
	}
}

func TestTaskStartRequiresGoalAndRetryKey(t *testing.T) {
	cmd := taskCommand(func() *socketClient { t.Fatal("unexpected request"); return nil })
	cmd.SetArgs([]string{"start", "--name", "lead", "--profile", "p"})
	err := cmd.Execute()
	for _, flag := range []string{"client-id", "goal", "done-when"} {
		if err == nil || !strings.Contains(err.Error(), flag) {
			t.Errorf("expected missing %s flag, got %v", flag, err)
		}
	}
}

func TestStandingTaskFlagsAreExplicit(t *testing.T) {
	const start = "start --name lead --profile p --goal check --done-when reported --client-id retry"
	for _, args := range []string{start + " --ongoing", start + " --every 15m", "resume ses_1"} {
		cmd := taskCommand(func() *socketClient { t.Fatal("unexpected request"); return nil })
		cmd.SetArgs(strings.Fields(args))
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err == nil {
			t.Errorf("accepted %s", args)
		}
	}
}
