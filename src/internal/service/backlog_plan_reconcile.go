package service

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"agentchat/src/internal/runtimeapi"
)

// Match the fixed diagnostic persisted by the native adapter for the failed
// legacy planner. This confirms rejection before app effects, not tool history.
const rejectedBacklogPlanDiagnostic = "Native output contained an action outside the recorded role; inspect the result before any new run."

func (s *Service) reconcileBacklogPlan(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 5 ||
		len(r.PostForm["id"]) != 1 || len(r.PostForm["snapshot"]) != 1 || len(r.PostForm["job"]) != 1 ||
		len(r.PostForm["evidence"]) != 1 || len(r.PostForm["acknowledge_prior_uncertainty"]) != 1 ||
		r.PostForm.Get("acknowledge_prior_uncertainty") != "true" {
		http.Error(w, "Expected the exact snapshot, failed job and acknowledgment of unresolved prior effects.", http.StatusBadRequest)
		return
	}
	project := r.PathValue("id")
	request, snapshot, priorJob := r.PostForm.Get("id"), r.PostForm.Get("snapshot"), r.PostForm.Get("job")
	evidence := strings.TrimSpace(r.PostForm.Get("evidence"))
	if !projectID.MatchString(project) || !continuationID.MatchString(request) || !continuationID.MatchString(snapshot) ||
		!continuationID.MatchString(priorJob) || evidence == "" || !utf8.ValidString(evidence) || len(evidence) > 4096 {
		http.Error(w, "Invalid reconciliation identity or evidence.", http.StatusBadRequest)
		return
	}
	note := "The operator acknowledged unresolved external effects from the prior plan attempt and authorized one new planning-only turn for this pinned snapshot.\n\n" + evidence
	created := false
	err := s.write(func(tx *sql.Tx) error {
		var savedProject, savedSnapshot, savedPrior, savedNote string
		e := tx.QueryRow(`SELECT b.project_id,r.snapshot_id,r.prior_job_id,m.text FROM backlog_plan_reconciliations r
			JOIN backlog_snapshots b ON b.id=r.snapshot_id JOIN messages m ON m.id=r.request_id
			WHERE r.request_id=? AND m.sender='operator' AND m.role='operator' AND m.project_id=b.project_id`, request).
			Scan(&savedProject, &savedSnapshot, &savedPrior, &savedNote)
		if e == nil {
			if savedProject == project && savedSnapshot == snapshot && savedPrior == priorJob && savedNote == note {
				return nil
			}
			return errConflict
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		var used int
		if e = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM messages WHERE id=?) OR
			EXISTS(SELECT 1 FROM backlog_plan_reconciliations WHERE snapshot_id=? OR prior_job_id=?)`, request, snapshot, priorJob).Scan(&used); e != nil {
			return e
		}
		if used != 0 {
			return errConflict
		}
		active, e := backlogSnapshotCurrent(tx, snapshot)
		if e != nil {
			return e
		}
		if !active {
			return errConflict
		}
		var priorSource, po string
		e = tx.QueryRow(`SELECT turn.source_id,b.po_id
			FROM backlog_snapshots b JOIN backlog_plan_turns turn ON turn.snapshot_id=b.id AND turn.first_ordinal=0
			JOIN jobs j ON j.source_id=turn.source_id AND j.project_id=b.project_id AND j.agent_id=b.po_id
			JOIN job_attempt_timing timing ON timing.job_id=j.id AND timing.ordinal=(SELECT max(a.ordinal) FROM job_attempt_timing a WHERE a.job_id=j.id)
			JOIN task_origins origin ON origin.task_id=b.parent_id AND origin.message_id=b.id
			JOIN messages source ON source.id=j.source_id AND source.project_id=b.project_id AND source.recipient=b.po_id AND source.sender='service' AND source.role='system' AND source.task_id IS NULL
			WHERE b.id=? AND b.project_id=? AND j.id=? AND j.kind=? AND j.task_id IS NULL
			AND j.status='uncertain' AND j.result IS NULL AND j.diagnostic=?
			AND timing.invoked_at IS NOT NULL AND timing.returned_at>=timing.invoked_at
			AND timing.settled_at>=timing.returned_at AND timing.outcome='uncertain'
			AND (SELECT count(*) FROM backlog_plan_turns q WHERE q.snapshot_id=b.id)=1
			AND (SELECT count(*) FROM jobs q WHERE q.source_id=turn.source_id)=1
			AND EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id AND i.ordinal=0)
			AND NOT EXISTS(SELECT 1 FROM backlog_snapshot_issues i WHERE i.snapshot_id=b.id AND
				(i.disposition<>'' OR i.worker_id<>'' OR i.work_title<>'' OR i.brief<>'' OR i.reason<>'' OR i.child_id IS NOT NULL))
			AND NOT EXISTS(SELECT 1 FROM backlog_issue_dependencies d WHERE d.snapshot_id=b.id)
			AND NOT EXISTS(SELECT 1 FROM po_work_items i WHERE i.parent_task_id=b.parent_id)
			AND NOT EXISTS(SELECT 1 FROM jobs q WHERE q.task_id=b.parent_id AND q.status IN ('pending','submitted','running','uncertain'))
			AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=j.id)`,
			snapshot, project, priorJob, runtimeapi.BacklogPlanKind, rejectedBacklogPlanDiagnostic).Scan(&priorSource, &po)
		if errors.Is(e, sql.ErrNoRows) {
			return errConflict
		}
		if e != nil {
			return e
		}
		if e = addMessage(tx, request, operator, po, "operator", note, project, ""); e != nil {
			return e
		}
		if e = s.scheduleBacklogPlanTurn(tx, snapshot, priorSource); e != nil {
			return e
		}
		var replacement string
		e = tx.QueryRow(`SELECT j.id FROM backlog_plan_turns turn JOIN jobs j ON j.source_id=turn.source_id
			WHERE turn.snapshot_id=? AND turn.first_ordinal=0 AND turn.source_id<>?
			AND j.kind=? AND j.agent_id=? AND j.project_id=? AND j.status='pending'`,
			snapshot, priorSource, runtimeapi.BacklogPlanKind, po, project).Scan(&replacement)
		if errors.Is(e, sql.ErrNoRows) {
			return errConflict
		}
		if e != nil {
			return e
		}
		_, e = tx.Exec(`INSERT INTO backlog_plan_reconciliations(request_id,snapshot_id,prior_job_id,replacement_job_id) VALUES(?,?,?,?)`,
			request, snapshot, priorJob, replacement)
		created = e == nil
		return e
	})
	if err != nil {
		if errors.Is(err, errConflict) || errors.Is(err, errWorkflow) || errors.Is(err, errAbsent) {
			http.Error(w, "Snapshot reconciliation unavailable for this attempt or current authority.", http.StatusConflict)
		} else {
			httpFailure(w, err)
		}
		return
	}
	w.WriteHeader(http.StatusAccepted)
	if created {
		s.signal()
	}
}
