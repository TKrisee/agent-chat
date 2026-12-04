package service

import (
	"database/sql"
	"reflect"
	"strings"
	"unicode"

	"agentchat/src/internal/runtimeapi"
)

const recoveredStalledReviewUnsupportedAction = "a recovered backlog review permits only acceptance, a report, or progress"

func upgradedStalledReceiptSource(tx *sql.Tx, j job) *sql.Row {
	return tx.QueryRow(`SELECT upgrade.original_receipt_id
		FROM stalled_receipt_revision_upgrades upgrade
		JOIN jobs fresh ON fresh.id=upgrade.review_job_id AND fresh.source_id=?
		JOIN jobs previous ON previous.id=upgrade.legacy_review_job_id AND previous.task_id=fresh.task_id
		  AND previous.project_id=fresh.project_id AND previous.agent_id=fresh.agent_id AND previous.kind='review'
		  AND previous.status='completed' AND previous.diagnostic=? AND previous.result IS NOT NULL
		JOIN backlog_stalled_review_recoveries legacy ON legacy.review_job_id=previous.id
		JOIN jobs original ON original.id=legacy.failed_job_id AND original.source_id=upgrade.original_receipt_id
		  AND original.task_id=fresh.task_id AND original.project_id=fresh.project_id AND original.agent_id=fresh.agent_id
		JOIN independent_review_workspaces previous_custody ON previous_custody.job_id=previous.id
		  AND previous_custody.receipt_id=original.source_id AND previous_custody.blocked=0
		JOIN independent_review_workspaces fresh_custody ON fresh_custody.job_id=fresh.id
		  AND fresh_custody.receipt_id=previous_custody.receipt_id AND fresh_custody.work_job_id=previous_custody.work_job_id
		  AND fresh_custody.uncertain_job_id=previous_custody.uncertain_job_id AND fresh_custody.blocked=0
		WHERE fresh.id=? AND fresh.project_id=? AND fresh.task_id=? AND fresh.agent_id=?
          AND NOT EXISTS(SELECT 1 FROM project_team_retired retired WHERE (retired.kind='job' AND retired.id IN (fresh.id,previous.id,original.id))
           OR (retired.kind='task' AND retired.id=fresh.task_id) OR (retired.kind='agent' AND retired.id=fresh.agent_id))`,
		j.Source, recoveredStalledReviewUnsupportedAction, j.ID, j.Project, j.Task, j.Agent)
}

func (s *Service) reconcileStalledReceiptRevisionUpgrades(tx *sql.Tx, project string) error {
	old, err := querySlice(tx, `SELECT j.id,j.agent_id,j.project_id,j.task_id,j.source_id,j.kind,j.status,j.request,j.result,custody.receipt_id
		FROM backlog_stalled_review_recoveries legacy
		JOIN jobs j ON j.id=legacy.review_job_id AND j.kind='review' AND j.status='completed'
		 AND j.diagnostic=? AND j.result IS NOT NULL
		JOIN backlog_stall_preparation_rows slice ON slice.child_id=j.task_id
		JOIN tasks child ON child.id=j.task_id AND child.status='blocked' AND child.owner_id=j.agent_id
		JOIN independent_review_workspaces custody ON custody.job_id=j.id AND custody.blocked=0
		JOIN jobs original ON original.id=legacy.failed_job_id AND original.source_id=custody.receipt_id
		  AND original.task_id=j.task_id AND original.agent_id=j.agent_id AND original.project_id=j.project_id
		JOIN messages receipt ON receipt.id=custody.receipt_id AND receipt.task_id=j.task_id AND receipt.project_id=j.project_id
		JOIN workflow_notices blocked ON blocked.event_key='blocked:'||j.id AND blocked.project_id=j.project_id
		WHERE (?='' OR j.project_id=?)
		  AND (SELECT count(*) FROM job_attempt_timing a WHERE a.job_id=j.id)=1
		  AND EXISTS(SELECT 1 FROM job_attempt_timing a WHERE a.job_id=j.id AND a.invoked_at>0
		   AND a.returned_at>=a.invoked_at AND a.settled_at>=a.returned_at AND a.outcome='completed')
		  AND NOT EXISTS(SELECT 1 FROM stalled_receipt_revision_upgrades u WHERE u.legacy_review_job_id=j.id OR u.original_receipt_id=receipt.id)
		  AND NOT EXISTS(SELECT 1 FROM stalled_receipt_revisions r WHERE r.prior_receipt_id=receipt.id)
		  AND NOT EXISTS(SELECT 1 FROM accepted_task_reports r WHERE r.task_id=j.task_id)
		  AND NOT EXISTS(SELECT 1 FROM messages later WHERE later.task_id=j.task_id AND later.sender=j.agent_id AND later.role='po' AND later.seq>receipt.seq)
		  AND NOT EXISTS(SELECT 1 FROM jobs later WHERE later.task_id=j.task_id AND later.id<>j.id
		   AND (later.rowid>j.rowid OR later.status IN ('pending','submitted','running','uncertain')))
		ORDER BY j.rowid`, func(r *sql.Rows) (stalledUpgradeCandidate, error) {
		var c stalledUpgradeCandidate
		err := r.Scan(&c.ID, &c.Agent, &c.Project, &c.Task, &c.Source, &c.Kind, &c.Status, &c.request, &c.result, &c.receipt)
		return c, err
	}, recoveredStalledReviewUnsupportedAction, project, project)
	if err != nil {
		return err
	}
	for _, c := range old {
		if c.decodeRequest() != nil || c.Request.ReceiptRevision != nil || c.Request.StalledReceiptRecovery != "" ||
			!c.Request.IndependentReviewIsolation || c.Request.BlockedParentReceiptReview || c.Request.ReceiptEvidenceReassessment ||
			c.Request.Provider != "" || c.Request.ProviderID != "" || c.Request.Scratch != "" {
			continue
		}
		result, err := decodePersistedResult(c.result)
		if err != nil || !legacyUnsupportedStalledDisposition(c.Project, result) {
			continue
		}
		po, err := getAgent(tx, c.Agent)
		if err != nil {
			return err
		}
		if po.Role != "po" || po.Project != c.Project || po.Provider != "" || po.Model != c.Request.Model {
			continue
		}
		if err := s.enqueueStalledSliceReviewRecovery(tx, c.job, po, nil, false, c.receipt, ""); err != nil {
			return err
		}
	}
	return nil
}

type stalledUpgradeCandidate struct {
	rawJob
	result  []byte
	receipt string
}

// Only the unsupported local disposition is proof. It must not be replayed as
// a hold or interpreted as a correction request.
func legacyUnsupportedStalledDisposition(project string, result runtimeapi.Result) bool {
	if len(result.Attachments) != 0 || len(result.Actions) != 1 {
		return false
	}
	action := result.Actions[0]
	if action.Type != "hold_task" || (action.Project != "" && action.Project != project) || strings.TrimSpace(action.Body) == "" {
		return false
	}
	if len(action.Title) > 250 || strings.TrimSpace(action.Title) != action.Title ||
		strings.IndexFunc(action.Title, unicode.IsControl) != -1 {
		return false
	}
	action.Type, action.Project, action.Title, action.Body = "", "", "", ""
	if len(action.DependsOn) == 0 {
		action.DependsOn = nil
	}
	if len(action.ReferenceIDs) == 0 {
		action.ReferenceIDs = nil
	}
	return reflect.DeepEqual(action, runtimeapi.Action{})
}
