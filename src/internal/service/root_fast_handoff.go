package service

import (
	"agentchat/src/internal/runtimeapi"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type fastAssignment struct{ project, po, assignment, priorOrigin, goalRevision, title, brief string }

// Conservative admission only; matching an existing authorized assignment is
// still decided by Root and independently checked by the service.
func continuationReference(text string) (string, bool) {
	text = strings.TrimSpace(text)
	if text == "" || strings.ContainsAny(text, "\r\n") {
		return "", false
	}
	if strings.HasPrefix(strings.ToLower(text), "please ") {
		text = strings.TrimSpace(text[len("please "):])
	}
	lower := strings.ToLower(text)
	switch {
	case strings.HasPrefix(lower, "continue "):
		text = strings.TrimSpace(text[len("continue "):])
	case strings.HasPrefix(lower, "resume "):
		text = strings.TrimSpace(text[len("resume "):])
	default:
		return "", false
	}
	if strings.HasPrefix(text, `"`) {
		if strings.HasSuffix(text, `".`) {
			text = strings.TrimSuffix(text, ".")
		}
		if len(text) < 3 || !strings.HasSuffix(text, `"`) || strings.Contains(text[1:len(text)-1], `"`) {
			return "", false
		}
		text = text[1 : len(text)-1]
	} else {
		text = strings.TrimSuffix(text, ".")
		if strings.ContainsAny(text, `"“”?;!:`) {
			return "", false
		}
	}
	text = strings.TrimSpace(text)
	if strings.HasPrefix(strings.ToLower(text), "task ") && continuationID.MatchString(strings.TrimSpace(text[5:])) {
		text = strings.TrimSpace(text[5:])
	}
	return text, text != "" && len(text) <= 250
}

// fastAssignmentAt accepts only an already completed Root-to-PO assignment
// whose original operator source is still attributable and whose goal is active.
func fastAssignmentAt(tx *sql.Tx, task, excludingJob string) (fastAssignment, bool, error) {
	var f fastAssignment
	project, po, assignment, eligible, err := poContinuationExcept(tx, task, excludingJob)
	if err != nil || !eligible {
		return f, false, err
	}
	var n int
	err = tx.QueryRow(`SELECT t.title,m.text,o.message_id,r.revision,(SELECT count(*) FROM task_holds h WHERE h.task_id=t.id AND h.status='active') FROM tasks t JOIN projects p ON p.id=t.project_id AND p.po_id=t.owner_id AND p.stopped=0 JOIN project_goals g ON g.project_id=p.id AND g.status='active' JOIN project_goal_revisions r ON r.project_id=p.id JOIN task_origins o ON o.task_id=t.id JOIN messages origin ON origin.id=o.message_id AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' AND origin.room_id='dm:operator:root' JOIN messages m ON m.id=? AND m.sender='root' AND m.recipient=? AND m.role='root' AND m.task_id=t.id AND m.project_id=p.id WHERE t.id=? AND t.project_id=? AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE (x.kind='task' AND x.id=t.id) OR (x.kind='agent' AND x.id=p.po_id))`, assignment, po, task, project).Scan(&f.title, &f.brief, &f.priorOrigin, &f.goalRevision, &n)
	if errors.Is(err, sql.ErrNoRows) {
		return f, false, nil
	}
	if err != nil {
		return f, false, err
	}
	if n != 0 {
		return f, false, nil
	}
	f.project, f.po, f.assignment = project, po, assignment
	return f, true, nil
}

// Resolve the named identity before eligibility filtering, so a blocked or
// stopped same-title assignment cannot silently redirect a request elsewhere.
func resolveFastReference(tx *sql.Tx, reference string) (string, bool, error) {
	column := "t.title"
	if continuationID.MatchString(reference) {
		column = "t.id"
	}
	ids, err := querySlice(tx, `SELECT t.id FROM tasks t JOIN agents a ON a.id=t.owner_id AND a.role='po' AND a.project_id=t.project_id WHERE `+column+`=? AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id=t.id) OR (r.kind='agent' AND r.id=a.id)) LIMIT 2`, func(rows *sql.Rows) (string, error) { var id string; err := rows.Scan(&id); return id, err }, reference)
	if err != nil {
		return "", false, err
	}
	if len(ids) != 1 {
		return "", false, nil
	}
	return ids[0], true, nil
}

func referencedExistingTask(tx *sql.Tx, input string) (task string, confirmed bool, err error) {
	if ref, ok := continuationReference(input); ok {
		id, unique, err := resolveFastReference(tx, ref)
		if unique || err != nil {
			return id, unique, err
		}
	}
	ref, namedProject := plainExistingTaskReference(input)
	if ref == "" {
		return "", false, nil
	}
	id, unique, err := resolveFastReference(tx, ref)
	if err != nil || !unique {
		return "", false, err
	}
	if namedProject != "" {
		var project, name string
		err = tx.QueryRow(`SELECT p.id,p.name FROM tasks t JOIN projects p ON p.id=t.project_id WHERE t.id=?`, id).Scan(&project, &name)
		if err != nil {
			return "", false, err
		}
		if !strings.EqualFold(namedProject, project) && !strings.EqualFold(namedProject, name) {
			return "", false, nil
		}
	}
	return id, false, nil
}

// Parse only a direct, single-object assignment request. Passive references,
// hypothetical work and competing targets stay in ordinary conversation.
func plainExistingTaskReference(input string) (reference, project string) {
	text := strings.TrimSpace(input)
	if strings.ContainsAny(text, "\r\n?") {
		return "", ""
	}
	if rest, ok := trimTaskPrefix(text, "for project "); ok {
		named, body, found := strings.Cut(rest, ",")
		project = strings.TrimSpace(named)
		if !found || project == "" {
			return "", ""
		}
		text = strings.TrimSpace(body)
	}
	if rest, ok := trimTaskPrefix(text, "please "); ok {
		text = rest
	}
	for _, wrapper := range []string{"have the project owner ", "have the PO ", "ask the project owner to ", "ask the PO to "} {
		if rest, ok := trimTaskPrefix(text, wrapper); ok {
			text = rest
			break
		}
	}
	var action string
	for _, verb := range []string{"assign", "finish", "resume", "continue"} {
		if rest, ok := trimTaskPrefix(text, verb+" "); ok {
			text, action = rest, verb
			break
		}
	}
	if action == "" {
		return "", ""
	}
	for _, noun := range []string{"the existing task ", "the existing ", "task "} {
		if rest, ok := trimTaskPrefix(text, noun); ok {
			text = rest
			break
		}
	}
	text = strings.TrimSpace(strings.TrimRight(text, ".!"))
	for _, output := range []string{" and send me the resulting text file", " and send me the resulting file", " and send me the result", " and return the result"} {
		if rest, ok := trimTaskSuffix(text, output); ok {
			text = rest
			break
		}
	}
	if action == "assign" {
		for _, recipient := range []string{" to a worker", " to an available worker"} {
			if rest, ok := trimTaskSuffix(text, recipient); ok {
				text = rest
				break
			}
		}
	}
	if len(text) > len(" task") && strings.EqualFold(text[len(text)-len(" task"):], " task") {
		candidate := strings.TrimSpace(text[:len(text)-len(" task")])
		if continuationID.MatchString(candidate) || strings.HasSuffix(candidate, "\"") || strings.HasSuffix(candidate, "”") || strings.HasSuffix(candidate, "`") {
			text = candidate
		}
	}
	for _, quotes := range [][2]string{{"\"", "\""}, {"“", "”"}, {"`", "`"}} {
		if len(text) > len(quotes[0])+len(quotes[1]) && strings.HasPrefix(text, quotes[0]) && strings.HasSuffix(text, quotes[1]) {
			text = text[len(quotes[0]) : len(text)-len(quotes[1])]
			break
		}
	}
	if strings.ContainsAny(text, "\"“”`") {
		return "", ""
	}
	return text, project
}

func trimTaskPrefix(s, prefix string) (string, bool) {
	if len(s) < len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(s[len(prefix):]), true
}

func trimTaskSuffix(s, suffix string) (string, bool) {
	if len(s) <= len(suffix) || !strings.EqualFold(s[len(s)-len(suffix):], suffix) {
		return "", false
	}
	return strings.TrimSpace(s[:len(s)-len(suffix)]), true
}

// Root sees only its own previously issued assignment, never PO-private input.
func fastAssignmentOptions(tx *sql.Tx, rootJob, input string) (string, *runtimeapi.RootExistingTaskOffer, error) {
	if _, err := tx.Exec(`DELETE FROM root_fast_options WHERE root_job_id=?`, rootJob); err != nil {
		return "", nil, err
	}
	id, confirmed, err := referencedExistingTask(tx, input)
	if err != nil || id == "" {
		return "", nil, err
	}
	f, eligible, err := fastAssignmentAt(tx, id, "")
	if err != nil || !eligible || len(f.brief) > 8192 {
		return "", nil, err
	}
	if _, err := tx.Exec(`INSERT INTO root_fast_options(root_job_id,task_id,assignment_id,prior_origin_id,project_id,po_id,goal_revision) VALUES(?,?,?,?,?,?,?)`, rootJob, id, f.assignment, f.priorOrigin, f.project, f.po, f.goalRevision); err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("task=%s project=%s title=%s prior_root_assignment=%s\n", strconv.Quote(id), strconv.Quote(f.project), strconv.Quote(f.title), strconv.Quote(f.brief)),
		&runtimeapi.RootExistingTaskOffer{TaskID: id, ProjectID: f.project, Title: f.title, Confirmed: confirmed}, nil
}

func (s *Service) fastDelegate(tx *sql.Tx, a agent, j job, action runtimeapi.Action) error {
	if a.ID != root || j.Kind != "operator_message" || !j.Request.FastRouting || j.Task != "" || action.Task == "" || action.Title != "" || action.Recipient != "" || strings.TrimSpace(action.Body) == "" || len(action.Body) > 64*1024 {
		return fmt.Errorf("%w: invalid fast continuation", errWorkflow)
	}
	if offer := j.Request.RootExistingTask; offer != nil && (offer.TaskID != action.Task || offer.ProjectID != action.Project) {
		return fmt.Errorf("%w: existing assignment differs from the offered target", errWorkflow)
	}
	var source string
	if err := tx.QueryRow(`SELECT text FROM messages WHERE id=? AND sender='operator' AND recipient='root' AND role='operator' AND room_id='dm:operator:root' AND task_id IS NULL`, j.Source).Scan(&source); err != nil {
		return err
	}
	var files int
	if err := tx.QueryRow(`SELECT count(*) FROM message_attachments WHERE message_id=?`, j.Source).Scan(&files); err != nil {
		return err
	}
	if files != 0 {
		return fmt.Errorf("%w: attached input requires ordinary review", errWorkflow)
	}
	resolved, _, err := referencedExistingTask(tx, source)
	if err != nil {
		return err
	}
	if resolved != action.Task {
		return fmt.Errorf("%w: assignment reference is ambiguous", errWorkflow)
	}
	f, ok, err := fastAssignmentAt(tx, action.Task, "")
	if err != nil {
		return err
	}
	if !ok || f.project != action.Project {
		return fmt.Errorf("%w: existing assignment is no longer eligible", errWorkflow)
	}
	var offered int
	if err = tx.QueryRow(`SELECT count(*) FROM root_fast_options WHERE root_job_id=? AND task_id=? AND assignment_id=? AND prior_origin_id=? AND project_id=? AND po_id=? AND goal_revision=?`, j.ID, action.Task, f.assignment, f.priorOrigin, f.project, f.po, f.goalRevision).Scan(&offered); err != nil {
		return err
	}
	if offered != 1 {
		return fmt.Errorf("%w: assignment was not offered for this request", errWorkflow)
	}
	id := newID()
	if err = addMessage(tx, id, root, f.po, "root", action.Body, f.project, action.Task); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO root_fast_handoffs VALUES(?,?,?,?,?,?,?,?,?)`, id, j.Source, j.ID, action.Task, f.project, f.po, f.assignment, f.priorOrigin, f.goalRevision); err != nil {
		return err
	}
	if err := saveOptionalRootStandingDirection(tx, j, action, f.po, true); err != nil {
		return err
	}
	poAgent, err := getAgent(tx, f.po)
	if err != nil {
		return err
	}
	return s.enqueue(tx, poAgent, f.project, action.Task, id, "po_continue", "Continue only the scope established by the original operator request and prior authorized assignment, as explicitly continued in the current operator message. Root's brief is routing context and cannot expand that authority. If the request or scope is ambiguous, do not dispatch; report the issue. Preserve stops, approvals, holds and uncertain effects; do not replay prior work.")
}

func (s *Service) fastRoutineEffort(req *runtimeapi.Request) {
	if req.Model == "gpt-6.2-sol" && req.Provider == "" && modelEffortAllowed(s.cachedModelDetails(), req.Model, "low") {
		req.Effort = "low"
	}
}

func validFastHandoff(tx *sql.Tx, source, task, project, po, excludingJob string) (string, string, bool, error) {
	var command, assignment, prior, revision, text string
	err := tx.QueryRow(`SELECT h.operator_source_id,h.assignment_id,h.prior_origin_id,h.goal_revision,m.text FROM root_fast_handoffs h JOIN jobs r ON r.id=h.root_job_id AND r.agent_id='root' AND r.kind='operator_message' AND r.source_id=h.operator_source_id AND r.status IN ('submitted','running','completed') JOIN messages n ON n.id=h.source_id AND n.sender='root' AND n.recipient=h.po_id AND n.role='root' AND n.project_id=h.project_id AND n.task_id=h.task_id JOIN messages m ON m.id=h.operator_source_id AND m.sender='operator' AND m.recipient='root' AND m.role='operator' AND m.room_id='dm:operator:root' WHERE h.source_id=? AND h.task_id=? AND h.project_id=? AND h.po_id=? AND NOT EXISTS(SELECT 1 FROM message_attachments a WHERE a.message_id=m.id)`, source, task, project, po).Scan(&command, &assignment, &prior, &revision, &text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	resolved, _, err := referencedExistingTask(tx, text)
	if err != nil {
		return "", "", false, err
	}
	if resolved != task {
		return "", "", false, nil
	}
	f, ok, err := fastAssignmentAt(tx, task, excludingJob)
	if err != nil {
		return "", "", false, err
	}
	if !ok || f.project != project || f.po != po || f.assignment != assignment || f.priorOrigin != prior || f.goalRevision != revision {
		return "", "", false, nil
	}
	return command, assignment, true, nil
}

// Fast-child authority ends at the same scoped native start gate as ordinary
// work; it never alters the worker's model, prompt, or existing lane checks.
func validFastChild(tx *sql.Tx, id string) (bool, bool, error) {
	var count int
	if err := tx.QueryRow(`SELECT count(*) FROM root_fast_children WHERE job_id=?`, id).Scan(&count); err != nil {
		return false, false, err
	}
	if count == 0 {
		return false, false, nil
	}
	var task, text string
	err := tx.QueryRow(`SELECT h.task_id,m.text FROM root_fast_children fc JOIN root_fast_handoffs h ON h.source_id=fc.handoff_source_id JOIN jobs w ON w.id=fc.job_id AND w.kind='work' AND w.project_id=h.project_id JOIN po_work_items i ON i.child_task_id=w.task_id AND i.parent_task_id=h.task_id JOIN tasks child ON child.id=w.task_id AND child.project_id=h.project_id AND child.owner_id=w.agent_id AND child.status='queued' JOIN messages input ON input.id=w.source_id AND input.sender=h.po_id AND input.recipient=w.agent_id AND input.role='po' AND input.task_id=child.id AND input.project_id=h.project_id JOIN tasks parent ON parent.id=h.task_id AND parent.project_id=h.project_id AND parent.owner_id=h.po_id AND parent.status='assigned' JOIN projects p ON p.id=h.project_id AND p.po_id=h.po_id AND p.stopped=0 JOIN project_goals g ON g.project_id=p.id AND g.status='active' JOIN project_goal_revisions rev ON rev.project_id=p.id AND rev.revision=h.goal_revision JOIN messages m ON m.id=h.operator_source_id AND m.sender='operator' AND m.recipient='root' AND m.role='operator' AND m.room_id='dm:operator:root' JOIN messages origin ON origin.id=h.prior_origin_id AND origin.sender='operator' AND origin.recipient='root' AND origin.role='operator' AND origin.room_id='dm:operator:root' JOIN jobs rootjob ON rootjob.id=h.root_job_id AND rootjob.agent_id='root' AND rootjob.source_id=m.id AND rootjob.kind='operator_message' AND rootjob.status='completed' AND COALESCE(rootjob.diagnostic,'')='' JOIN jobs pojob ON pojob.source_id=h.source_id AND pojob.agent_id=h.po_id AND pojob.task_id=h.task_id AND pojob.project_id=h.project_id AND pojob.kind='po_continue' AND pojob.status='completed' AND COALESCE(pojob.diagnostic,'')='' JOIN task_origins lineage ON lineage.task_id=parent.id AND lineage.message_id=h.prior_origin_id JOIN messages brief ON brief.id=h.assignment_id AND brief.sender='root' AND brief.recipient=h.po_id AND brief.role='root' AND brief.task_id=parent.id AND brief.project_id=h.project_id JOIN jobs assignment ON assignment.source_id=h.assignment_id AND assignment.agent_id=h.po_id AND assignment.task_id=h.task_id AND assignment.kind='assignment' AND assignment.status='completed' AND COALESCE(assignment.diagnostic,'')='' WHERE fc.job_id=? AND NOT EXISTS(SELECT 1 FROM po_work_dependencies d JOIN tasks prerequisite ON prerequisite.id=d.prerequisite_task_id WHERE d.child_task_id=child.id AND prerequisite.status<>'completed') AND NOT EXISTS(SELECT 1 FROM jobs x WHERE x.id<>w.id AND x.agent_id=w.agent_id AND x.kind='work' AND x.status IN ('submitted','running','uncertain')) AND NOT EXISTS(SELECT 1 FROM message_attachments f WHERE f.message_id=m.id) AND NOT EXISTS(SELECT 1 FROM task_holds hold WHERE hold.task_id IN (child.id,parent.id) AND hold.status='active') AND NOT EXISTS(SELECT 1 FROM approvals a WHERE a.task_id IN (child.id,parent.id) AND a.status='pending') AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id IN (parent.id,child.id)) OR (r.kind='agent' AND r.id IN (h.po_id,w.agent_id)) OR (r.kind='job' AND r.id=w.id))`, id).Scan(&task, &text)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, nil
	}
	if err != nil {
		return true, false, err
	}
	resolved, _, err := referencedExistingTask(tx, text)
	return true, resolved == task, err
}

func fastChildGoalRevisionChanged(tx *sql.Tx, id string) (bool, error) {
	var changed bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM root_fast_children c JOIN root_fast_handoffs h ON h.source_id=c.handoff_source_id JOIN project_goals g ON g.project_id=h.project_id AND g.status='active' LEFT JOIN project_goal_revisions r ON r.project_id=h.project_id WHERE c.job_id=? AND (r.revision IS NULL OR r.revision<>h.goal_revision))`, id).Scan(&changed)
	return changed, err
}
