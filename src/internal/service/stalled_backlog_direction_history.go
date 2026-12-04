package service

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"agentchat/src/internal/runtimeapi"
)

const maxStandingDirections = 8

type standingDirectionInput struct {
	ID          string `json:"id"`
	Origin      string `json:"origin"`
	Text        string `json:"text"`
	Supersedes  string `json:"supersedes,omitempty"`
	ProjectWide bool   `json:"project_wide,omitempty"`
}

func (in standingDirectionInput) valid() bool {
	return continuationID.MatchString(in.ID) && continuationID.MatchString(in.Origin) &&
		(in.Supersedes == "" || continuationID.MatchString(in.Supersedes)) &&
		(in.Text != "" || in.Supersedes != "") && strings.TrimSpace(in.Text) == in.Text &&
		utf8.ValidString(in.Text) && len(in.Text) <= runtimeapi.MaxStandingGuidanceBytes
}

func currentStandingDirectionSnapshot(tx *sql.Tx, project, po, parent string) (string, error) {
	ids, err := querySlice(tx, `SELECT id FROM backlog_snapshots WHERE project_id=? AND po_id=? AND status='planning'
		AND (?='' OR parent_id=?) ORDER BY rowid DESC`, func(row *sql.Rows) (string, error) {
		var id string
		err := row.Scan(&id)
		return id, err
	}, project, po, parent, parent)
	if err != nil {
		return "", err
	}
	var selected string
	for _, id := range ids {
		current, err := backlogSnapshotCurrent(tx, id)
		if err != nil {
			return "", err
		}
		if current {
			if selected != "" {
				return "", errConflict
			}
			selected = id
		}
	}
	if selected == "" {
		return "", errConflict
	}
	return selected, nil
}

