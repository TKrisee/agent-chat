package service

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const isolatedOperatorIntakeSchema = `
CREATE TABLE IF NOT EXISTS isolated_operator_intakes (
 job_id TEXT PRIMARY KEY REFERENCES isolated_direct_assignments(job_id),
 request_id TEXT NOT NULL UNIQUE,
 origin_id TEXT NOT NULL REFERENCES messages(id),
 denial_id TEXT NOT NULL REFERENCES approvals(id),
 denial_source_id TEXT NOT NULL REFERENCES messages(id),
 worker_job_id TEXT UNIQUE REFERENCES jobs(id),
 deliver_preview INTEGER NOT NULL CHECK(deliver_preview IN (0,1)),
 preview_message_id TEXT UNIQUE REFERENCES messages(id)
);`

type isolateIntakeRequest struct {
	ID             string `json:"id"`
	Job            string `json:"assignment_job_id"`
	Uncertain      string `json:"uncertain_job_id"`
	Denial         string `json:"denial_approval_id"`
	DenialSource   string `json:"denial_source_id"`
	Origin         string `json:"origin_message_id"`
	DeliverPreview bool   `json:"deliver_operator_preview"`
}

func (s *Service) isolateOperatorIntake(w http.ResponseWriter, r *http.Request) {
	var request isolateIntakeRequest
	if err := requestJSON(w, r, &request); err != nil {
		httpFailure(w, err)
		return
	}
	task := r.PathValue("id")
	for _, id := range []string{task, request.ID, request.Job, request.Uncertain, request.Denial, request.DenialSource, request.Origin} {
		if !clientID.MatchString(id) {
			httpFailure(w, errInvalid)
			return
		}
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	err := s.writeCurrentRow("task", task, func(tx *sql.Tx) error {
		return s.rehomeOperatorIntake(tx, task, request)
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	s.signal()
	respond(w, http.StatusAccepted, map[string]string{"job_id": request.Job})
}

func (s *Service) rehomeOperatorIntake(tx *sql.Tx, task string, request isolateIntakeRequest) error {
	var prior isolateIntakeRequest
	var priorTask string
	err := tx.QueryRow(`SELECT m.task_id,b.request_id,b.job_id,m.uncertain_job_id,b.denial_id,b.denial_source_id,b.origin_id,b.deliver_preview
   FROM isolated_operator_intakes b JOIN isolated_direct_assignments m ON m.job_id=b.job_id WHERE b.request_id=? OR b.job_id=?`,
		request.ID, request.Job).Scan(&priorTask, &prior.ID, &prior.Job, &prior.Uncertain, &prior.Denial, &prior.DenialSource, &prior.Origin, &prior.DeliverPreview)
	if err == nil {
		if priorTask == task && prior == request {
			return nil
		}
		return errConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=? AND task_id=? AND status='pending'`, request.Job, task))
	if errors.Is(err, sql.ErrNoRows) {
		return errConflict
	}
	if err != nil {
		return err
	}
	if err = raw.decodeRequest(); err != nil {
		return err
	}
	j := raw.job
	proof, current, err := readIsolatedIntakeProof(tx, j, request)
	if err != nil {
		return err
	}
	if !current || j.Request.IsolatedDirectAssignment {
		return errConflict
	}
	if len(proof.references) != 0 {
		po, err := getAgent(tx, j.Agent)
		if err != nil {
			return err
		}
		check := j
		check.Request.ReferenceSelection = true
		if err = s.shareWorkerReferences(tx, check, po, "", proof.references, false); err != nil {
			if errors.Is(err, errWorkflow) {
				return fmt.Errorf("%w: one or more exact input references are not currently authorized", errConflict)
			}
			return err
		}
	}
	var priorPath, rootPath string
	err = tx.QueryRow(`SELECT own.path,p.path FROM persistent_workspace_jobs own JOIN persistent_workspace_jobs old ON old.job_id=?
   AND old.path=own.path AND old.project_id=own.project_id AND old.agent_id=own.agent_id
   JOIN persistent_project_workspaces p ON p.project_id=own.project_id
   WHERE own.job_id=? AND own.project_id=? AND own.agent_id=?
   AND NOT EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=own.job_id)
   AND NOT EXISTS(SELECT 1 FROM jobs live WHERE live.agent_id=own.agent_id AND live.status IN ('submitted','running'))
   AND NOT EXISTS(SELECT 1 FROM jobs other JOIN persistent_workspace_jobs lane ON lane.job_id=other.id
    WHERE lane.project_id=own.project_id AND lane.agent_id=own.agent_id AND other.status='uncertain' AND other.id<>?)`,
		request.Uncertain, j.ID, j.Project, j.Agent, request.Uncertain).Scan(&priorPath, &rootPath)
	if errors.Is(err, sql.ErrNoRows) {
		return errConflict
	}
	if err != nil {
		return err
	}
	digest := sha256.Sum256([]byte(j.ID))
	if _, err = os.Lstat(filepath.Join(s.dir, "codex", hex.EncodeToString(digest[:]))); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		return errConflict
	}
	req := runtimeapi.Request{ID: j.ID, AgentID: j.Agent, Role: "po", Kind: "assignment", ProjectID: j.Project, TaskID: j.Task,
		Workspace: filepath.Join(rootPath, "clean", j.ID), Model: j.Request.Model, Effort: j.Request.Effort,
		Provider: j.Request.Provider, ProviderID: j.Request.ProviderID, ProviderPort: j.Request.ProviderPort,
		IsolatedDirectAssignment: true, IsolatedOperatorIntake: true,
		Context:      proof.context,
		Instructions: "Assess only the pinned operator intake and the separate denied approval. The previous native result is unavailable and its effects remain unknown. Preserve that fence, the old workspace and the denial. If this exact intake can be carried out independently in a new workspace without conflicting or repeating earlier work, select one existing registered same-project worker. Return one queue_work_item with only type, exact project and worker ID populated. The app supplies the original unchanged approved brief. If independence or required inputs cannot be established, leave actions empty and report the exact blocker. Do not use tools, create workers, contact external services, apply extra changes or revisit the denied work.",
	}
	if len(proof.references) != 0 {
		req.Instructions += " The app verified these source references and will stage them unchanged for the selected worker:"
		for _, id := range proof.references {
			var name string
			if err := tx.QueryRow(`SELECT name FROM attachments WHERE id=?`, id).Scan(&name); err != nil {
				return err
			}
			req.Instructions += fmt.Sprintf(" %q", name)
		}
	}
	workers, err := querySlice(tx, `SELECT id,name FROM agents a WHERE project_id=? AND role='worker'
   AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=a.id)
   AND NOT EXISTS(SELECT 1 FROM jobs u WHERE u.agent_id=a.id AND u.status='uncertain')
   ORDER BY id LIMIT 65`, func(r *sql.Rows) (runtimeapi.Message, error) {
		var m runtimeapi.Message
		err := r.Scan(&m.ID, &m.Text)
		m.Sender, m.Role = "service", "system"
		return m, err
	}, j.Project)
	if err != nil {
		return err
	}
	if len(workers) == 0 || len(workers) > 64 {
		return errConflict
	}
	req.Context = append(req.Context, workers...)
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO isolated_direct_assignments(job_id,uncertain_job_id,old_workspace_path,project_id,po_id,task_id,source_id) VALUES(?,?,?,?,?,?,?)`,
		j.ID, request.Uncertain, priorPath, j.Project, j.Agent, j.Task, j.Source); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO isolated_operator_intakes(job_id,request_id,origin_id,denial_id,denial_source_id,deliver_preview) VALUES(?,?,?,?,?,?)`,
		j.ID, request.ID, request.Origin, request.Denial, request.DenialSource, request.DeliverPreview); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM attachment_alias_first_claim WHERE job_id=?`, j.ID); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM persistent_workspace_jobs WHERE job_id=?`, j.ID); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,?,?,?,?)`,
		j.ID, j.Project, j.Agent, req.Workspace, "pending:"+newID()); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE jobs SET request=? WHERE id=? AND status='pending'`, data, j.ID)
	return err
}

type isolatedIntakeProof struct {
	title, brief string
	context      []runtimeapi.Message
	references   []string
}

func readIsolatedIntakeProof(tx *sql.Tx, j job, in isolateIntakeRequest) (proof isolatedIntakeProof, current bool, err error) {
	var origin, denial, title, body, note string
	var originRecipient, briefSender, briefRole, briefRoom string
	if j.Kind != "assignment" || j.Request.ID != j.ID || j.Request.Kind != j.Kind || j.Request.Role != "po" ||
		j.Request.AgentID != j.Agent || j.Request.TaskID != j.Task || j.Request.ProjectID != j.Project {
		return proof, false, nil
	}
	grant, rootBound, err := readRootCleanHandoff(tx, in.Origin)
	if err != nil {
		return proof, false, err
	}
	originRecipient, briefSender, briefRole = j.Agent, "service", "system"
	briefRoom = directRoom("service", j.Agent)
	if rootBound {
		if grant.Project != j.Project || grant.Uncertain != in.Uncertain || grant.Denial != in.Denial || grant.DenialSource != in.DenialSource {
			return proof, false, nil
		}
		if bound, current, err := directRootAssignmentValid(tx, j); err != nil || !bound || !current {
			return proof, false, err
		}
		originRecipient, briefSender, briefRole, briefRoom = root, root, "root", directRoom(root, j.Agent)
		proof.references = grant.References
	}
	err = tx.QueryRow(`WITH provenance AS (
	  SELECT task_id,project_id,po_id,source_id,assignment_id FROM po_operator_intakes WHERE ?=0
	  UNION ALL SELECT task_id,project_id,po_id,origin_id,assignment_id FROM direct_root_assignments WHERE ?=1
	 )
	 SELECT t.title,m.text,o.text,d.text,a.title,a.body,n.note
 FROM provenance i
 JOIN projects p ON p.id=i.project_id AND p.po_id=i.po_id AND p.stopped=0
 JOIN agents po ON po.id=p.po_id AND po.project_id=p.id AND po.role='po'
 JOIN tasks t ON t.id=i.task_id AND t.project_id=p.id AND t.owner_id=po.id AND t.status='assigned'
 JOIN task_origins origin ON origin.task_id=t.id AND origin.message_id=i.source_id
 JOIN messages o ON o.id=origin.message_id AND o.sender='operator' AND o.recipient=? AND o.role='operator' AND o.room_id=? AND (?=1 OR o.project_id=p.id)
 JOIN messages m ON m.id=i.assignment_id AND m.sender=? AND m.recipient=po.id AND m.role=? AND m.room_id=? AND m.project_id=p.id AND m.task_id=t.id
 JOIN jobs old ON old.id=? AND old.task_id<>t.id AND old.project_id=p.id AND old.agent_id=po.id AND old.kind='approval_denied' AND old.status='uncertain'
 JOIN messages d ON d.id=old.source_id AND d.id=? AND d.sender='operator' AND d.recipient=po.id AND d.role='operator' AND d.room_id=? AND d.task_id=old.task_id AND d.project_id=p.id
 JOIN approvals a ON a.id=? AND a.requested_by=po.id AND a.task_id=old.task_id AND a.project_id=p.id AND a.status='denied'
 JOIN approval_decision_notes n ON n.approval_id=a.id AND length(trim(n.note))>0
 WHERE i.task_id=? AND i.assignment_id=? AND i.source_id=? AND i.project_id=? AND i.po_id=?
 AND length(trim(o.text))>0 AND length(trim(m.text)) BETWEEN 1 AND 64000
 AND NOT EXISTS(SELECT 1 FROM message_attachments link WHERE link.message_id IN (o.id,m.id,d.id))
 AND NOT EXISTS(SELECT 1 FROM approvals duplicate JOIN approval_decision_notes dn ON dn.approval_id=duplicate.id
  WHERE duplicate.id<>a.id AND duplicate.project_id=a.project_id AND duplicate.task_id=a.task_id
  AND duplicate.requested_by=a.requested_by AND duplicate.status='denied' AND duplicate.title=a.title
  AND duplicate.body=a.body AND dn.note=n.note)
 AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active')
 AND NOT EXISTS(SELECT 1 FROM approvals pending WHERE pending.task_id=t.id AND pending.status='pending')
 AND NOT EXISTS(SELECT 1 FROM project_team_retired retired WHERE (retired.kind='agent' AND retired.id=po.id)
  OR (retired.kind='task' AND retired.id=t.id) OR (retired.kind='job' AND retired.id IN (old.id,?))
  OR (retired.kind='approval' AND retired.id=a.id))`,
		rootBound, rootBound, originRecipient, directRoom(operator, originRecipient), rootBound, briefSender, briefRole, briefRoom, in.Uncertain, in.DenialSource, directRoom(operator, j.Agent), in.Denial,
		j.Task, j.Source, in.Origin, j.Project, j.Agent, j.ID).Scan(&proof.title, &proof.brief, &origin, &denial, &title, &body, &note)
	if errors.Is(err, sql.ErrNoRows) {
		return proof, false, nil
	}
	if err != nil {
		return proof, false, err
	}
	if denial != "Operator denied “"+title+"”.\n"+body+"\n\nOperator decision note: "+note {
		return proof, false, nil
	}
	proof.context = []runtimeapi.Message{
		{ID: in.Origin, Sender: operator, Role: "operator", Text: origin},
		{ID: j.Source, Sender: briefSender, Role: briefRole, Text: proof.brief},
		{ID: in.DenialSource, Sender: operator, Role: "operator", Text: denial},
	}
	return proof, true, nil
}

func readIsolatedIntakeBinding(tx *sql.Tx, j job) (isolateIntakeRequest, bool, error) {
	var in isolateIntakeRequest
	err := tx.QueryRow(`SELECT b.request_id,b.job_id,m.uncertain_job_id,b.denial_id,b.denial_source_id,b.origin_id
 FROM isolated_operator_intakes b JOIN isolated_direct_assignments m ON m.job_id=b.job_id WHERE b.job_id=?`, j.ID).
		Scan(&in.ID, &in.Job, &in.Uncertain, &in.Denial, &in.DenialSource, &in.Origin)
	if errors.Is(err, sql.ErrNoRows) {
		return in, false, nil
	}
	return in, err == nil, err
}

func validIntakeContext(j job, proof isolatedIntakeProof) bool {
	if len(j.Request.Context) < 4 || len(j.Request.Context) > 67 {
		return false
	}
	for idx, expected := range proof.context {
		actual := j.Request.Context[idx]
		if actual.ID != expected.ID || actual.Role != expected.Role || actual.Sender != expected.Sender || actual.Text != expected.Text ||
			actual.GroupRecipient != "" || len(actual.Attachments) != 0 {
			return false
		}
	}
	return true
}

func (s *Service) applyIsolatedOperatorIntake(tx *sql.Tx, j job, result runtimeapi.Result, files []attachmentData) error {
	if _, valid, err := validIsolatedDirectAssignment(tx, j); err != nil {
		return err
	} else if !valid || len(files) != 0 || !runtimeapi.ValidIsolatedIntakeResult(j.Request, result) {
		return fmt.Errorf("%w: isolated operator intake authority changed or result exceeded scope", errWorkflow)
	}
	if len(result.Actions) == 0 {
		if text := strings.TrimSpace(result.Text); text != "" {
			return addMessage(tx, newID(), j.Agent, operator, "po", text, j.Project, j.Task)
		}
		return nil
	}
	in, _, err := readIsolatedIntakeBinding(tx, j)
	if err != nil {
		return err
	}
	proof, current, err := readIsolatedIntakeProof(tx, j, in)
	if err != nil {
		return err
	}
	if !current {
		return fmt.Errorf("%w: intake source changed", errWorkflow)
	}
	recipient := result.Actions[0].Recipient
	if !clientID.MatchString(recipient) {
		return fmt.Errorf("%w: exact offered worker ID required", errWorkflow)
	}
	offered := false
	for _, m := range j.Request.Context[3:] {
		if m.ID == recipient {
			offered = true
			break
		}
	}
	if !offered {
		return fmt.Errorf("%w: worker was not an offered registered candidate", errWorkflow)
	}
	po, err := getAgent(tx, j.Agent)
	if err != nil {
		return err
	}
	child := newID()
	// Only the service fills the original immutable scope and selects a clean
	// workspace. The recovered PO chooses the worker, never modifies that scope.
	action := runtimeapi.Action{Type: "queue_work_item", Project: j.Project, Recipient: recipient, Title: proof.title, Body: proof.brief, CleanWorkspace: true, ReferenceIDs: proof.references}
	j.Request.CleanWorkspaceSelection = true
	if err = s.queuePOWorkItem(tx, j, po, action, plannedWorkItem{child: child}); err != nil {
		return err
	}
	res, err := tx.Exec(`UPDATE isolated_operator_intakes SET worker_job_id=(SELECT id FROM jobs WHERE task_id=? AND kind='work' AND agent_id=?)
 WHERE job_id=? AND worker_job_id IS NULL`, child, recipient, j.ID)
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err == nil && count != 1 {
		return fmt.Errorf("%w: recovery already has a worker handoff", errWorkflow)
	}
	return err
}

func isolatedOperatorIntakeChild(tx *sql.Tx, j job) (bool, bool, error) {
	var parent string
	err := tx.QueryRow(`SELECT job_id FROM isolated_operator_intakes WHERE worker_job_id=?`, j.ID).Scan(&parent)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return true, false, err
	}
	raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=? AND status='completed' AND COALESCE(diagnostic,'')=''`, parent))
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return true, false, err
	}
	if err = raw.decodeRequest(); err != nil {
		return true, false, err
	}
	_, current, err := validIsolatedDirectAssignment(tx, raw.job)
	if err != nil || !current {
		return true, false, err
	}
	var ready bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM po_work_items i JOIN tasks child ON child.id=i.child_task_id
  JOIN messages input ON input.id=? AND input.task_id=child.id AND input.project_id=child.project_id AND input.sender=? AND input.recipient=child.owner_id AND input.role='po'
  JOIN clean_workspace_jobs c ON c.job_id=? AND c.project_id=child.project_id AND c.agent_id=child.owner_id AND c.path<>? AND c.blocked=0
  WHERE i.parent_task_id=? AND i.child_task_id=? AND child.project_id=? AND child.owner_id=? AND child.status='queued')`,
		j.Source, raw.Agent, j.ID, raw.Request.Workspace, raw.Task, j.Task, j.Project, j.Agent).Scan(&ready)
	return true, ready, err
}

// The normal clean receipt reviewer can recognize the exact child of an
// explicitly isolated operator intake. No unrelated parent gains authority.
func isolatedIntakeReviewParent(tx *sql.Tx, review job) (bool, error) {
	var assignment string
	err := tx.QueryRow(`SELECT b.job_id FROM (
   SELECT job_id,worker_job_id FROM isolated_operator_intakes
   UNION ALL SELECT assignment_job_id,worker_job_id FROM local_candidate_intents
   UNION ALL SELECT intent.assignment_job_id, row.worker_job_id FROM local_candidate_issue_rows row
     JOIN local_candidate_intents intent ON intent.origin_id=row.origin_id WHERE row.disposition='assigned'
  ) b JOIN isolated_direct_assignments m ON m.job_id=b.job_id AND m.task_id=? AND m.project_id=? AND m.po_id=?
  JOIN jobs work ON work.id=b.worker_job_id AND work.status='completed' AND COALESCE(work.diagnostic,'')=''
  JOIN jobs r ON r.id=? AND r.kind='review' AND r.task_id=work.task_id AND r.source_id=? AND r.agent_id=m.po_id AND r.project_id=m.project_id
  JOIN messages receipt ON receipt.id=r.source_id AND receipt.sender=work.agent_id
   AND receipt.recipient=r.agent_id AND receipt.role='worker' AND receipt.task_id=work.task_id
  JOIN po_work_items i ON i.child_task_id=work.task_id AND i.parent_task_id=m.task_id`,
		review.Task, review.Project, review.Agent, review.ID, review.Source).Scan(&assignment)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	raw, err := scanJob(tx.QueryRow(`SELECT `+jobColumns+` FROM jobs WHERE id=? AND status='completed' AND COALESCE(diagnostic,'')=''`, assignment))
	if err != nil {
		return false, err
	}
	if err = raw.decodeRequest(); err != nil {
		return false, err
	}
	_, current, err := validIsolatedDirectAssignment(tx, raw.job)
	return current, err
}

func isolatedIntakePreviewOffered(tx *sql.Tx, work string) (bool, error) {
	var allowed bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM isolated_operator_intakes WHERE worker_job_id=? AND deliver_preview=1 AND preview_message_id IS NULL)`, work).Scan(&allowed)
	return allowed, err
}

