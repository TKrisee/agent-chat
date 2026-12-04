package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/gob"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

type supplementalIntakePayload struct {
	Text           string              `json:"text"`
	LocalCandidate localCandidateInput `json:"local_candidate"`
}

type supplementalIntakeProposal struct {
	approval, intake, project, po, grant, revision, fence, fencePath, status, reason string
	payload                                                                          []byte
}

const supplementalIntakeColumns = "approval_id,intake_id,project_id,po_id,grant_id,goal_revision,fence_job_id,fence_path,status,reason,payload"

func scanSupplementalIntake(row *sql.Row) (p supplementalIntakeProposal, err error) {
	err = row.Scan(&p.approval, &p.intake, &p.project, &p.po, &p.grant, &p.revision, &p.fence, &p.fencePath, &p.status, &p.reason, &p.payload)
	return
}

func (p supplementalIntakeProposal) input() (input supplementalIntakePayload, err error) {
	// The proposal payload is created by the service from the validated HTTP
	// request. It is never interpreted as an operator message or model result.
	err = gob.NewDecoder(bytes.NewReader(p.payload)).Decode(&input)
	return
}

func supplementalIntakeAuthority(tx *sql.Tx, p supplementalIntakeProposal) error {
	var owner, goal, revision string
	var stopped, grantCurrent bool
	err := tx.QueryRow(`SELECT p.po_id,p.stopped,COALESCE(goal.status,''),COALESCE(rev.revision,''),
		EXISTS(SELECT 1 FROM authorized_root_backlog_intakes auth
			WHERE auth.origin_id=? AND auth.project_id=p.id AND auth.po_id=p.po_id
			AND NOT EXISTS(SELECT 1 FROM project_team_retired r WHERE r.kind='agent' AND r.id=auth.po_id))
		FROM projects p LEFT JOIN project_goals goal ON goal.project_id=p.id
		LEFT JOIN project_goal_revisions rev ON rev.project_id=p.id WHERE p.id=?`, p.grant, p.project).
		Scan(&owner, &stopped, &goal, &revision, &grantCurrent)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: the proposal project is unavailable", errConflict)
	}
	if err != nil {
		return err
	}
	switch {
	case stopped:
		return fmt.Errorf("%w: the proposal project is stopped", errConflict)
	case owner != p.po:
		return fmt.Errorf("%w: the appointed project owner changed after this proposal was prepared", errConflict)
	case goal != "active" || revision != p.revision:
		return fmt.Errorf("%w: the pinned project goal is no longer active at the proposed revision", errConflict)
	case !grantCurrent:
		return fmt.Errorf("%w: the pinned backlog grant is no longer current", errConflict)
	}
	return nil
}

func requireUnreservedSupplementalIntake(db interface {
	QueryRow(string, ...any) *sql.Row
}, id string) error {
	var reserved bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM supplemental_intake_proposals WHERE intake_id=?)", id).Scan(&reserved); err != nil {
		return err
	}
	if reserved {
		return fmt.Errorf("%w: this intake ID belongs to an operator approval card", errConflict)
	}
	return nil
}

var supplementalIntakeFenceChanged = fmt.Errorf("%w: the pinned project-owner workspace fence changed or is no longer the sole active fence", errConflict)

func requireSupplementalIntakeFence(tx *sql.Tx, p supplementalIntakeProposal) error {
	_, fence, _, _, path, err := candidateWorkspaceFence(tx, p.project)
	if errors.Is(err, errConflict) || (err == nil && (fence != p.fence || path != p.fencePath)) {
		return supplementalIntakeFenceChanged
	}
	return err
}

