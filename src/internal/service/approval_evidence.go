package service

import (
	"fmt"
	"path/filepath"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

// approvalAttachmentIDs binds only current PO-visible direct-child receipts to
// an explicit approval request. The blob stays in managed storage.
func (s *Service) approvalAttachmentIDs(tx attachmentQuerier, j job, result runtimeapi.Result) ([]string, error) {
	if j.Request.Role != "po" || j.Project == "" || j.Task == "" || len(result.Actions) != 1 || result.Actions[0].Type != "request_approval" {
		return nil, nil
	}
	rows, err := tx.Query(`SELECT DISTINCT a.id,a.name,a.media_type FROM tasks parent
 JOIN projects p ON p.id=parent.project_id AND p.po_id=parent.owner_id AND p.stopped=0
 JOIN po_work_items i ON i.parent_task_id=parent.id
 JOIN tasks child ON child.id=i.child_task_id AND child.project_id=p.id AND child.status='completed' AND child.owner_id=p.po_id
 JOIN messages m ON m.task_id=child.id AND m.project_id=p.id AND m.recipient=p.po_id AND m.role='worker'
  AND m.room_id='dm:'||CASE WHEN m.sender<m.recipient THEN m.sender||':'||m.recipient ELSE m.recipient||':'||m.sender END
 JOIN agents worker ON worker.id=m.sender AND worker.role='worker' AND worker.project_id=p.id
 JOIN jobs work ON work.id=(SELECT latest.id FROM jobs latest WHERE latest.task_id=child.id AND latest.project_id=p.id AND latest.kind='work' ORDER BY latest.rowid DESC LIMIT 1)
  AND work.agent_id=worker.id AND work.status='completed' AND COALESCE(work.diagnostic,'')=''
 JOIN messages input ON input.id=work.source_id AND input.task_id=child.id AND input.project_id=p.id AND m.seq>input.seq
 JOIN jobs review ON review.source_id=m.id AND review.kind='review' AND review.task_id=child.id AND review.project_id=p.id AND review.agent_id=p.po_id AND review.status='completed' AND COALESCE(review.diagnostic,'')='' AND review.rowid>work.rowid
 JOIN message_attachments link ON link.message_id=m.id JOIN attachments a ON a.id=link.attachment_id
 WHERE parent.id=? AND p.id=? AND p.po_id=?
 AND (SELECT count(*) FROM jobs x WHERE x.task_id=child.id AND x.kind='work')=1
 AND (SELECT count(*) FROM messages x WHERE x.task_id=child.id AND x.project_id=p.id AND x.sender=worker.id AND x.recipient=p.po_id AND x.role='worker')=1
 AND m.id=(SELECT latest.id FROM messages latest WHERE latest.task_id=child.id AND latest.project_id=p.id AND latest.sender=worker.id AND latest.recipient=p.po_id AND latest.role='worker' ORDER BY latest.seq DESC LIMIT 1)
 AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE (r.kind='task' AND r.id IN (parent.id,child.id)) OR (r.kind='agent' AND r.id IN (worker.id,p.po_id)) OR (r.kind='job' AND r.id IN (work.id,review.id)))`, j.Task, j.Project, j.Agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	allowed := map[string]runtimeapi.AttachmentRef{}
	for rows.Next() {
		var ref runtimeapi.AttachmentRef
		if err = rows.Scan(&ref.ID, &ref.Name, &ref.MediaType); err != nil {
			return nil, err
		}
		ref.Path = filepath.Join(s.dir, "attachments", ref.ID)
		allowed[ref.Path] = ref
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	pinned := map[string]runtimeapi.AttachmentRef{}
	for _, message := range j.Request.Context {
		for _, ref := range message.Attachments {
			if existing, ok := allowed[ref.Path]; ok && existing.ID == ref.ID && existing.Name == ref.Name && existing.MediaType == ref.MediaType {
				pinned[ref.Path] = existing
			}
		}
	}
	var ids []string
	seen := map[string]bool{}
	for _, ref := range result.Attachments {
		path := filepath.Clean(ref.Path)
		managed := filepath.Dir(path) == filepath.Join(s.dir, "attachments")
		if !managed {
			continue
		}
		known, ok := pinned[path]
		if !ok || path != ref.Path || known.MediaType == "" || ref.MediaType != known.MediaType || strings.TrimSpace(ref.Name) == "" || seen[known.ID] {
			return nil, fmt.Errorf("%w: approval evidence is not an authorized direct-child receipt attachment", errWorkflow)
		}
		seen[known.ID] = true
		ids = append(ids, known.ID)
	}
	return ids, nil
}
