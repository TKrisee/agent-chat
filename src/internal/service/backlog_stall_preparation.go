package service

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

type stalledBacklogOffer struct {
	project, parent, po, key string
	source                   standingBacklogSource
	oversized                []runtimeapi.BacklogIssue
	issues                   []runtimeapi.BacklogIssue
	workers                  []runtimeapi.BacklogWorker
	references               []runtimeapi.BacklogReference
}

func (s *Service) stalledBacklogOffer(tx *sql.Tx, snapshot string) (out stalledBacklogOffer, err error) {
	valid, err := backlogSnapshotCurrent(tx, snapshot)
	if err != nil || !valid {
		return out, err
	}
	if err = tx.QueryRow("SELECT project_id,parent_id,po_id FROM backlog_snapshots WHERE id=?", snapshot).Scan(&out.project, &out.parent, &out.po); err != nil {
		return out, err
	}
	var busy bool
	err = tx.QueryRow(`SELECT
  EXISTS(SELECT 1 FROM backlog_snapshot_issues WHERE snapshot_id=? AND disposition='') OR
  NOT EXISTS(SELECT 1 FROM backlog_issue_dependencies dependency
   JOIN backlog_snapshot_issues held ON held.snapshot_id=dependency.snapshot_id AND held.issue_id=dependency.prerequisite_id
   LEFT JOIN tasks c ON c.id=held.child_id
   WHERE dependency.snapshot_id=? AND (held.disposition='blocked' OR c.status='blocked'
    OR EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=c.id AND h.status='active')
    OR EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=c.id AND a.status='pending')
    OR ((c.status='queued' OR c.id IS NULL) AND EXISTS(SELECT 1 FROM jobs old WHERE old.agent_id=COALESCE(c.owner_id,held.worker_id)
       AND old.project_id=? AND old.kind='work' AND old.status='uncertain')))) OR
  EXISTS(SELECT 1 FROM project_workspace_roots WHERE project_id=?) OR
  EXISTS(SELECT 1 FROM backlog_stall_preparation_rows r JOIN tasks child ON child.id=r.child_id
    WHERE r.snapshot_id=? AND child.status NOT IN ('completed','blocked')) OR
  EXISTS(SELECT 1 FROM jobs j WHERE j.project_id=? AND j.kind='work' AND
    (j.status IN ('submitted','running') OR (`+pendingClaimPredicate+`)))`, snapshot, snapshot, out.project, out.project, snapshot, out.project, false).Scan(&busy)
	if err != nil || busy {
		return out, err
	}
	type row struct {
		issue                  runtimeapi.BacklogIssue
		title, brief, evidence string
		initialPreparation     string
	}
	rows, err := querySlice(tx, `SELECT i.issue_id,i.revision,i.title,i.source_status,i.state_type,i.description,i.work_title,i.brief,
  COALESCE((SELECT COALESCE(p.child_id,'pending') FROM backlog_issue_preparations p WHERE p.snapshot_id=i.snapshot_id AND p.issue_id=i.issue_id),''),
  COALESCE((SELECT group_concat(state,'; ') FROM (
   SELECT p.issue_id || ' (' || COALESCE(t.status, 'not admitted') || ')' AS state
   FROM backlog_issue_dependencies d JOIN backlog_snapshot_issues p
    ON p.snapshot_id=d.snapshot_id AND p.issue_id=d.prerequisite_id
   LEFT JOIN tasks t ON t.id=p.child_id
   WHERE d.snapshot_id=i.snapshot_id AND d.issue_id=i.issue_id
    AND NOT (p.disposition='no_action' AND p.state_type='completed')
    AND (p.disposition<>'ready' OR t.status IS NULL OR t.status<>'completed')
   ORDER BY p.issue_id
  )), '')
  FROM backlog_snapshot_issues i
  WHERE i.snapshot_id=? AND i.disposition='ready' AND i.child_id IS NULL ORDER BY i.ordinal`, func(r *sql.Rows) (row, error) {
		var v row
		e := r.Scan(&v.issue.ID, &v.issue.Revision, &v.issue.Title, &v.issue.Status, &v.issue.StateType, &v.issue.Description, &v.title, &v.brief, &v.initialPreparation, &v.evidence)
		return v, e
	}, snapshot)
	if err != nil {
		return out, err
	}
	h := sha256.New()
	out.source, err = currentStandingSource(tx, snapshot)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	if out.source.id != "" {
		fmt.Fprintf(h, "%q %q %q\n", out.source.id, out.source.Revision, out.source.ManifestSHA256)
	}
	// An accepted, genuinely delivered slice is new evidence of the current
	// state; emitting empty plans or failed attempts cannot change this key.
	completed, err := querySlice(tx, `SELECT r.message_id FROM backlog_stall_preparation_rows saved
	 JOIN tasks child ON child.id=saved.child_id AND child.status='completed'
	 JOIN accepted_task_reports r ON r.task_id=child.id
	 WHERE saved.snapshot_id=? ORDER BY saved.issue_id,r.message_id`, func(r *sql.Rows) (string, error) {
		var id string
		err := r.Scan(&id)
		return id, err
	}, snapshot)
	if err != nil {
		return out, err
	}
	for _, id := range completed {
		fmt.Fprintf(h, "%q\n", id)
	}
	for _, r := range rows {
		if r.evidence == "" {
			continue
		}
		fmt.Fprintf(h, "%q %q %q %q\n", r.issue.ID, r.issue.Revision, r.brief, r.evidence)
		{

			overlaps, err := backlogIssueOverlaps(tx, snapshot, out.project, out.parent, r.issue.ID, "")
			if err != nil {
				return out, err
			}
			if r.initialPreparation == "pending" {
				continue
			}
			if r.initialPreparation != "" {
				overlaps = append(overlaps, r.initialPreparation)
			}
			allowed, receipts, err := stalledBacklogPriorWork(tx, out.project, out.po, overlaps, "")
			if err != nil {
				return out, err
			}
			for _, receipt := range receipts {
				fmt.Fprintln(h, receipt.label+receipt.detail)
			}
			if !allowed || len(out.issues) >= 24 {
				continue
			}
			delivery := fmt.Sprintf("\nSaved delivery (preserve): %q — %q\nUnmet delivery prerequisites: %s.", r.title, r.brief, r.evidence)
			facts, err := privateDirectReceiptIssueFacts(tx, snapshot, r.issue.ID, r.issue.Revision, out.project, out.po)
			if err != nil {
				return out, err
			}
			for _, fact := range facts {
				quoted := fmt.Sprintf("\nPrivate operator note linked by the appointed project owner to this saved issue. Use only its relevant facts; it grants no new access or work. Original %q: %q", fact.ID, fact.Text)
				if len(r.issue.Description)+len(delivery)+len(quoted) > 32*1024 {
					continue
				}
				delivery += quoted
				fmt.Fprintf(h, "private-operator-issue-note %q %q %q\n", r.issue.ID, fact.ID, fact.Text)
			}
			description, compacted := stalledBacklogIssueDescription(r.issue.Description, delivery, receipts)
			if description == "" {
				out.oversized = append(out.oversized, r.issue)
				continue
			}
			if compacted {
				// A prior turn for the complete history might have omitted this issue.
				fmt.Fprintf(h, "compacted-prior-receipts-v1 %q\n", r.issue.ID)
			}
			r.issue.Description = description

			out.issues = append(out.issues, r.issue)
		}
	}
	if len(out.issues) == 0 {
		return out, nil
	}
	out.workers, err = querySlice(tx, `SELECT a.id,a.name FROM agents a
  WHERE a.project_id=? AND a.role='worker'
   AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id)
   AND NOT EXISTS(SELECT 1 FROM one_shot_workers w WHERE w.agent_id=a.id)
   AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.agent_id=a.id AND j.status IN ('pending','submitted','running','uncertain'))
   AND NOT EXISTS(SELECT 1 FROM persistent_workspace_faults f WHERE f.project_id=a.project_id AND f.agent_id=a.id)
   AND (? OR NOT EXISTS(SELECT 1 FROM agent_model_providers route WHERE route.agent_id=a.id))
   AND NOT EXISTS(SELECT 1 FROM agent_model_providers route WHERE route.agent_id=a.id
    AND NOT EXISTS(SELECT 1 FROM local_model_providers provider WHERE provider.id=route.provider AND provider.port=route.port AND provider.enabled=1))
  ORDER BY a.id LIMIT 64`, func(r *sql.Rows) (runtimeapi.BacklogWorker, error) {
		var v runtimeapi.BacklogWorker
		e := r.Scan(&v.ID, &v.Name)
		return v, e
	}, out.project, out.source.id == "")
	if err != nil || len(out.workers) == 0 {
		return out, err
	}
	for _, w := range out.workers {
		fmt.Fprintf(h, "%q\n", w.ID)
	}
	out.references, err = stalledBacklogReferences(tx, out.project, out.parent, out.po)
	if err != nil {
		return out, err
	}
	for _, ref := range out.references {
		fmt.Fprintf(h, "worker reference %q %q %q %d\n", ref.ID, ref.Name, ref.SHA256, ref.Bytes)
	}
	out.key = fmt.Sprintf("%x", h.Sum(nil))
	return out, nil
}

