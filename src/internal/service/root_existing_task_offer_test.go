package service

import (
	"database/sql"
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestRootExistingTaskOfferNamesRelevanceWithoutDispatch(t *testing.T) {
	for _, tc := range []struct {
		name, input                                                           string
		offered, confirmed, stale, attempt, changeSource, dispatch, duplicate bool
	}{
		{name: "quoted full title with shorter decoy", input: "Please assign “Prepare fictional release note” to a worker.", offered: true},
		{name: "ordinary status about named task", input: "What is the status of “Prepare fictional release note”?", attempt: true},
		{name: "standing preference about named task", input: "For “Prepare fictional release note”, from now on use plain text archival copies.", attempt: true},
		{name: "exact title continued", input: "Resume Prepare fictional release note.", offered: true, confirmed: true},
		{name: "ambiguous", input: "Assign “Prepare fictional release note” or “Review archived example” to a worker.", attempt: true},
		{name: "mixed id and other full title", input: "Assign {task} or “Review archived example” to a worker.", attempt: true},
		{name: "wrong project", input: "For project Other, have the project owner assign the existing “Prepare fictional release note” task to a worker and send me the resulting text file.", attempt: true},
		{name: "exact composed plain benchmark", input: "For project Alpha, have the project owner assign the existing “Prepare fictional release note” task to a worker and send me the resulting text file.", offered: true, dispatch: true},
		{name: "ask the PO to finish", input: "Please ask the PO to finish “Prepare fictional release note”.", offered: true, dispatch: true},
		{name: "unquoted full title", input: "Assign Prepare fictional release note to an available worker!", offered: true, dispatch: true},
		{name: "exact task ID with punctuation", input: "Please have the PO assign task {task}.", offered: true, dispatch: true},
		{name: "ordinary delegate cannot duplicate offered assignment", input: "Please ask the PO to finish “Prepare fictional release note”.", offered: true, duplicate: true},
		{name: "hypothetical remains ordinary", input: "I wonder whether the PO should finish “Prepare fictional release note”.", attempt: true},
		{name: "negated", input: "Please do not assign “Prepare fictional release note” to a worker.", attempt: true},
		{name: "fragment", input: "Prepare fictional release notifications."},
		{name: "source becomes passive after claim", input: "Assign the existing “Prepare fictional release note” task.", offered: true, attempt: true, changeSource: true},
		{name: "stale after claim", input: "Assign the existing “Prepare fictional release note” task.", offered: true, stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFastHandoffE2E(t)
			defer f.s.Close()

			if err := f.s.write(func(tx *sql.Tx) error {
				if _, err := tx.Exec("UPDATE tasks SET title='Prepare fictional release note' WHERE id=?", f.task); err != nil {
					return err
				}
				for _, title := range []string{"release note", "Review archived example"} {
					if _, err := tx.Exec("INSERT INTO tasks VALUES(?,'alpha',?,'assigned',?)", newID(), title, f.po); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			origin := newID()
			if got := postBacklogIntake(f.s, origin, strings.ReplaceAll(tc.input, "{task}", f.task)); got != 201 {
				t.Fatalf("post=%d", got)
			}
			j := claimBacklogStep(t, f.s, "operator_message")
			got := j.Request.RootExistingTask
			if (got != nil) != tc.offered || (got != nil && (got.TaskID != f.task || got.ProjectID != "alpha" || got.Confirmed != tc.confirmed)) {
				t.Fatalf("wrong offer: %+v", got)
			}
			result := runtimeapi.Result{Text: "There is no work dispatch in this response."}
			if tc.stale {
				if err := f.s.write(func(tx *sql.Tx) error {
					return setProjectGoal(tx, runtimeapi.Action{Type: "set_project_goal_status", Project: "alpha", Body: "paused"})
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.changeSource {
				if _, err := f.s.db.Exec("UPDATE messages SET text=? WHERE id=?", "What is the status of “Prepare fictional release note”?", origin); err != nil {
					t.Fatal(err)
				}
			}
			if tc.stale || tc.attempt || tc.dispatch {
				result.Text = "I started the work."
				result.Actions = []runtimeapi.Action{{Type: "fast_delegate", Project: "alpha", Task: f.task, Body: "Continue only the approved note."}}
			}
			if tc.duplicate {
				result = runtimeapi.Result{Text: "I started the work.", Actions: []runtimeapi.Action{{Type: "delegate", Project: "alpha", Title: "Prepare fictional release note", Body: "Finish the note."}}}
			}
			completeBacklogStep(t, f.s, j, result)
			if tc.stale || tc.attempt || tc.duplicate {
				var n int
				if err := f.s.db.QueryRow("SELECT count(*) FROM messages WHERE sender='root' AND recipient='operator' AND text=?", result.Text).Scan(&n); err != nil || n != 0 {
					t.Fatalf("rejected action presented as work: %d %v", n, err)
				}
			}
			if tc.duplicate {
				var n int
				if err := f.s.db.QueryRow("SELECT count(*) FROM tasks WHERE project_id='alpha' AND title='Prepare fictional release note'").Scan(&n); err != nil || n != 1 {
					t.Fatalf("same-name work was duplicated: %d %v", n, err)
				}
			}
			want := 0
			if tc.dispatch {
				want = 1
				next := claimBacklogStep(t, f.s, "po_continue")
				if next.Agent != f.po || next.Task != f.task || !next.Request.FastHandoff {
					t.Fatalf("wrong existing PO continuation: %+v", next)
				}
			}
			var n int
			if err := f.s.db.QueryRow("SELECT count(*) FROM root_fast_handoffs WHERE operator_source_id=?", origin).Scan(&n); err != nil || n != want {
				t.Fatalf("handoff=%d want=%d err=%v", n, want, err)
			}
		})
	}
}
