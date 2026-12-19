package shell

import (
	"net/http"
	"strings"
	"syscall"
	"testing"
)

func TestAMissingJobSaysWhy(t *testing.T) {
	r := newRig("", syscall.SIGKILL)
	for _, c := range []struct{ input, code, text string }{
		{`{"action":"output","job":"job_1f3a9c0b7d42"}`, "not_found", "no job job_1f3a9c0b7d42 in this box. Use job list to see running jobs and the last 20 finished ones. A box restart ends local jobs. Running host jobs keep their IDs through a box refresh or harness switch. Check the end notice for a finished job."},
		{`{"action":"stop","job":"job_1f3a9c0b7d42"}`, "not_found", "no job job_1f3a9c0b7d42 in this box"},
		{`{"action":"output","job":"4012"}`, "invalid", `no job \"4012\": a job ID looks like job_1f3a9c0b7d42, and job list shows the current ones`},
		{`{"action":"output"}`, "invalid", "job is required for output and stop (fields: action, job)"},
	} {
		status, body := call(t, r.server.Handler(), "/job", c.input)
		if status != http.StatusBadRequest || !strings.Contains(body, `"code":"`+c.code+`"`) || !strings.Contains(body, c.text) {
			t.Fatalf("%s = %d %s", c.input, status, body)
		}
	}
}
