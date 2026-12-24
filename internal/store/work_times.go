package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Clock adds up how long something really ran, so time when the project was
// stopped or the app closed doesn't count: the seconds of the runs that ended,
// and when the one that goes on began.
type Clock struct {
	Worked int       `json:"worked,omitempty"`
	Since  time.Time `json:"since,omitzero"`
}

func (c Clock) run(running bool) Clock {
	switch {
	case !running && !c.Since.IsZero():
		return Clock{Worked: c.Worked + int(time.Since(c.Since).Seconds())}
	case running && c.Since.IsZero():
		c.Since = time.Now().UTC()
	}
	return c
}

func (c Clock) minutes() int { return (c.run(false).Worked + 59) / 60 }

// runMilestone runs the clock of a part's milestone while any of its workers does.
func runMilestone(ctx context.Context, tx *sql.Tx, part Part) error {
	var working bool
	var data []byte
	err := tx.QueryRowContext(ctx, `SELECT data,EXISTS(SELECT 1 FROM project_parts p JOIN project_members w ON w.id='worker:'||p.id
WHERE p.project_id=m.project_id AND p.milestone=m.number AND json_extract(CAST(w.data AS TEXT),'$.state')='running')
FROM project_milestones m WHERE project_id=? AND number=?`, part.ProjectID, part.Milestone).Scan(&data, &working)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // a plan without a roadmap
	}
	var milestone Milestone
	if err == nil {
		err = json.Unmarshal(data, &milestone)
	}
	clock := milestone.run(working)
	if err != nil || clock == milestone.Clock {
		return err
	}
	milestone.Clock = clock
	data, err = json.Marshal(milestone)
	if err == nil {
		_, err = tx.ExecContext(ctx, "UPDATE project_milestones SET data=? WHERE id=?", data, milestone.ID)
	}
	return err
}

// MilestoneTime is how long agents took for a milestone, and what it was.
type MilestoneTime struct {
	Project   string     `json:"project"`
	About     string     `json:"about"`
	Milestone string     `json:"milestone"`
	State     string     `json:"state"`
	Minutes   int        `json:"minutes"`
	Agents    int        `json:"agents"`
	Parts     []PartTime `json:"parts"`
	projectID string
	number    int
}

// PartTime is how long an agent worked on a part, with its check and review.
type PartTime struct {
	Part    string `json:"part"`
	Minutes int    `json:"minutes,omitempty"`
	Status  string `json:"status"`
	Model   string `json:"model"`
	Effort  string `json:"effort"`
}

// WorkTimes lists what the latest milestones of all projects took, the given
// project's own first, for the Lead's estimates.
func (s *Store) WorkTimes(ctx context.Context, projectID string) ([]MilestoneTime, error) {
	times, err := queryAll(ctx, s.db, func(row scanner) (MilestoneTime, error) {
		var out MilestoneTime
		var data []byte
		if err := row.Scan(&out.Project, &out.About, &data); err != nil {
			return out, err
		}
		var milestone Milestone
		err := json.Unmarshal(data, &milestone)
		out.About, out.Milestone, out.State, out.Minutes = excerpt(out.About, 300), milestone.Title, milestone.State, milestone.minutes()
		out.projectID, out.number = milestone.ProjectID, milestone.Index
		return out, err
	}, `SELECT p.name,coalesce(json_extract(CAST(s.state AS TEXT),'$.Brief'),''),m.data
FROM project_milestones m JOIN projects p ON p.id=m.project_id LEFT JOIN project_states s ON s.project_id=p.id
WHERE coalesce(json_extract(CAST(m.data AS TEXT),'$.worked'),json_extract(CAST(m.data AS TEXT),'$.since')) IS NOT NULL
ORDER BY m.project_id=? DESC, m.rowid DESC LIMIT 20`, projectID)
	for i := range times {
		var partsErr error
		times[i].Parts, partsErr = queryAll(ctx, s.db, func(row scanner) (PartTime, error) {
			var partData, workerData []byte
			var part Part
			var worker Member
			if err := row.Scan(&partData, &workerData); err != nil {
				return PartTime{}, err
			}
			err := errors.Join(json.Unmarshal(partData, &part), json.Unmarshal(workerData, &worker))
			return PartTime{Part: part.Title, Minutes: worker.minutes(), Status: part.Status, Model: part.Model, Effort: part.Effort}, err
		}, `SELECT p.data,w.data FROM project_parts p JOIN project_members w ON w.id='worker:'||p.id
WHERE p.project_id=? AND p.milestone=? AND json_extract(CAST(p.data AS TEXT),'$.status')<>'cancelled' ORDER BY p.rowid`, times[i].projectID, times[i].number)
		times[i].Agents, err = len(times[i].Parts), errors.Join(err, partsErr)
	}
	return times, err
}
