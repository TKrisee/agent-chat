package service

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type localCandidateRowInput struct {
	TrackerSource string `json:"tracker_source"`
	Issue         string `json:"issue_id"`
	Revision      string `json:"issue_revision"`
	Title         string `json:"title"`
	Brief         string `json:"brief"`
}

type localCandidateRow struct {
	localCandidateRowInput
	key, workerJob, disposition string
}

func validateLocalCandidateRows(rows []localCandidateRowInput) error {
	if len(rows) > runtimeapi.LocalCandidateRowLimit {
		return fmt.Errorf("%w: too many local candidate issue rows", errInvalid)
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if !issueSourcePattern.MatchString(row.TrackerSource) || len(row.TrackerSource) > 128 ||
			!issueIDPattern.MatchString(row.Issue) || len(row.Issue) > 128 || seen[strings.ToUpper(row.Issue)] ||
			strings.TrimSpace(row.Revision) == "" || len(row.Revision) > 128 || strings.TrimSpace(row.Title) == "" || len(row.Title) > 250 ||
			strings.TrimSpace(row.Brief) == "" || len(row.Brief) > 4096 {
			return fmt.Errorf("%w: issue rows require distinct exact tracker IDs, revisions and bounded work briefs", errInvalid)
		}
		seen[strings.ToUpper(row.Issue)] = true
	}
	return nil
}

func localCandidateRows(tx *sql.Tx, origin string) ([]localCandidateRow, error) {
	return querySlice(tx, `SELECT row_key,tracker_source,issue_id,revision,title,brief,COALESCE(worker_job_id,''),disposition
  FROM local_candidate_issue_rows WHERE origin_id=? ORDER BY ordinal`, func(r *sql.Rows) (localCandidateRow, error) {
		var row localCandidateRow
		err := r.Scan(&row.key, &row.TrackerSource, &row.Issue, &row.Revision, &row.Title, &row.Brief, &row.workerJob, &row.disposition)
		return row, err
	}, origin)
}

// Stale evidence removes only files from that receipt. The original source
// grant and unrelated rows remain eligible; selected references still recheck.
func supplementalCandidateReferences(tx *sql.Tx, j job, reportIDs []string) ([]string, string, error) {
	var files []string
	var offer strings.Builder
	for _, report := range reportIDs {
		ids, text, err := candidateReportEvidence(tx, j.Project, j.Agent, []string{report})
		if errors.Is(err, errWorkflow) || errors.Is(err, errConflict) || errors.Is(err, errAbsent) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		files = append(files, ids...)
		offer.WriteString(text)
	}
	return files, offer.String(), nil
}