func supplementalIntakeLaunchCurrent(tx *sql.Tx, p supplementalIntakeProposal, id, project, po, revision string) error {
	if err := supplementalIntakeAuthority(tx, p); err != nil {
		return err
	}
	var allowed bool
	err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM supplemental_intake_proposals sp
		JOIN approvals a ON a.id=sp.approval_id AND a.status='approved' AND a.requested_by='root' AND a.project_id=sp.project_id
		WHERE sp.approval_id=? AND sp.status='ready' AND sp.intake_id=? AND sp.project_id=? AND sp.po_id=? AND sp.goal_revision=?
		AND sp.grant_id=? AND sp.fence_job_id=? AND sp.fence_path=? AND sp.payload=?)`, p.approval, id, project, po, revision, p.grant, p.fence, p.fencePath, p.payload).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return fmt.Errorf("%w: the approved intake no longer matches the original frozen proposal", errConflict)
	}
	input, err := p.input()
	if err != nil {
		return err
	}
	var conflicts []string
	for _, row := range input.LocalCandidate.Rows {
		busy, err := supplementalCandidateConflict(tx, project, row.Issue, id)
		if err != nil {
			return err
		}
		if busy {
			conflicts = append(conflicts, row.Issue)
		}
	}
	if len(conflicts) == len(input.LocalCandidate.Rows) {
		return fmt.Errorf("%w: existing work reserves all proposed issues (%s)", errConflict, strings.Join(conflicts, ", "))
	}
	return nil
}

func validateSupplementalIntake(input supplementalIntakePayload) error {
	if strings.TrimSpace(input.Text) == "" || len(input.Text) > 8192 || len(input.LocalCandidate.Rows) == 0 || len(input.LocalCandidate.Reports) > 8 {
		return fmt.Errorf("%w: provide a short local brief and exact scoped issue rows, with up to eight accepted report IDs", errInvalid)
	}
	if err := validateLocalCandidateRows(input.LocalCandidate.Rows); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, report := range input.LocalCandidate.Reports {
		if !clientID.MatchString(report) || seen[report] {
			return fmt.Errorf("%w: provide distinct accepted report IDs", errInvalid)
		}
		seen[report] = true
	}
	_, err := input.LocalCandidate.Source.binding()
	return err
}

func supplementalIntakeCard(input supplementalIntakePayload) string {
	var body strings.Builder
	body.WriteString("Approval sends these items to the project owner to assign work that can proceed independently and produce local files for review. Denial starts no work.\n\n")
	for _, row := range input.LocalCandidate.Rows {
		fmt.Fprintf(&body, "- %s\n", row.Title)
	}
	fmt.Fprintf(&body, "\n### Exact scope and source\n\n%s\n", input.Text)
	for _, row := range input.LocalCandidate.Rows {
		fmt.Fprintf(&body, "\n%s · %s · revision %s\n%s\n%s\n", row.TrackerSource, row.Issue, row.Revision, row.Title, row.Brief)
	}
	if reports := input.LocalCandidate.Reports; len(reports) != 0 {
		fmt.Fprintf(&body, "\nSelected accepted reports: %s\n", strings.Join(reports, ", "))
	}
	if source := input.LocalCandidate.Source; source.Root != "" {
		fmt.Fprintf(&body, "\nSource: %s at %s\nTracked paths: %s\nHydrate from local LFS: %t\n", source.Root, source.Revision, strings.Join(source.Paths, ", "), source.HydrateLFS)
		for _, module := range source.Submodules {
			fmt.Fprintf(&body, "Submodule: %s at %s\n", module.Path, module.Revision)
		}
	}
	return body.String()
}

func (s *Service) proposeSupplementalIntake(w http.ResponseWriter, r *http.Request) {
	var request struct {
		ID      string `json:"id"`
		GrantID string `json:"grant_id"`
		supplementalIntakePayload
	}
	if err := requestJSON(w, r, &request); err != nil {
		httpFailure(w, err)
		return
	}
	project := r.PathValue("id")
	if !projectID.MatchString(project) || !clientID.MatchString(request.ID) || (request.GrantID != "" && !clientID.MatchString(request.GrantID)) || request.LocalCandidate.Project != project {
		httpFailure(w, fmt.Errorf("%w: provide an exact proposal ID and the matching project in the local candidate", errInvalid))
		return
	}
	if err := validateSupplementalIntake(request.supplementalIntakePayload); err != nil {
		httpFailure(w, err)
		return
	}
	var packet bytes.Buffer
	if err := gob.NewEncoder(&packet).Encode(request.supplementalIntakePayload); err != nil {
		httpFailure(w, err)
		return
	}
	created := false
	var p supplementalIntakeProposal
	err := s.write(func(tx *sql.Tx) error {
		var err error
		p, err = scanSupplementalIntake(tx.QueryRow("SELECT "+supplementalIntakeColumns+" FROM supplemental_intake_proposals WHERE approval_id=?", request.ID))
		if err == nil {
			if p.project != project || (request.GrantID != "" && p.grant != request.GrantID) || !bytes.Equal(p.payload, packet.Bytes()) {
				return fmt.Errorf("%w: this proposal ID already binds different scope", errConflict)
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		p = supplementalIntakeProposal{approval: request.ID, intake: newID(), project: project, grant: request.GrantID, status: "pending", payload: packet.Bytes()}
		err = tx.QueryRow(`SELECT auth.po_id,g.goal_revision,auth.origin_id FROM authorized_root_backlog_intakes auth
			JOIN root_backlog_grants g ON g.origin_id=auth.origin_id
			WHERE auth.project_id=? AND (?='' OR auth.origin_id=?)`, project, request.GrantID, request.GrantID).Scan(&p.po, &p.revision, &p.grant)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: the exact original backlog grant is unavailable", errConflict)
		}
		if err != nil {
			return err
		}
		if err := supplementalIntakeAuthority(tx, p); err != nil {
			return err
		}
		_, p.fence, _, _, p.fencePath, err = candidateWorkspaceFence(tx, project)
		if err != nil {
			return err
		}
		var duplicate bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM supplemental_intake_proposals
			WHERE project_id=? AND grant_id=? AND fence_job_id=? AND payload=? AND status IN ('pending','ready'))`,
			project, p.grant, p.fence, p.payload).Scan(&duplicate); err != nil {
			return err
		}
		if duplicate {
			return fmt.Errorf("%w: this exact scope already awaits a decision or admission in Root", errConflict)
		}
		if len(request.LocalCandidate.Reports) != 0 {
			if _, err := candidateReportReferences(tx, project, p.po, request.LocalCandidate.Reports); err != nil {
				if errors.Is(err, errWorkflow) || errors.Is(err, errAbsent) {
					return fmt.Errorf("%w: %v", errConflict, err)
				}
				return err
			}
		}
		var projectName string
		if err := tx.QueryRow("SELECT name FROM projects WHERE id=?", project).Scan(&projectName); err != nil {
			return err
		}
		title := "Approve local review work for " + projectName + "?"
		body := supplementalIntakeCard(request.supplementalIntakePayload)
		if _, err := tx.Exec(`INSERT INTO approvals(id,project_id,requested_by,title,body,status) VALUES(?,?,'root',?,?,'pending')`, p.approval, project, title, body); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO supplemental_intake_proposals (approval_id,intake_id,project_id,po_id,grant_id,goal_revision,fence_job_id,fence_path,payload,status)
			VALUES(?,?,?,?,?,?,?,?,?,'pending')`, p.approval, p.intake, project, p.po, p.grant, p.revision, p.fence, p.fencePath, p.payload); err != nil {
			return err
		}
		if err := deliverRootApproval(tx, p.approval, project, "", title, body, nil); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	respond(w, status, p.summary())
}

func (p supplementalIntakeProposal) summary() map[string]any {
	view := map[string]any{"approval_id": p.approval, "project_id": p.project, "po_id": p.po,
		"grant_id": p.grant, "goal_revision": p.revision, "fence_job_id": p.fence, "status": p.status, "reason": p.reason}
	if p.status == "launched" {
		view["intake_id"] = p.intake
	}
	return view
}

func (s *Service) getSupplementalIntakeProposal(w http.ResponseWriter, r *http.Request) {
	p, err := scanSupplementalIntake(s.db.QueryRow("SELECT "+supplementalIntakeColumns+" FROM supplemental_intake_proposals WHERE approval_id=? AND project_id=?", r.PathValue("approval"), r.PathValue("id")))
	if errors.Is(err, sql.ErrNoRows) {
		err = errAbsent
	}
	if err != nil {
		httpFailure(w, err)
		return
	}
	rows, err := querySlice(s.db, `SELECT issue_id,disposition,reason FROM local_candidate_issue_rows WHERE origin_id=? ORDER BY ordinal`,
		func(row *sql.Rows) (map[string]string, error) {
			var issue, disposition, reason string
			err := row.Scan(&issue, &disposition, &reason)
			return map[string]string{"issue_id": issue, "disposition": disposition, "reason": reason}, err
		}, p.intake)
	if err != nil {
		httpFailure(w, err)
		return
	}
	view := p.summary()
	view["rows"] = rows
	respond(w, http.StatusOK, view)
}

func recordSupplementalIntakeDecision(tx *sql.Tx, id, decision string) (bool, error) {
	p, err := scanSupplementalIntake(tx.QueryRow("SELECT "+supplementalIntakeColumns+" FROM supplemental_intake_proposals WHERE approval_id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if decision == "denied" {
		_, err := tx.Exec("UPDATE supplemental_intake_proposals SET status='denied' WHERE approval_id=? AND status='pending'", id)
		return true, err
	}
	err = supplementalIntakeAuthority(tx, p)
	if err == nil {
		err = requireSupplementalIntakeFence(tx, p)
	}
	if errors.Is(err, errConflict) {
		return true, blockSupplementalIntake(tx, p, "pending", err.Error())
	}
	if err != nil {
		return true, err
	}
	_, err = tx.Exec("UPDATE supplemental_intake_proposals SET status='ready' WHERE approval_id=? AND status='pending'", id)
	return true, err
}

func blockSupplementalIntake(tx *sql.Tx, p supplementalIntakeProposal, from, reason string) error {
	result, err := tx.Exec("UPDATE supplemental_intake_proposals SET status='blocked',reason=? WHERE approval_id=? AND status=?", reason, p.approval, from)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	return operatorRootNotice(tx, p.project, "", fmt.Sprintf("Supplemental intake %s could not start. %s", p.approval, reason))
}

func (s *Service) runSupplementalIntakes(ctx context.Context) {
	tick := time.NewTicker(max(time.Second, s.opts.Poll))
	defer tick.Stop()
	var cursor string
	for ctx.Err() == nil {
		if s.runtimeReady() {
			next, err := s.launchReadySupplementalIntakeAfter(ctx, cursor)
			if err != nil && ctx.Err() == nil {
				log.Printf("supplemental intake launch deferred: %v", err)
			}
			cursor = next
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Service) launchReadySupplementalIntakeAfter(ctx context.Context, cursor string) (string, error) {
	p, err := scanSupplementalIntake(s.db.QueryRow("SELECT "+supplementalIntakeColumns+" FROM supplemental_intake_proposals WHERE status='ready' AND approval_id>? ORDER BY approval_id LIMIT 1", cursor))
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	input, err := p.input()
	if err != nil {
		return p.approval, s.write(func(tx *sql.Tx) error {
			return blockSupplementalIntake(tx, p, "ready", "The frozen proposal could not be read.")
		})
	}
	err = s.write(func(tx *sql.Tx) error {
		if err := supplementalIntakeLaunchCurrent(tx, p, p.intake, p.project, p.po, p.revision); err != nil {
			return err
		}
		return requireSupplementalIntakeFence(tx, p)
	})
	if err == nil {
		_, err = s.storeLocalCandidateWithProposal(ctx, p.intake, input.Text, input.LocalCandidate, &p)
	}
	if errors.Is(err, errInvalid) || errors.Is(err, errWorkflow) || errors.Is(err, errConflict) || errors.Is(err, errAbsent) {
		err = s.write(func(tx *sql.Tx) error { return blockSupplementalIntake(tx, p, "ready", err.Error()) })
	} else if err != nil && ctx.Err() == nil {
		recordErr := s.write(func(tx *sql.Tx) error {
			const reason = "The service could not finish preparing this approved intake. It will retry."
			result, err := tx.Exec("UPDATE supplemental_intake_proposals SET reason=? WHERE approval_id=? AND status='ready' AND reason=''", reason, p.approval)
			if err != nil {
				return err
			}
			count, err := result.RowsAffected()
			if err != nil || count == 0 {
				return err
			}
			return operatorRootNotice(tx, p.project, "", reason+" Proposal "+p.approval+".")
		})
		err = errors.Join(err, recordErr)
	}
	return p.approval, err
}
