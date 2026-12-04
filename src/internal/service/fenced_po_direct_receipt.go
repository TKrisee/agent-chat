package service

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const directReceiptPrompt = "Respond privately to the operator about this exact message. State what was received, what is known, and any remaining prerequisite. This turn cannot start or alter work. If the operator asks to retain the information with a specific existing assignment and an offered task matches, link it privately to that task."

const directReceiptOrigin = `
	FROM jobs original JOIN projects p ON p.id=original.project_id AND p.po_id=original.agent_id AND p.stopped=0
	JOIN agents a ON a.id=p.po_id AND a.project_id=p.id AND a.role='po'
	JOIN messages m ON m.id=original.source_id AND m.project_id=p.id AND m.recipient=p.po_id`

const directReceiptOriginWhere = `
	WHERE original.kind='operator_message' AND original.task_id IS NULL AND original.status='pending'
	AND m.sender='operator' AND m.role='operator' AND m.task_id IS NULL AND m.room_id='dm:'||CASE WHEN p.po_id<'operator' THEN p.po_id||':operator' ELSE 'operator:'||p.po_id END
	AND length(trim(m.text))>0 AND length(CAST(m.text AS BLOB))<=8192
	AND NOT EXISTS(SELECT 1 FROM attachments f WHERE f.message_id=m.id)
	AND NOT EXISTS(SELECT 1 FROM job_attempt_timing t WHERE t.job_id=original.id)
	AND NOT EXISTS(SELECT 1 FROM job_commands c WHERE c.job_id=original.id)
	AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='agent' AND r.id=a.id) OR (r.kind='job' AND r.id=original.id))
	AND NOT EXISTS(SELECT 1 FROM project_team_resets r WHERE r.project_id=p.id AND m.seq<=r.operator_seq)`