func recordStandingDirection(tx *sql.Tx, project, snapshot, currentRootJob string, standalone bool, in standingDirectionInput) error {
	if !in.valid() {
		return errInvalid
	}
	var existing standingDirectionInput
	var saved, savedProject string
	err := tx.QueryRow(`SELECT COALESCE(snapshot_id,''),COALESCE(project_id,''),origin_id,text,COALESCE(supersedes_id,'') FROM backlog_standing_directions WHERE id=?`, in.ID).
		Scan(&saved, &savedProject, &existing.Origin, &existing.Text, &existing.Supersedes)
	if err == nil {
		existing.ID, existing.ProjectWide = in.ID, savedProject != ""
		if saved == snapshot && (savedProject == "" || savedProject == project) && existing == in {
			return nil
		}
		return errConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var originText string
	var originSeq int64
	if in.ProjectWide {
		err = tx.QueryRow(`SELECT origin.text,origin.seq FROM messages origin
            JOIN jobs root_job ON root_job.agent_id='root' AND root_job.kind='operator_message' AND root_job.source_id=origin.id
            WHERE origin.id=? AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' AND origin.room_id='dm:operator:root'
             AND COALESCE(origin.project_id,?)=?
             AND NOT EXISTS(SELECT 1 FROM message_attachments linked WHERE linked.message_id=origin.id)
             AND NOT EXISTS(SELECT 1 FROM project_team_retired retired WHERE retired.kind='job' AND retired.id=root_job.id)
             AND (root_job.id=? OR (root_job.status='completed' AND COALESCE(root_job.diagnostic,'')=''))
             AND (? OR EXISTS(SELECT 1 FROM direct_root_assignments d
              JOIN messages delivered ON delivered.id=d.assignment_id AND delivered.sender='root' AND delivered.role='root'
               AND delivered.recipient=d.po_id AND delivered.project_id=d.project_id AND delivered.task_id=d.task_id AND delivered.seq>origin.seq
              WHERE d.project_id=? AND d.root_job_id=root_job.id AND d.origin_id=origin.id
               AND NOT EXISTS(SELECT 1 FROM project_team_retired retired WHERE retired.kind='task' AND retired.id=d.task_id)))`,
			in.Origin, project, project, currentRootJob, standalone, project).Scan(&originText, &originSeq)
	} else if standalone {
		err = tx.QueryRow(`SELECT origin.text,origin.seq FROM backlog_snapshots saved
            JOIN messages captured ON captured.id=saved.id
            JOIN messages origin ON origin.id=? AND origin.seq>captured.seq
             AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' AND origin.room_id='dm:operator:root'
             AND COALESCE(origin.project_id,saved.project_id)=saved.project_id
            JOIN jobs root_job ON root_job.id=? AND root_job.agent_id='root' AND root_job.kind='operator_message' AND root_job.source_id=origin.id
            WHERE saved.id=? AND NOT EXISTS(SELECT 1 FROM message_attachments linked WHERE linked.message_id=origin.id)
             AND NOT EXISTS(SELECT 1 FROM project_team_retired retired WHERE retired.kind='job' AND retired.id=root_job.id)`,
			in.Origin, currentRootJob, snapshot).Scan(&originText, &originSeq)
	} else {
		err = tx.QueryRow(`SELECT origin.text,origin.seq FROM backlog_snapshots saved
		JOIN direct_root_assignments d ON d.project_id=saved.project_id AND d.po_id=saved.po_id AND d.goal_revision=saved.goal_revision
		JOIN messages captured ON captured.id=saved.id
		JOIN messages origin ON origin.id=d.origin_id AND origin.sender='operator' AND origin.recipient='root'
		 AND origin.role='operator' AND origin.room_id='dm:operator:root' AND origin.seq>captured.seq
		JOIN jobs root_job ON root_job.id=d.root_job_id AND root_job.agent_id='root' AND root_job.kind='operator_message' AND root_job.source_id=origin.id
		JOIN messages delivered ON delivered.id=d.assignment_id AND delivered.sender='root' AND delivered.recipient=saved.po_id
		 AND delivered.role='root' AND delivered.project_id=saved.project_id AND delivered.task_id=d.task_id AND delivered.seq>origin.seq
		WHERE saved.id=? AND origin.id=?
		 AND (root_job.id=? OR (root_job.status='completed' AND COALESCE(root_job.diagnostic,'')=''))
		 AND NOT EXISTS(SELECT 1 FROM message_attachments linked WHERE linked.message_id=origin.id)
		 AND NOT EXISTS(SELECT 1 FROM project_team_retired retired WHERE (retired.kind='task' AND retired.id=d.task_id)
		  OR (retired.kind='job' AND retired.id=root_job.id))`, snapshot, in.Origin, currentRootJob).Scan(&originText, &originSeq)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return errConflict
	}
	if err != nil {
		return err
	}
	if in.Text != "" && !strings.Contains(originText, in.Text) {
		return fmt.Errorf("%w: standing guidance must quote the authenticated operator message exactly", errInvalid)
	}
	projectScope := ""
	if in.ProjectWide {
		projectScope = project
	}
	var active, replaced int
	var duplicate bool
	err = tx.QueryRow(`SELECT count(*),count(CASE WHEN d.id=? AND origin.seq<? THEN 1 END),
		EXISTS(SELECT 1 FROM backlog_standing_directions prior WHERE prior.snapshot_id IS NULLIF(?,'') AND prior.project_id IS NULLIF(?,'') AND prior.origin_id=? AND prior.text=? AND prior.text<>'')
		FROM backlog_standing_directions d JOIN messages origin ON origin.id=d.origin_id
		WHERE d.snapshot_id IS NULLIF(?,'') AND d.project_id IS NULLIF(?,'') AND d.text<>''
		 AND NOT EXISTS(SELECT 1 FROM backlog_standing_directions replacement WHERE replacement.supersedes_id=d.id)`,
		in.Supersedes, originSeq, snapshot, projectScope, in.Origin, in.Text, snapshot, projectScope).Scan(&active, &replaced, &duplicate)
	if err != nil {
		return err
	}
	if duplicate || (in.Supersedes != "" && replaced != 1) || (in.Text != "" && active-replaced >= maxStandingDirections) {
		return errConflict
	}
	_, err = tx.Exec(`INSERT INTO backlog_standing_directions(id,snapshot_id,project_id,origin_id,text,supersedes_id)
        VALUES(?,NULLIF(?,''),NULLIF(?,''),?,?,NULLIF(?,''))`, in.ID, snapshot, projectScope, in.Origin, in.Text, in.Supersedes)
	return err
}

// The normal Root handoff can retain exact, explicitly standing operator
// wording. It cannot change the snapshot, its grant or how work is scheduled.
func recordRootStandingDirection(tx *sql.Tx, rootJob job, project, po string, texts, supersedes []string, projectWide, standalone bool) error {
	if rootJob.Agent != root || rootJob.Kind != "operator_message" || rootJob.Request.StandingGuidanceSource != rootJob.Source {
		return errWorkflow
	}
	if !projectID.MatchString(project) {
		return errInvalid
	}
	if err := requireCurrentProjectSource(tx, project, rootJob.Source); err != nil {
		return err
	}
	if standalone || projectWide {
		var currentPO string
		if err := tx.QueryRow(`SELECT p.po_id FROM projects p JOIN agents a ON a.id=p.po_id AND a.role='po' AND a.project_id=p.id
             WHERE p.id=? AND p.stopped=0 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id)`, project).Scan(&currentPO); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errConflict
			}
			return err
		}
		if po != "" && po != currentPO {
			return errConflict
		}
		po = currentPO
	}
	snapshot := ""
	if !projectWide {
		var err error
		snapshot, err = currentStandingDirectionSnapshot(tx, project, po, "")
		if err != nil {
			return err
		}
	}
	if len(texts) > runtimeapi.MaxStandingGuidanceExcerpts || len(supersedes) > runtimeapi.MaxStandingGuidanceExcerpts ||
		(len(texts) == 0 && len(supersedes) == 0) {
		return errInvalid
	}
	total := 0
	for i, text := range texts {
		total += len(text)
		if text == "" || total > runtimeapi.MaxStandingGuidanceBytes || slices.Contains(texts[:i], text) {
			return errInvalid
		}
	}
	for i, id := range supersedes {
		if !continuationID.MatchString(id) || slices.Contains(supersedes[:i], id) {
			return errInvalid
		}
	}
	for i := 0; i < max(len(texts), len(supersedes)); i++ {
		in := standingDirectionInput{ID: newID(), Origin: rootJob.Source, ProjectWide: projectWide}
		if i < len(texts) {
			in.Text = texts[i]
		}
		if i < len(supersedes) {
			in.Supersedes = supersedes[i]
		}
		if err := recordStandingDirection(tx, project, snapshot, rootJob.ID, standalone, in); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) recoverStandingDirection(w http.ResponseWriter, r *http.Request) {
	var in standingDirectionInput
	if err := requestJSON(w, r, &in); err != nil {
		httpFailure(w, err)
		return
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	err := s.writeCurrentRow("task", r.PathValue("id"), func(tx *sql.Tx) error {
		var project, po string
		if err := tx.QueryRow(`SELECT t.project_id,p.po_id FROM tasks t JOIN projects p ON p.id=t.project_id
			WHERE t.id=? AND t.owner_id=p.po_id AND t.status='assigned'`, r.PathValue("id")).Scan(&project, &po); err != nil {
			return err
		}
		snapshot, err := currentStandingDirectionSnapshot(tx, project, po, r.PathValue("id"))
		if err != nil {
			return err
		}
		if in.ProjectWide {
			snapshot = ""
			if err := requireCurrentProjectSource(tx, project, in.Origin); err != nil {
				return errConflict
			}
		}
		return recordStandingDirection(tx, project, snapshot, "", false, in)
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func standingBacklogDirectionContext(tx *sql.Tx, snapshot string) (string, error) {
	var project string
	if err := tx.QueryRow("SELECT project_id FROM backlog_snapshots WHERE id=?", snapshot).Scan(&project); err != nil {
		return "", err
	}
	return standingDirectionContext(tx, project, snapshot)
}

func standingDirectionContext(tx *sql.Tx, project, snapshot string) (string, error) {
	type direction struct{ id, origin, text, scope string }
	directions, err := querySlice(tx, `SELECT d.id,d.origin_id,d.text,CASE WHEN d.project_id IS NULL THEN 'saved goal' ELSE 'project' END
        FROM backlog_standing_directions d JOIN messages origin ON origin.id=d.origin_id
        WHERE (d.snapshot_id=? OR d.project_id=?) AND NOT EXISTS(
          SELECT 1 FROM backlog_standing_directions replacement WHERE replacement.supersedes_id=d.id)
        ORDER BY origin.seq,d.rowid`, func(row *sql.Rows) (direction, error) {
		var d direction
		err := row.Scan(&d.id, &d.origin, &d.text, &d.scope)
		return d, err
	}, snapshot, project)
	if err != nil || len(directions) == 0 {
		return "", err
	}
	var context strings.Builder
	context.WriteString("\n\nCurrent standing operator guidance, oldest first. These exact excerpts apply only to work they address and confer no further authority. Carry applicable guidance in the relevant worker brief in your own words. Preserve private context and do not replay one-time work.\n")
	for _, d := range directions {
		if d.text != "" {
			fmt.Fprintf(&context, "- Standing direction %q (%s), operator source %q: %q\n", d.id, d.scope, d.origin, d.text)
		}
	}
	if !slices.ContainsFunc(directions, func(d direction) bool { return d.text != "" }) {
		return "\n\nNo current standing guidance remains for this saved scope.", nil
	}
	return context.String(), nil
}

// The ordinary Root turn needs exact replacement IDs. Keeping this list
// separate from wake selection means historical context cannot enqueue work.
func rootStandingDirectionOffer(tx *sql.Tx, source string, history []runtimeapi.Message) (string, *[]string, error) {
	var boundProject string
	err := tx.QueryRow(`SELECT COALESCE(origin.project_id,'') FROM messages origin WHERE origin.id=?
        AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' AND origin.room_id='dm:operator:root'
        AND NOT EXISTS(SELECT 1 FROM message_attachments link WHERE link.message_id=origin.id)`, source).Scan(&boundProject)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	var included bool
	for _, m := range history {
		included = included || (m.ID == source && m.Sender == operator && m.Role == "operator" && len(m.Attachments) == 0)
	}
	if !included {
		return "", nil, nil
	}
	type candidate struct{ project, po string }
	candidates, err := querySlice(tx, `SELECT p.id,p.po_id FROM projects p
        JOIN agents a ON a.id=p.po_id AND a.project_id=p.id AND a.role='po'
        WHERE p.stopped=0 AND (?='' OR p.id=?) AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id)
        ORDER BY p.id`,
		func(row *sql.Rows) (candidate, error) {
			var c candidate
			err := row.Scan(&c.project, &c.po)
			return c, err
		}, boundProject, boundProject)
	if err != nil {
		return "", nil, err
	}
	var offer strings.Builder
	projects := make([]string, 0, len(candidates))
	for _, c := range candidates {
		projects = append(projects, c.project)
		snapshot, err := currentStandingDirectionSnapshot(tx, c.project, c.po, "")
		if err != nil && !errors.Is(err, errConflict) {
			return "", nil, err
		}
		context, err := standingDirectionContext(tx, c.project, snapshot)
		if err != nil {
			return "", nil, err
		}
		if offer.Len()+len(context)+150 > 24<<10 {
			continue
		}
		fmt.Fprintf(&offer, "\nStanding guidance for project %q (saved-goal scope available: %t).%s", c.project, snapshot != "", context)
	}
	return offer.String(), &projects, nil
}

type standingDirectionChanged struct{}

func (*standingDirectionChanged) Error() string {
	return "Standing operator guidance changed before this plan could apply."
}

func (*standingDirectionChanged) PermanentNoLaunch() bool { return true }

// Move the existing planning slot to a fresh request while retaining the
// unapplied result and its journal under their original identity.
func (s *Service) replaceStandingDirectionPlan(tx *sql.Tx, j job, text string, payload []byte) error {
	p := *j.Request.BacklogPlan
	current, err := backlogSnapshotCurrent(tx, p.SnapshotID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE jobs SET status='completed',result=?,diagnostic=? WHERE id=?`, payload, (&standingDirectionChanged{}).Error(), j.ID); err != nil {
		return err
	}
	if !current {
		return s.reconcileAfterCompletion(tx, j.Project)
	}
	var owns bool
	if p.PreparationOnly {
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_stall_preparation_turns WHERE job_id=? AND snapshot_id=?)`, j.ID, p.SnapshotID).Scan(&owns)
	} else {
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_plan_turns WHERE source_id=? AND snapshot_id=? AND first_ordinal=?)`, j.Source, p.SnapshotID, p.Cursor).Scan(&owns)
	}
	if err != nil || !owns {
		return err
	}
	req, source := j.Request, newID()
	req.ID = newID()
	p.StandingGuidance, req.BacklogPlan = text, &p
	if err := addMessage(tx, source, "service", j.Agent, "system", "Reassess the existing saved plan using the updated operator guidance.", j.Project, ""); err != nil {
		return err
	}
	if err := insertQueuedJob(tx, req, source); err != nil {
		return err
	}
	if p.PreparationOnly {
		_, err = tx.Exec(`UPDATE backlog_stall_preparation_turns SET job_id=? WHERE job_id=? AND snapshot_id=?`, req.ID, j.ID, p.SnapshotID)
	} else {
		_, err = tx.Exec(`UPDATE backlog_plan_turns SET source_id=? WHERE source_id=? AND snapshot_id=? AND first_ordinal=?`, source, j.Source, p.SnapshotID, p.Cursor)
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO backlog_standing_direction_plan_refreshes(old_job_id,new_job_id) VALUES(?,?)`, j.ID, req.ID)
	return err
}

func standingDirectionActionError(err error) error {
	if errors.Is(err, errConflict) || errors.Is(err, errInvalid) {
		return fmt.Errorf("%w: %v", errWorkflow, err)
	}
	return err
}

func ordinaryPOStandingGuidance(j job) bool {
	return j.Request.Role == "po" && j.Project != "" && j.Task != "" &&
		(j.Kind == "assignment" || j.Kind == "po_continue" || j.Kind == "po_followup") &&
		!j.Request.ReportOnly && !j.Request.PlanRetirementOnly
}

func currentPOProjectStandingGuidance(tx *sql.Tx, j job) (string, error) {
	var current bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM projects p
        JOIN agents a ON a.id=p.po_id AND a.project_id=p.id AND a.role='po'
        WHERE p.id=? AND p.po_id=? AND p.stopped=0
        AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id))`, j.Project, j.Agent).Scan(&current); err != nil || !current {
		return "", err
	}
	return standingDirectionContext(tx, j.Project, "")
}

func offeredStandingGuidanceProject(req runtimeapi.Request, project string) bool {
	return req.StandingGuidanceProjectIDs == nil || slices.Contains(*req.StandingGuidanceProjectIDs, project)
}
