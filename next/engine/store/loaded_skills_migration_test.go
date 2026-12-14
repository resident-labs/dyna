package store

import "testing"

func TestLoadedSkillsMigration(t *testing.T) {
	for _, version := range []string{"156", "157"} {
		t.Run(version, func(t *testing.T) {
			dir := t.TempDir()
			s, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.writer.Exec(`ALTER TABLE deliveries DROP COLUMN runtime_retry; DROP TABLE loaded_skills`); err != nil {
				t.Fatal(err)
			}
			if version == "156" {
				if _, err := s.writer.Exec(`DROP TABLE task_sessions; DROP TABLE task_cycles`); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.writer.Exec(`UPDATE meta SET value=? WHERE key='schema_version'`, version); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			upgraded, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer upgraded.Close()
			if err := compareSchema(upgraded.writer); err != nil {
				t.Fatal(err)
			}
		})
	}
}