func (s *Service) scheduleStalledBacklogPreparation(tx *sql.Tx, snapshot, resume, note string) (bool, error) {
	offer, err := s.stalledBacklogOffer(tx, snapshot)
	if err != nil {
		return false, err
	}
	for _, issue := range offer.oversized {
		key := fmt.Sprintf("backlog-required-scope-too-large:%s:%s:%s", snapshot, issue.ID, issue.Revision)
		text := fmt.Sprintf("The independent backlog planner could not offer %s because its required issue, delivery or prerequisite text exceeds the planning limit. The saved scope and prerequisites remain in effect.", issue.ID)
		if err := workflowNotice(tx, offer.project, key, text); err != nil {
			return false, err
		}
	}
	if offer.key == "" {
		return false, nil
	}
	stateKey := offer.key
	var handoff runtimeapi.Message
	if resume == "" {
		handoff, err = stalledBacklogNextHandoff(tx, snapshot)
		if err != nil {
			return false, err
		}
		if handoff.ID != "" {
			stateKey += ":handoff:" + handoff.ID
		}
	}
	if resume != "" {
		var alreadyHandled bool
		err = tx.QueryRow(`SELECT EXISTS(
		 SELECT 1 FROM backlog_stall_preparation_turns t JOIN jobs plan ON plan.id=t.job_id
		 JOIN messages origin ON origin.id=substr(t.state_key,length(?)+10) AND origin.text=?
		 WHERE t.snapshot_id=? AND t.state_key LIKE ?
		   AND (plan.status='uncertain' OR (plan.status='completed' AND COALESCE(plan.diagnostic,'')=''))
		)`, offer.key, note, snapshot, offer.key+":handoff:%").Scan(&alreadyHandled)
		if err != nil {
			return false, err
		}
		if alreadyHandled {
			return false, errConflict
		}
		stateKey += ":operator"
	}
	var busy bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_stall_preparation_turns t JOIN jobs j ON j.id=t.job_id
  WHERE t.snapshot_id=? AND (t.state_key=? OR (? AND t.state_key=?)
    OR (? AND t.state_key LIKE ? AND j.status='completed' AND COALESCE(j.diagnostic,'')='')
    OR j.status IN ('pending','submitted','running')))`, snapshot, stateKey, resume == "" && handoff.ID == "", offer.key+":operator", resume == "" && handoff.ID == "", offer.key+":handoff:%").Scan(&busy)
	if err != nil || busy {
		return false, err
	}
	po, err := getAgent(tx, offer.po)
	if err != nil || po.Provider != "" {
		return false, err
	}
	var scope string
	if err = tx.QueryRow("SELECT g.scope FROM backlog_snapshots b JOIN root_backlog_grants g ON g.origin_id=b.grant_origin WHERE b.id=?", snapshot).Scan(&scope); err != nil {
		return false, err
	}
	source, id := newID(), newID()
	if resume != "" {
		source = resume
		if err = addMessage(tx, source, operator, offer.po, "operator", note, offer.project, offer.parent); err != nil {
			return false, err
		}
	} else if err = addMessage(tx, source, "service", offer.po, "system", "Check the stalled saved backlog for independent delivery slices.", offer.project, ""); err != nil {
		return false, err
	}
	req := runtimeapi.Request{ID: id, AgentID: offer.po, Role: "po", ProjectID: offer.project, Kind: runtimeapi.BacklogPlanKind,
		Workspace: s.workspace("_root"), Model: po.Model, Effort: po.Effort,
		Instructions: "Use only this existing operator grant: " + scope + "\nFind useful independently runnable implementation or production deliverables within the offered frozen issue rows. A slice can be code, an asset, tooling, or testing that can finish independently. Preserve original delivery, prerequisites, reviews and all held workspaces. Historical accepted reports below are context. This turn does not stage their attachments or grant access to a held checkout. Choose a slice that can finish with the issued brief and independently approved tools or inputs. If no such slice is ready, explain the concrete missing input or capability." + standingSourcePlanningText(offer.source),
		BacklogPlan:  &runtimeapi.BacklogPlanInput{PreparationOnly: true, StalledSourceID: &offer.source.id, SnapshotID: snapshot, ParentTaskID: offer.parent, Issues: offer.issues, Workers: offer.workers, References: offer.references}}
	if resume != "" {
		req.Context = []runtimeapi.Message{{ID: source, Sender: operator, Role: "operator", Text: note}}
	} else if handoff.ID != "" {
		req.Context = []runtimeapi.Message{handoff}
	} else {
		// A prior Root-assigned request provides context only. The grant remains
		// the original exact snapshot grant, even if the request asks for more.
		var prior runtimeapi.Message
		err = tx.QueryRow(`SELECT origin.id,origin.text FROM direct_root_assignments d
		 JOIN backlog_snapshots b ON b.id=? AND b.project_id=d.project_id AND b.po_id=d.po_id AND b.goal_revision=d.goal_revision
		 JOIN messages captured ON captured.id=b.id
		 JOIN jobs root_turn ON root_turn.id=d.root_job_id AND root_turn.agent_id='root' AND root_turn.source_id=d.origin_id
		  AND root_turn.status='completed' AND COALESCE(root_turn.diagnostic,'')=''
		 JOIN messages origin ON origin.id=root_turn.source_id AND origin.sender='operator' AND origin.recipient='root'
		  AND origin.role='operator' AND origin.room_id='dm:operator:root' AND origin.seq>captured.seq
		 JOIN tasks assigned ON assigned.id=d.task_id AND assigned.status='blocked' AND assigned.owner_id=d.po_id
		 JOIN jobs fault ON fault.source_id=d.assignment_id AND fault.task_id=assigned.id AND fault.agent_id=d.po_id
		  AND fault.kind='assignment' AND fault.status='completed' AND COALESCE(fault.diagnostic,'')<>''
		 WHERE NOT EXISTS(SELECT 1 FROM message_attachments a WHERE a.message_id=origin.id)
		 ORDER BY origin.seq DESC LIMIT 1`, snapshot).Scan(&prior.ID, &prior.Text)
		if err != nil && err != sql.ErrNoRows {
			return false, err
		}
		if err == nil {
			prior.Sender, prior.Role = operator, "operator"
			req.Context = []runtimeapi.Message{prior}
		}
	}
	direction, err := standingBacklogDirectionContext(tx, snapshot)
	if err != nil {
		return false, err
	}
	req.BacklogPlan.StandingGuidance = direction
	body, err := json.Marshal(req)
	if err != nil {
		return false, err
	}
	if _, err = tx.Exec("INSERT INTO jobs(id,agent_id,project_id,source_id,kind,status,request,next_at) VALUES(?,?,?,?,?,'pending',?,?)", id, offer.po, offer.project, source, req.Kind, body, now()); err != nil {
		return false, err
	}
	_, err = tx.Exec("INSERT INTO backlog_stall_preparation_turns(job_id,snapshot_id,state_key) VALUES(?,?,?)", id, snapshot, stateKey)
	return err == nil, err
}

func (s *Service) stalledBacklogPreparationCurrent(tx *sql.Tx, j job) (stalledBacklogOffer, bool, error) {
	return s.stalledBacklogPreparationApplicable(tx, j, nil)
}

func (s *Service) stalledBacklogPreparationApplicable(tx *sql.Tx, j job, selected []runtimeapi.Action) (stalledBacklogOffer, bool, error) {
	p := j.Request.BacklogPlan
	var snapshot, key string
	err := tx.QueryRow("SELECT snapshot_id,state_key FROM backlog_stall_preparation_turns WHERE job_id=?", j.ID).Scan(&snapshot, &key)
	if err == sql.ErrNoRows {
		return stalledBacklogOffer{}, false, nil
	}
	if err != nil || p == nil || !p.PreparationOnly || p.SnapshotID != snapshot || j.Task != "" {
		return stalledBacklogOffer{}, false, err
	}
	offer, err := s.stalledBacklogOffer(tx, snapshot)
	if err != nil || offer.key == "" || offer.parent != p.ParentTaskID || offer.po != j.Agent || offer.project != j.Project {
		return offer, false, err
	}
	if p.StalledSourceID != nil && *p.StalledSourceID != offer.source.id {
		return offer, false, nil
	}
	if _, id, bound := strings.Cut(key, ":handoff:"); bound {
		current, err := stalledBacklogDirectHandoff(tx, snapshot, id)
		if err != nil || current.ID != id || len(j.Request.Context) == 0 || j.Request.Context[0].ID != id || j.Request.Context[0].Text != current.Text {
			return offer, false, err
		}
	}
	exact := offer.key == stalledBacklogOfferKey(key) && slices.Equal(offer.issues, p.Issues) && slices.Equal(offer.workers, p.Workers)
	if !exact && (len(selected) == 0 || p.StalledSourceID == nil ||
		!stalledBacklogSelectionsCurrent(p, offer, selected)) {
		return offer, false, nil
	}
	po, err := getAgent(tx, offer.po)
	return offer, err == nil && po.Provider == "" && j.Request.Model == po.Model, err
}

// Permit unrelated offer changes after a run starts, but keep the exact
// selected issue briefs, evidence, and workers from that run.
func stalledBacklogSelectionsCurrent(p *runtimeapi.BacklogPlanInput, current stalledBacklogOffer, selected []runtimeapi.Action) bool {
	for _, a := range selected {
		if !slices.ContainsFunc(p.Issues, func(issue runtimeapi.BacklogIssue) bool {
			return issue.ID == a.BacklogIssueID && slices.Contains(current.issues, issue)
		}) || !slices.ContainsFunc(p.Workers, func(worker runtimeapi.BacklogWorker) bool {
			return worker.ID == a.Recipient && slices.Contains(current.workers, worker)
		}) {
			return false
		}
	}
	return true
}

func (s *Service) applyStalledBacklogPreparation(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	if len(files) != 0 || !runtimeapi.ValidBacklogPreparationOnlyResult(j.Request, result) {
		return fmt.Errorf("%w: stalled backlog scope or authority changed", errWorkflow)
	}
	offer, ok, err := s.stalledBacklogPreparationApplicable(tx, j, result.Actions)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: stalled backlog scope or authority changed", errWorkflow)
	}
	for _, a := range result.Actions {
		var title, brief string
		if err = tx.QueryRow("SELECT work_title,brief FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id=?", j.Request.BacklogPlan.SnapshotID, a.BacklogIssueID).Scan(&title, &brief); err != nil {
			return err
		}
		if strings.EqualFold(strings.TrimSpace(brief), strings.TrimSpace(a.Body)) || strings.EqualFold(title, a.BacklogIssueID+" "+strings.TrimSpace(a.Title)) {
			return fmt.Errorf("%w: independent slice duplicates saved delivery", errWorkflow)
		}
	}
	if len(result.Actions) == 0 {
		if strings.TrimSpace(result.Text) == "" {
			return fmt.Errorf("%w: explain the missing input for independent work", errWorkflow)
		}
		return workflowNotice(tx, j.Project, "backlog-stall-preparation:"+j.ID, "The project owner found no ready independent slice for the current saved backlog. "+result.Text)
	}
	po, err := getAgent(tx, j.Agent)
	if err != nil {
		return err
	}
	for _, action := range result.Actions {
		if err = s.queueStalledBacklogSlice(tx, j, po, offer.parent, action); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) queueStalledBacklogSlice(tx *sql.Tx, turn job, po agent, parent string, action runtimeapi.Action) error {
	snapshot := turn.Request.BacklogPlan.SnapshotID
	key := stalledDeliverableTitle(action.BacklogIssueID, action.Title)
	var duplicate bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_stall_preparation_rows WHERE snapshot_id=? AND issue_id=?
	 AND (deliverable_key=? OR trim(brief)=trim(?)))`, snapshot, action.BacklogIssueID, key, action.Body).Scan(&duplicate)
	if err != nil {
		return err
	}
	if duplicate {
		return fmt.Errorf("%w: this independent deliverable already has a saved work item", errWorkflow)
	}
	competing, err := querySlice(tx, `SELECT child.title,m.text FROM project_tracked_issue_work ordinary
	 JOIN tasks child ON child.id=ordinary.child_task_id AND child.status<>'completed'
	 JOIN jobs work ON work.task_id=child.id AND work.kind='work'
	 JOIN messages m ON m.id=work.source_id
	 WHERE ordinary.project_id=? AND upper(ordinary.issue_id)=upper(?)`, scanStalledDeliverable, turn.Project, action.BacklogIssueID)
	if err != nil {
		return err
	}
	if matchesStalledDeliverable(competing, action.BacklogIssueID, action.Title, action.Body) {
		return workItemPlanning("an ordinary assignment already has this independent deliverable")
	}
	overlaps, err := backlogIssueOverlaps(tx, snapshot, turn.Project, parent, action.BacklogIssueID, "")
	if err != nil {
		return err
	}
	allowed, _, err := stalledBacklogPriorWork(tx, turn.Project, po.ID, overlaps, action.Body)
	if err != nil {
		return err
	}
	if !allowed {
		return fmt.Errorf("%w: independent deliverable overlaps unfinished or already accepted work", errWorkflow)
	}
	child := newID()
	brief := action.Body + fmt.Sprintf("\n\nSaved issue %s at revision %s. Produce and return the scoped files through normal review. Work only in this clean workspace with inputs already approved for this assignment. Earlier report references do not provide their attachments or access to any held checkout. Report the exact missing input if you cannot complete the slice.", action.BacklogIssueID, action.BacklogIssueRevision)
	turn.Task = parent
	turn.Request.CleanWorkspaceSelection = true
	if err = s.queuePOWorkItem(tx, turn, po, runtimeapi.Action{Type: "queue_work_item", Project: turn.Project, Recipient: action.Recipient,
		Title: action.BacklogIssueID + " preparation: " + action.Title, Body: brief, CleanWorkspace: true, ReferenceIDs: action.ReferenceIDs}, plannedWorkItem{child: child}); err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO backlog_stall_preparation_rows(snapshot_id,issue_id,revision,job_id,child_id,deliverable_key,title,brief) VALUES(?,?,?,?,?,?,?,?)",
		snapshot, action.BacklogIssueID, action.BacklogIssueRevision, turn.ID, child, key, action.Title, action.Body)
	return err
}

