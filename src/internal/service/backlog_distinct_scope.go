package service

import (
	"database/sql"
	"errors"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"
)

type distinctTaskProof struct{ task, work, receipt, review, report, originalBrief string }

func issueTokenInTitle(title, issue string) bool {
	s := strings.ToUpper(title)
	for from := 0; from <= len(s)-len(issue); {
		i := strings.Index(s[from:], issue)
		if i < 0 {
			return false
		}
		i += from
		end := i + len(issue)
		alnum := func(b byte) bool { return b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' }
		if (i == 0 || !alnum(s[i-1])) && (end == len(s) || !alnum(s[end])) {
			return true
		}
		from = i + 1
	}
	return false
}
func backlogIssueOverlaps(tx *sql.Tx, snapshot, project, parent, issue, ownChild string) ([]string, error) {
	type candidate struct {
		id, title string
		exact     bool
	}
	// Earlier snapshots have a durable source/issue binding. Only historical
	// tasks without a comparable snapshot binding use the old title-token fence.
	rows, err := querySlice(tx, `WITH recorded AS (
		SELECT old_issue.child_id,MAX(old.source_project=current.source_project AND old_issue.issue_id=?) AS matches
		FROM backlog_snapshots old JOIN backlog_snapshots current ON current.id=? AND current.project_id=old.project_id
		JOIN backlog_bound_children old_issue ON old_issue.snapshot_id=old.id AND old_issue.child_id IS NOT NULL
		GROUP BY old_issue.child_id)
		SELECT t.id,t.title,COALESCE(recorded.matches,0) FROM tasks t LEFT JOIN recorded ON recorded.child_id=t.id
		WHERE t.project_id=? AND t.id<>? AND t.id<>? AND (recorded.matches=1 OR (recorded.child_id IS NULL AND instr(upper(t.title),?)>0))
		AND NOT EXISTS(SELECT 1 FROM backlog_issue_preparations prep WHERE prep.snapshot_id=? AND prep.issue_id=? AND prep.child_id=t.id)
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='task' AND x.id=t.id) ORDER BY t.id`, func(r *sql.Rows) (candidate, error) {
		var c candidate
		err := r.Scan(&c.id, &c.title, &c.exact)
		return c, err
	}, issue, snapshot, project, parent, ownChild, issue, snapshot, issue)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, r := range rows {
		if r.exact || issueTokenInTitle(r.title, issue) {
			ids = append(ids, r.id)
		}
	}
	return ids, nil
}
func distinctAcceptedTask(tx *sql.Tx, project, po, task string) (distinctTaskProof, bool, error) {
	var p distinctTaskProof
	p.task = task
	err := tx.QueryRow(`SELECT w.id,m.id,r.id,ar.message_id,COALESCE((SELECT text FROM jobs first JOIN messages assignment ON assignment.id=first.source_id
     WHERE first.task_id=c.id AND first.project_id=c.project_id AND first.kind='work' ORDER BY first.rowid LIMIT 1),input.text) FROM tasks c JOIN projects p ON p.id=c.project_id AND p.po_id=? JOIN po_work_items i ON i.child_task_id=c.id JOIN jobs w ON w.task_id=c.id AND w.project_id=c.project_id AND w.kind='work' AND w.status='completed' AND COALESCE(w.diagnostic,'')='' JOIN messages input ON input.id=w.source_id AND input.task_id=c.id AND input.project_id=c.project_id JOIN messages m ON m.task_id=c.id AND m.project_id=c.project_id AND m.sender=w.agent_id AND m.recipient=p.po_id AND m.role='worker' AND m.seq>input.seq JOIN jobs r ON COALESCE((SELECT upgraded.original_receipt_id FROM stalled_receipt_revision_upgrades upgraded WHERE upgraded.review_job_id=r.id),(SELECT old.source_id FROM backlog_stalled_review_recoveries recovery JOIN jobs old ON old.id=recovery.failed_job_id WHERE recovery.review_job_id=r.id),(SELECT e.receipt_id FROM receipt_evidence_requests e WHERE e.reassessment_job_id=r.id),r.source_id)=m.id AND r.task_id=c.id AND r.project_id=c.project_id AND r.agent_id=p.po_id AND r.kind='review' AND r.status='completed' AND COALESCE(r.diagnostic,'')='' AND r.rowid>w.rowid JOIN accepted_task_reports ar ON ar.task_id=c.id AND ar.job_id=r.id JOIN messages report ON report.id=ar.message_id AND report.task_id=c.id AND report.project_id=c.project_id AND report.sender=p.po_id AND report.recipient=p.po_id AND report.role='po' AND report.seq>m.seq WHERE c.id=? AND c.project_id=? AND c.status='completed' AND c.owner_id=p.po_id AND NOT EXISTS(SELECT 1 FROM po_work_items nested WHERE nested.parent_task_id=c.id)  AND m.room_id=('dm:'||CASE WHEN m.sender<m.recipient THEN m.sender||':'||m.recipient ELSE m.recipient||':'||m.sender END) AND (SELECT count(*) FROM accepted_task_reports x WHERE x.task_id=c.id)=1 AND ((NOT EXISTS(SELECT 1 FROM stalled_receipt_revisions revision JOIN jobs corrected ON corrected.id=revision.work_job_id WHERE corrected.task_id=c.id)
      AND (SELECT count(*) FROM jobs x WHERE x.task_id=c.id AND x.kind='work')=1
      AND (SELECT count(*) FROM messages x WHERE x.task_id=c.id AND x.sender=w.agent_id AND x.recipient=p.po_id AND x.role='worker')=1)
    OR EXISTS(SELECT 1 FROM stalled_receipt_revisions revision WHERE revision.work_job_id=w.id AND revision.result_receipt_id=m.id)) AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=c.id AND x.status IN ('pending','submitted','running')) AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=c.id AND h.status='active') AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=c.id AND a.status='pending') AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='task' AND x.id=c.id) OR (x.kind='agent' AND x.id IN (w.agent_id,p.po_id)) OR (x.kind='job' AND x.id IN (w.id,r.id)))`, po, task, project).Scan(&p.work, &p.receipt, &p.review, &p.report, &p.originalBrief)
	if errors.Is(err, sql.ErrNoRows) {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	var uncertain, recoveredRejection int
	err = tx.QueryRow(`SELECT count(*), count(recovery.failed_job_id) FROM jobs old
		LEFT JOIN backlog_stalled_review_recoveries recovery ON recovery.failed_job_id=old.id AND recovery.review_job_id=?
		 AND old.kind='review' AND old.agent_id=? AND old.project_id=? AND old.source_id=?
		 AND old.result IS NULL AND old.diagnostic=?
		WHERE old.task_id=? AND old.status='uncertain'`,
		p.review, po, project, p.receipt, nativeStalledReviewRejected, task).Scan(&uncertain, &recoveredRejection)
	if err != nil || uncertain != recoveredRejection {
		return p, false, err
	}
	if uncertain == 0 {
		proven, err := workspaceSourceProven(tx, p.work)
		if err != nil || proven {
			return p, proven, err
		}
	}
	// The native pre-apply rejection stays uncertain in the ledger. Only the
	// accepted fresh review can clear its veto for distinct planning; validate
	// the original receipt and fence below before treating it as evidence.
	// A recovered receipt is evidence for scheduling distinct saved work.
	// It does not change the separate proof needed to reuse a workspace.
	review := job{ID: p.review, Kind: "review", Agent: po, Project: project, Task: task}
	err = tx.QueryRow(`SELECT fresh.source_id FROM jobs fresh
		JOIN backlog_stall_preparation_rows slice ON slice.child_id=fresh.task_id
		JOIN backlog_snapshots saved ON saved.id=slice.snapshot_id AND saved.project_id=fresh.project_id AND saved.po_id=fresh.agent_id
		JOIN po_work_items child ON child.child_task_id=slice.child_id AND child.parent_task_id=saved.parent_id
		WHERE fresh.id=? AND fresh.project_id=? AND fresh.agent_id=? AND fresh.task_id=?
		  AND EXISTS(SELECT 1 FROM job_attempt_timing attempt WHERE attempt.job_id=fresh.id AND attempt.invoked_at IS NOT NULL)`,
		review.ID, project, po, task).Scan(&review.Source)
	if errors.Is(err, sql.ErrNoRows) {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	receipt, err := stalledReviewReceiptSource(tx, review)
	return p, err == nil && receipt != review.Source && receipt == p.receipt, err
}

type distinctPlanBinding struct{ project, parent, po, revision, worker, title, brief, child, plan string }

func backlogDistinctBinding(tx *sql.Tx, snapshot, issue string) (distinctPlanBinding, bool, error) {
	var b distinctPlanBinding
	var ordinal int
	err := tx.QueryRow(`SELECT s.project_id,s.parent_id,s.po_id,i.revision,COALESCE(staff.new_worker_id,i.worker_id),i.work_title,i.brief,COALESCE(i.child_id,''),i.ordinal FROM backlog_snapshots s JOIN backlog_snapshot_issues i ON i.snapshot_id=s.id LEFT JOIN snapshot_staffing_current staff ON staff.snapshot_id=i.snapshot_id AND staff.issue_id=i.issue_id WHERE s.id=? AND i.issue_id=? AND i.disposition='ready'`, snapshot, issue).Scan(&b.project, &b.parent, &b.po, &b.revision, &b.worker, &b.title, &b.brief, &b.child, &ordinal)
	if errors.Is(err, sql.ErrNoRows) {
		return b, false, nil
	}
	if err != nil {
		return b, false, err
	}
	ok, err := backlogSnapshotCurrent(tx, snapshot)
	if err != nil || !ok {
		return b, false, err
	}
	var count int
	err = tx.QueryRow(`SELECT count(*),COALESCE(min(j.id),'') FROM backlog_plan_turns t JOIN jobs j ON j.source_id=t.source_id AND j.kind='po_backlog_plan' AND j.project_id=? AND j.agent_id=? AND j.status='completed' AND COALESCE(j.diagnostic,'')='' AND j.result IS NOT NULL WHERE t.snapshot_id=? AND t.first_ordinal<=? AND ?<t.first_ordinal+24`, b.project, b.po, snapshot, ordinal, ordinal).Scan(&count, &b.plan)
	return b, count == 1, err
}

func backlogDistinctValid(tx *sql.Tx, snapshot, issue string) (bool, error) {
	b, ok, err := backlogDistinctBinding(tx, snapshot, issue)
	if err != nil || !ok {
		return false, err
	}
	var request, revision, worker, title, brief, plan string
	err = tx.QueryRow(`SELECT request_id,revision,worker_id,work_title,brief,plan_job_id FROM backlog_distinct_scopes WHERE snapshot_id=? AND issue_id=?`, snapshot, issue).Scan(&request, &revision, &worker, &title, &brief, &plan)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if revision != b.revision || worker != b.worker || title != b.title || brief != b.brief || plan != b.plan {
		return false, nil
	}
	overlaps, err := backlogIssueOverlaps(tx, snapshot, b.project, b.parent, issue, b.child)
	if err != nil {
		return false, err
	}
	var count int
	if err = tx.QueryRow(`SELECT count(*) FROM backlog_distinct_scope_tasks WHERE request_id=?`, request).Scan(&count); err != nil {
		return false, err
	}
	if len(overlaps) == 0 || len(overlaps) != count {
		return false, nil
	}
	for _, id := range overlaps {
		p, valid, e := distinctAcceptedTask(tx, b.project, b.po, id)
		if e != nil {
			return false, e
		}
		if !valid || strings.TrimSpace(p.originalBrief) == strings.TrimSpace(b.brief) {
			return false, nil
		}
		var n int
		e = tx.QueryRow(`SELECT count(*) FROM backlog_distinct_scope_tasks WHERE request_id=? AND task_id=? AND work_job_id=? AND receipt_id=? AND review_job_id=? AND report_id=?`, request, id, p.work, p.receipt, p.review, p.report).Scan(&n)
		if e != nil {
			return false, e
		}
		if n != 1 {
			return false, nil
		}
	}
	return true, nil
}

// The authenticated operator names every exact overlapping accepted task and
// explicitly attests that the immutable planned brief is a distinct scope.
func (s *Service) reconcileBacklogDistinctScope(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil || len(r.PostForm) != 5 || len(r.PostForm["id"]) != 1 || len(r.PostForm["snapshot"]) != 1 || len(r.PostForm["issue"]) != 1 || len(r.PostForm["evidence"]) != 1 {
		http.Error(w, "Invalid scope reconciliation", 400)
		return
	}
	id, snapshot, issue, evidence, project := r.PostForm.Get("id"), r.PostForm.Get("snapshot"), r.PostForm.Get("issue"), strings.TrimSpace(r.PostForm.Get("evidence")), r.PathValue("id")
	tasks := append([]string(nil), r.PostForm["task_id"]...)
	sort.Strings(tasks)
	if !continuationID.MatchString(id) || !continuationID.MatchString(snapshot) || !backlogIssueID.MatchString(issue) || !projectID.MatchString(project) || evidence == "" || len(evidence) > 4096 || !utf8.ValidString(evidence) || len(tasks) == 0 || len(tasks) > 64 {
		http.Error(w, "Invalid scope reconciliation", 400)
		return
	}
	for i, v := range tasks {
		if !continuationID.MatchString(v) || (i > 0 && tasks[i-1] == v) {
			http.Error(w, "Invalid task identities", 400)
			return
		}
	}
	created := false
	err := s.write(func(tx *sql.Tx) error {
		var oldSnapshot, oldIssue, oldProject, oldText string
		e := tx.QueryRow(`SELECT d.snapshot_id,d.issue_id,s.project_id,m.text FROM backlog_distinct_scopes d JOIN backlog_snapshots s ON s.id=d.snapshot_id JOIN messages m ON m.id=d.request_id AND m.sender='operator' AND m.role='operator' WHERE d.request_id=?`, id).Scan(&oldSnapshot, &oldIssue, &oldProject, &oldText)
		if e == nil {
			if oldSnapshot != snapshot || oldIssue != issue || oldProject != project || oldText != evidence {
				return errConflict
			}
			saved, e := querySlice(tx, `SELECT task_id FROM backlog_distinct_scope_tasks WHERE request_id=? ORDER BY task_id`, func(rows *sql.Rows) (string, error) { var x string; e := rows.Scan(&x); return x, e }, id)
			if e != nil {
				return e
			}
			if len(saved) != len(tasks) {
				return errConflict
			}
			for i := range tasks {
				if saved[i] != tasks[i] {
					return errConflict
				}
			}
			return nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		b, ok, e := backlogDistinctBinding(tx, snapshot, issue)
		if e != nil {
			return e
		}
		if !ok || b.project != project || b.child != "" {
			return errConflict
		}
		var busy int
		if e = tx.QueryRow(`SELECT count(*) FROM jobs j WHERE j.agent_id=? AND j.kind='work' AND j.status='uncertain'`, b.worker).Scan(&busy); e != nil {
			return e
		}
		if busy != 0 {
			return errConflict
		}
		var used int
		if e = tx.QueryRow(`SELECT (SELECT count(*) FROM messages WHERE id=?)+(SELECT count(*) FROM backlog_distinct_scopes WHERE snapshot_id=? AND issue_id=?)`, id, snapshot, issue).Scan(&used); e != nil {
			return e
		}
		if used != 0 {
			return errConflict
		}
		overlaps, e := backlogIssueOverlaps(tx, snapshot, project, b.parent, issue, "")
		if e != nil {
			return e
		}
		if len(overlaps) != len(tasks) {
			return errConflict
		}
		for i := range tasks {
			if tasks[i] != overlaps[i] {
				return errConflict
			}
		}
		proofs := make([]distinctTaskProof, 0, len(tasks))
		for _, task := range tasks {
			p, valid, e := distinctAcceptedTask(tx, project, b.po, task)
			if e != nil {
				return e
			}
			if !valid || strings.TrimSpace(p.originalBrief) == strings.TrimSpace(b.brief) {
				return errConflict
			}
			proofs = append(proofs, p)
		}
		if e = addMessage(tx, id, operator, b.po, "operator", evidence, project, b.parent); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO backlog_distinct_scopes(request_id,snapshot_id,issue_id,revision,worker_id,work_title,brief,plan_job_id) VALUES(?,?,?,?,?,?,?,?)`, id, snapshot, issue, b.revision, b.worker, b.title, b.brief, b.plan); e != nil {
			return e
		}
		for _, p := range proofs {
			if _, e = tx.Exec(`INSERT INTO backlog_distinct_scope_tasks(request_id,task_id,work_job_id,receipt_id,review_job_id,report_id) VALUES(?,?,?,?,?,?)`, id, p.task, p.work, p.receipt, p.review, p.report); e != nil {
				return e
			}
		}
		valid, e := backlogDistinctValid(tx, snapshot, issue)
		if e != nil {
			return e
		}
		if !valid {
			return errConflict
		}
		if e = s.admitBacklogReady(tx, snapshot); e != nil {
			return e
		}
		created = true
		return nil
	})
	if err != nil {
		if errors.Is(err, errConflict) || errors.Is(err, errAbsent) || errors.Is(err, errWorkflow) {
			http.Error(w, "Scope reconciliation unavailable", 409)
		} else {
			http.Error(w, "Scope reconciliation failed", 500)
		}
		return
	}
	w.WriteHeader(http.StatusAccepted)
	if created {
		s.signal()
	}
}
