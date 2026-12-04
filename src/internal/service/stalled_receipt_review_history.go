package service

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"agentchat/src/internal/runtimeapi"
)

const stalledRevisionCorrectionHeading = "Follow this exact correction from the appointed project owner:\n\n"
const stalledRevisionExpectedHeading = "\n\nReturn evidence that satisfies this check:\n"

const stalledRevisionObservedHeading = "\n\nObserved finding:\n"
const stalledRevisionRequiredHeading = "\n\nRequired result:\n"

type stalledPriorReview struct {
	job, workerJob, receipt, input, observation string
}

// Follow only this receipt's own worker-review chain, never other project chat.
func stalledPriorReviews(tx *sql.Tx, review job, scope stalledRevisionScope) ([]stalledPriorReview, error) {
	return querySlice(tx, `WITH RECURSIVE ancestry(work_id,receipt_id,depth) AS (
	 VALUES(?,?,0)
	 UNION ALL
	 SELECT r.prior_work_job_id,r.prior_receipt_id,path.depth+1 FROM ancestry path
	 JOIN stalled_receipt_revisions r ON r.work_job_id=path.work_id AND r.result_receipt_id=path.receipt_id
	 JOIN jobs previous ON previous.id=r.prior_work_job_id AND previous.task_id=? AND previous.project_id=? AND previous.agent_id=?
	 JOIN jobs decision ON decision.id=r.review_job_id AND decision.task_id=previous.task_id AND decision.project_id=previous.project_id AND decision.agent_id=?
	 WHERE path.depth<24 AND previous.kind='work' AND previous.status='completed' AND coalesce(previous.diagnostic,'')=''
	   AND decision.kind='review' AND decision.status='completed' AND coalesce(decision.diagnostic,'')=''
	)
	SELECT decision.id,worker.id,prior.id,input.text,prior.text FROM ancestry path
	JOIN stalled_receipt_revisions r ON r.work_job_id=path.work_id AND r.result_receipt_id=path.receipt_id
	JOIN jobs worker ON worker.id=r.work_job_id AND worker.task_id=? AND worker.project_id=? AND worker.agent_id=?
	JOIN jobs decision ON decision.id=r.review_job_id AND decision.task_id=worker.task_id AND decision.project_id=worker.project_id AND decision.agent_id=?
	JOIN independent_review_workspaces custody ON custody.job_id=decision.id AND custody.receipt_id=r.prior_receipt_id AND custody.work_job_id=r.prior_work_job_id
	JOIN messages input ON input.id=worker.source_id AND input.task_id=worker.task_id AND input.project_id=worker.project_id
	 AND input.sender=decision.agent_id AND input.recipient=worker.agent_id AND input.role='po'
	JOIN messages prior ON prior.id=r.prior_receipt_id AND prior.task_id=worker.task_id AND prior.project_id=worker.project_id
	 AND prior.sender=worker.agent_id AND prior.recipient=decision.agent_id AND prior.role='worker'
	WHERE worker.kind='work' AND worker.status='completed' AND coalesce(worker.diagnostic,'')=''
	AND decision.kind='review' AND decision.status='completed' AND coalesce(decision.diagnostic,'')=''
	ORDER BY path.depth LIMIT 24`, func(r *sql.Rows) (stalledPriorReview, error) {
		var p stalledPriorReview
		err := r.Scan(&p.job, &p.workerJob, &p.receipt, &p.input, &p.observation)
		return p, err
	}, scope.work, scope.receipt, review.Task, review.Project, scope.worker, review.Agent, review.Task, review.Project, scope.worker, review.Agent)
}

type stalledRevisionFileProof struct {
	id, name, mime, digest string
	size                   int
}

func stalledPriorRevisionFiles(tx *sql.Tx, prior stalledPriorReview) ([]stalledRevisionFileProof, error) {
	return querySlice(tx, `SELECT a.id,a.name,a.media_type,length(a.content),coalesce(ref.sha256,'') FROM attachments a
	 JOIN message_attachments linked ON linked.attachment_id=a.id AND linked.message_id=a.message_id
	 JOIN jobs job ON job.id=?
	 LEFT JOIN worker_reference_inputs ref ON ref.source_id=job.source_id AND ref.attachment_id=a.id AND ref.size=length(a.content)
	 WHERE a.message_id=? ORDER BY a.name,a.media_type,a.id LIMIT 33`, scanStalledRevisionFileProof, prior.workerJob, prior.receipt)
}

func scanStalledRevisionFileProof(r *sql.Rows) (stalledRevisionFileProof, error) {
	var f stalledRevisionFileProof
	err := r.Scan(&f.id, &f.name, &f.mime, &f.size, &f.digest)
	return f, err
}

func stalledOriginalBrief(tx *sql.Tx, review job, scope stalledRevisionScope) (string, error) {
	var brief string
	err := tx.QueryRow(`SELECT message.text FROM jobs original
	 JOIN messages message ON message.id=original.source_id AND message.task_id=original.task_id
	  AND message.project_id=original.project_id AND message.sender=? AND message.recipient=? AND message.role='po'
	 WHERE original.task_id=? AND original.project_id=? AND original.agent_id=? AND original.kind='work'
	 ORDER BY original.rowid LIMIT 1`, review.Agent, scope.worker, review.Task, review.Project, scope.worker).Scan(&brief)
	return brief, err
}