func supplementalCandidateGrantCurrent(tx *sql.Tx, in localCandidateIntent) (bool, error) {
	var current bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM local_candidate_batch_grants batch
  JOIN authorized_root_backlog_intakes auth ON auth.origin_id=batch.backlog_origin AND auth.project_id=? AND auth.po_id=?
  WHERE batch.origin_id=?)`, in.project, in.po, in.origin).Scan(&current)
	return current, err
}

// Offered rows reserve their issue only while a model turn can still apply the
// authenticated plan. Assigned rows keep custody until reviewed.
const activeSupplementalReservation = `(row.disposition='assigned' OR (row.disposition='offered' AND EXISTS(
 SELECT 1 FROM jobs pending WHERE pending.id IN (i.root_job_id,i.assignment_job_id)
 AND pending.status IN ('pending','submitted','running','uncertain'))))`

func supplementalCandidateConflict(tx *sql.Tx, project, issue, origin string) (bool, error) {
	var conflict bool
	// A display identifier collision is conservative within one app project.
	// The snapshot's tracker project label is not a provider identifier.
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_snapshot_issues i
  JOIN backlog_snapshots b ON b.id=i.snapshot_id AND b.project_id=? AND b.status='planning' WHERE upper(i.issue_id)=upper(?) AND i.disposition<>'no_action'
    AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=b.parent_id))
  OR EXISTS(SELECT 1 FROM project_tracked_issue_work w WHERE w.project_id=? AND upper(w.issue_id)=upper(?))
  OR EXISTS(SELECT 1 FROM local_candidate_issue_rows row JOIN local_candidate_intents i ON i.origin_id=row.origin_id
   WHERE i.project_id=? AND upper(row.issue_id)=upper(?) AND row.origin_id<>? AND `+activeSupplementalReservation+`)`,
		project, issue, project, issue, project, issue, origin).Scan(&conflict)
	if err != nil || conflict {
		return conflict, err
	}
	type pendingRow struct {
		result []byte
		index  int
	}
	pending, err := querySlice(tx, `SELECT j.result,row.source_index FROM po_assignment_plan_rows row
	 JOIN po_assignment_plans plan ON plan.job_id=row.plan_job_id AND plan.project_id=?
	 JOIN jobs j ON j.id=plan.job_id AND j.status='completed' AND j.result IS NOT NULL
	 JOIN tasks parent ON parent.id=plan.parent_task_id AND parent.status IN ('assigned','blocked')
	 WHERE row.child_task_id IS NULL AND row.status IN ('pending','blocked')
	  AND NOT EXISTS(SELECT 1 FROM po_plan_row_retirements retired WHERE retired.plan_job_id=row.plan_job_id
	   AND retired.ordinal=row.ordinal AND retired.action_sha256=row.action_sha256)`,
		func(r *sql.Rows) (pendingRow, error) {
			var v pendingRow
			err := r.Scan(&v.result, &v.index)
			return v, err
		}, project)
	if err != nil {
		return false, err
	}
	for _, saved := range pending {
		result, err := decodePersistedResult(saved.result)
		if err != nil {
			return false, err
		}
		if saved.index >= 0 && saved.index < len(result.Actions) && strings.EqualFold(result.Actions[saved.index].ExternalIssueID, issue) {
			return true, nil
		}
	}
	return conflict, err
}

