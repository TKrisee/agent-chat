package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// A nil selection is the complete compatibility snapshot. Delta selections
// use primary keys and skip queries for entity types with no changes.
type stateSelection map[string][]string

func queryStateRows[T any](tx *sql.Tx, selected stateSelection, kind, predicate, order, query string, scan func(*sql.Rows) (T, error), args ...any) ([]T, error) {
	if selected != nil {
		ids := selected[kind]
		if len(ids) == 0 {
			return []T{}, nil
		}
		query += predicate + " IN (?" + strings.Repeat(",?", len(ids)-1) + ")"
		for _, id := range ids {
			args = append(args, id)
		}
	}
	return querySlice(tx, query+" ORDER BY "+order, scan, args...)
}

func (s *Service) projectState(tx *sql.Tx, selected stateSelection, view *State) error {
	var err error
	// Decision echoes stay available to audit and callbacks. Only proven decision
	// lineage distinguishes an echo from an operator-authored chat message.
	view.Messages, err = queryStateRows(tx, selected, "message", " AND m.id", "m.seq", `SELECT m.seq,m.id,m.sender,m.recipient,m.role,m.text,m.at,
		COALESCE(m.task_id,''),COALESCE(m.project_id,''),COALESCE(reply.parent_id,''),receipt.read_at,m.room_id,COALESCE(delivery.approval_id,''),
		CASE WHEN backlog.origin_id IS NOT NULL THEN 'backlog' WHEN recovery.request_message_id IS NOT NULL THEN 'recover_report' ELSE '' END,
		COALESCE(backlog.project_id,relay.project_id,''),COALESCE(relay.task_id,''),
		COALESCE(question.worker_id,''),
		CASE WHEN answer.source_id IS NULL THEN ''
		     WHEN answer.delivery_id IS NOT NULL THEN 'delivered'
		     WHEN answer.unavailable<>'' OR answer_job.status IN ('completed','uncertain') THEN 'unavailable'
		     ELSE 'pending' END,
		CASE WHEN answer.unavailable<>'' THEN answer.unavailable
		     WHEN answer.delivery_id IS NULL AND answer_job.status IN ('completed','uncertain') THEN 'relay'
		     ELSE '' END,
		EXISTS(SELECT 1 FROM product_choice_cards choice WHERE choice.message_id=m.id AND m.sender='root' AND m.recipient='operator' AND m.role='root' AND m.room_id='dm:operator:root'),
        CASE WHEN m.sender='root' AND m.recipient='operator' AND m.role='root' AND m.room_id='dm:operator:root'
         AND EXISTS(SELECT 1 FROM product_question_external_resolutions r JOIN po_product_questions q ON q.po_message_id=r.question_id
          WHERE q.root_message_id=m.id AND q.answer_id IS NULL) THEN 'resolved_elsewhere' ELSE '' END,
        (m.sender='operator' AND m.role='operator' AND (
            EXISTS(SELECT 1 FROM approval_origins x WHERE x.decision_id=m.id)
            OR EXISTS(SELECT 1 FROM detached_root_decision_receipts x WHERE x.decision_message_id=m.id)
            OR EXISTS(SELECT 1 FROM project_report_decisions x WHERE x.decision_message_id=m.id OR x.owner_message_id=m.id)
            OR EXISTS(SELECT 1 FROM project_report_choices x WHERE x.owner_message_id=m.id)
            OR EXISTS(SELECT 1 FROM project_approval_answers x WHERE x.source_id=m.id)
            OR EXISTS(SELECT 1 FROM jobs x WHERE x.agent_id=m.recipient AND x.source_id=m.id AND x.kind IN ('approval_approved','approval_denied'))
        )),
        COALESCE(history.option_a,''),COALESCE(history.option_b,''),COALESCE(historical_approval.status,''),
        historical_answer.at,COALESCE(historical_note.note,'')
        FROM messages m
		LEFT JOIN approval_deliveries delivery ON delivery.message_id=m.id
        LEFT JOIN historical_report_choice_labels history ON history.card_message_id=m.id AND delivery.approval_id=history.approval_id
          AND m.sender='root' AND m.recipient='operator' AND m.role='root' AND m.room_id='dm:operator:root'
        LEFT JOIN approvals historical_approval ON historical_approval.id=history.approval_id AND historical_approval.status IN ('approved','denied')
        LEFT JOIN approval_decision_notes historical_note ON historical_note.approval_id=historical_approval.id
        LEFT JOIN messages historical_answer ON historical_answer.id=history.decision_message_id
		LEFT JOIN message_replies reply ON reply.message_id=m.id
		LEFT JOIN operator_message_reads receipt ON receipt.message_id=m.id
		LEFT JOIN root_backlog_grants backlog ON backlog.origin_id=m.id
			AND m.sender='operator' AND m.recipient='root' AND m.role='operator' AND m.room_id='dm:operator:root'
		LEFT JOIN project_report_review_attempts recovery ON recovery.request_message_id=m.id
			AND m.sender='operator' AND m.recipient='root' AND m.role='operator' AND m.room_id='dm:operator:root'
		LEFT JOIN jobs relay ON relay.id=recovery.relay_job_id
		LEFT JOIN worker_question_forwards question ON question.message_id=m.id AND m.recipient='operator'
		LEFT JOIN worker_question_answers answer ON answer.source_id=m.id AND m.sender='operator'
		LEFT JOIN jobs answer_job ON answer_job.source_id=answer.source_id AND answer_job.agent_id=answer.po_id
			AND answer_job.kind='po_worker_answer_relay'
            WHERE `+operatorMessageRoomSQL, func(rows *sql.Rows) (Message, error) {
		var m Message
		var command MessageCommand
		var millis int64
		var readMillis, historicalMillis sql.NullInt64
		var history HistoricalReportChoice
		err := rows.Scan(&m.Position, &m.ID, &m.Sender, &m.Recipient, &m.Role, &m.Text, &millis,
			&m.Task, &m.Project, &m.ReplyTo, &readMillis, &m.RoomID, &m.ApprovalID, &command.Kind, &command.Project, &command.Task, &m.ForwardedWorker, &m.ForwardReplyStatus, &m.ForwardReplyReason, &m.hasChoice, &m.ProductQuestionStatus, &m.ApprovalDecisionEcho,
			&history.OptionA, &history.OptionB, &history.Status, &historicalMillis, &history.Note)
		if historicalMillis.Valid && history.Status != "" && history.OptionA != "" && history.OptionB != "" {
			history.At = time.UnixMilli(historicalMillis.Int64).UTC()
			m.HistoricalChoice = &history
		}
		if command.Kind != "" {
			m.Command = &command
		}
		m.At = time.UnixMilli(millis).UTC()
		if readMillis.Valid {
			at := time.UnixMilli(readMillis.Int64).UTC()
			m.OperatorReadAt = &at
		}
		m.Attachments = []AttachmentRef{}
		return m, err
	})
	if err != nil {
		return err
	}
	type mention struct{ message, agent string }
	mentions, err := queryStateRows(tx, selected, "message", " WHERE message_id", "message_id,agent_id", "SELECT message_id,agent_id FROM message_mentions", func(rows *sql.Rows) (mention, error) {
		var m mention
		err := rows.Scan(&m.message, &m.agent)
		return m, err
	})
	if err != nil {
		return err
	}
	scopeDetails, err := queryStateRows(tx, selected, "message", " WHERE message_id", "message_id", "SELECT message_id FROM ("+scopeDetailsSQL+")", func(rows *sql.Rows) (string, error) { var id string; err := rows.Scan(&id); return id, err })
	if err != nil {
		return err
	}
	scopeEligible := make(map[string]bool, len(scopeDetails))
	for _, d := range scopeDetails {
		scopeEligible[d] = true
	}
	byMentionedMessage := make(map[string][]string)
	for _, m := range mentions {
		byMentionedMessage[m.message] = append(byMentionedMessage[m.message], m.agent)
	}
	type ref struct {
		AttachmentRef
		Message string
	}
	refs, err := queryStateRows(tx, selected, "message", " WHERE m.message_id", "a.id", `SELECT a.id,m.message_id,a.name,a.media_type
		FROM message_attachments m JOIN attachments a ON a.id=m.attachment_id`, func(rows *sql.Rows) (ref, error) {
		var a ref
		err := rows.Scan(&a.ID, &a.Message, &a.Name, &a.MediaType)
		a.URL = "/api/attachments/" + a.ID
		return a, err
	})
	if err != nil {
		return err
	}
	byMessage := make(map[string][]AttachmentRef)
	for _, a := range refs {
		byMessage[a.Message] = append(byMessage[a.Message], a.AttachmentRef)
	}
	for i := range view.Messages {
		if view.Messages[i].hasChoice {
			_, _, _, view.Messages[i].Choice, err = readProductChoice(tx, view.Messages[i].ID)
			if err != nil {
				return err
			}
		}
		if scopeEligible[view.Messages[i].ID] {
			view.Messages[i].NoticeDetail = "scope_request"
		}
		view.Messages[i].MentionIDs = byMentionedMessage[view.Messages[i].ID]
		if refs := byMessage[view.Messages[i].ID]; len(refs) > 0 {
			view.Messages[i].Attachments = refs
		}
	}
	view.Projects, err = queryStateRows(tx, selected, "project", " WHERE p.id", "p.id", `SELECT p.id,p.name,p.po_id,p.stopped,COALESCE(g.objective,''),COALESCE(g.status,''),COALESCE((SELECT path FROM project_workspace_roots w WHERE w.project_id=p.id),''),COALESCE((SELECT limit_mib FROM workspace_budgets b WHERE b.project_id=p.id),0),(SELECT COUNT(*) FROM jobs j
		WHERE j.project_id=p.id AND j.status IN ('submitted','running','uncertain')
		  AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=j.id))
		FROM projects p LEFT JOIN project_goals g ON g.project_id=p.id`, func(rows *sql.Rows) (Project, error) {
		var p Project
		var stopped bool
		err := rows.Scan(&p.ID, &p.Name, &p.PO, &stopped, &p.GoalObjective, &p.GoalStatus, &p.WorkspaceRoot, &p.WorkspaceBudgetMiB, &p.UnsettledEffects)
		p.Status = "running"
		if stopped {
			p.Status = "stopped"
			if p.UnsettledEffects != 0 {
				p.Status = "stopping"
			}
		}
		return p, err
	})
	if err != nil {
		return err
	}
	view.Tasks, err = queryStateRows(tx, selected, "task", " WHERE t.id", "t.rowid", `SELECT t.rowid,t.id,t.project_id,t.title,t.status,t.owner_id,
		EXISTS(SELECT 1 FROM po_work_dependencies d JOIN tasks p ON p.id=d.prerequisite_task_id WHERE d.child_task_id=t.id AND p.status!='completed') AND t.status='queued',
		t.status='queued' AND EXISTS(SELECT 1 FROM jobs j JOIN direct_root_children c ON c.job_id=j.id
			WHERE j.task_id=t.id AND j.status='pending' AND (`+childPendingApproval+` OR `+directChildApproval+`)),
		EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='task' AND x.id=t.id) FROM tasks t`, func(rows *sql.Rows) (Task, error) {
		var t Task
		err := rows.Scan(&t.Position, &t.ID, &t.Project, &t.Title, &t.Status, &t.Owner, &t.WaitingOnDependencies, &t.WaitingOnApproval, &t.Retired)
		return t, err
	})
	if err != nil {
		return err
	}
	for i := range view.Tasks {
		if view.Tasks[i].Retired {
			continue
		}
		if view.Tasks[i].Status == "blocked" {
			h, found, holdErr := s.activeTaskHold(tx, view.Tasks[i].ID)
			if holdErr != nil {
				return holdErr
			}
			if found {
				view.Tasks[i].ResolveHoldEligible, holdErr = s.holdCanResolve(tx, h)
				if holdErr != nil {
					return holdErr
				}
			}
		}
		view.Tasks[i].ContinuePOEligible, err = s.continuationEligible(tx, view.Tasks[i].ID, view.Tasks[i].Status)
		if err != nil {
			return err
		}
	}
	view.Agents, err = queryStateRows(tx, selected, "agent", " WHERE a.id", "a.rowid", `SELECT a.rowid,a.id,a.name,a.role,COALESCE(a.project_id,''),a.model,COALESCE((SELECT provider FROM agent_model_providers WHERE agent_id=a.id),''),COALESCE((SELECT lp.name FROM agent_model_providers b JOIN local_model_providers lp ON lp.id=b.provider WHERE b.agent_id=a.id),''),
		CASE WHEN x.id IS NOT NULL THEN 'retired' WHEN p.stopped=1 THEN 'stopped' WHEN EXISTS(SELECT 1 FROM jobs j
		WHERE j.agent_id=a.id AND j.status IN ('submitted','running')) THEN 'busy' ELSE 'idle' END,
		CASE WHEN x.id IS NOT NULL THEN '' WHEN a.role='po' AND a.id=po.id THEN ? WHEN a.role='worker' THEN COALESCE(po.id,'') ELSE '' END,
		EXISTS(SELECT 1 FROM one_shot_workers o WHERE o.agent_id=a.id),
		EXISTS(SELECT 1 FROM one_shot_workers o JOIN tasks t ON t.id=o.child_task_id AND t.status='completed' WHERE o.agent_id=a.id
		 AND NOT EXISTS(SELECT 1 FROM jobs j WHERE (j.agent_id=a.id OR j.task_id=t.id) AND j.status IN ('pending','submitted','running','uncertain'))
		 AND NOT EXISTS(SELECT 1 FROM approvals x WHERE x.task_id=t.id AND x.status='pending')
		 AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active')),
		x.id IS NOT NULL
		FROM agents a LEFT JOIN projects p ON p.id=a.project_id
		LEFT JOIN project_team_retired x ON x.kind='agent' AND x.id=a.id
		LEFT JOIN agents po ON po.id=p.po_id AND po.role='po' AND po.project_id=p.id`, func(rows *sql.Rows) (Agent, error) {
		var a Agent
		err := rows.Scan(&a.Position, &a.ID, &a.Name, &a.Role, &a.Project, &a.Model, &a.ModelProvider, &a.ModelProviderLabel, &a.Status, &a.Parent, &a.OneShot, &a.OneShotRetired, &a.Retired)
		return a, err
	}, root)
	if err != nil {
		return err
	}
	// A delivery or attachment can arrive after the initial approval row.
	// Its message revision also refreshes that exact pending sidebar model.
	if selected != nil {
		for _, message := range view.Messages {
			if message.ApprovalID != "" && !slices.Contains(selected["approval"], message.ApprovalID) {
				selected["approval"] = append(selected["approval"], message.ApprovalID)
			}
		}
	}
	view.Approvals, err = queryStateRows(tx, selected, "approval", " WHERE a.id", "a.rowid", `SELECT a.rowid,a.id,COALESCE(a.project_id,''),COALESCE(a.task_id,''),
		a.requested_by,a.title,a.body,a.status,COALESCE(n.note,''),
		EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='approval' AND x.id=a.id),
		COALESCE(m.id,''),COALESCE(m.room_id,CASE WHEN d.message_id IS NULL AND a.requested_by='root' AND a.status='pending' THEN 'dm:operator:root' ELSE '' END)
		FROM approvals a LEFT JOIN approval_decision_notes n ON n.approval_id=a.id
		LEFT JOIN approval_deliveries d ON d.approval_id=a.id AND a.status='pending'
		LEFT JOIN messages m ON m.id=d.message_id AND m.project_id IS a.project_id AND m.task_id IS a.task_id
		  AND `+operatorMessageRoomSQL+``, func(rows *sql.Rows) (Approval, error) {
		var a Approval
		err := rows.Scan(&a.Position, &a.ID, &a.Project, &a.Task, &a.RequestedBy, &a.Title, &a.Body, &a.Status, &a.DecisionNote, &a.Retired, &a.MessageID, &a.RoomID)
		return a, err
	})
	if err != nil {
		return err
	}
	for i := range view.Approvals {
		approval := &view.Approvals[i]
		if approval.Retired {
			approval.MessageID, approval.RoomID = "", ""
		}
		if approval.MessageID == "" {
			continue
		}
		approval.Attachments, err = operatorVisibleMessageAttachments(tx, approval.MessageID)
		if err != nil {
			return err
		}
	}

	view.Jobs, err = queryStateRows(tx, selected, "job", " WHERE j.id", "j.rowid", `SELECT j.rowid,j.id,j.agent_id,COALESCE(j.project_id,''),COALESCE(j.task_id,''),
		COALESCE(transfer.old_kind,j.kind),j.source_id,CASE WHEN transfer.child_id IS NOT NULL THEN 'superseded' WHEN EXISTS(SELECT 1 FROM po_uncertain_job_releases release WHERE release.uncertain_job_id=j.id) THEN 'uncertain' ELSE j.status END,COALESCE(j.diagnostic,''),
		(transfer.child_id IS NOT NULL OR EXISTS(SELECT 1 FROM po_uncertain_job_releases release WHERE release.uncertain_job_id=j.id) OR EXISTS(SELECT 1 FROM scope_draft_confirmations c WHERE c.review_job_id=j.id AND c.task_id=j.task_id AND c.confirmed_by='operator' AND c.effects_unknown_ack=1 AND j.kind='scope_review' AND j.status='uncertain') OR EXISTS(SELECT 1 FROM po_assignment_plan_recoveries r JOIN po_assignment_plans p ON p.job_id=r.job_id WHERE r.job_id=j.id AND (r.outcome='admitted' OR (r.outcome='rejected' AND r.reason='invalid runtime result: assignment plan requires unique work row keys' AND EXISTS(SELECT 1 FROM po_assignment_plan_row_retries retry WHERE retry.job_id=r.job_id AND retry.first_reason=r.reason AND retry.outcome='admitted'))) AND r.original_diagnostic=j.diagnostic AND p.parent_task_id=j.task_id AND p.project_id=j.project_id)),
		(j.status='pending' AND EXISTS(SELECT 1 FROM agent_model_providers b WHERE b.agent_id=j.agent_id AND NOT EXISTS(SELECT 1 FROM local_model_providers lp WHERE lp.id=b.provider AND lp.enabled=1 AND lp.port=b.port))),
		EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=j.id),
		COALESCE(fulfillment.implementation_report_id,''),COALESCE(fulfillment.validation_report_id,'')
		FROM jobs j LEFT JOIN snapshot_work_transfers transfer ON transfer.old_job_id=j.id
		LEFT JOIN snapshot_late_scope_fulfillments fulfillment ON fulfillment.original_job_id=j.id AND j.status='completed'`, func(rows *sql.Rows) (Job, error) {
		var j Job
		var fulfillment savedScopeReportReferences
		err := rows.Scan(&j.Position, &j.ID, &j.Agent, &j.Project, &j.Task, &j.Kind, &j.Source, &j.Status, &j.Diagnostic, &j.Superseded, &j.ProviderUnavailable, &j.Retired, &fulfillment.Implementation, &fulfillment.Validation)
		if fulfillment.Implementation != "" {
			j.SavedScopeFulfillment = &fulfillment
		}
		return j, err
	})
	if err != nil {
		return err
	}
	for i := range view.Jobs {
		var r WorkspaceStorage
		var data string
		err = tx.QueryRow(`SELECT workspace_path,baseline_bytes,total_bytes,changed_json,limited,complete FROM workspace_storage_reports WHERE job_id=?`, view.Jobs[i].ID).Scan(&r.Workspace, &r.Baseline, &r.Total, &data, &r.Limited, &r.Complete)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if err = json.Unmarshal([]byte(data), &r.Changed); err != nil {
			return err
		}
		view.Jobs[i].WorkspaceStorage = &r
	}
	return nil
}
