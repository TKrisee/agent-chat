package service

import (
	"agentchat/src/internal/runtimeapi"
	"net/http"
	"testing"
)

func TestOptionalGuidanceOmissionKeepsPrimaryStop(t *testing.T) {
	f := newFastHandoffE2E(t)
	defer f.s.Close()
	id := newID()
	if code := postBacklogIntake(f.s, id, "Stop project alpha."); code != http.StatusCreated {
		t.Fatalf("ingress %d", code)
	}
	j := claimBacklogStep(t, f.s, "operator_message")
	const notice = "The optional standing guidance edit was not saved because its target could not be matched unambiguously to the requested actions."
	completeBacklogStep(t, f.s, j, runtimeapi.Result{Text: notice, Actions: []runtimeapi.Action{{Type: "stop_project", Project: "alpha"}}})
	var stopped, edits, notices int
	if err := f.s.db.QueryRow(`SELECT (SELECT stopped FROM projects WHERE id='alpha'),(SELECT count(*) FROM backlog_standing_directions WHERE origin_id=?),(SELECT count(*) FROM messages WHERE sender='root' AND recipient='operator' AND room_id='dm:operator:root' AND instr(text,?)>0)`, id, notice).Scan(&stopped, &edits, &notices); err != nil {
		t.Fatal(err)
	}
	if stopped != 1 || edits != 0 || notices != 1 {
		t.Fatalf("stopped=%d edits=%d private_notices=%d", stopped, edits, notices)
	}
}