func (s *Service) reconcileFencedPODirectReceipts(tx *sql.Tx, project string) error {
	if !s.runtimeReady() {
		return nil
	}
	type origin struct{ job, source, project, po, text, fence, root string }
	rows, err := querySlice(tx, `SELECT original.id,m.id,p.id,p.po_id,m.text,
		(SELECT x.id FROM persistent_workspace_jobs other JOIN jobs x ON x.id=other.job_id
		 WHERE other.project_id=p.id AND other.agent_id=p.po_id AND other.path=own.path AND x.status='uncertain'
		 ORDER BY x.rowid LIMIT 1), root.path`+directReceiptOrigin+`
		JOIN persistent_workspace_jobs own ON own.job_id=original.id
		JOIN persistent_project_workspaces root ON root.project_id=p.id`+directReceiptOriginWhere+`
		AND own.project_id=p.id AND own.agent_id=p.po_id AND (?='' OR p.id=?) AND NOT EXISTS(SELECT 1 FROM fenced_po_direct_receipts d WHERE d.original_job_id=original.id OR d.source_id=m.id)
		AND EXISTS(SELECT 1 FROM persistent_workspace_jobs other JOIN jobs x ON x.id=other.job_id
		 WHERE other.project_id=p.id AND other.agent_id=p.po_id AND other.path=own.path AND x.status='uncertain')
		ORDER BY m.seq LIMIT 12`, func(r *sql.Rows) (origin, error) {
		var o origin
		err := r.Scan(&o.job, &o.source, &o.project, &o.po, &o.text, &o.fence, &o.root)
		return o, err
	}, project, project)
	if err != nil {
		return err
	}
	for _, o := range rows {
		po, err := getAgent(tx, o.po)
		if err != nil {
			return err
		}
		if po.Provider != "" || po.ProviderPort != 0 {
			continue
		}
		targets, err := querySlice(tx, `SELECT id,substr(title,1,200) FROM tasks WHERE project_id=? AND owner_id=?
			AND status IN ('assigned','blocked','planning','review')
 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=tasks.id) ORDER BY rowid DESC LIMIT 12`,
			func(r *sql.Rows) (runtimeapi.FencedPODirectReceiptTask, error) {
				var t runtimeapi.FencedPODirectReceiptTask
				err := r.Scan(&t.ID, &t.Title)
				return t, err
			}, o.project, o.po)
		if err != nil {
			return err
		}
		var snapshot string
		var issues []runtimeapi.FencedPODirectReceiptIssue
		if len(targets) != 0 {
			snapshot, issues, err = fencedPODirectReceiptIssueOffer(tx, o.project, o.po)
			if err != nil {
				return err
			}
		}
		id := newID()
		req := runtimeapi.Request{ID: id, AgentID: o.po, Role: "po", Kind: runtimeapi.FencedPODirectReceiptKind,
			ProjectID: o.project, Model: po.Model, Effort: po.Effort, Instructions: directReceiptPrompt,
			Context:               []runtimeapi.Message{{ID: o.source, Sender: operator, Role: "operator", Text: o.text}},
			FencedPODirectReceipt: true, FencedPODirectReceiptTasks: targets, FencedPODirectReceiptIssues: issues, Workspace: filepath.Join(o.root, "clean", id)}
		if err = insertQueuedJob(tx, req, o.source); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO clean_workspace_jobs(job_id,project_id,agent_id,path,identity) VALUES(?,?,?,?,?)`,
			id, o.project, o.po, req.Workspace, "pending:"+newID()); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO fenced_po_direct_receipts(job_id,original_job_id,source_id,fence_job_id,offered_snapshot_id) VALUES(?,?,?,?,?)`, id, o.job, o.source, o.fence, nullIfEmpty(snapshot)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) fencedPODirectReceiptCurrent(tx *sql.Tx, j job) (bool, error) {
	if j.Kind != runtimeapi.FencedPODirectReceiptKind || j.Task != "" || !j.Request.FencedPODirectReceipt ||
		j.Request.ID != j.ID || j.Request.ProjectID != j.Project || j.Request.AgentID != j.Agent ||
		j.Request.Kind != j.Kind || j.Request.TaskID != "" || j.Request.Role != "po" || j.Request.Scratch != "" ||
		j.Request.Instructions != directReceiptPrompt || len(j.Request.Context) != 1 {
		return false, nil
	}
	m := j.Request.Context[0]
	if m.ID != j.Source || m.Sender != operator || m.Role != "operator" || m.GroupRecipient != "" || len(m.Attachments) != 0 {
		return false, nil
	}
	po, err := getAgent(tx, j.Agent)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !workerEvidenceProviderCurrent(po, j) {
		return false, nil
	}
	var current bool
	err = tx.QueryRow(`SELECT EXISTS(SELECT 1`+directReceiptOrigin+directReceiptOriginWhere+`
		AND p.id=? AND p.po_id=? AND m.id=? AND m.text=?
		AND EXISTS(SELECT 1 FROM fenced_po_direct_receipts d JOIN clean_workspace_jobs c ON c.job_id=d.job_id AND c.blocked=0
		 WHERE d.job_id=? AND d.original_job_id=original.id AND d.source_id=m.id AND d.reply_id IS NULL
		 AND c.path=? AND c.project_id=p.id AND c.agent_id=p.po_id))`,
		j.Project, j.Agent, j.Source, m.Text, j.ID, j.Request.Workspace).Scan(&current)
	return current, err
}

func (s *Service) applyFencedPODirectReceipt(tx *sql.Tx, a agent, j job, result runtimeapi.Result, files []attachmentData) error {
	current, err := s.fencedPODirectReceiptCurrent(tx, j)
	if err != nil {
		return err
	}
	if !current || a.ID != j.Agent || a.Role != "po" || len(result.Attachments) != 0 || len(files) != 0 || len(result.Actions) > 1 ||
		len(result.Text) > 4096 || strings.TrimSpace(result.Text) == "" {
		return fmt.Errorf("%w: private operator receipt is no longer available or returned outside its read-only scope", errWorkflow)
	}
	var linked, issue, revision, snapshot string
	if len(result.Actions) == 1 {
		action := result.Actions[0]
		linked = action.Task
		if linked == "" || !reflect.DeepEqual(action, runtimeapi.Action{Type: runtimeapi.FencedPODirectReceiptLinkAction, Project: j.Project, Task: linked, BacklogIssueID: action.BacklogIssueID}) {
			return fmt.Errorf("%w: only an offered private task link is allowed", errWorkflow)
		}
		var offered, current bool
		for _, t := range j.Request.FencedPODirectReceiptTasks {
			if t.ID == linked {
				offered = true
				break
			}
		}
		err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND project_id=? AND owner_id=? AND status IN ('assigned','blocked','planning','review')
 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=tasks.id))`, linked, j.Project, j.Agent).Scan(&current)
		if err != nil {
			return err
		}
		if !offered {
			return fmt.Errorf("%w: the selected private task was not offered", errWorkflow)
		}
		if !current {
			linked = ""
			result.Text += "\n\nThe assignment became unavailable, so I couldn't save the link."
		}
		if action.BacklogIssueID != "" {
			for _, v := range j.Request.FencedPODirectReceiptIssues {
				if v.ID == action.BacklogIssueID {
					issue, revision = v.ID, v.Revision
					break
				}
			}
			if issue == "" {
				return fmt.Errorf("%w: the selected saved issue was not offered", errWorkflow)
			}
			if linked != "" {
				err = tx.QueryRow(`SELECT coalesce(offered_snapshot_id,'') FROM fenced_po_direct_receipts WHERE job_id=?`, j.ID).Scan(&snapshot)
				if err != nil {
					return err
				}
				available, err := backlogSnapshotCurrent(tx, snapshot)
				if err != nil {
					return err
				}
				if available {
					err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM backlog_snapshot_issues WHERE snapshot_id=? AND issue_id=? AND revision=?
			 AND disposition='ready' AND child_id IS NULL)`, snapshot, issue, revision).Scan(&available)
					if err != nil {
						return err
					}
				}
				if !available {
					snapshot = ""
					result.Text += "\n\nThe saved issue changed, so I couldn't save the issue link."
				}
			}
		}
	}
	reply, err := outputMessage(tx, a, operator, j, result.Text, nil)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO message_replies(message_id,parent_id) VALUES(?,?)`, reply, j.Source); err != nil {
		return err
	}
	if linked != "" && issue != "" && snapshot != "" {
		if _, err = tx.Exec(`INSERT INTO fenced_po_direct_receipt_issues(job_id,snapshot_id,issue_id,revision) VALUES(?,?,?,?)`, j.ID, snapshot, issue, revision); err != nil {
			return err
		}
	}
	_, err = tx.Exec(`UPDATE fenced_po_direct_receipts SET reply_id=?,linked_task_id=? WHERE job_id=? AND reply_id IS NULL`, reply, nullIfEmpty(linked), j.ID)
	return err
}

func (s *Service) finishInvalidFencedPODirectReceipt(tx *sql.Tx, id string) error {
	_, err := tx.Exec(`UPDATE jobs SET status='completed',diagnostic='The private operator receipt no longer matches its original scope.' WHERE id=? AND status IN ('pending','submitted','running')`, id)
	return err
}

func fencedPODirectReceiptFenceCurrent(tx *sql.Tx, id string) (bool, error) {
	var current bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM fenced_po_direct_receipts d
	 JOIN persistent_workspace_jobs original ON original.job_id=d.original_job_id
	 JOIN persistent_workspace_jobs old ON old.job_id=d.fence_job_id AND old.project_id=original.project_id
	   AND old.agent_id=original.agent_id AND old.path=original.path
	 JOIN jobs x ON x.id=old.job_id AND x.status='uncertain' WHERE d.job_id=?)`, id).Scan(&current)
	return current, err
}

