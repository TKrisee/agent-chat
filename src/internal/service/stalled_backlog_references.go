package service

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"agentchat/src/internal/runtimeapi"
)

// Offer only explicitly shared operator originals on this exact saved parent.
// The planner receives metadata. Only selected child assignments receive bytes.
func stalledBacklogReferences(tx *sql.Tx, project, parent, po string) ([]runtimeapi.BacklogReference, error) {
	seeds, err := querySlice(tx, `SELECT a.id,a.name,length(a.content)
		FROM attachments a JOIN messages original ON original.id=a.message_id AND original.sender='operator' AND original.role='operator'
		JOIN attachment_shares share ON share.attachment_id=a.id JOIN messages grant ON grant.id=share.message_id
		WHERE grant.sender='operator' AND grant.role='operator' AND grant.room_id=? AND grant.recipient=?
		 AND grant.project_id=? AND grant.task_id=? AND length(a.content) BETWEEN 1 AND ?
		GROUP BY a.id ORDER BY min(grant.seq) DESC,a.id LIMIT ?`,
		func(row *sql.Rows) (runtimeapi.BacklogReference, error) {
			var ref runtimeapi.BacklogReference
			err := row.Scan(&ref.ID, &ref.Name, &ref.Bytes)
			return ref, err
		}, directRoom(operator, po), po, project, parent, maxAttachment, runtimeapi.MaxBacklogReferences)
	if err != nil {
		return nil, err
	}
	var refs []runtimeapi.BacklogReference
	total := 0
	for _, ref := range seeds {
		if total+ref.Bytes > maxAttachmentBytes {
			continue
		}
		var content []byte
		if err := tx.QueryRow("SELECT content FROM attachments WHERE id=?", ref.ID).Scan(&content); err != nil {
			return nil, err
		}
		ref.SHA256 = fmt.Sprintf("%x", sha256.Sum256(content))
		refs = append(refs, ref)
		total += ref.Bytes
	}
	return refs, nil
}

func currentStalledReference(tx *sql.Tx, j job, po, id string, content []byte) (bool, error) {
	ref := runtimeapi.BacklogReference{ID: id, SHA256: fmt.Sprintf("%x", sha256.Sum256(content)), Bytes: len(content)}
	var granted bool
	err := tx.QueryRow(`SELECT a.name,EXISTS(SELECT 1 FROM attachment_shares share JOIN messages grant ON grant.id=share.message_id
		WHERE share.attachment_id=a.id AND grant.sender='operator' AND grant.role='operator' AND grant.room_id=?
		 AND grant.recipient=? AND grant.project_id=? AND grant.task_id=?)
		FROM attachments a JOIN messages original ON original.id=a.message_id AND original.sender='operator' AND original.role='operator'
		WHERE a.id=?`, directRoom(operator, po), po, j.Project, j.Task, id).Scan(&ref.Name, &granted)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return granted && slices.Contains(j.Request.BacklogPlan.References, ref), err
}

// The common worker start gate verifies staged bytes. Resolve the saved-slice
// authorizer to its exact parent here, since the planner job itself is taskless.
func (s *Service) verifyStalledBacklogReferences(tx *sql.Tx, worker job, groups map[string][]string) (bool, error) {
	var authorizer, parent, po, issue, revision string
	var payload []byte
	err := tx.QueryRow(`SELECT j.id,b.parent_id,b.po_id,row.issue_id,row.revision,j.result
		FROM backlog_stall_preparation_rows row JOIN backlog_snapshots b ON b.id=row.snapshot_id AND b.project_id=?
		JOIN jobs j ON j.id=row.job_id AND j.project_id=b.project_id AND j.agent_id=b.po_id AND j.kind='po_backlog_plan'
		 AND j.status='completed' AND COALESCE(j.diagnostic,'')=''
		JOIN po_work_items item ON item.child_task_id=row.child_id AND item.parent_task_id=b.parent_id
		JOIN messages assignment ON assignment.id=? AND assignment.task_id=row.child_id AND assignment.project_id=b.project_id
		 AND assignment.sender=b.po_id AND assignment.recipient=? AND assignment.role='po'
		JOIN agents recipient ON recipient.id=assignment.recipient AND recipient.project_id=b.project_id AND recipient.role='worker'
		JOIN tasks child ON child.id=row.child_id AND child.project_id=b.project_id AND child.owner_id=recipient.id
		WHERE row.child_id=? AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id IN (j.id,?))`,
		worker.Project, worker.Source, worker.Agent, worker.Task, worker.ID).Scan(&authorizer, &parent, &po, &issue, &revision, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	j, err := referenceAuthorizingJob(tx, authorizer)
	if err != nil {
		return true, err
	}
	if len(groups) == 0 && (j.Request.BacklogPlan == nil || len(j.Request.BacklogPlan.References) == 0) {
		return true, nil
	}
	bound, current, err := stalledBacklogSliceCurrent(tx, worker)
	if err != nil {
		return true, err
	}
	if !bound || !current {
		return true, invalidWorkerReference("saved preparation authority changed")
	}
	j.Task = parent
	result, err := decodePersistedResult(payload)
	if err != nil || !runtimeapi.ValidBacklogPreparationOnlyResult(j.Request, result) {
		return true, invalidWorkerReference("saved preparation authorization invalid")
	}
	for _, action := range result.Actions {
		if action.BacklogIssueID != issue || action.BacklogIssueRevision != revision || action.Recipient != worker.Agent {
			continue
		}
		selected := slices.Clone(action.ReferenceIDs)
		slices.Sort(selected)
		if len(groups) > 1 || !slices.Equal(selected, groups[authorizer]) || (len(selected) == 0 && len(groups) != 0) {
			return true, invalidWorkerReference("saved preparation reference selection changed")
		}
		return true, s.shareWorkerReferences(tx, j, agent{ID: po}, worker.Source, selected, false)
	}
	return true, invalidWorkerReference("saved preparation selection missing")
}