func stalledBacklogSliceCurrent(tx *sql.Tx, j job) (bool, bool, error) {
	if j.Kind != "work" {
		return false, false, nil
	}
	var snapshot string
	var bound bool
	err := tx.QueryRow(`SELECT r.snapshot_id, EXISTS(SELECT 1 FROM backlog_snapshot_issues i
	 WHERE i.snapshot_id=r.snapshot_id AND i.issue_id=r.issue_id AND i.revision=r.revision AND i.disposition='ready')
	 FROM backlog_stall_preparation_rows r WHERE r.child_id=?`, j.Task).Scan(&snapshot, &bound)
	if err == sql.ErrNoRows {
		return false, false, nil
	}
	if err != nil || !bound {
		return true, false, err
	}
	var held bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=? AND h.status='active')
	 OR EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=? AND a.status='pending')`, j.Task, j.Task).Scan(&held)
	if err != nil || held {
		return true, false, err
	}
	ok, err := backlogSnapshotCurrent(tx, snapshot)
	return true, ok, err
}

func stalledBacklogPriorWork(tx *sql.Tx, project, po string, overlaps []string, proposed string) (bool, []stalledBacklogReceipt, error) {
	var receipts []stalledBacklogReceipt
	for _, task := range overlaps {
		proof, accepted, err := distinctAcceptedTask(tx, project, po, task)
		if err == nil && !accepted && proof.work != "" {
			accepted, err = clarifiedStalledReceiptCurrent(tx, project, po, proof)
		}
		if err != nil || !accepted {
			return false, nil, err
		}
		if proposed != "" && strings.EqualFold(strings.TrimSpace(proposed), strings.TrimSpace(proof.originalBrief)) {
			return false, nil, nil
		}
		var title, text string
		var seq int64
		if err = tx.QueryRow("SELECT m.seq,t.title,substr(m.text,1,700) FROM tasks t JOIN messages m ON m.task_id=t.id AND m.id=? WHERE t.id=?", proof.report, task).Scan(&seq, &title, &text); err != nil {
			return false, nil, err
		}
		receipts = append(receipts, stalledBacklogReceipt{
			seq: seq, excerpt: fmt.Sprintf("%q: %.120q", proof.report, text), label: fmt.Sprintf("task %q (%q), accepted report %q", task, title, proof.report),
			detail: fmt.Sprintf(": %q Saved scope: %s", text, strings.TrimSpace(proof.originalBrief)),
		})
	}
	return true, receipts, nil
}

func (s *Service) stalledBacklogContinuation(tx *sql.Tx, task string) (string, bool, error) {
	var snapshot string
	err := tx.QueryRow("SELECT id FROM backlog_snapshots WHERE parent_id=? AND status='planning'", task).Scan(&snapshot)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	offer, err := s.stalledBacklogOffer(tx, snapshot)
	if err != nil || offer.key == "" {
		return "", false, err
	}
	var available bool
	err = tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM backlog_stall_preparation_turns t JOIN jobs j ON j.id=t.job_id
	 WHERE t.snapshot_id=? AND (t.state_key=? OR j.status IN ('pending','submitted','running')))`, snapshot, offer.key+":operator").Scan(&available)
	return snapshot, available, err
}

