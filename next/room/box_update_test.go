package room

import (
	"testing"

	"github.com/resident-labs/dyna/contract"
)

func TestHostJobIsNamedButDoesNotDelayAnUpdate(t *testing.T) {
	job := contract.Responsibility{Kind: contract.ResponsibilityHostJob, ID: "job_a"}
	if name := ResponsibilityName(job); name != "host job job_a" {
		t.Fatalf("name: %q", name)
	}
	if notice := BoxUpdateNotice([]contract.Responsibility{job}); notice != "" {
		t.Fatalf("unexpected notice: %q", notice)
	}
}

func TestBoxUpdateNoticeNamesWhatOutlastsTheTurn(t *testing.T) {
	turn := contract.Responsibility{Kind: contract.ResponsibilityTurn, ID: "turn_a"}
	job := contract.Responsibility{Kind: contract.ResponsibilityShellJob, ID: "job_7f3b"}
	other := contract.Responsibility{Kind: contract.ResponsibilityShellJob, ID: "job_9c1d"}
	unnamed := contract.Responsibility{Kind: contract.ResponsibilityShellJob}
	terminal := contract.Responsibility{Kind: contract.ResponsibilityTerminal}
	crew := contract.Responsibility{Kind: contract.ResponsibilityWorkflow, ID: "wf_a"}
	steps := contract.Responsibility{Kind: contract.ResponsibilityTodo, ID: "2"}
	const before, after = "An update is ready for your box. It applies when ", ". Your files and conversation are kept; finished jobs are not, so a job's output after that is only what its end notice shows."
	for _, tc := range []struct {
		held []contract.Responsibility
		want string
	}{
		{nil, ""},
		{[]contract.Responsibility{steps}, ""},
		{[]contract.Responsibility{turn}, ""},
		{[]contract.Responsibility{turn, crew}, ""},
		{[]contract.Responsibility{job}, before + "job_7f3b ends" + after},
		{[]contract.Responsibility{unnamed}, before + "a shell job ends" + after},
		{[]contract.Responsibility{terminal}, before + "your open terminal ends" + after},
		{[]contract.Responsibility{turn, job}, before + "job_7f3b and your open turn end" + after},
		{[]contract.Responsibility{job, other, steps}, before + "job_7f3b and job_9c1d end" + after},
		{[]contract.Responsibility{turn, job, other, terminal}, before + "job_7f3b, job_9c1d, your open terminal and your open turn end" + after},
	} {
		if got := BoxUpdateNotice(tc.held); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.held, got, tc.want)
		}
	}
}