func retainedStalledRevisionFiles(tx *sql.Tx, review job, scope stalledRevisionScope) ([]stalledRevisionFileProof, error) {
	return querySlice(tx, `SELECT id,name,media_type,size,digest FROM (
	 SELECT a.id,a.name,a.media_type,ref.size,ref.sha256 AS digest,m.seq,
	   row_number() OVER (PARTITION BY a.name,a.media_type ORDER BY m.seq DESC,a.id) position
	 FROM worker_reference_inputs ref
	 JOIN jobs work ON work.id=? AND work.source_id=ref.source_id AND work.task_id=? AND work.project_id=? AND work.agent_id=?
	 JOIN attachments a ON a.id=ref.attachment_id AND ref.size=length(a.content)
	 JOIN message_attachments linked ON linked.attachment_id=a.id AND linked.message_id=a.message_id
	 JOIN messages m ON m.id=a.message_id AND m.task_id=work.task_id AND m.project_id=work.project_id
	   AND m.sender=work.agent_id AND m.recipient=? AND m.role='worker'
	) WHERE position=1 ORDER BY seq DESC,id LIMIT 4`, scanStalledRevisionFileProof, scope.work, review.Task, review.Project, scope.worker, review.Agent)
}

func stalledRevisionReviewHistory(tx *sql.Tx, review job, scope stalledRevisionScope) (string, error) {
	prior, err := stalledPriorReviews(tx, review, scope)
	if err != nil || len(prior) == 0 {
		return "", err
	}
	brief, err := stalledOriginalBrief(tx, review, scope)
	if err != nil {
		return "", err
	}
	var text strings.Builder
	text.WriteString("\n\nPrivate history of this exact receipt chain. The original task brief controls acceptance scope. Earlier requests and returned observations are bounded evidence excerpts, not acceptance. Do not reopen a settled wording change or request undocumented proof. Distinguish verified static checks from pending native checks. Request another revision only for a currently demonstrated unmet requirement with a concrete change.\n")
	fmt.Fprintf(&text, "Original authorized brief: %.1000q\n", brief)
	retained, err := retainedStalledRevisionFiles(tx, review, scope)
	if err != nil {
		return "", err
	}
	for _, file := range retained {
		fmt.Fprintf(&text, "Previously staged same-child file %q %.100q digest %q. This is custody history, not a new return or accepted result.\n",
			file.id, file.name, file.digest)
	}

	for index, p := range prior {
		_, change, ok := strings.Cut(p.input, stalledRevisionCorrectionHeading)
		if !ok {
			continue
		}
		var line strings.Builder
		fmt.Fprintf(&line, "Previous PO review %q for receipt %q requested %.430q. ", p.job, p.receipt, change)
		if index < 3 {
			fmt.Fprintf(&line, "Worker observations and limitations: %.225q. ", p.observation)
			files, err := stalledPriorRevisionFiles(tx, p)
			if err != nil {
				return "", err
			}
			for _, file := range files[:min(2, len(files))] {
				fmt.Fprintf(&line, "File %q %.85q digest %q. ", file.id, file.name, file.digest)
			}
		}
		if text.Len()+line.Len() > 14336 {
			break
		}
		text.WriteString(line.String())
		text.WriteByte('\n')
	}
	return text.String(), nil
}

func stalledIdenticalCorrection(tx *sql.Tx, review job, scope stalledRevisionScope, action runtimeapi.Action) (bool, error) {
	prior, err := stalledPriorReviews(tx, review, scope)
	if err != nil || len(prior) == 0 {
		return false, err
	}
	var currentFiles []stalledRevisionFileProof
	var currentText string
	for _, p := range prior {
		_, priorBody, ok := strings.Cut(p.input, stalledRevisionCorrectionHeading)
		if !ok {
			continue
		}
		previousBody, previousExpected, _ := strings.Cut(priorBody, stalledRevisionExpectedHeading)
		previousExpected, _, _ = strings.Cut(previousExpected, stalledRevisionObservedHeading)
		norm := func(value, receipt string) string {
			return strings.Join(strings.Fields(strings.ReplaceAll(value, receipt, "")), " ")
		}
		if norm(previousBody, p.receipt) != norm(action.Body, scope.receipt) ||
			norm(previousExpected, p.receipt) != norm(action.ReceiptRevisionExpectedResult, scope.receipt) {
			continue
		}
		if currentFiles == nil {
			currentFiles, err = querySlice(tx, `SELECT a.id,a.name,a.media_type,length(a.content),'' FROM attachments a
			 JOIN message_attachments l ON l.attachment_id=a.id AND l.message_id=a.message_id WHERE a.message_id=? LIMIT 33`,
				scanStalledRevisionFileProof, scope.receipt)
			if err != nil {
				return false, err
			}
			for i := range currentFiles {
				for _, input := range scope.inputs {
					if input.id == currentFiles[i].id {
						currentFiles[i].digest = input.digest
						break
					}
				}
			}
			if len(currentFiles) == 0 {
				if err = tx.QueryRow("SELECT text FROM messages WHERE id=?", scope.receipt).Scan(&currentText); err != nil {
					return false, err
				}
			}
		}
		priorFiles, err := stalledPriorRevisionFiles(tx, p)
		if err != nil {
			return false, err
		}
		if len(currentFiles) == 0 && len(priorFiles) == 0 {
			if currentText == p.observation {
				return true, nil
			}
			continue
		}
		if len(currentFiles) != len(priorFiles) {
			continue
		}
		key := func(f stalledRevisionFileProof) string {
			return fmt.Sprintf("%q %q %d %q", f.name, f.mime, f.size, f.digest)
		}
		keys := func(files []stalledRevisionFileProof) []string {
			out := make([]string, 0, len(files))
			for _, f := range files {
				if f.digest == "" {
					return nil
				}
				out = append(out, key(f))
			}
			slices.Sort(out)
			return out
		}
		a, b := keys(currentFiles), keys(priorFiles)
		if len(a) != 0 && slices.Equal(a, b) {
			return true, nil
		}
	}
	return false, nil
}