type stalledDeliverable struct{ title, body string }

func scanStalledDeliverable(r *sql.Rows) (stalledDeliverable, error) {
	var out stalledDeliverable
	err := r.Scan(&out.title, &out.body)
	return out, err
}

func stalledDeliverableTitle(issue, title string) string {
	name := strings.ToLower(strings.Join(strings.Fields(title), " "))
	name = strings.TrimPrefix(name, strings.ToLower(issue)+" ")
	return strings.TrimPrefix(name, "preparation: ")
}

func matchesStalledDeliverable(items []stalledDeliverable, issue, title, body string) bool {
	key := stalledDeliverableTitle(issue, title)
	return slices.ContainsFunc(items, func(item stalledDeliverable) bool {
		return stalledDeliverableTitle(issue, item.title) == key ||
			strings.EqualFold(strings.TrimSpace(item.body), strings.TrimSpace(body))
	})
}

func guardStalledBacklogSliceReservation(tx *sql.Tx, project string, action runtimeapi.Action) error {
	if action.ExternalIssueID == "" {
		return nil
	}
	items, err := querySlice(tx, `SELECT r.title,r.brief FROM backlog_stall_preparation_rows r
	 JOIN backlog_snapshots b ON b.id=r.snapshot_id JOIN tasks child ON child.id=r.child_id
	 WHERE b.project_id=? AND upper(r.issue_id)=upper(?) AND child.status<>'completed'`,
		scanStalledDeliverable, project, action.ExternalIssueID)
	if err != nil {
		return err
	}
	if matchesStalledDeliverable(items, action.ExternalIssueID, action.Title, action.Body) {
		return workItemPlanning("a saved independent slice already reserves this tracked deliverable")
	}
	return nil
}

