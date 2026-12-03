package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
)

type jobAttemptTiming struct {
	Ordinal    int64   `json:"ordinal"`
	ClaimedAt  int64   `json:"claimed_at"`
	InvokedAt  *int64  `json:"invoked_at"`
	ReturnedAt *int64  `json:"returned_at"`
	SettledAt  *int64  `json:"settled_at"`
	Outcome    *string `json:"outcome"`
}
type jobTimingView struct {
	AgentID               string             `json:"agent_id"`
	JobID                 string             `json:"job_id"`
	Status                string             `json:"status"`
	SupersededByJobID     string             `json:"superseded_by_job_id,omitempty"`
	SupersedesJobID       string             `json:"supersedes_job_id,omitempty"`
	BatchLeaderID         string             `json:"batch_leader_id,omitempty"`
	EnqueuedAt            *int64             `json:"enqueued_at"`
	SettledAt             *int64             `json:"settled_at"`
	Attempts              []jobAttemptTiming `json:"attempts"`
	CommandHistoryLimited bool               `json:"command_history_limited,omitempty"`
	Commands              []jobCommand       `json:"commands"`
}

// timingClaim is transactional with the pending-to-submitted claim.
func timingClaim(tx *sql.Tx, jobID string) error {
	if _, err := tx.Exec(`UPDATE job_timing SET settled_at=NULL WHERE job_id=?`, jobID); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO job_attempt_timing(job_id,ordinal,claimed_at) SELECT ?,COALESCE(MAX(ordinal),0)+1,max(CAST((julianday('now')-2440587.5)*86400000 AS INTEGER),COALESCE((SELECT enqueued_at FROM job_timing WHERE job_id=?),0)) FROM job_attempt_timing WHERE job_id=?`, jobID, jobID, jobID)
	return err
}

// timingInvoke marks a call to Runner.Execute, not proof of provider startup.
// Missing attempt rows are expected for legacy in-flight jobs.
func (s *Service) timingInvoke(jobID string) int64 {
	var ordinal int64
	err := s.db.QueryRow(`SELECT ordinal FROM job_attempt_timing WHERE job_id=? AND settled_at IS NULL ORDER BY ordinal DESC LIMIT 1`, jobID).Scan(&ordinal)
	if errors.Is(err, sql.ErrNoRows) {
		return 0
	}
	if err != nil {
		log.Printf("job timing lookup: %v", err)
		return 0
	}
	if _, err = s.db.Exec(`UPDATE job_attempt_timing SET invoked_at=max(CAST((julianday('now')-2440587.5)*86400000 AS INTEGER),claimed_at) WHERE job_id=? AND ordinal=? AND invoked_at IS NULL`, jobID, ordinal); err != nil {
		log.Printf("job timing invocation: %v", err)
		return 0
	}
	return ordinal
}
func (s *Service) timingReturn(jobID string, ordinal int64) {
	if ordinal == 0 {
		return
	}
	if _, err := s.db.Exec(`UPDATE job_attempt_timing SET returned_at=max(CAST((julianday('now')-2440587.5)*86400000 AS INTEGER),claimed_at,COALESCE(invoked_at,0)) WHERE job_id=? AND ordinal=? AND returned_at IS NULL`, jobID, ordinal); err != nil {
		log.Printf("job timing return: %v", err)
	}
}

// jobTiming also retains audit metadata for a never-started staffing continuation.
func (s *Service) jobTiming(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !clientID.MatchString(id) {
		http.Error(w, "job unavailable", http.StatusNotFound)
		return
	}
	var v jobTimingView
	v.JobID = id
	v.Attempts = []jobAttemptTiming{}
	tx, err := s.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		http.Error(w, "timing unavailable", http.StatusInternalServerError)
		return
	}
	defer tx.Rollback()
	err = tx.QueryRow(`
		SELECT j.agent_id,CASE WHEN prior.old_job_id IS NOT NULL OR archived.staffing_archive_id IS NOT NULL THEN 'superseded' ELSE j.status END,
			t.enqueued_at,t.settled_at,COALESCE(prior.new_job_id,''),COALESCE(replacement.old_job_id,''),
			COALESCE((SELECT h.leader_id FROM po_review_batch_history h JOIN jobs leader ON leader.id=h.leader_id
				WHERE h.member_id=j.id ORDER BY leader.rowid DESC LIMIT 1),'')
		FROM jobs j LEFT JOIN job_timing t ON t.job_id=j.id
		LEFT JOIN snapshot_work_transfers prior ON prior.old_job_id=j.id
		LEFT JOIN snapshot_work_transfers replacement ON replacement.new_job_id=j.id
		LEFT JOIN project_team_retired archived ON archived.kind='job' AND archived.id=j.id
		WHERE j.id=? AND (archived.id IS NULL OR archived.staffing_archive_id IS NOT NULL)`, id).
		Scan(&v.AgentID, &v.Status, &v.EnqueuedAt, &v.SettledAt, &v.SupersededByJobID, &v.SupersedesJobID, &v.BatchLeaderID)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "job unavailable", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "timing unavailable", http.StatusInternalServerError)
		return
	}
	rows, err := tx.Query(`SELECT ordinal,claimed_at,invoked_at,returned_at,settled_at,outcome FROM job_attempt_timing WHERE job_id=? ORDER BY ordinal`, id)
	if err != nil {
		http.Error(w, "timing unavailable", http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var a jobAttemptTiming
		if err = rows.Scan(&a.Ordinal, &a.ClaimedAt, &a.InvokedAt, &a.ReturnedAt, &a.SettledAt, &a.Outcome); err != nil {
			http.Error(w, "timing unavailable", http.StatusInternalServerError)
			return
		}
		v.Attempts = append(v.Attempts, a)
	}
	if err = rows.Err(); err != nil {
		http.Error(w, "timing unavailable", http.StatusInternalServerError)
		return
	}
	if err = rows.Close(); err != nil {
		http.Error(w, "timing unavailable", http.StatusInternalServerError)
		return
	}
	if v.Commands, err = readJobCommands(tx, id); err != nil {
		http.Error(w, "timing unavailable", http.StatusInternalServerError)
		return
	}
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM job_commands WHERE job_id=? GROUP BY attempt_ordinal HAVING count(*)>=?)`, id, maxCommandsPerAttempt).Scan(&v.CommandHistoryLimited); err != nil {
		http.Error(w, "timing unavailable", http.StatusInternalServerError)
		return
	}
	if err = tx.Commit(); err != nil {
		http.Error(w, "timing unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
