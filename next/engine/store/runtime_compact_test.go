package store

import (
	"strings"
	"testing"
)

func TestRuntimeHistoryPlans(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, tc := range []struct {
		query   string
		args    []any
		indexes []string
	}{
		{runtimeHistory, []any{"session", "gen"}, []string{"events_session_clear", "turns_session_started", "deliveries_by_turn", "events_sender_type", "SEARCH events USING INTEGER PRIMARY KEY"}},
		{runtimeAgentHistory, []any{"session", "agent", "key"}, []string{"events_session_clear", "agents_run"}},
	} {
		plan, err := queryAll(t.Context(), st.Read(), func(row scanner) (string, error) {
			var id, parent, unused int
			var step string
			err := row.Scan(&id, &parent, &unused, &step)
			return step, err
		}, "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
		if err != nil {
			t.Fatal(err)
		}
		steps := strings.Join(plan, "\n")
		t.Log(steps)
		for _, index := range tc.indexes {
			if !strings.Contains(steps, index) {
				t.Errorf("missing %s", index)
			}
		}
	}
}