func stalledBacklogOfferKey(stateKey string) string {
	key, _, _ := strings.Cut(stateKey, ":")
	return key
}

// A text-only Root handoff that could not see any ready rows can inform the
// existing snapshot planner. It carries context, never a new grant.
func stalledBacklogDirectHandoff(tx *sql.Tx, snapshot, originID string) (runtimeapi.Message, error) {
	var message runtimeapi.Message
	var request, result []byte
	err := tx.QueryRow(`SELECT origin.id,origin.text,assignment.request,assignment.result
	 FROM direct_root_assignments d
	 JOIN backlog_snapshots b ON b.id=? AND b.project_id=d.project_id AND b.po_id=d.po_id AND b.goal_revision=d.goal_revision
	 JOIN messages captured ON captured.id=b.id
	 JOIN jobs root_turn ON root_turn.id=d.root_job_id AND root_turn.agent_id='root' AND root_turn.source_id=d.origin_id
	  AND root_turn.status='completed' AND COALESCE(root_turn.diagnostic,'')=''
	 JOIN messages origin ON origin.id=root_turn.source_id AND origin.sender='operator' AND origin.recipient='root'
	  AND origin.role='operator' AND origin.room_id='dm:operator:root' AND origin.seq>captured.seq
	 JOIN tasks assigned ON assigned.id=d.task_id AND assigned.project_id=b.project_id AND assigned.owner_id=b.po_id AND assigned.status='assigned'
	 JOIN jobs assignment ON assignment.source_id=d.assignment_id AND assignment.task_id=assigned.id AND assignment.project_id=b.project_id
	  AND assignment.agent_id=b.po_id AND assignment.kind='assignment' AND assignment.status='completed' AND COALESCE(assignment.diagnostic,'')=''
	 JOIN isolated_direct_assignments isolated ON isolated.job_id=assignment.id AND isolated.source_id=d.assignment_id
	  AND isolated.task_id=d.task_id AND isolated.project_id=b.project_id AND isolated.po_id=b.po_id AND isolated.blocked=0
	 WHERE (?='' OR origin.id=?) AND NOT EXISTS(SELECT 1 FROM message_attachments a WHERE a.message_id=origin.id)
	   AND NOT EXISTS(SELECT 1 FROM po_work_items child WHERE child.parent_task_id=d.task_id)
	   AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=d.task_id AND h.status='active')
	   AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id=d.task_id AND a.status='pending')
	   AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=d.task_id)
	 ORDER BY origin.seq DESC LIMIT 1`, snapshot, originID, originID).Scan(&message.ID, &message.Text, &request, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return runtimeapi.Message{}, nil
	}
	if err != nil {
		return runtimeapi.Message{}, err
	}
	var req runtimeapi.Request
	prior, err := decodePersistedResult(result)
	if err != nil || json.Unmarshal(request, &req) != nil || !req.IsolatedDirectAssignment ||
		req.IsolatedOperatorIntake || len(req.IsolatedReadyActions) != 0 ||
		len(prior.Attachments) != 0 || len(prior.Actions) != 1 || prior.Actions[0].Type != "report_progress" {
		return runtimeapi.Message{}, nil
	}
	message.Sender, message.Role = operator, "operator"
	return message, nil
}