func fencedPODirectReceiptIssueOffer(tx *sql.Tx, project, po string) (string, []runtimeapi.FencedPODirectReceiptIssue, error) {
	var snapshot string
	err := tx.QueryRow(`SELECT id FROM backlog_snapshots WHERE project_id=? AND po_id=? AND status='planning' ORDER BY rowid DESC LIMIT 1`, project, po).Scan(&snapshot)
	if err == sql.ErrNoRows {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	current, err := backlogSnapshotCurrent(tx, snapshot)
	if err != nil || !current {
		return "", nil, err
	}
	issues, err := querySlice(tx, `SELECT issue_id,substr(title,1,200),revision FROM backlog_snapshot_issues
	 WHERE snapshot_id=? AND disposition='ready' AND child_id IS NULL ORDER BY ordinal LIMIT 24`,
		func(r *sql.Rows) (runtimeapi.FencedPODirectReceiptIssue, error) {
			var v runtimeapi.FencedPODirectReceiptIssue
			err := r.Scan(&v.ID, &v.Title, &v.Revision)
			return v, err
		}, snapshot)
	return snapshot, issues, err
}

func privateDirectReceiptIssueFacts(tx *sql.Tx, snapshot, issue, rev, project, po string) ([]runtimeapi.Message, error) {
	return querySlice(tx, `SELECT m.id,m.sender,m.role,m.text FROM fenced_po_direct_receipt_issues i
	 JOIN fenced_po_direct_receipts d ON d.job_id=i.job_id AND d.reply_id IS NOT NULL
	 JOIN messages m ON m.id=d.source_id AND m.project_id=? AND m.sender='operator' AND m.role='operator' AND m.recipient=? AND m.task_id IS NULL
	 JOIN tasks t ON t.id=d.linked_task_id AND t.project_id=m.project_id AND t.owner_id=m.recipient
	 WHERE i.snapshot_id=? AND i.issue_id=? AND i.revision=?
	 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=t.id)
	 AND NOT EXISTS(SELECT 1 FROM attachments f WHERE f.message_id=m.id)
	 AND NOT EXISTS(SELECT 1 FROM project_team_resets r WHERE r.project_id=m.project_id AND m.seq<=r.operator_seq)
	 AND m.room_id='dm:'||CASE WHEN m.recipient<'operator' THEN m.recipient||':operator' ELSE 'operator:'||m.recipient END
	 ORDER BY m.seq DESC LIMIT 2`, func(r *sql.Rows) (runtimeapi.Message, error) {
		var m runtimeapi.Message
		err := r.Scan(&m.ID, &m.Sender, &m.Role, &m.Text)
		return m, err
	}, project, po, snapshot, issue, rev)
}