func deliverIsolatedIntakePreview(tx *sql.Tx, review job, nominations []runtimeapi.Attachment) error {
	if review.Kind != "review" || !review.Request.IndependentReviewIsolation {
		return nil
	}
	var assignment, report, po, parent string
	err := tx.QueryRow(`SELECT b.job_id,a.message_id,review.agent_id,m.task_id
  FROM isolated_operator_intakes b JOIN isolated_direct_assignments m ON m.job_id=b.job_id
  JOIN jobs work ON work.id=b.worker_job_id
  JOIN independent_review_workspaces custody ON custody.work_job_id=work.id AND custody.job_id=?
   AND custody.uncertain_job_id=m.uncertain_job_id AND custody.uncertain_workspace_path=m.old_workspace_path AND custody.blocked=0
  JOIN jobs review ON review.id=custody.job_id AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
  JOIN accepted_task_reports a ON a.task_id=work.task_id AND a.job_id=review.id
  WHERE b.deliver_preview=1 AND b.preview_message_id IS NULL`, review.ID).Scan(&assignment, &report, &po, &parent)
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
	offered := map[runtimeapi.Attachment]string{}
	for _, message := range review.Request.Context {
		if message.ID != review.Source {
			continue
		}
		for _, ref := range message.Attachments {
			offered[runtimeapi.Attachment{Path: ref.Path, Name: ref.Name, MediaType: ref.MediaType}] = ref.ID
		}
	}
	selected := []string{}
	seen := map[string]bool{}
	for _, candidate := range nominations {
		attachment := offered[candidate]
		if attachment == "" || seen[attachment] {
			continue
		}
		var media string
		var bytes []byte
		err = tx.QueryRow(`SELECT a.media_type,substr(a.content,1,512)
		 FROM message_attachments reviewed JOIN message_attachments original ON original.attachment_id=reviewed.attachment_id AND original.message_id=?
		 JOIN attachments a ON a.id=reviewed.attachment_id WHERE reviewed.message_id=? AND a.id=?`,
			review.Source, report, attachment).Scan(&media, &bytes)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if strings.HasPrefix(attachmentPreviewType(media, bytes), "image/") {
			selected = append(selected, attachment)
			seen[attachment] = true
		}
	}
	if len(selected) == 0 {
		return addMessage(tx, newID(), "service", po, "system", "No operator preview was shared. If operator review is still needed, identify and nominate actual previewable images from the exact accepted worker receipt through an authorized delivery step. Do not substitute text for the requested visuals.", review.Project, parent)
	}
	id := newID()
	text := "The appointed project owner selected the attached visual evidence from the exact accepted worker receipt. It is ready for operator review. No further production authority is recorded."
	if _, err = tx.Exec(`INSERT INTO messages(id,sender,recipient,role,text,at,task_id,project_id,room_id)
		 VALUES(?,'service','operator','system',?,?,?,?,?)`, id, text, now(), parent, review.Project, directRoom(operator, root)); err != nil {
		return err
	}
	for _, attachment := range selected {
		if _, err = tx.Exec(`INSERT INTO attachment_shares VALUES(?,?)`, id, attachment); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`UPDATE isolated_operator_intakes SET preview_message_id=? WHERE job_id=? AND preview_message_id IS NULL`, id, assignment)
	return err
}