// For an untargeted handoff there must be exactly one live saved parent. A
// completed newer direction is a watermark, including after its task settles.
func stalledBacklogNextHandoff(tx *sql.Tx, snapshot string) (runtimeapi.Message, error) {
	candidates, err := querySlice(tx, `SELECT candidate.id FROM backlog_snapshots candidate
	 JOIN backlog_snapshots target ON target.id=? AND target.project_id=candidate.project_id
	  AND target.po_id=candidate.po_id AND target.goal_revision=candidate.goal_revision
	 WHERE candidate.status='planning'`, func(r *sql.Rows) (string, error) {
		var id string
		err := r.Scan(&id)
		return id, err
	}, snapshot)
	if err != nil {
		return runtimeapi.Message{}, err
	}
	for _, candidate := range candidates {
		if candidate == snapshot {
			continue
		}
		current, err := backlogSnapshotCurrent(tx, candidate)
		if err != nil || current {
			return runtimeapi.Message{}, err
		}
	}
	message, err := stalledBacklogDirectHandoff(tx, snapshot, "")
	if err != nil || message.ID == "" {
		return message, err
	}
	var handled bool
	err = tx.QueryRow(`SELECT EXISTS(
	 SELECT 1 FROM backlog_stall_preparation_turns turn JOIN jobs plan ON plan.id=turn.job_id
	 JOIN messages origin ON origin.id=?
	 JOIN messages newer ON newer.id=substr(turn.state_key,instr(turn.state_key,':handoff:')+9)
	   AND newer.seq>=origin.seq
	 WHERE turn.snapshot_id=? AND instr(turn.state_key,':handoff:')<>0
	    AND (plan.status='uncertain' OR (plan.status='completed' AND COALESCE(plan.diagnostic,'')=''))
	 ) OR EXISTS(
	 SELECT 1 FROM backlog_stall_preparation_turns turn JOIN jobs plan ON plan.id=turn.job_id
	 JOIN backlog_snapshots saved ON saved.id=turn.snapshot_id AND plan.project_id=saved.project_id AND plan.agent_id=saved.po_id
	 JOIN messages origin ON origin.id=?
	 JOIN messages note ON note.id=plan.source_id AND note.sender='operator' AND note.role='operator'
	    AND note.recipient=saved.po_id AND note.project_id=saved.project_id AND note.task_id=saved.parent_id
	    AND note.text=origin.text AND note.seq>origin.seq
	 WHERE turn.snapshot_id=? AND turn.state_key LIKE '%:operator' AND plan.status='completed'
	    AND COALESCE(plan.diagnostic,'')=''
	 )`, message.ID, snapshot, message.ID, snapshot).Scan(&handled)
	if err != nil || handled {
		return runtimeapi.Message{}, err
	}
	return message, nil
}

