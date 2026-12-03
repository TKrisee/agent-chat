package service

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const maxCitedAcceptedReports = 8
const maxCitedAcceptedReportFiles = 32

var citedReportUUID = regexp.MustCompile(`\b[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\b`)

func citedAcceptedReportFileOffer(tx *sql.Tx, j job) (string, error) {
	if !j.Request.ReferenceSelection || !j.Request.InitialProjectPlan || !ordinarySnapshotPlanning(j) {
		return "", nil
	}
	var assignment, brief string
	err := tx.QueryRow(`
		SELECT m.id,m.text FROM direct_root_assignments d
		JOIN messages m ON m.id=d.assignment_id AND m.task_id=d.task_id AND m.project_id=d.project_id
			AND m.sender='root' AND m.recipient=d.po_id AND m.role='root' AND m.room_id=?
		WHERE d.task_id=? AND d.project_id=? AND d.po_id=?`,
		directRoom(root, j.Agent), j.Task, j.Project, j.Agent).Scan(&assignment, &brief)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var pinned bool
	for _, msg := range j.Request.Context {
		if msg.ID == assignment && msg.Sender == root && msg.Role == "root" {
			pinned = true
			break
		}
	}
	if !pinned {
		return "", nil
	}
	matches := citedReportUUID.FindAllString(brief, 64)
	if len(matches) == 0 {
		return "", nil
	}
	current, err := projectPlanCurrent(tx, j)
	if err != nil || !current {
		return "", err
	}
	seen := map[string]bool{}
	reports, total := 0, 0
	var offer strings.Builder
	for _, id := range matches {
		if reports == maxCitedAcceptedReports || total == maxCitedAcceptedReportFiles {
			break
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		files, err := citedAcceptedReportFiles(tx, j, id)
		if err != nil {
			return "", err
		}
		before := total
		for _, file := range files {
			if total >= maxCitedAcceptedReportFiles {
				break
			}
			eligible, err := reviewedWorkerReferenceEligible(tx, file.id, j.Project, j.Agent, file.receipt, file.review)
			if err != nil {
				return "", err
			}
			if !eligible {
				continue
			}
			fmt.Fprintf(&offer, "Reviewed report %s · original worker receipt %s · attachment %s name=%s type=%s bytes=%d\n",
				id, file.receipt, file.id, snapshotQuote(file.name, 240), snapshotQuote(file.media, 128), file.size)
			total++
		}
		if total > before {
			reports++
		}
	}
	if total == 0 {
		return "", nil
	}
	return "\n\nEligible files from accepted reports cited by the pinned Root assignment (metadata only):\n" +
		offer.String() + "Use only relevant exact attachment IDs in queue_work_item reference_ids. The service will recheck eligibility and stage selected files for that worker.\n", nil
}

type citedReportFile struct {
	id, name, media, receipt, review string
	size                             int
}

func citedAcceptedReportFiles(tx *sql.Tx, j job, report string) ([]citedReportFile, error) {
	return querySlice(tx, `
		SELECT DISTINCT file.id,file.name,file.media_type,length(file.content),review.source_id,review.id
		FROM accepted_task_reports accepted
		JOIN tasks child ON child.id=accepted.task_id AND child.project_id=? AND child.owner_id=? AND child.status='completed'
		JOIN po_work_items i ON i.child_task_id=child.id
		JOIN tasks parent ON parent.id=i.parent_task_id AND parent.project_id=child.project_id AND parent.owner_id=child.owner_id
		JOIN messages m ON m.id=accepted.message_id AND m.task_id=child.id AND m.project_id=child.project_id
			AND m.sender=child.owner_id AND m.recipient=child.owner_id AND m.role='po' AND m.room_id=?
		JOIN jobs review ON review.id=accepted.job_id AND review.task_id=child.id AND review.project_id=child.project_id
			AND review.agent_id=child.owner_id AND review.kind='review' AND review.status='completed' AND COALESCE(review.diagnostic,'')=''
		JOIN message_attachments report_files ON report_files.message_id=m.id
		JOIN attachments file ON file.id=report_files.attachment_id AND length(file.content)<=?
		WHERE accepted.message_id=?
			AND EXISTS(SELECT 1 FROM message_attachments original_files
				WHERE original_files.message_id=review.source_id AND original_files.attachment_id=file.id)
			AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='task' AND r.id=parent.id)
		ORDER BY file.id LIMIT ?`, func(r *sql.Rows) (citedReportFile, error) {
		var file citedReportFile
		err := r.Scan(&file.id, &file.name, &file.media, &file.size, &file.receipt, &file.review)
		return file, err
	}, j.Project, j.Agent, directRoom(j.Agent, j.Agent), maxAttachment, report, maxCitedAcceptedReportFiles)
}
