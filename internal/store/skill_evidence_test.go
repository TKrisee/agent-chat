package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestSkillUsePreservesExactEvidence(t *testing.T) {
	ctx := t.Context()
	st, err := Open(filepath.Join(t.TempDir(), "evidence.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SaveSkillVersion(ctx, SkillStatus{ID: "skill", Name: "skill", Version: "version", State: "provisional"}, []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSkillUse(ctx, "skill", "version", "unknown", false, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSkillUse(ctx, "skill", "version", "recorded", true, []string{"SKILL.md"}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSkillUse(ctx, "skill", "version", "recorded", false, nil); err != nil {
		t.Fatal(err)
	}
	var pass bool
	var observed sql.NullString
	for _, row := range []struct {
		attempt, files string
		pass           bool
	}{
		{attempt: "unknown"}, {attempt: "recorded", files: `["SKILL.md"]`, pass: true},
	} {
		err := st.db.QueryRowContext(ctx, "SELECT first_try_pass,observed_files FROM skill_uses WHERE skill_id=? AND version=? AND attempt=?", "skill", "version", row.attempt).Scan(&pass, &observed)
		if err != nil || pass != row.pass || observed.Valid != (row.files != "") || observed.String != row.files {
			t.Fatalf("wrong evidence for %s: %v %v %v", row.attempt, pass, observed, err)
		}
	}
	item, _, err := st.ExportSkill(ctx, "skill")
	if err != nil || item.Uses != 2 || item.FirstTrySuccesses != 1 {
		t.Fatalf("wrong aggregate: %+v %v", item, err)
	}
}