type stalledBacklogReceipt struct {
	seq                    int64
	label, detail, excerpt string
}

func stalledBacklogIssueDescription(description, delivery string, receipts []stalledBacklogReceipt) (string, bool) {
	const budget = 32 * 1024
	base := description + delivery
	if len(base) > budget {
		return "", false
	}
	const heading = "\nPreviously accepted work for this issue (compare exact records; do not duplicate):\n"
	if len(receipts) == 0 {
		return base, false
	}
	var total int
	for _, receipt := range receipts {
		total += len(receipt.label) + len(receipt.detail) + 1
	}
	if len(description)+len(delivery)+len(heading)+total-1 <= budget {
		var out strings.Builder
		out.WriteString(description)
		out.WriteString(heading)
		for index, receipt := range receipts {
			if index > 0 {
				out.WriteByte('\n')
			}
			out.WriteString(receipt.label)
			out.WriteString(receipt.detail)
		}
		out.WriteString(delivery)
		return out.String(), false
	}

	ordered := slices.Clone(receipts)
	slices.SortStableFunc(ordered, func(a, b stalledBacklogReceipt) int { return cmp.Compare(b.seq, a.seq) })
	notice := func(omitted int) string {
		return fmt.Sprintf("\nPrior-work history shortened. %d of %d accepted records are not listed. The complete receipts remain in project history and are outside this planning turn. Do not treat omitted history as undone work.", omitted, len(receipts))
	}
	optional := min(8*1024, budget-len(base))
	if optional < len(notice(len(receipts))) {
		return base, true
	}
	remaining := optional - len(heading) - len(notice(len(receipts)))
	var summary strings.Builder
	listed := 0
	for _, receipt := range ordered {
		if len(receipt.label)+1 > remaining {
			break
		}
		summary.WriteString(receipt.label)
		remaining -= len(receipt.label) + 1
		summary.WriteByte('\n')
		listed++
	}
	if listed == 0 {
		return base + notice(len(receipts)), true
	}
	const excerpts = "Recent accepted report excerpts:\n"
	if remaining > len(excerpts) {
		remaining -= len(excerpts)
		for i, receipt := range ordered[:min(listed, 4)] {
			if len(receipt.excerpt)+1 > remaining || receipt.excerpt == "" {
				break
			}
			if i == 0 {
				summary.WriteString(excerpts)
			}
			summary.WriteString(receipt.excerpt)
			summary.WriteByte('\n')
			remaining -= len(receipt.excerpt) + 1
		}
	}
	return base + heading + strings.TrimSuffix(summary.String(), "\n") + notice(len(receipts)-listed), true
}