// Ordinary tracker-linked work cannot race an admitted supplemental reservation.
func guardSupplementalCandidateReservation(tx *sql.Tx, j job, issue string) error {
	if issue == "" {
		return nil
	}
	var reserved bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM local_candidate_issue_rows row
	 JOIN local_candidate_intents i ON i.origin_id=row.origin_id
	 WHERE i.project_id=? AND upper(row.issue_id)=upper(?) AND `+activeSupplementalReservation+`
	  AND (i.assignment_job_id IS NULL OR i.assignment_job_id<>?))`, j.Project, issue, j.ID).Scan(&reserved)
	if err != nil {
		return err
	}
	if reserved {
		return workItemPlanning("this issue is reserved by a supplemental local assignment")
	}
	return nil
}

func recordLocalCandidateRows(tx *sql.Tx, in localCandidateIntent, rows []localCandidateRowInput) error {
	if len(rows) == 0 {
		return nil
	}
	var origin string
	err := tx.QueryRow(`SELECT origin_id FROM authorized_root_backlog_intakes WHERE project_id=? AND po_id=?`, in.project, in.po).Scan(&origin)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: supplemental execution requires the current authenticated backlog grant", errConflict)
	}
	if err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO local_candidate_batch_grants(origin_id,backlog_origin) VALUES(?,?)", in.origin, origin); err != nil {
		return err
	}
	for i, row := range rows {
		conflict, err := supplementalCandidateConflict(tx, in.project, row.Issue, in.origin)
		if err != nil {
			return err
		}
		disposition, reason := "offered", ""
		if conflict {
			disposition, reason = "conflict", "Existing work or a saved backlog reserves this issue."
		}
		if _, err = tx.Exec(`INSERT INTO local_candidate_issue_rows (origin_id,ordinal,row_key,tracker_source,issue_id,revision,title,brief,disposition,reason)
   VALUES(?,?,?,?,?,?,?,?,?,?)`, in.origin, i, newID(), row.TrackerSource, row.Issue, row.Revision, row.Title, row.Brief, disposition, reason); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) applySupplementalCandidateRows(tx *sql.Tx, j job, in localCandidateIntent, result runtimeapi.Result) error {
	rows, err := localCandidateRows(tx, in.origin)
	if err != nil {
		return err
	}
	var refs []string
	if len(in.reportIDs) > 0 {
		refs, _, err = supplementalCandidateReferences(tx, j, in.reportIDs)
		if err != nil {
			return err
		}
	}
	var operatorBrief string
	if err = tx.QueryRow("SELECT text FROM messages WHERE id=? AND sender='operator' AND recipient='root' AND role='operator' AND room_id='dm:operator:root'", in.origin).Scan(&operatorBrief); err != nil {
		return err
	}
	po, err := getAgent(tx, j.Agent)
	if err != nil {
		return err
	}
	roster := map[string]bool{}
	for _, worker := range j.Request.Context[3:] {
		roster[worker.ID] = true
	}
	proposed := map[string]runtimeapi.Action{}
	duplicates := map[string]bool{}
	for _, action := range result.Actions {
		if _, ok := proposed[action.PlanKey]; ok {
			duplicates[action.PlanKey] = true
		}
		proposed[action.PlanKey] = action
	}
	byKey := map[string]localCandidateRow{}
	for _, row := range rows {
		byKey[row.key] = row
	}
	admitted := map[string]string{}
	handled := map[string]bool{}
	var notes []string
	for _, action := range result.Actions {
		key := action.PlanKey
		row, ok := byKey[key]
		if !ok || handled[key] {
			continue
		}
		handled[key] = true
		if row.disposition != "offered" {
			continue
		}
		reason := ""
		conflict, err := supplementalCandidateConflict(tx, j.Project, row.Issue, in.origin)
		if err != nil {
			return err
		}
		if conflict {
			reason = "the issue is reserved by existing work"
		}
		if duplicates[key] {
			reason = "the planning turn selected the same issue twice"
		}
		if !roster[action.Recipient] {
			reason = "the selected worker is not in the authorized roster"
		}
		seen := map[string]bool{}
		for _, ref := range action.ReferenceIDs {
			if seen[ref] || !slices.Contains(refs, ref) {
				reason = "a selected attachment is outside the authorized exhibits"
			}
			seen[ref] = true
		}
		var prerequisites []string
		for _, predecessor := range action.DependsOn {
			if child := admitted[predecessor]; child != "" && !slices.Contains(prerequisites, child) {
				prerequisites = append(prerequisites, child)
			} else {
				reason = "a prerequisite was not independently admitted"
			}
		}
		if reason == "" {
			if _, err = tx.Exec("SAVEPOINT candidate_issue"); err != nil {
				return err
			}
			brief := fmt.Sprintf("Only the following issue is assigned: %s (tracker %s, pinned revision %s).\n\nExact issue brief:\n%s\n\nShared constraints and direction from the authenticated operator brief apply within this issue only:\n%s", row.Issue, row.TrackerSource, row.Revision, row.Brief, operatorBrief)
			worker, launchErr := s.queueLocalCandidateWorker(tx, j, in, po, action.Recipient, row.Title, brief, action.ReferenceIDs, prerequisites, row.TrackerSource, row.Issue)
			if launchErr != nil {
				if _, err = tx.Exec("ROLLBACK TO candidate_issue"); err != nil {
					return err
				}
				if !errors.Is(launchErr, errWorkflow) {
					return launchErr
				}
				reason = launchErr.Error()
			} else {
				if _, err = tx.Exec(`UPDATE local_candidate_issue_rows SET worker_job_id=?,disposition='assigned' WHERE row_key=? AND disposition='offered'`, worker, key); err != nil {
					return err
				}
				var child string
				if err = tx.QueryRow("SELECT task_id FROM jobs WHERE id=?", worker).Scan(&child); err != nil {
					return err
				}
				admitted[key] = child
			}
			if _, err = tx.Exec("RELEASE candidate_issue"); err != nil {
				return err
			}
		}
		if reason != "" {
			if _, err = tx.Exec("UPDATE local_candidate_issue_rows SET disposition='deferred',reason=? WHERE row_key=? AND disposition='offered'", reason, key); err != nil {
				return err
			}
			notes = append(notes, row.Issue+": "+reason+".")
		}
	}
	for _, row := range rows {
		switch {
		case row.disposition == "conflict":
			notes = append(notes, row.Issue+": existing work or a saved backlog reserves this issue.")
		case !handled[row.key] && row.disposition == "offered":
			notes = append(notes, row.Issue+": the PO did not select a ready owner for this item.")
		}
	}
	if _, err = tx.Exec("UPDATE local_candidate_issue_rows SET disposition='deferred',reason='No eligible owner was selected during this planning turn.' WHERE origin_id=? AND disposition='offered'", in.origin); err != nil {
		return err
	}
	if len(admitted) == 0 && len(result.Actions) == 0 {
		return operatorRootNotice(tx, j.Project, j.Task, localCandidateDeclineText(result.Text)+" "+strings.Join(notes, " "))
	}

	if len(notes) == 0 {
		return nil
	}
	return operatorRootNotice(tx, j.Project, j.Task, fmt.Sprintf("The project owner assigned %d local item(s). %s", len(admitted), strings.Join(notes, " ")))
}

func (s *Service) publishSupplementalCandidateReview(tx *sql.Tx, review job) error {
	if review.Kind != "review" || !review.Request.IndependentReviewIsolation {
		return nil
	}
	var origin, key, issue, accepted, body, parent string
	err := tx.QueryRow(`SELECT row.origin_id,row.row_key,row.issue_id,a.message_id,out.text,m.task_id
  FROM local_candidate_issue_rows row JOIN local_candidate_intents intent ON intent.origin_id=row.origin_id
  JOIN isolated_direct_assignments m ON m.job_id=intent.assignment_job_id AND m.uncertain_job_id=intent.uncertain_job_id
  JOIN jobs work ON work.id=row.worker_job_id AND work.status='completed' AND COALESCE(work.diagnostic,'')=''
  JOIN independent_review_workspaces custody ON custody.work_job_id=work.id AND custody.uncertain_job_id=intent.uncertain_job_id AND custody.blocked=0
  JOIN jobs r ON r.id=custody.job_id AND r.task_id=work.task_id AND r.kind='review' AND r.status='completed' AND COALESCE(r.diagnostic,'')=''
  JOIN accepted_task_reports a ON a.job_id=r.id AND a.task_id=r.task_id
  JOIN messages out ON out.id=a.message_id AND out.sender=intent.po_id AND out.recipient=intent.po_id AND out.role='po'
  WHERE row.disposition='assigned' AND row.published_id IS NULL AND r.id=? AND r.source_id=?
   AND r.task_id=? AND r.project_id=? AND r.agent_id=?`,
		review.ID, review.Source, review.Task, review.Project, review.Agent).Scan(&origin, &key, &issue, &accepted, &body, &parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	scope := review
	scope.Task = parent
	current, err := isolatedIntakeReviewParent(tx, scope)
	if err != nil || !current {
		return err
	}
	po, err := getAgent(tx, review.Agent)
	if err != nil {
		return err
	}
	var hasFiles bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM attachments a JOIN message_attachments link ON link.message_id=? AND link.attachment_id=a.id WHERE a.message_id=?)`,
		accepted, review.Source).Scan(&hasFiles); err != nil {
		return err
	}
	text := fmt.Sprintf("%s local result. %s", issue, body)
	if !hasFiles {
		text = issue + " local result. " + localCandidateNoFileReport(accepted, body)
	}
	publication, err := outputMessage(tx, po, root, review, text, nil)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO attachment_shares(message_id,attachment_id)
  SELECT ?,a.id FROM attachments a JOIN message_attachments link ON link.message_id=? AND link.attachment_id=a.id WHERE a.message_id=?`,
		publication, accepted, review.Source); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE local_candidate_issue_rows SET published_id=?,disposition='reviewed' WHERE row_key=? AND published_id IS NULL", publication, key); err != nil {
		return err
	}
	manager, err := getAgent(tx, root)
	if err != nil {
		return err
	}
	event, err := localCandidatePublicationEvent(tx, publication, text)
	if err != nil {
		return err
	}

	return s.enqueue(tx, manager, review.Project, review.Task, publication, "project_report", event)
}
