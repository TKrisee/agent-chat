package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type localHoldDecisionReview struct {
	id, hold, review, progress, project, task string
}

func (s *Service) reviewLocalHoldDecision(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	fields := []string{"id", "hold", "review", "progress", "project"}
	if err := r.ParseForm(); err != nil || len(r.PostForm) != len(fields) {
		http.Error(w, "Invalid local hold review.", http.StatusBadRequest)
		return
	}
	for _, field := range fields {
		value := r.PostForm.Get(field)
		if len(r.PostForm[field]) != 1 || value == "" || (field != "project" && !continuationID.MatchString(value)) {
			http.Error(w, "Invalid local hold review.", http.StatusBadRequest)
			return
		}
	}
	in := localHoldDecisionReview{
		id: r.PostForm.Get("id"), hold: r.PostForm.Get("hold"), review: r.PostForm.Get("review"),
		progress: r.PostForm.Get("progress"), project: r.PostForm.Get("project"), task: r.PathValue("id"),
	}
	if !continuationID.MatchString(in.task) {
		http.Error(w, "Invalid local hold review.", http.StatusBadRequest)
		return
	}
	var jobID string
	err := s.writeCurrentRow("task", in.task, func(tx *sql.Tx) error {
		var prior localHoldDecisionReview
		err := tx.QueryRow(`SELECT x.request_id,x.hold_job_id,x.prior_job_id,x.progress_id,j.project_id,j.task_id,j.id
		 FROM local_hold_decision_reviews x JOIN jobs j ON j.id=x.job_id WHERE x.request_id=? OR x.hold_job_id=?`,
			in.id, in.hold).Scan(&prior.id, &prior.hold, &prior.review, &prior.progress, &prior.project, &prior.task, &jobID)
		if err == nil {
			if prior == in {
				return nil
			}
			return errConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		jobID, err = s.enqueueLocalHoldDecisionReview(tx, in)
		return err
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	s.signal()
	respond(w, http.StatusAccepted, struct {
		JobID string `json:"job_id"`
	}{jobID})
}

// localHoldDecisionEvidence checks the current hold, assignment and latest
// explicitly shared PO progress at admission, launch, and apply.
func (s *Service) localHoldDecisionEvidence(tx *sql.Tx, in localHoldDecisionReview, exclude string) (runtimeapi.Message, bool, error) {
	var evidence runtimeapi.Message
	h, active, err := s.activeTaskHold(tx, in.task)
	if err != nil || !active || h.legacy || h.job != in.hold || h.project != in.project {
		return evidence, false, err
	}
	allowed, err := s.holdCanResolveExcluding(tx, h, exclude, false)
	if err != nil || !allowed {
		return evidence, false, err
	}
	err = tx.QueryRow(`SELECT m.id,m.sender,m.role,m.text FROM task_local_supervisions x
	 JOIN task_local_holds l ON l.job_id=x.hold_job_id
	 JOIN jobs held ON held.id=x.hold_job_id AND held.status='completed' AND COALESCE(held.diagnostic,'')=''
	 JOIN jobs j ON j.id=? AND j.source_id=x.source_id AND j.agent_id='root' AND j.kind='task_blocked'
	   AND j.task_id=? AND j.project_id=? AND j.status='completed' AND COALESCE(j.diagnostic,'')=''
	 JOIN direct_root_assignments d ON d.task_id=COALESCE((SELECT parent_task_id FROM po_work_items WHERE child_task_id=j.task_id),j.task_id)
	   AND d.project_id=j.project_id AND d.po_id=? AND d.assignment_id=?
	 JOIN task_origins o ON o.task_id=d.task_id AND o.message_id=d.origin_id
	 JOIN messages m ON m.id=? AND m.task_id=j.task_id AND m.project_id=j.project_id AND m.sender=d.po_id
	   AND m.recipient='root' AND m.role='po' AND m.room_id=? AND length(trim(m.text))>0
	 JOIN po_explicit_progress progress ON progress.message_id=m.id
	 WHERE x.hold_job_id=? AND x.source_id=? AND x.recovery_task_id IS NULL
	 AND COALESCE((SELECT status FROM project_goals WHERE project_id=j.project_id),'')=d.goal_status
	 AND COALESCE((SELECT revision FROM project_goal_revisions WHERE project_id=j.project_id),'')=d.goal_revision
	 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id IN (j.task_id,d.task_id))
	   OR (r.kind='agent' AND r.id=d.po_id) OR (r.kind='job' AND r.id IN (held.id,j.id,d.root_job_id)))
	 AND NOT EXISTS(SELECT 1 FROM jobs u WHERE u.project_id=j.project_id AND u.status='uncertain'
	   AND NOT EXISTS(SELECT 1 FROM local_hold_decision_reviews r JOIN task_holds reviewed ON reviewed.job_id=r.hold_job_id
	     WHERE r.job_id=u.id AND reviewed.project_id=u.project_id AND reviewed.task_id=u.task_id
	     AND u.kind='`+runtimeapi.LocalHoldDecisionReviewKind+`' AND u.agent_id='root')
	   AND NOT EXISTS(SELECT 1 FROM local_hold_answer_assessments a JOIN local_hold_operator_approvals b ON b.approval_id=a.approval_id
	     JOIN task_holds assessed ON assessed.job_id=b.hold_job_id WHERE a.job_id=u.id
	     AND assessed.project_id=u.project_id AND assessed.task_id=u.task_id AND assessed.po_id=u.agent_id
	     AND u.kind='`+runtimeapi.LocalHoldAnswerAssessmentKind+`'))
	 AND NOT EXISTS(SELECT 1 FROM local_hold_operator_approvals a WHERE a.hold_job_id=held.id)
	 AND NOT EXISTS(SELECT 1 FROM local_hold_investigations i WHERE i.hold_job_id=held.id)
	 AND NOT EXISTS(SELECT 1 FROM po_technical_hold_reviews r WHERE r.hold_job_id=held.id)
	 AND NOT EXISTS(SELECT 1 FROM po_explicit_progress newer JOIN messages n ON n.id=newer.message_id
	   WHERE n.task_id=m.task_id AND n.project_id=m.project_id AND n.sender=m.sender AND n.recipient=m.recipient
	     AND n.role=m.role AND n.room_id=m.room_id AND n.seq>m.seq AND length(trim(n.text))>0)
	 AND m.seq>COALESCE((SELECT max(note.seq) FROM task_holds old JOIN po_followups f ON f.trigger_id=old.job_id
	   JOIN messages note ON note.id=f.source_id WHERE old.task_id=m.task_id AND old.status='resolved'),0)`,
		in.review, in.task, in.project, h.po, h.assignment, in.progress, directRoomForPO(h.po), in.hold, h.rootSource).
		Scan(&evidence.ID, &evidence.Sender, &evidence.Role, &evidence.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return evidence, false, nil
	}
	return evidence, err == nil, err
}

func (s *Service) enqueueLocalHoldDecisionReview(tx *sql.Tx, in localHoldDecisionReview) (string, error) {
	evidence, current, err := s.localHoldDecisionEvidence(tx, in, "")
	if err != nil {
		return "", err
	}
	if !current || !s.runtimeReady() {
		return "", errConflict
	}
	prior, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=?`, in.review))
	if err != nil {
		return "", err
	}
	var payload []byte
	if err = tx.QueryRow(`SELECT result FROM jobs WHERE id=?`, in.review).Scan(&payload); err != nil {
		return "", err
	}
	result, err := decodePersistedResult(payload)
	if err != nil || len(result.Actions) != 0 || len(result.Attachments) != 0 {
		return "", errConflict
	}
	if err = prior.decodeRequest(); err != nil || !prior.Request.LocalHoldSupervisor ||
		!slices.ContainsFunc(prior.Request.Context, func(m runtimeapi.Message) bool {
			return m.ID == evidence.ID && m.Sender == evidence.Sender && m.Role == evidence.Role && m.Text == evidence.Text
		}) {
		return "", errConflict
	}
	manager, err := getAgent(tx, root)
	if err != nil {
		return "", err
	}
	source := newID()
	if err = addMessage(tx, source, "service", root, "system", "Review the one pinned project-owner question for the active local hold.", in.project, in.task); err != nil {
		return "", err
	}
	req := runtimeapi.Request{
		ID: newID(), AgentID: root, Role: "root", ProjectID: in.project, TaskID: in.task,
		Kind: runtimeapi.LocalHoldDecisionReviewKind, Workspace: s.workspace("_root"), Model: manager.Model, Effort: manager.Effort,
		Context: []runtimeapi.Message{evidence}, LocalHoldDecisionRefs: []string{evidence.ID},
		Instructions: "Review only the pinned project-owner progress. If it asks the operator for a concrete input or decision genuinely outside project authority, return one informational request_approval using its exact message ID in reply_to. Describe the specific ask, scope and options supported by that progress. Keep all existing holds, prior decisions and restrictions intact. Always leave summary text and attachments empty. Leave actions empty if no supported operator question exists. Do not run tools, perform work, contact external services or start any other action.",
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	if _, err = tx.Exec(`INSERT INTO jobs(id,agent_id,project_id,task_id,source_id,kind,status,request,next_at)
	 VALUES(?,?,?,?,?,?,'pending',?,?)`, req.ID, root, in.project, in.task, source, req.Kind, body, now()); err != nil {
		return "", err
	}
	_, err = tx.Exec(`INSERT INTO local_hold_decision_reviews(request_id,hold_job_id,prior_job_id,progress_id,job_id)
	 VALUES(?,?,?,?,?)`, in.id, in.hold, in.review, in.progress, req.ID)
	return req.ID, err
}

func (s *Service) localHoldDecisionReviewCurrent(tx *sql.Tx, j job) (localHoldDecisionReview, bool, error) {
	in := localHoldDecisionReview{task: j.Task, project: j.Project}
	if j.Agent != root {
		return in, false, nil
	}
	err := tx.QueryRow(`SELECT x.hold_job_id,x.prior_job_id,x.progress_id FROM local_hold_decision_reviews x
	 JOIN jobs j ON j.id=x.job_id WHERE j.id=? AND j.source_id=? AND j.kind=? AND j.project_id=? AND j.task_id=?`,
		j.ID, j.Source, runtimeapi.LocalHoldDecisionReviewKind, j.Project, j.Task).Scan(&in.hold, &in.review, &in.progress)
	if errors.Is(err, sql.ErrNoRows) {
		return in, false, nil
	}
	if err != nil {
		return in, false, err
	}
	evidence, current, err := s.localHoldDecisionEvidence(tx, in, j.ID)
	current = current && len(j.Request.Context) == 1 && j.Request.Context[0].ID == evidence.ID &&
		j.Request.Context[0].Text == evidence.Text && j.Request.Context[0].Sender == evidence.Sender &&
		j.Request.Context[0].Role == evidence.Role && slices.Equal(j.Request.LocalHoldDecisionRefs, []string{evidence.ID})
	return in, current, err
}

func (s *Service) applyLocalHoldDecisionReview(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	in, current, err := s.localHoldDecisionReviewCurrent(tx, j)
	if err != nil {
		return err
	}
	if !current || len(result.Actions) > 1 || len(result.Attachments) != 0 || len(files) != 0 || strings.TrimSpace(result.Text) != "" {
		return fmt.Errorf("%w: local hold decision review is stale or outside its allowed result", errWorkflow)
	}
	if len(result.Actions) == 0 {
		return nil
	}
	action := result.Actions[0]
	if action.Type != "request_approval" || action.Project != j.Project || action.Task != "" ||
		(action.Recipient != "" && action.Recipient != operator) || strings.TrimSpace(action.Title) == "" || len(action.Title) > 250 ||
		strings.TrimSpace(action.Body) == "" || len(action.Body) > 4096 ||
		!slices.Contains(j.Request.LocalHoldDecisionRefs, action.ReplyTo) || len(action.DependsOn) != 0 {
		return fmt.Errorf("%w: local hold decision review requires one pinned informational question", errWorkflow)
	}
	return recordLocalHoldApproval(tx, j, in.hold, action)
}
