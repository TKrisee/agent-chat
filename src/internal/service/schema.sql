CREATE TABLE IF NOT EXISTS projects (
  id TEXT PRIMARY KEY, name TEXT NOT NULL, po_id TEXT NOT NULL UNIQUE,
  workspace TEXT NOT NULL, stopped INTEGER NOT NULL DEFAULT 0 CHECK(stopped IN (0,1))
);
CREATE TABLE IF NOT EXISTS agents (
  id TEXT PRIMARY KEY, name TEXT NOT NULL, role TEXT NOT NULL CHECK(role IN ('root','po','worker')),
  project_id TEXT REFERENCES projects(id), model TEXT NOT NULL, effort TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS agent_model_providers (
 agent_id TEXT PRIMARY KEY REFERENCES agents(id), provider TEXT NOT NULL CHECK(provider!=''), port INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS worker_effort_fallbacks (agent_id TEXT PRIMARY KEY REFERENCES agents(id), requested_effort TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS local_model_providers (id TEXT PRIMARY KEY, name TEXT NOT NULL, enabled INTEGER NOT NULL CHECK(enabled IN (0,1)), port INTEGER NOT NULL CHECK(port BETWEEN 1 AND 65535));
CREATE TABLE IF NOT EXISTS one_shot_workers (
 agent_id TEXT PRIMARY KEY REFERENCES agents(id),
 child_task_id TEXT UNIQUE REFERENCES tasks(id)
);
CREATE TABLE IF NOT EXISTS operator_preview_workers (
 agent_id TEXT PRIMARY KEY REFERENCES agents(id),
 project_id TEXT NOT NULL REFERENCES projects(id)
);
CREATE TABLE IF NOT EXISTS operator_preview_deliveries (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id),
 message_id TEXT NOT NULL UNIQUE REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS tasks (
  id TEXT PRIMARY KEY, project_id TEXT NOT NULL REFERENCES projects(id), title TEXT NOT NULL,
  status TEXT NOT NULL CHECK(status IN ('assigned','queued','review','accepted','completed','blocked')),
  owner_id TEXT NOT NULL REFERENCES agents(id)
);
CREATE TABLE IF NOT EXISTS messages (
  seq INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, sender TEXT NOT NULL, recipient TEXT NOT NULL,
  role TEXT NOT NULL, text TEXT NOT NULL, at INTEGER NOT NULL,
  task_id TEXT REFERENCES tasks(id), project_id TEXT REFERENCES projects(id)
);
CREATE TABLE IF NOT EXISTS project_team_resets (
 request_id TEXT PRIMARY KEY REFERENCES messages(id), project_id TEXT NOT NULL REFERENCES projects(id),
 old_po_id TEXT NOT NULL REFERENCES agents(id), new_po_id TEXT NOT NULL REFERENCES agents(id),
 operator_seq INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS project_team_reset_project ON project_team_resets(project_id,operator_seq);
CREATE TABLE IF NOT EXISTS operator_task_retirements (
 request_id TEXT PRIMARY KEY, task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id),
 uncertain_job_id TEXT NOT NULL REFERENCES jobs(id), note TEXT NOT NULL, retired_at INTEGER NOT NULL,
 UNIQUE(request_id,task_id)
);
CREATE TABLE IF NOT EXISTS staffing_duplicate_archives (
 request_id TEXT PRIMARY KEY, project_id TEXT NOT NULL REFERENCES projects(id), po_id TEXT NOT NULL REFERENCES agents(id),
 canonical_task_id TEXT NOT NULL REFERENCES tasks(id), duplicate_task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id),
 canonical_plan_id TEXT NOT NULL REFERENCES jobs(id), duplicate_plan_id TEXT NOT NULL REFERENCES jobs(id),
 continuation_id TEXT REFERENCES jobs(id), containment_hold_id TEXT REFERENCES task_holds(job_id),
 note TEXT NOT NULL, archived_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS staffing_duplicate_archive_members (
 request_id TEXT NOT NULL REFERENCES staffing_duplicate_archives(request_id),
 kind TEXT NOT NULL CHECK(kind IN ('agent','task','job')), id TEXT NOT NULL,
 canonical_id TEXT NOT NULL, PRIMARY KEY(request_id,kind,id)
);
CREATE TABLE IF NOT EXISTS project_team_retired (
 kind TEXT NOT NULL CHECK(kind IN ('agent','task','job','approval')),
 id TEXT NOT NULL, reset_id TEXT REFERENCES project_team_resets(request_id), task_retirement_id TEXT, staffing_archive_id TEXT,
 PRIMARY KEY(kind,id),
 FOREIGN KEY(task_retirement_id,id) REFERENCES operator_task_retirements(request_id,task_id),
 FOREIGN KEY(staffing_archive_id,kind,id) REFERENCES staffing_duplicate_archive_members(request_id,kind,id),
 CHECK((reset_id IS NOT NULL AND task_retirement_id IS NULL AND staffing_archive_id IS NULL) OR
       (reset_id IS NULL AND kind='task' AND task_retirement_id IS NOT NULL AND staffing_archive_id IS NULL) OR
       (reset_id IS NULL AND task_retirement_id IS NULL AND staffing_archive_id IS NOT NULL))
);
CREATE TABLE IF NOT EXISTS task_origins (
  task_id TEXT PRIMARY KEY REFERENCES tasks(id),
  message_id TEXT NOT NULL REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS message_replies (
  message_id TEXT PRIMARY KEY REFERENCES messages(id),
  parent_id TEXT NOT NULL REFERENCES messages(id),
  CHECK(message_id<>parent_id)
);
CREATE TABLE IF NOT EXISTS worker_po_handoffs (
 message_id TEXT PRIMARY KEY REFERENCES messages(id),
 source_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 project_id TEXT NOT NULL REFERENCES projects(id)
);
CREATE TABLE IF NOT EXISTS message_mentions (
  message_id TEXT NOT NULL REFERENCES messages(id),
  agent_id TEXT NOT NULL REFERENCES agents(id),
  PRIMARY KEY(message_id,agent_id)
);
CREATE TABLE IF NOT EXISTS message_implicit_dispatch (
 message_id TEXT PRIMARY KEY REFERENCES messages(id),
 agent_id TEXT NOT NULL REFERENCES agents(id)
);
CREATE TABLE IF NOT EXISTS operator_message_reads (
  message_id TEXT PRIMARY KEY REFERENCES messages(id),
  read_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS attachments (
  id TEXT PRIMARY KEY, message_id TEXT NOT NULL REFERENCES messages(id),
  name TEXT NOT NULL, media_type TEXT NOT NULL, content BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS attachments_message ON attachments(message_id);
CREATE TABLE IF NOT EXISTS attachment_shares (
  message_id TEXT NOT NULL REFERENCES messages(id),
  attachment_id TEXT NOT NULL REFERENCES attachments(id),
  PRIMARY KEY(message_id,attachment_id)
);
CREATE TABLE IF NOT EXISTS worker_reference_inputs (
 source_id TEXT NOT NULL REFERENCES messages(id), attachment_id TEXT NOT NULL REFERENCES attachments(id), po_job_id TEXT NOT NULL REFERENCES jobs(id),
 sha256 TEXT NOT NULL, size INTEGER NOT NULL, PRIMARY KEY(source_id,attachment_id)
);
CREATE VIEW IF NOT EXISTS message_attachments AS
  SELECT id AS attachment_id,message_id FROM attachments
  UNION ALL
  SELECT attachment_id,message_id FROM attachment_shares;
CREATE TABLE IF NOT EXISTS approvals (
  id TEXT PRIMARY KEY, project_id TEXT REFERENCES projects(id), task_id TEXT REFERENCES tasks(id),
  requested_by TEXT NOT NULL REFERENCES agents(id), title TEXT NOT NULL, body TEXT NOT NULL,
  status TEXT NOT NULL CHECK(status IN ('pending','approved','denied'))
);
CREATE TABLE IF NOT EXISTS project_approval_subjects (
 approval_id TEXT NOT NULL REFERENCES approvals(id), child_id TEXT NOT NULL REFERENCES tasks(id),
 PRIMARY KEY(approval_id,child_id)
);
CREATE TABLE IF NOT EXISTS project_approval_work_permissions (
 approval_id TEXT NOT NULL REFERENCES approvals(id), job_id TEXT NOT NULL REFERENCES jobs(id),
 child_id TEXT NOT NULL REFERENCES tasks(id), worker_id TEXT NOT NULL REFERENCES agents(id),
 source_id TEXT NOT NULL REFERENCES messages(id), origin TEXT NOT NULL CHECK(origin IN ('scoped_po','operator_exception')),
 note TEXT NOT NULL DEFAULT '', issue_source TEXT NOT NULL DEFAULT '', issue_id TEXT NOT NULL DEFAULT '', issue_role TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(approval_id,job_id)
);
CREATE TABLE IF NOT EXISTS project_approval_answers (
 approval_id TEXT PRIMARY KEY REFERENCES approvals(id), source_id TEXT NOT NULL UNIQUE REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS project_approval_assessments (
 approval_id TEXT NOT NULL REFERENCES project_approval_answers(approval_id),
 child_id TEXT NOT NULL REFERENCES tasks(id), job_id TEXT NOT NULL REFERENCES jobs(id),
 decision TEXT NOT NULL CHECK(decision IN ('retain_original','revise_within_grant','needs_revision')),
 original_request BLOB,
 PRIMARY KEY(approval_id,child_id)
);
CREATE TABLE IF NOT EXISTS approval_deliveries (
 approval_id TEXT PRIMARY KEY REFERENCES approvals(id),
 message_id TEXT NOT NULL REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS approval_decision_notes (
 approval_id TEXT PRIMARY KEY REFERENCES approvals(id), note TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS jobs (
  id TEXT PRIMARY KEY, agent_id TEXT NOT NULL REFERENCES agents(id),
  project_id TEXT REFERENCES projects(id), task_id TEXT REFERENCES tasks(id),
  source_id TEXT NOT NULL REFERENCES messages(id), kind TEXT NOT NULL,
  status TEXT NOT NULL CHECK(status IN ('pending','submitted','running','completed','uncertain')),
  request BLOB NOT NULL, result BLOB, diagnostic TEXT, next_at INTEGER NOT NULL,
  UNIQUE(agent_id,source_id,kind)
);
CREATE TABLE IF NOT EXISTS attachment_alias_first_claim (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS po_review_batch_members (
 leader_id TEXT NOT NULL REFERENCES jobs(id), member_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 PRIMARY KEY(leader_id,member_id)
);
CREATE TABLE IF NOT EXISTS po_review_batch_history (leader_id TEXT NOT NULL REFERENCES jobs(id), member_id TEXT NOT NULL REFERENCES jobs(id), PRIMARY KEY(leader_id,member_id));
CREATE TABLE IF NOT EXISTS po_review_batch_exclusions (member_id TEXT PRIMARY KEY REFERENCES jobs(id));
CREATE TABLE IF NOT EXISTS po_review_batch_recoveries (request_id TEXT PRIMARY KEY REFERENCES messages(id), leader_id TEXT NOT NULL REFERENCES jobs(id), member_id TEXT NOT NULL UNIQUE REFERENCES jobs(id));
CREATE TABLE IF NOT EXISTS job_timing (job_id TEXT PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE, enqueued_at INTEGER NOT NULL, settled_at INTEGER);
CREATE TABLE IF NOT EXISTS job_attempt_timing (job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE, ordinal INTEGER NOT NULL, claimed_at INTEGER NOT NULL, invoked_at INTEGER, returned_at INTEGER, settled_at INTEGER, outcome TEXT, PRIMARY KEY(job_id,ordinal));
CREATE TABLE IF NOT EXISTS job_commands (
 job_id TEXT NOT NULL, attempt_ordinal INTEGER NOT NULL, event_id TEXT NOT NULL, command TEXT NOT NULL, cwd TEXT NOT NULL, status TEXT NOT NULL,
 started_at INTEGER, ended_at INTEGER, exit_code INTEGER, PRIMARY KEY(job_id,attempt_ordinal,event_id),
 FOREIGN KEY(job_id,attempt_ordinal) REFERENCES job_attempt_timing(job_id,ordinal) ON DELETE CASCADE
);
CREATE TRIGGER IF NOT EXISTS job_timing_insert AFTER INSERT ON jobs WHEN NEW.status='pending' BEGIN INSERT INTO job_timing(job_id,enqueued_at) VALUES(NEW.id,CAST((julianday('now')-2440587.5)*86400000 AS INTEGER)); END;
CREATE TRIGGER IF NOT EXISTS job_timing_settle AFTER UPDATE OF status ON jobs WHEN OLD.status IN ('submitted','running') AND NEW.status IN ('pending','completed','uncertain') BEGIN UPDATE job_attempt_timing SET settled_at=max(CAST((julianday('now')-2440587.5)*86400000 AS INTEGER),claimed_at,COALESCE(invoked_at,0),COALESCE(returned_at,0)),outcome=NEW.status WHERE job_id=NEW.id AND ordinal=(SELECT max(ordinal) FROM job_attempt_timing WHERE job_id=NEW.id) AND settled_at IS NULL; END;
CREATE TRIGGER IF NOT EXISTS job_timing_job_settle AFTER UPDATE OF status ON jobs WHEN OLD.status<>NEW.status AND NEW.status IN ('completed','uncertain') BEGIN UPDATE job_timing SET settled_at=max(CAST((julianday('now')-2440587.5)*86400000 AS INTEGER),COALESCE((SELECT max(COALESCE(returned_at,invoked_at,claimed_at)) FROM job_attempt_timing WHERE job_id=NEW.id),0)) WHERE job_id=NEW.id; END;
CREATE INDEX IF NOT EXISTS jobs_ready ON jobs(status,next_at);

CREATE TABLE IF NOT EXISTS project_workspace_roots (
 project_id TEXT PRIMARY KEY REFERENCES projects(id), path TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS workspace_budgets (
 project_id TEXT PRIMARY KEY REFERENCES projects(id), limit_mib INTEGER NOT NULL CHECK(limit_mib>0)
);
CREATE TABLE IF NOT EXISTS workspace_storage_reports (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), workspace_path TEXT NOT NULL, baseline_bytes INTEGER NOT NULL, total_bytes INTEGER NOT NULL,
 changed_json TEXT NOT NULL, limited INTEGER NOT NULL DEFAULT 0, complete INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS project_workspace_jobs (
 job_id TEXT PRIMARY KEY, path TEXT NOT NULL, created INTEGER NOT NULL DEFAULT 0 CHECK(created IN (0,1))
);
CREATE TABLE IF NOT EXISTS fresh_workspace_notices (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), path TEXT NOT NULL DEFAULT '', notice TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS workspace_reuse_leases (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), source_job_id TEXT NOT NULL REFERENCES jobs(id),
 path TEXT NOT NULL, identity TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS workspace_receipt_recoveries (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), request_id TEXT NOT NULL UNIQUE,
 prior_diagnostic TEXT NOT NULL, receipt_id TEXT NOT NULL REFERENCES messages(id),
 review_job_id TEXT NOT NULL REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS job_scratch (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), created INTEGER NOT NULL DEFAULT 0,
 cleaned INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS po_followups (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 trigger_id TEXT NOT NULL REFERENCES jobs(id), ordinal INTEGER NOT NULL CHECK(ordinal BETWEEN 1 AND 2),
 phase TEXT NOT NULL CHECK(phase IN ('assigned','review','accepted')),
 assignment_id TEXT NOT NULL REFERENCES messages(id), note_id TEXT REFERENCES messages(id), review_id TEXT REFERENCES messages(id),
 UNIQUE(trigger_id,phase,ordinal)
);

CREATE TABLE IF NOT EXISTS po_retirement_group_corrections (
 source_id TEXT PRIMARY KEY REFERENCES po_followups(source_id),
 rejected_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id)
);

CREATE TABLE IF NOT EXISTS po_denial_followthrough (
 denial_job_id TEXT PRIMARY KEY REFERENCES jobs(id),
 followup_source_id TEXT UNIQUE REFERENCES po_followups(source_id)
);

CREATE TABLE IF NOT EXISTS po_empty_production_corrections (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 rejected_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS po_assignment_corrections (
 source_id TEXT PRIMARY KEY REFERENCES po_followups(source_id)
);

CREATE TABLE IF NOT EXISTS po_coordination_requests (
 source_id TEXT PRIMARY KEY REFERENCES messages(id), source_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 project_id TEXT NOT NULL REFERENCES projects(id), task_id TEXT NOT NULL REFERENCES tasks(id),
 po_id TEXT NOT NULL REFERENCES agents(id), assignment_id TEXT NOT NULL REFERENCES messages(id),
 origin_id TEXT NOT NULL REFERENCES messages(id), goal_revision TEXT NOT NULL,
 worker_id TEXT NOT NULL REFERENCES agents(id), title TEXT NOT NULL, body TEXT NOT NULL, prior_job_id TEXT NOT NULL,
 response_id TEXT UNIQUE REFERENCES messages(id), decision TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS po_coordination_children (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), response_id TEXT NOT NULL UNIQUE REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS po_coordination_goal_snapshots (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), goal_revision TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS po_parent_outcome_events (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id),
 parent_task_id TEXT NOT NULL REFERENCES tasks(id),
 child_task_id TEXT NOT NULL REFERENCES tasks(id),
 delivered_source_id TEXT REFERENCES messages(id)
);

CREATE TABLE IF NOT EXISTS po_independent_outcome_wakes (
 source_id TEXT PRIMARY KEY REFERENCES messages(id), parent_task_id TEXT NOT NULL REFERENCES tasks(id),
 assignment_id TEXT NOT NULL REFERENCES messages(id), fenced_job_id TEXT NOT NULL REFERENCES jobs(id),
 uncertain_job_id TEXT NOT NULL REFERENCES jobs(id), goal_revision TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS po_independent_outcome_preapply_wakes (
 source_id TEXT PRIMARY KEY REFERENCES po_independent_outcome_wakes(source_id),
 failed_job_id TEXT NOT NULL REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS po_independent_outcome_preapply_events (
 event_job_id TEXT PRIMARY KEY REFERENCES po_parent_outcome_events(job_id),
 wake_source_id TEXT NOT NULL REFERENCES po_independent_outcome_preapply_wakes(source_id)
);
CREATE TABLE IF NOT EXISTS po_independent_outcome_replans (
 original_source_id TEXT PRIMARY KEY REFERENCES po_independent_outcome_wakes(source_id),
 retry_source_id TEXT NOT NULL UNIQUE REFERENCES po_independent_outcome_wakes(source_id)
);
CREATE TABLE IF NOT EXISTS po_independent_outcome_storage_failures (
 event_job_id TEXT PRIMARY KEY REFERENCES po_parent_outcome_events(job_id),
 wake_source_id TEXT NOT NULL REFERENCES po_independent_outcome_wakes(source_id)
);
CREATE TABLE IF NOT EXISTS po_independent_outcome_proposals (
 job_id TEXT NOT NULL REFERENCES jobs(id), source_index INTEGER NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('queued','rejected')), reason TEXT NOT NULL,
 PRIMARY KEY(job_id,source_index)
);
CREATE TABLE IF NOT EXISTS po_independent_outcome_issues (
 source_id TEXT NOT NULL REFERENCES po_independent_outcome_wakes(source_id), tracker TEXT NOT NULL, issue_id TEXT NOT NULL,
 worker_id TEXT NOT NULL REFERENCES agents(id), PRIMARY KEY(source_id,tracker,issue_id,worker_id)
);
CREATE TABLE IF NOT EXISTS po_independent_outcome_children (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), source_id TEXT NOT NULL REFERENCES po_independent_outcome_wakes(source_id),
 tracker TEXT NOT NULL, issue_id TEXT NOT NULL, work_role TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS task_holds (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), task_id TEXT NOT NULL REFERENCES tasks(id),
 project_id TEXT NOT NULL REFERENCES projects(id), po_id TEXT NOT NULL REFERENCES agents(id),
 phase TEXT NOT NULL CHECK(phase IN ('assigned','review','accepted')),
 assignment_id TEXT NOT NULL REFERENCES messages(id), note_id TEXT REFERENCES messages(id), review_id TEXT REFERENCES messages(id),
 root_source_id TEXT NOT NULL REFERENCES messages(id), root_message_id TEXT REFERENCES messages(id),
 status TEXT NOT NULL CHECK(status IN ('active','resolved'))
);
CREATE TABLE IF NOT EXISTS task_local_holds (
 job_id TEXT PRIMARY KEY REFERENCES task_holds(job_id)
);
CREATE TABLE IF NOT EXISTS po_technical_holds (
 job_id TEXT PRIMARY KEY REFERENCES task_local_holds(job_id)
);
CREATE TABLE IF NOT EXISTS po_technical_hold_reviews (
 hold_job_id TEXT PRIMARY KEY REFERENCES po_technical_holds(job_id),
 source_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 evidence_id TEXT NOT NULL REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS task_local_supervision_candidates (
 hold_job_id TEXT PRIMARY KEY REFERENCES task_local_holds(job_id)
);
CREATE TABLE IF NOT EXISTS task_internal_wakes (
 source_id TEXT PRIMARY KEY REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS task_local_supervisions (
 hold_job_id TEXT PRIMARY KEY REFERENCES task_holds(job_id),
 source_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 recovery_task_id TEXT UNIQUE REFERENCES tasks(id)
);
CREATE TABLE IF NOT EXISTS local_hold_investigations (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 hold_job_id TEXT NOT NULL UNIQUE REFERENCES task_holds(job_id),
 supervisor_source_id TEXT NOT NULL UNIQUE REFERENCES task_local_supervisions(source_id),
 assessment_id TEXT UNIQUE REFERENCES messages(id)
);

CREATE TABLE IF NOT EXISTS technical_hold_noop_assessments (
 source_id TEXT PRIMARY KEY REFERENCES local_hold_investigations(source_id)
);

CREATE TABLE IF NOT EXISTS project_goals (
 project_id TEXT PRIMARY KEY REFERENCES projects(id),
 objective TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('active','paused','complete'))
);
CREATE TABLE IF NOT EXISTS project_goal_revisions (
 project_id TEXT PRIMARY KEY REFERENCES project_goals(project_id), revision TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS root_backlog_grants (
 origin_id TEXT PRIMARY KEY REFERENCES messages(id), project_id TEXT NOT NULL REFERENCES projects(id),
 po_id TEXT NOT NULL REFERENCES agents(id), goal_revision TEXT NOT NULL, scope TEXT NOT NULL,
 UNIQUE(project_id,goal_revision)
);
CREATE TABLE IF NOT EXISTS root_fast_handoffs (
 source_id TEXT PRIMARY KEY REFERENCES messages(id), operator_source_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 root_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id), task_id TEXT NOT NULL REFERENCES tasks(id),
 project_id TEXT NOT NULL REFERENCES projects(id), po_id TEXT NOT NULL REFERENCES agents(id),
 assignment_id TEXT NOT NULL REFERENCES messages(id), prior_origin_id TEXT NOT NULL REFERENCES messages(id),
 goal_revision TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS root_fast_options (
 root_job_id TEXT NOT NULL REFERENCES jobs(id), task_id TEXT NOT NULL REFERENCES tasks(id),
 assignment_id TEXT NOT NULL REFERENCES messages(id), prior_origin_id TEXT NOT NULL REFERENCES messages(id),
 project_id TEXT NOT NULL REFERENCES projects(id), po_id TEXT NOT NULL REFERENCES agents(id), goal_revision TEXT NOT NULL,
 PRIMARY KEY(root_job_id,task_id)
);
CREATE TABLE IF NOT EXISTS root_fast_children (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), handoff_source_id TEXT NOT NULL UNIQUE REFERENCES root_fast_handoffs(source_id)
);
CREATE TABLE IF NOT EXISTS root_backlog_wakes (
 parent_task_id TEXT PRIMARY KEY REFERENCES tasks(id), source_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 origin_id TEXT NOT NULL REFERENCES messages(id), project_id TEXT NOT NULL REFERENCES projects(id),
 po_id TEXT NOT NULL REFERENCES agents(id), objective TEXT NOT NULL, next_task_id TEXT UNIQUE REFERENCES tasks(id)
);
CREATE TABLE IF NOT EXISTS independent_parent_wakes (
 source_job_id TEXT PRIMARY KEY REFERENCES jobs(id), source_task_id TEXT NOT NULL REFERENCES tasks(id),
 project_id TEXT NOT NULL REFERENCES projects(id), po_id TEXT NOT NULL REFERENCES agents(id), goal_revision TEXT NOT NULL,
 target_task_id TEXT REFERENCES tasks(id), assignment_id TEXT REFERENCES messages(id), trigger_job_id TEXT REFERENCES jobs(id),
 grant_origin TEXT REFERENCES messages(id), wake_source_id TEXT UNIQUE REFERENCES messages(id), next_task_id TEXT REFERENCES tasks(id), root_attempted INTEGER NOT NULL DEFAULT 0 CHECK(root_attempted IN (0,1)), root_job_id TEXT REFERENCES jobs(id), root_disposition TEXT NOT NULL DEFAULT '',
 outcome TEXT NOT NULL CHECK(outcome IN ('pending','unavailable','po','root'))
);
CREATE TABLE IF NOT EXISTS root_backlog_candidates (
 parent_task_id TEXT PRIMARY KEY REFERENCES tasks(id), report_message_id TEXT NOT NULL REFERENCES messages(id),
 objective TEXT NOT NULL
);
CREATE VIEW IF NOT EXISTS authorized_root_backlog_intakes AS
 SELECT grant.origin_id,grant.project_id,grant.po_id,grant.scope,g.objective
 FROM root_backlog_grants grant
 JOIN project_goal_revisions rev ON rev.project_id=grant.project_id AND rev.revision=grant.goal_revision
 JOIN project_goals g ON g.project_id=rev.project_id AND g.status='active'
 JOIN projects p ON p.id=grant.project_id AND p.po_id=grant.po_id
 JOIN agents po ON po.id=p.po_id AND po.project_id=p.id AND po.role='po'
 JOIN messages m ON m.id=grant.origin_id AND m.sender='operator' AND m.recipient='root'
  AND m.role='operator' AND m.room_id='dm:operator:root' AND m.project_id IS NULL AND m.task_id IS NULL;
CREATE VIEW IF NOT EXISTS eligible_root_backlog_wakes AS
 SELECT w.source_id,w.parent_task_id,w.project_id,w.po_id,w.origin_id
 FROM root_backlog_wakes w
 JOIN authorized_root_backlog_intakes a ON a.origin_id=w.origin_id AND a.project_id=w.project_id
  AND a.po_id=w.po_id AND a.objective=w.objective
 JOIN projects p ON p.id=w.project_id AND p.stopped=0
 JOIN tasks t ON t.id=w.parent_task_id AND t.project_id=w.project_id AND t.owner_id=w.po_id AND t.status='completed'
 JOIN task_origins o ON o.task_id=t.id AND o.message_id=a.origin_id
 WHERE w.next_task_id IS NULL
  AND NOT EXISTS(SELECT 1 FROM approvals ap WHERE ap.task_id=t.id AND ap.status='pending')
  AND NOT EXISTS(SELECT 1 FROM task_holds h WHERE h.task_id=t.id AND h.status='active')
  AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.task_id=t.id AND x.status='uncertain');

CREATE TABLE IF NOT EXISTS usage_settings (
 id INTEGER PRIMARY KEY CHECK(id=1), enabled INTEGER NOT NULL CHECK(enabled IN (0,1)),
 warn INTEGER NOT NULL CHECK(warn BETWEEN 0 AND 100), reserve INTEGER NOT NULL CHECK(reserve BETWEEN 0 AND warn)
);
CREATE TABLE IF NOT EXISTS concurrency_settings (
 id INTEGER PRIMARY KEY CHECK(id=1), capacity INTEGER NOT NULL CHECK(capacity BETWEEN 1 AND 32)
);
CREATE TABLE IF NOT EXISTS model_preferences (
 id INTEGER PRIMARY KEY CHECK(id=1), reasoning TEXT NOT NULL DEFAULT '', implementation TEXT NOT NULL DEFAULT '',
 precise_edits TEXT NOT NULL DEFAULT '', research TEXT NOT NULL DEFAULT '', routine_checks TEXT NOT NULL DEFAULT ''
);
INSERT OR IGNORE INTO model_preferences VALUES (1,'','','','','');
CREATE TABLE IF NOT EXISTS reasoning_preferences (
 id INTEGER PRIMARY KEY CHECK(id=1), reasoning TEXT NOT NULL DEFAULT '', implementation TEXT NOT NULL DEFAULT '',
 precise_edits TEXT NOT NULL DEFAULT '', research TEXT NOT NULL DEFAULT '', routine_checks TEXT NOT NULL DEFAULT ''
);
INSERT OR IGNORE INTO reasoning_preferences VALUES (1,'','','','','');
CREATE TABLE IF NOT EXISTS codex_source_settings (
 id INTEGER PRIMARY KEY CHECK(id=1), source TEXT NOT NULL CHECK(source IN ('managed','override'))
);
INSERT OR IGNORE INTO usage_settings VALUES (1,0,40,30);

CREATE TABLE IF NOT EXISTS workflow_notices (
 event_key TEXT PRIMARY KEY, message_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 project_id TEXT NOT NULL REFERENCES projects(id)
);

CREATE TABLE IF NOT EXISTS po_work_items (
 parent_task_id TEXT NOT NULL REFERENCES tasks(id),
 child_task_id TEXT PRIMARY KEY REFERENCES tasks(id)
);
CREATE INDEX IF NOT EXISTS po_work_items_parent ON po_work_items(parent_task_id);
CREATE TABLE IF NOT EXISTS direct_root_children (job_id TEXT PRIMARY KEY REFERENCES jobs(id), child_task_id TEXT NOT NULL REFERENCES po_work_items(child_task_id), parent_task_id TEXT NOT NULL REFERENCES direct_root_assignments(task_id));
CREATE TABLE IF NOT EXISTS po_work_dependencies (
 child_task_id TEXT NOT NULL REFERENCES po_work_items(child_task_id),
 prerequisite_task_id TEXT NOT NULL REFERENCES po_work_items(child_task_id),
 PRIMARY KEY(child_task_id, prerequisite_task_id)
);
CREATE TABLE IF NOT EXISTS po_planning_wakes (
 source_id TEXT PRIMARY KEY REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS po_report_recoveries (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id),
 child_id TEXT NOT NULL REFERENCES tasks(id),
 failed_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS approval_planning_recoveries (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id),
 failed_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 decision_id TEXT NOT NULL REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS approval_progress_targets (
 source_id TEXT PRIMARY KEY REFERENCES approval_planning_recoveries(source_id),
 worker_id TEXT NOT NULL REFERENCES agents(id), workspace_job_id TEXT NOT NULL REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS po_child_receipt_recoveries (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id),
 review_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 parent_task_id TEXT NOT NULL REFERENCES tasks(id)
);
CREATE TABLE IF NOT EXISTS po_child_receipt_corrections (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 task_id TEXT NOT NULL REFERENCES tasks(id),
 review_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 parent_task_id TEXT NOT NULL REFERENCES tasks(id)
);
CREATE TABLE IF NOT EXISTS po_child_hold_progress_recoveries (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 task_id TEXT NOT NULL REFERENCES tasks(id),
 review_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS po_parent_hold_progress_recoveries (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 task_id TEXT NOT NULL REFERENCES tasks(id),
 failed_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS uncertain_evidence_reviews (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 parent_task_id TEXT NOT NULL REFERENCES tasks(id),
 child_task_id TEXT NOT NULL REFERENCES tasks(id),
 work_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 evidence_id TEXT NOT NULL REFERENCES messages(id),
 hold_job_id TEXT NOT NULL REFERENCES task_holds(job_id),
 po_id TEXT NOT NULL REFERENCES agents(id),
 assessment_id TEXT REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS po_uncertain_job_reviews (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 po_id TEXT NOT NULL REFERENCES agents(id),
 task_id TEXT NOT NULL REFERENCES tasks(id),
 uncertain_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 diagnostic TEXT NOT NULL,
 pinned TEXT NOT NULL,
 successor_job_id TEXT NOT NULL REFERENCES jobs(id),
 successor_request_hash TEXT NOT NULL,
 audit_text TEXT NOT NULL,
 assessment_id TEXT REFERENCES messages(id),
 created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS po_uncertain_job_review_events (
 review_source_id TEXT NOT NULL REFERENCES po_uncertain_job_reviews(source_id),
 event_job_id TEXT NOT NULL REFERENCES jobs(id),
 child_task_id TEXT NOT NULL REFERENCES tasks(id),
 PRIMARY KEY(review_source_id,event_job_id)
);
CREATE TABLE IF NOT EXISTS po_uncertain_job_rebuilt (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id),
 review_source_id TEXT NOT NULL UNIQUE REFERENCES po_uncertain_job_reviews(source_id),
 source_id TEXT NOT NULL UNIQUE REFERENCES po_followups(source_id),
 assignment_id TEXT NOT NULL REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS po_uncertain_job_releases (
 request_id TEXT PRIMARY KEY,
 review_source_id TEXT NOT NULL UNIQUE REFERENCES po_uncertain_job_reviews(source_id),
 uncertain_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 decided_by TEXT NOT NULL CHECK(decided_by='operator'),
 decided_at INTEGER NOT NULL,
 audit_text TEXT NOT NULL,
 assessment_id TEXT NOT NULL REFERENCES messages(id),
 decision_text TEXT NOT NULL,
 notice_key TEXT NOT NULL UNIQUE
);
CREATE TABLE IF NOT EXISTS po_uncertain_job_denials (
 request_id TEXT PRIMARY KEY,
 review_source_id TEXT NOT NULL UNIQUE REFERENCES po_uncertain_job_reviews(source_id),
 uncertain_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 assessment_id TEXT NOT NULL REFERENCES messages(id),
 decided_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS po_progress_notes (
 message_id TEXT PRIMARY KEY REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS root_file_handoff_sources (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 po_id TEXT NOT NULL REFERENCES agents(id)
);
CREATE TABLE IF NOT EXISTS root_evidence_handoffs (
 message_id TEXT PRIMARY KEY REFERENCES messages(id),
 source_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 project_id TEXT NOT NULL REFERENCES projects(id)
);
CREATE TABLE IF NOT EXISTS po_evidence_wakes (
 source_id TEXT PRIMARY KEY REFERENCES messages(id), project_id TEXT NOT NULL REFERENCES projects(id),
 po_id TEXT NOT NULL REFERENCES agents(id)
);
CREATE TABLE IF NOT EXISTS po_evidence_wake_items (
 source_id TEXT NOT NULL REFERENCES po_evidence_wakes(source_id),
 message_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 consumed_job_id TEXT REFERENCES jobs(id), PRIMARY KEY(source_id,message_id)
);
CREATE TABLE IF NOT EXISTS po_evidence_assessments (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), message_id TEXT NOT NULL UNIQUE REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS po_evidence_rejections (
 message_id TEXT PRIMARY KEY REFERENCES messages(id), job_id TEXT NOT NULL REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS po_explicit_progress (
 message_id TEXT PRIMARY KEY REFERENCES po_progress_notes(message_id)
);

CREATE TABLE IF NOT EXISTS root_owned_holds (
 job_id TEXT PRIMARY KEY REFERENCES task_holds(job_id)
);
CREATE TABLE IF NOT EXISTS root_hold_approvals (
 approval_id TEXT PRIMARY KEY REFERENCES approvals(id),
 hold_job_id TEXT NOT NULL UNIQUE REFERENCES root_owned_holds(job_id)
);
CREATE TABLE IF NOT EXISTS local_hold_operator_approvals (
 approval_id TEXT PRIMARY KEY REFERENCES approvals(id),
 hold_job_id TEXT NOT NULL UNIQUE REFERENCES task_local_holds(job_id),
 progress_id TEXT NOT NULL REFERENCES po_explicit_progress(message_id)
);
CREATE TABLE IF NOT EXISTS root_hold_decisions (
 task_id TEXT PRIMARY KEY REFERENCES tasks(id),
 hold_job_id TEXT NOT NULL REFERENCES task_holds(job_id),
 note_id TEXT NOT NULL REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS local_hold_decision_reviews (
 request_id TEXT PRIMARY KEY,
 hold_job_id TEXT NOT NULL UNIQUE REFERENCES task_local_holds(job_id),
 prior_job_id TEXT NOT NULL REFERENCES jobs(id),
 progress_id TEXT NOT NULL REFERENCES po_explicit_progress(message_id),
 job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS local_hold_answer_assessments (
 approval_id TEXT PRIMARY KEY REFERENCES local_hold_operator_approvals(approval_id),
 answer_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 assessment_id TEXT UNIQUE REFERENCES messages(id)
);

CREATE TABLE IF NOT EXISTS quoted_hold_answer_assessments (
 approval_id TEXT PRIMARY KEY REFERENCES approvals(id),
 question_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 answer_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 hold_job_id TEXT NOT NULL REFERENCES task_holds(job_id),
 goal_revision TEXT NOT NULL,
 source_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 assessment_id TEXT UNIQUE REFERENCES messages(id)
);

CREATE TABLE IF NOT EXISTS quoted_hold_answer_relays (
 assessment_job_id TEXT PRIMARY KEY REFERENCES quoted_hold_answer_assessments(job_id),
 source_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 output_id TEXT UNIQUE REFERENCES messages(id)
);

-- Operator explicitly chose the already-recorded Root draft while retaining
-- the uncertain scope-review receipt and its unknown effects.
CREATE TABLE IF NOT EXISTS scope_draft_confirmations (
 request_id TEXT PRIMARY KEY,
 task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id),
 review_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 draft_message_id TEXT NOT NULL REFERENCES messages(id),
 assignment_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 confirmed_by TEXT NOT NULL CHECK(confirmed_by='operator'),
 effects_unknown_ack INTEGER NOT NULL CHECK(effects_unknown_ack=1),
 created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS po_operator_intakes (
 source_id TEXT PRIMARY KEY REFERENCES messages(id), task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id),
 assignment_id TEXT NOT NULL UNIQUE REFERENCES messages(id), po_id TEXT NOT NULL REFERENCES agents(id), project_id TEXT NOT NULL REFERENCES projects(id)
);
CREATE TABLE IF NOT EXISTS po_parent_attachment_corrections (
 source_id TEXT PRIMARY KEY REFERENCES messages(id), task_id TEXT NOT NULL REFERENCES tasks(id),
 failed_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id), evidence_id TEXT NOT NULL REFERENCES messages(id),
 assignment_id TEXT NOT NULL REFERENCES messages(id), goal_revision TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS po_parent_attachment_second_corrections (
 source_id TEXT PRIMARY KEY REFERENCES messages(id), task_id TEXT NOT NULL REFERENCES tasks(id),
 first_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id), failed_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 evidence_id TEXT NOT NULL REFERENCES messages(id), assignment_id TEXT NOT NULL REFERENCES messages(id), goal_revision TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS backlog_snapshots (
 id TEXT PRIMARY KEY REFERENCES messages(id), project_id TEXT NOT NULL REFERENCES projects(id), parent_id TEXT NOT NULL REFERENCES tasks(id),
 po_id TEXT NOT NULL REFERENCES agents(id), grant_origin TEXT NOT NULL REFERENCES root_backlog_grants(origin_id), goal_revision TEXT NOT NULL,
 assignment_id TEXT NOT NULL REFERENCES messages(id), source_project TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'planning'
);
CREATE TABLE IF NOT EXISTS backlog_snapshot_issues (
 snapshot_id TEXT NOT NULL REFERENCES backlog_snapshots(id), issue_id TEXT NOT NULL, revision TEXT NOT NULL, title TEXT NOT NULL,
 source_status TEXT NOT NULL, state_type TEXT NOT NULL, description TEXT NOT NULL, ordinal INTEGER NOT NULL, disposition TEXT NOT NULL DEFAULT '',
 worker_id TEXT NOT NULL DEFAULT '', work_title TEXT NOT NULL DEFAULT '', brief TEXT NOT NULL DEFAULT '', reason TEXT NOT NULL DEFAULT '',
 child_id TEXT REFERENCES tasks(id), PRIMARY KEY(snapshot_id,issue_id), UNIQUE(snapshot_id,ordinal)
);
CREATE TABLE IF NOT EXISTS snapshot_work_transfers (
 child_id TEXT PRIMARY KEY REFERENCES tasks(id), snapshot_id TEXT NOT NULL REFERENCES backlog_snapshots(id),
 project_id TEXT NOT NULL REFERENCES projects(id), parent_id TEXT NOT NULL REFERENCES tasks(id),
 po_id TEXT NOT NULL REFERENCES agents(id), transfer_job_id TEXT NOT NULL REFERENCES jobs(id),
 old_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id), new_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 old_worker_id TEXT NOT NULL REFERENCES agents(id), new_worker_id TEXT NOT NULL REFERENCES agents(id),
 old_kind TEXT NOT NULL CHECK(old_kind='work'), old_status TEXT NOT NULL CHECK(old_status='pending'),
 old_enqueued_at INTEGER NOT NULL, transferred_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS backlog_issue_dependencies (
 snapshot_id TEXT NOT NULL, issue_id TEXT NOT NULL, prerequisite_id TEXT NOT NULL,
 PRIMARY KEY(snapshot_id,issue_id,prerequisite_id),
 FOREIGN KEY(snapshot_id,issue_id) REFERENCES backlog_snapshot_issues(snapshot_id,issue_id),
 FOREIGN KEY(snapshot_id,prerequisite_id) REFERENCES backlog_snapshot_issues(snapshot_id,issue_id)
);
CREATE TABLE IF NOT EXISTS backlog_issue_preparations (
 snapshot_id TEXT NOT NULL, issue_id TEXT NOT NULL, revision TEXT NOT NULL,
 worker_id TEXT NOT NULL REFERENCES agents(id), work_title TEXT NOT NULL, brief TEXT NOT NULL,
 required_for_delivery INTEGER NOT NULL CHECK(required_for_delivery IN (0,1)),
 child_id TEXT UNIQUE REFERENCES tasks(id), reason TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(snapshot_id,issue_id),
 FOREIGN KEY(snapshot_id,issue_id) REFERENCES backlog_snapshot_issues(snapshot_id,issue_id)
);
CREATE TABLE IF NOT EXISTS backlog_preparation_dependencies (
 snapshot_id TEXT NOT NULL, issue_id TEXT NOT NULL, prerequisite_id TEXT NOT NULL,
 PRIMARY KEY(snapshot_id,issue_id,prerequisite_id),
 FOREIGN KEY(snapshot_id,issue_id) REFERENCES backlog_issue_preparations(snapshot_id,issue_id),
 FOREIGN KEY(snapshot_id,prerequisite_id) REFERENCES backlog_snapshot_issues(snapshot_id,issue_id)
);
CREATE VIEW IF NOT EXISTS backlog_bound_children AS
 SELECT snapshot_id,issue_id,child_id FROM backlog_snapshot_issues WHERE child_id IS NOT NULL
 UNION ALL SELECT snapshot_id,issue_id,child_id FROM backlog_issue_preparations WHERE child_id IS NOT NULL;
CREATE TABLE IF NOT EXISTS backlog_preparation_delivery_inputs (
 child_id TEXT PRIMARY KEY REFERENCES tasks(id), source_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 report_id TEXT NOT NULL REFERENCES messages(id), review_job_id TEXT NOT NULL REFERENCES jobs(id),
 report_digest TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS standing_backlog_sources (
 id TEXT PRIMARY KEY, project_id TEXT NOT NULL REFERENCES projects(id), snapshot_id TEXT NOT NULL REFERENCES backlog_snapshots(id),
 po_id TEXT NOT NULL REFERENCES agents(id), grant_origin TEXT NOT NULL REFERENCES root_backlog_grants(origin_id), goal_revision TEXT NOT NULL,
 authority_id TEXT NOT NULL REFERENCES messages(id), repository TEXT NOT NULL, revision TEXT NOT NULL,
 checkout TEXT NOT NULL, source_root TEXT NOT NULL UNIQUE, manifest_sha256 TEXT NOT NULL, excluded_modules TEXT NOT NULL,
 total_bytes INTEGER NOT NULL, file_count INTEGER NOT NULL, active INTEGER NOT NULL CHECK(active IN (0,1)),
 UNIQUE(snapshot_id,authority_id)
);
CREATE UNIQUE INDEX IF NOT EXISTS standing_backlog_sources_current ON standing_backlog_sources(snapshot_id) WHERE active=1;
CREATE TABLE IF NOT EXISTS standing_backlog_source_jobs (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), standing_source_id TEXT NOT NULL REFERENCES standing_backlog_sources(id)
);
CREATE TABLE IF NOT EXISTS receipt_evidence_requests (
 receipt_id TEXT PRIMARY KEY REFERENCES messages(id),
 review_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id), attachment_id TEXT NOT NULL REFERENCES attachments(id),
 request_message_id TEXT NOT NULL UNIQUE REFERENCES messages(id), worker_job_id TEXT UNIQUE REFERENCES jobs(id),
 sha256 TEXT NOT NULL, bytes INTEGER NOT NULL,
 answer_message_id TEXT UNIQUE REFERENCES messages(id), reassessment_job_id TEXT UNIQUE REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS backlog_stalled_review_recoveries (
 failed_job_id TEXT PRIMARY KEY REFERENCES jobs(id), review_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS stalled_receipt_revision_upgrades (
 legacy_review_job_id TEXT PRIMARY KEY REFERENCES backlog_stalled_review_recoveries(review_job_id),
 original_receipt_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 review_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS stalled_receipt_revisions (
 prior_receipt_id TEXT PRIMARY KEY REFERENCES messages(id),
 prior_work_job_id TEXT NOT NULL REFERENCES jobs(id),
 review_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 work_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 result_receipt_id TEXT UNIQUE REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS stalled_receipt_disposition_retries (
    receipt_id TEXT PRIMARY KEY NOT NULL,
    rejected_review_id TEXT NOT NULL UNIQUE,
    review_job_id TEXT NOT NULL UNIQUE
);
CREATE TABLE IF NOT EXISTS backlog_standing_directions (
 id TEXT PRIMARY KEY, snapshot_id TEXT REFERENCES backlog_snapshots(id), project_id TEXT REFERENCES projects(id),
 origin_id TEXT NOT NULL REFERENCES messages(id), text TEXT NOT NULL,
 supersedes_id TEXT UNIQUE REFERENCES backlog_standing_directions(id),
 CHECK ((snapshot_id IS NULL) != (project_id IS NULL))
);
CREATE UNIQUE INDEX IF NOT EXISTS unique_backlog_standing_direction_text
 ON backlog_standing_directions(snapshot_id,origin_id,text) WHERE snapshot_id IS NOT NULL AND text<>'';
CREATE UNIQUE INDEX IF NOT EXISTS unique_project_standing_direction_text
 ON backlog_standing_directions(project_id,origin_id,text) WHERE project_id IS NOT NULL AND text<>'';
CREATE TABLE IF NOT EXISTS backlog_standing_direction_plan_refreshes (
 old_job_id TEXT PRIMARY KEY REFERENCES jobs(id), new_job_id TEXT UNIQUE NOT NULL REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS backlog_stall_preparation_turns (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), snapshot_id TEXT NOT NULL REFERENCES backlog_snapshots(id),
 state_key TEXT NOT NULL, UNIQUE(snapshot_id,state_key)
);
CREATE TABLE IF NOT EXISTS backlog_stall_preparation_rows (
 snapshot_id TEXT NOT NULL, issue_id TEXT NOT NULL, revision TEXT NOT NULL,
 job_id TEXT NOT NULL REFERENCES backlog_stall_preparation_turns(job_id), child_id TEXT NOT NULL UNIQUE REFERENCES tasks(id),
 deliverable_key TEXT NOT NULL, title TEXT NOT NULL, brief TEXT NOT NULL,
 PRIMARY KEY(snapshot_id,issue_id,deliverable_key), UNIQUE(job_id,issue_id),
 FOREIGN KEY(snapshot_id,issue_id) REFERENCES backlog_snapshot_issues(snapshot_id,issue_id)
);
CREATE TABLE IF NOT EXISTS backlog_plan_turns (
 source_id TEXT PRIMARY KEY REFERENCES messages(id), snapshot_id TEXT NOT NULL REFERENCES backlog_snapshots(id), first_ordinal INTEGER NOT NULL,
 UNIQUE(snapshot_id,first_ordinal)
);
CREATE TABLE IF NOT EXISTS backlog_approval_continuations (
 failed_job_id TEXT PRIMARY KEY REFERENCES jobs(id),
 source_id TEXT NOT NULL UNIQUE REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS backlog_followup_recoveries (
 failed_job_id TEXT PRIMARY KEY REFERENCES jobs(id), snapshot_id TEXT NOT NULL REFERENCES backlog_snapshots(id)
);
CREATE TABLE IF NOT EXISTS backlog_followup_recovery_assessments (
 failed_job_id TEXT PRIMARY KEY REFERENCES backlog_followup_recoveries(failed_job_id),
 source_id TEXT NOT NULL UNIQUE REFERENCES po_followups(source_id)
);
CREATE TABLE IF NOT EXISTS backlog_transfer_assessments (
 snapshot_id TEXT PRIMARY KEY REFERENCES backlog_snapshots(id),
 failed_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id), plan_job_id TEXT NOT NULL REFERENCES jobs(id),
 source_id TEXT UNIQUE REFERENCES po_followups(source_id)
);
CREATE TABLE IF NOT EXISTS backlog_transfer_turns (
 source_id TEXT PRIMARY KEY REFERENCES po_followups(source_id),
 snapshot_id TEXT NOT NULL REFERENCES backlog_transfer_assessments(snapshot_id),
 trigger_id TEXT NOT NULL REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS backlog_transfer_offered_pairs (
 snapshot_id TEXT NOT NULL REFERENCES backlog_transfer_assessments(snapshot_id),
 child_job_id TEXT NOT NULL REFERENCES jobs(id), destination_id TEXT NOT NULL REFERENCES agents(id),
 source_id TEXT NOT NULL REFERENCES backlog_transfer_turns(source_id),
 PRIMARY KEY(snapshot_id,child_job_id,destination_id)
);
CREATE TABLE IF NOT EXISTS backlog_no_launch_rearms (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), failed_job_id TEXT NOT NULL REFERENCES backlog_followup_recoveries(failed_job_id),
 diagnostic TEXT NOT NULL, settled_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS backlog_plan_reconciliations (
 request_id TEXT PRIMARY KEY REFERENCES messages(id),
 snapshot_id TEXT NOT NULL UNIQUE REFERENCES backlog_snapshots(id),
 prior_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 replacement_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id)
);

CREATE TABLE IF NOT EXISTS backlog_distinct_scopes (
 request_id TEXT PRIMARY KEY REFERENCES messages(id), snapshot_id TEXT NOT NULL REFERENCES backlog_snapshots(id), issue_id TEXT NOT NULL,
 revision TEXT NOT NULL, worker_id TEXT NOT NULL, work_title TEXT NOT NULL, brief TEXT NOT NULL, plan_job_id TEXT NOT NULL REFERENCES jobs(id),
 UNIQUE(snapshot_id,issue_id), FOREIGN KEY(snapshot_id,issue_id) REFERENCES backlog_snapshot_issues(snapshot_id,issue_id)
);
CREATE TABLE IF NOT EXISTS backlog_distinct_scope_tasks (
 request_id TEXT NOT NULL REFERENCES backlog_distinct_scopes(request_id), task_id TEXT NOT NULL REFERENCES tasks(id),
 work_job_id TEXT NOT NULL REFERENCES jobs(id), receipt_id TEXT NOT NULL REFERENCES messages(id),
 review_job_id TEXT NOT NULL REFERENCES jobs(id), report_id TEXT NOT NULL REFERENCES messages(id), PRIMARY KEY(request_id,task_id)
);

CREATE TABLE IF NOT EXISTS direct_root_assignments (
 task_id TEXT PRIMARY KEY REFERENCES tasks(id), project_id TEXT NOT NULL REFERENCES projects(id), po_id TEXT NOT NULL REFERENCES agents(id),
 root_job_id TEXT NOT NULL REFERENCES jobs(id), origin_id TEXT NOT NULL REFERENCES messages(id), assignment_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 goal_status TEXT NOT NULL, goal_revision TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS po_decision_assignments (
 task_id TEXT PRIMARY KEY REFERENCES direct_root_assignments(task_id)
);
CREATE TABLE IF NOT EXISTS po_product_question_origins (
 question_id TEXT PRIMARY KEY REFERENCES po_product_questions(po_message_id),
 job_id TEXT NOT NULL REFERENCES jobs(id)
);
CREATE TABLE IF NOT EXISTS po_assignment_plans (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), parent_task_id TEXT NOT NULL REFERENCES tasks(id), project_id TEXT NOT NULL REFERENCES projects(id)
);
CREATE TABLE IF NOT EXISTS po_assignment_plan_rows (
 plan_job_id TEXT NOT NULL REFERENCES po_assignment_plans(job_id), ordinal INTEGER NOT NULL, item_key TEXT NOT NULL,
 source_index INTEGER NOT NULL, action_sha256 TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('pending','applied','blocked')), reason TEXT NOT NULL DEFAULT '',
 artifact_attempted INTEGER NOT NULL DEFAULT 0 CHECK(artifact_attempted IN (0,1)),
 child_task_id TEXT REFERENCES tasks(id), PRIMARY KEY(plan_job_id,ordinal), UNIQUE(plan_job_id,source_index)
);
CREATE INDEX IF NOT EXISTS po_assignment_plan_pending ON po_assignment_plan_rows(plan_job_id) WHERE status='pending';
CREATE UNIQUE INDEX IF NOT EXISTS po_assignment_plan_keys ON po_assignment_plan_rows(plan_job_id,item_key) WHERE item_key<>'';
CREATE TABLE IF NOT EXISTS po_plan_row_retirements (
 plan_job_id TEXT NOT NULL, ordinal INTEGER NOT NULL,
 decision_job_id TEXT NOT NULL REFERENCES jobs(id), reason TEXT NOT NULL,
 action_sha256 TEXT NOT NULL,
 PRIMARY KEY(plan_job_id,ordinal),
 FOREIGN KEY(plan_job_id,ordinal) REFERENCES po_assignment_plan_rows(plan_job_id,ordinal)
);
CREATE TABLE IF NOT EXISTS po_plan_retirement_corrections (
 source_id TEXT PRIMARY KEY REFERENCES messages(id),
 task_id TEXT NOT NULL REFERENCES tasks(id),
 failed_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 assignment_id TEXT NOT NULL REFERENCES messages(id),
 goal_status TEXT NOT NULL, goal_revision TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS po_replan_assignments (
 task_id TEXT PRIMARY KEY REFERENCES direct_root_assignments(task_id),
 prior_task_id TEXT NOT NULL REFERENCES direct_root_assignments(task_id), CHECK(task_id<>prior_task_id)
);
CREATE TABLE IF NOT EXISTS po_plan_supersessions (
 prior_plan_id TEXT NOT NULL, prior_ordinal INTEGER NOT NULL,
 plan_id TEXT NOT NULL, ordinal INTEGER NOT NULL, child_task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id),
 PRIMARY KEY(prior_plan_id,prior_ordinal), UNIQUE(plan_id,ordinal), CHECK(prior_plan_id<>plan_id),
 FOREIGN KEY(prior_plan_id,prior_ordinal) REFERENCES po_assignment_plan_rows(plan_job_id,ordinal),
 FOREIGN KEY(plan_id,ordinal) REFERENCES po_assignment_plan_rows(plan_job_id,ordinal)
);
CREATE TABLE IF NOT EXISTS po_replan_parent_wakes (
 prior_task_id TEXT PRIMARY KEY REFERENCES direct_root_assignments(task_id),
 source_id TEXT NOT NULL UNIQUE REFERENCES messages(id)
);
CREATE TABLE IF NOT EXISTS po_assignment_plan_communications (
 plan_job_id TEXT NOT NULL REFERENCES po_assignment_plans(job_id), source_index INTEGER NOT NULL, action_type TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('applied','rejected')), reason TEXT NOT NULL DEFAULT '', PRIMARY KEY(plan_job_id,source_index)
);

CREATE TABLE IF NOT EXISTS po_artifact_rejection_corrections (
 parent_task_id TEXT NOT NULL REFERENCES tasks(id), plan_job_id TEXT PRIMARY KEY REFERENCES jobs(id), source_id TEXT NOT NULL UNIQUE REFERENCES po_followups(source_id)
);

CREATE TABLE IF NOT EXISTS po_child_review_extras (
 review_job_id TEXT NOT NULL REFERENCES jobs(id), source_index INTEGER NOT NULL, action_type TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('applied','rejected')), reason TEXT NOT NULL DEFAULT '', PRIMARY KEY(review_job_id,source_index)
);
CREATE TABLE IF NOT EXISTS project_tracked_issues (
 project_id TEXT NOT NULL REFERENCES projects(id), source TEXT NOT NULL, issue_id TEXT NOT NULL,
 PRIMARY KEY(project_id,source,issue_id)
);
CREATE TABLE IF NOT EXISTS project_tracked_issue_work (
 project_id TEXT NOT NULL, source TEXT NOT NULL, issue_id TEXT NOT NULL, work_role TEXT NOT NULL, child_task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id),
 PRIMARY KEY(project_id,source,issue_id,work_role),
 FOREIGN KEY(project_id,source,issue_id) REFERENCES project_tracked_issues(project_id,source,issue_id)
);

CREATE TABLE IF NOT EXISTS persistent_project_workspaces (
 project_id TEXT PRIMARY KEY REFERENCES projects(id), path TEXT NOT NULL, identity TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS persistent_agent_workspaces (
 project_id TEXT NOT NULL REFERENCES persistent_project_workspaces(project_id), agent_id TEXT NOT NULL REFERENCES agents(id),
 path TEXT NOT NULL, identity TEXT NOT NULL, PRIMARY KEY(project_id,agent_id)
);
CREATE TABLE IF NOT EXISTS persistent_workspace_jobs (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id) DEFERRABLE INITIALLY DEFERRED, project_id TEXT NOT NULL, agent_id TEXT NOT NULL, path TEXT NOT NULL,
 FOREIGN KEY(project_id,agent_id) REFERENCES persistent_agent_workspaces(project_id,agent_id)
);
CREATE TABLE IF NOT EXISTS persistent_workspace_faults (
 project_id TEXT NOT NULL, agent_id TEXT NOT NULL, diagnostic TEXT NOT NULL, PRIMARY KEY(project_id,agent_id),
 FOREIGN KEY(project_id,agent_id) REFERENCES persistent_agent_workspaces(project_id,agent_id)
);
CREATE TABLE IF NOT EXISTS clean_workspace_jobs (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), project_id TEXT NOT NULL REFERENCES projects(id), agent_id TEXT NOT NULL REFERENCES agents(id),
 path TEXT NOT NULL, identity TEXT NOT NULL, blocked INTEGER NOT NULL DEFAULT 0 CHECK(blocked IN (0,1))
);

CREATE TABLE IF NOT EXISTS po_artifact_requests (
 plan_job_id TEXT NOT NULL REFERENCES po_assignment_plans(job_id),
 item_key TEXT NOT NULL, project_id TEXT NOT NULL REFERENCES projects(id),
 parent_task_id TEXT NOT NULL REFERENCES tasks(id), po_id TEXT NOT NULL REFERENCES agents(id),
 original_message_id TEXT NOT NULL REFERENCES messages(id), original_sender TEXT NOT NULL, goal_revision TEXT NOT NULL,
 request_message_id TEXT NOT NULL UNIQUE REFERENCES messages(id), replacement_message_id TEXT UNIQUE REFERENCES messages(id), replacement_attachment_id TEXT REFERENCES attachments(id), sender_child_task_id TEXT UNIQUE REFERENCES tasks(id), sender_wait_reason TEXT NOT NULL DEFAULT '', admitted_child_task_id TEXT UNIQUE REFERENCES tasks(id),
 PRIMARY KEY(plan_job_id,item_key)
);

CREATE TABLE IF NOT EXISTS po_assignment_plan_recoveries (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), original_diagnostic TEXT NOT NULL,
 outcome TEXT NOT NULL CHECK(outcome IN ('admitted','rejected')), reason TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS po_assignment_plan_row_retries (
 job_id TEXT PRIMARY KEY REFERENCES po_assignment_plan_recoveries(job_id),
 first_reason TEXT NOT NULL, outcome TEXT NOT NULL CHECK(outcome IN ('admitted','rejected')), reason TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS independent_review_workspaces (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), uncertain_job_id TEXT NOT NULL REFERENCES jobs(id), uncertain_workspace_path TEXT NOT NULL,
 project_id TEXT NOT NULL REFERENCES projects(id), po_id TEXT NOT NULL REFERENCES agents(id),
 parent_task_id TEXT NOT NULL REFERENCES tasks(id), child_task_id TEXT NOT NULL REFERENCES tasks(id),
 receipt_id TEXT NOT NULL REFERENCES messages(id), source_id TEXT NOT NULL REFERENCES messages(id),
 work_job_id TEXT NOT NULL REFERENCES jobs(id), work_source_id TEXT NOT NULL REFERENCES messages(id),
 blocked INTEGER NOT NULL DEFAULT 0 CHECK(blocked IN (0,1))
);
CREATE TABLE IF NOT EXISTS independent_blocked_parent_reviews (
 job_id TEXT PRIMARY KEY REFERENCES independent_review_workspaces(job_id)
);

CREATE TABLE IF NOT EXISTS independent_po_continuation_workspaces (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), uncertain_job_id TEXT NOT NULL REFERENCES jobs(id), uncertain_workspace_path TEXT NOT NULL,
 project_id TEXT NOT NULL REFERENCES projects(id), po_id TEXT NOT NULL REFERENCES agents(id), parent_task_id TEXT NOT NULL REFERENCES tasks(id),
 child_task_id TEXT NOT NULL REFERENCES tasks(id), source_id TEXT NOT NULL REFERENCES messages(id), mode TEXT NOT NULL,
 assignment_id TEXT NOT NULL REFERENCES messages(id), receipt_id TEXT NOT NULL REFERENCES messages(id), work_job_id TEXT NOT NULL REFERENCES jobs(id),
 work_source_id TEXT NOT NULL REFERENCES messages(id), note_id TEXT NOT NULL DEFAULT '', hold_job_id TEXT NOT NULL DEFAULT '', hold_source_id TEXT NOT NULL DEFAULT '',
 blocked INTEGER NOT NULL DEFAULT 0 CHECK(blocked IN (0,1))
);

CREATE TABLE IF NOT EXISTS isolated_direct_assignments (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), uncertain_job_id TEXT NOT NULL REFERENCES jobs(id),
 old_workspace_path TEXT NOT NULL, project_id TEXT NOT NULL REFERENCES projects(id),
 po_id TEXT NOT NULL REFERENCES agents(id), task_id TEXT NOT NULL REFERENCES tasks(id),
 source_id TEXT NOT NULL REFERENCES messages(id), blocked INTEGER NOT NULL DEFAULT 0 CHECK(blocked IN (0,1))
);

CREATE TABLE IF NOT EXISTS snapshot_staffing_authorizations (
 snapshot_id TEXT PRIMARY KEY REFERENCES backlog_snapshots(id),
 source_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 grant_origin TEXT NOT NULL REFERENCES root_backlog_grants(origin_id)
);
CREATE TABLE IF NOT EXISTS snapshot_staffing_turns (
 source_id TEXT PRIMARY KEY REFERENCES messages(id), snapshot_id TEXT NOT NULL REFERENCES snapshot_staffing_authorizations(snapshot_id),
 roster TEXT NOT NULL, UNIQUE(snapshot_id,roster)
);
CREATE TABLE IF NOT EXISTS snapshot_staffing_changes (
 snapshot_id TEXT NOT NULL, issue_id TEXT NOT NULL, revision TEXT NOT NULL,
 source_id TEXT NOT NULL REFERENCES snapshot_staffing_turns(source_id),
 old_worker_id TEXT NOT NULL REFERENCES agents(id), new_worker_id TEXT NOT NULL REFERENCES agents(id),
 PRIMARY KEY(source_id,issue_id),
 FOREIGN KEY(snapshot_id,issue_id) REFERENCES backlog_snapshot_issues(snapshot_id,issue_id)
);
CREATE INDEX IF NOT EXISTS snapshot_staffing_changes_row ON snapshot_staffing_changes(snapshot_id,issue_id);
CREATE VIEW IF NOT EXISTS snapshot_staffing_current AS
 SELECT s.snapshot_id,s.issue_id,s.new_worker_id FROM snapshot_staffing_changes s
 WHERE s.rowid=(SELECT max(p.rowid) FROM snapshot_staffing_changes p WHERE p.snapshot_id=s.snapshot_id AND p.issue_id=s.issue_id);

CREATE TABLE IF NOT EXISTS root_pending_reply_inputs (
 message_id TEXT PRIMARY KEY REFERENCES messages(id),
 job_id TEXT NOT NULL REFERENCES jobs(id)
);
CREATE INDEX IF NOT EXISTS root_pending_reply_inputs_job ON root_pending_reply_inputs(job_id);

CREATE TABLE IF NOT EXISTS root_hold_evidence_assessments (
 hold_job_id TEXT NOT NULL REFERENCES root_owned_holds(job_id),
 prior_job_id TEXT NOT NULL REFERENCES jobs(id),
 source_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 goal_revision TEXT NOT NULL,
 output_id TEXT REFERENCES messages(id),
 po_output_id TEXT UNIQUE REFERENCES messages(id),
 ordinal INTEGER NOT NULL CHECK(ordinal IN (1,2)),
 facts_digest TEXT NOT NULL,
 PRIMARY KEY(hold_job_id,ordinal)
);

CREATE TABLE IF NOT EXISTS snapshot_late_scope_links (
 snapshot_id TEXT NOT NULL, issue_id TEXT NOT NULL, revision TEXT NOT NULL,
 original_job_id TEXT NOT NULL REFERENCES jobs(id), later_child_id TEXT NOT NULL REFERENCES tasks(id),
 source TEXT NOT NULL, work_role TEXT NOT NULL, decision_job_id TEXT NOT NULL REFERENCES jobs(id),
 work_job_id TEXT NOT NULL REFERENCES jobs(id),
 evidence_kind TEXT NOT NULL CHECK(evidence_kind IN ('implementation','validation')),
 implementation_report_id TEXT REFERENCES messages(id),
 identity_binding TEXT NOT NULL,
 PRIMARY KEY(original_job_id,later_child_id),
 FOREIGN KEY(snapshot_id,issue_id) REFERENCES backlog_snapshot_issues(snapshot_id,issue_id)
);

CREATE UNIQUE INDEX IF NOT EXISTS snapshot_scope_one_implementation
 ON snapshot_late_scope_links(original_job_id) WHERE evidence_kind='implementation';

CREATE TABLE IF NOT EXISTS snapshot_late_scope_fulfillments (
 original_job_id TEXT PRIMARY KEY NOT NULL REFERENCES jobs(id),
 decision_job_id TEXT NOT NULL REFERENCES jobs(id),
 implementation_report_id TEXT NOT NULL REFERENCES messages(id),
 validation_report_id TEXT NOT NULL REFERENCES messages(id),
 criteria_digest TEXT NOT NULL, attestation TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS snapshot_external_identities (
 snapshot_id TEXT NOT NULL, issue_id TEXT NOT NULL, revision TEXT NOT NULL,
 provider TEXT NOT NULL, namespace TEXT NOT NULL, external_project TEXT NOT NULL,
 issue_uid TEXT NOT NULL, binding TEXT NOT NULL, attestation_id TEXT NOT NULL REFERENCES messages(id),
 legacy_child_id TEXT NOT NULL, legacy_work_id TEXT NOT NULL, legacy_report_id TEXT NOT NULL,
 PRIMARY KEY(snapshot_id,issue_id), UNIQUE(snapshot_id,binding),
 FOREIGN KEY(snapshot_id,issue_id) REFERENCES backlog_snapshot_issues(snapshot_id,issue_id)
);

CREATE TABLE IF NOT EXISTS po_product_questions (
 po_message_id TEXT PRIMARY KEY REFERENCES messages(id),
 parent_id TEXT NOT NULL REFERENCES tasks(id),
 report_id TEXT NOT NULL REFERENCES messages(id),
 root_message_id TEXT UNIQUE REFERENCES messages(id),
 answer_id TEXT UNIQUE REFERENCES messages(id),
 assessment_job_id TEXT UNIQUE REFERENCES jobs(id),
 assessment_id TEXT UNIQUE REFERENCES messages(id),
 UNIQUE(parent_id,report_id)
);
CREATE TABLE IF NOT EXISTS product_question_external_resolutions (
 question_id TEXT PRIMARY KEY REFERENCES po_product_questions(po_message_id),
 evidence_message_id TEXT NOT NULL UNIQUE REFERENCES messages(id),
 actor TEXT NOT NULL CHECK(actor='operator'),
 reason TEXT NOT NULL,
 notice_id TEXT NOT NULL UNIQUE REFERENCES messages(id)
);
CREATE TRIGGER IF NOT EXISTS state_feed_product_question_resolution AFTER INSERT ON product_question_external_resolutions
BEGIN
 INSERT INTO state_feed(kind,entity)
 SELECT 'message',root_message_id FROM po_product_questions WHERE po_message_id=NEW.question_id AND root_message_id IS NOT NULL
 ON CONFLICT(kind,entity) DO UPDATE SET version=excluded.version;
END;
-- Typed, forward-only provenance of a PO task approval: the job that requested
-- it and, once decided, the operator decision message that its decision turn
-- is sourced from. Neither is rewritten after it is set.
CREATE TABLE IF NOT EXISTS approval_origins (
 approval_id TEXT PRIMARY KEY REFERENCES approvals(id),
 requester_job_id TEXT NOT NULL REFERENCES jobs(id),
 parent_task_id TEXT NOT NULL REFERENCES tasks(id),
 po_id TEXT NOT NULL REFERENCES agents(id),
 decision_id TEXT UNIQUE REFERENCES messages(id)
);

CREATE TABLE IF NOT EXISTS product_choice_cards (
 origin_id TEXT PRIMARY KEY REFERENCES messages(id),
 message_id TEXT UNIQUE REFERENCES messages(id),
 mode TEXT NOT NULL CHECK(mode IN ('single','multiple')),
 minimum INTEGER NOT NULL,
 maximum INTEGER NOT NULL,
 answer_id TEXT UNIQUE REFERENCES messages(id),
 note TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS product_choice_options (
 origin_id TEXT NOT NULL REFERENCES product_choice_cards(origin_id),
 id TEXT NOT NULL,
 ordinal INTEGER NOT NULL,
 label TEXT NOT NULL,
 PRIMARY KEY(origin_id,id),
 UNIQUE(origin_id,ordinal)
);
CREATE TABLE IF NOT EXISTS product_choice_selections (
 origin_id TEXT NOT NULL,
 option_id TEXT NOT NULL,
 PRIMARY KEY(origin_id,option_id),
 FOREIGN KEY(origin_id,option_id) REFERENCES product_choice_options(origin_id,id)
);
CREATE TRIGGER IF NOT EXISTS state_feed_product_choice_answer AFTER UPDATE OF answer_id ON product_choice_cards
WHEN NEW.message_id IS NOT NULL AND OLD.answer_id IS NOT NEW.answer_id
BEGIN
 INSERT INTO state_feed(kind,entity) VALUES('message',NEW.message_id)
 ON CONFLICT(kind,entity) DO UPDATE SET version=excluded.version;
END;

CREATE TABLE IF NOT EXISTS supplemental_intake_proposals (
 approval_id TEXT PRIMARY KEY REFERENCES approvals(id),
 intake_id TEXT NOT NULL UNIQUE,
 project_id TEXT NOT NULL REFERENCES projects(id),
 po_id TEXT NOT NULL REFERENCES agents(id),
 grant_id TEXT NOT NULL REFERENCES messages(id),
 goal_revision TEXT NOT NULL,
 fence_job_id TEXT NOT NULL REFERENCES jobs(id),
 fence_path TEXT NOT NULL,
 payload BLOB NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('pending','ready','launched','denied','blocked')),
 reason TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS supplemental_intake_assignment_recoveries (
 approval_id TEXT PRIMARY KEY REFERENCES supplemental_intake_proposals(approval_id),
 old_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 new_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 new_task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id)
);
CREATE INDEX IF NOT EXISTS supplemental_intake_ready ON supplemental_intake_proposals(status) WHERE status='ready';
CREATE TABLE IF NOT EXISTS local_candidate_intents (
 origin_id TEXT PRIMARY KEY REFERENCES messages(id),
 root_job_id TEXT NOT NULL UNIQUE REFERENCES jobs(id),
 project_id TEXT NOT NULL REFERENCES projects(id),
 po_id TEXT NOT NULL REFERENCES agents(id),
 uncertain_job_id TEXT NOT NULL REFERENCES jobs(id),
 goal_status TEXT NOT NULL,
 goal_revision TEXT NOT NULL,
 report_ids TEXT NOT NULL,
 source_binding TEXT NOT NULL,
 source_export TEXT NOT NULL,
 source_revision TEXT NOT NULL,
 assignment_job_id TEXT UNIQUE REFERENCES jobs(id),
 worker_job_id TEXT UNIQUE REFERENCES jobs(id)
);

CREATE TABLE IF NOT EXISTS fenced_po_evidence (
 job_id TEXT PRIMARY KEY REFERENCES jobs(id), source_id TEXT NOT NULL UNIQUE REFERENCES po_evidence_wakes(source_id),
 uncertain_job_id TEXT NOT NULL REFERENCES jobs(id), uncertain_path TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS local_candidate_source_manifests (
 origin_id TEXT PRIMARY KEY REFERENCES local_candidate_intents(origin_id),
 source_export TEXT NOT NULL UNIQUE,
 digest TEXT NOT NULL,
 total_bytes INTEGER NOT NULL,
 file_count INTEGER NOT NULL,
 released INTEGER NOT NULL DEFAULT 0 CHECK(released IN (0,1))
);

CREATE TABLE IF NOT EXISTS local_candidate_batch_grants (
 origin_id TEXT PRIMARY KEY REFERENCES local_candidate_intents(origin_id),
 backlog_origin TEXT NOT NULL REFERENCES root_backlog_grants(origin_id)
);
CREATE TABLE IF NOT EXISTS local_candidate_issue_rows (
 origin_id TEXT NOT NULL REFERENCES local_candidate_batch_grants(origin_id),
 ordinal INTEGER NOT NULL, row_key TEXT NOT NULL UNIQUE,
 tracker_source TEXT NOT NULL, issue_id TEXT NOT NULL, revision TEXT NOT NULL,
 title TEXT NOT NULL, brief TEXT NOT NULL,
 disposition TEXT NOT NULL CHECK(disposition IN ('offered','conflict','assigned','deferred','reviewed')),
 reason TEXT NOT NULL DEFAULT '', worker_job_id TEXT UNIQUE REFERENCES jobs(id), published_id TEXT UNIQUE REFERENCES messages(id),
 PRIMARY KEY(origin_id,ordinal), UNIQUE(origin_id,issue_id)
);

CREATE TABLE IF NOT EXISTS fenced_po_direct_receipts (
    job_id TEXT PRIMARY KEY NOT NULL,
    original_job_id TEXT NOT NULL UNIQUE,
    source_id TEXT NOT NULL UNIQUE,
    fence_job_id TEXT NOT NULL,
    offered_snapshot_id TEXT,
    reply_id TEXT,
    linked_task_id TEXT
);

CREATE TABLE IF NOT EXISTS fenced_po_direct_receipt_issues (
    job_id TEXT PRIMARY KEY NOT NULL,
    snapshot_id TEXT NOT NULL,
    issue_id TEXT NOT NULL,
    revision TEXT NOT NULL
);
