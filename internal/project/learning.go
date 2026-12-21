package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/skills"
	"github.com/TKrisee/agent-chat/internal/store"
)

type learningFailure struct {
	Part, Command, Stdout, Stderr string
	Attempt                       int
	Behavioral                    bool
}

type learningPart struct {
	ID, Goal, Summary string
	Folder            string `json:",omitempty"`
	Attempts          int
	Skills            []skills.Selection
}

type learningMember struct{ Name, Commit string }

type learningSnapshot struct {
	Members     []learningMember `json:",omitempty"`
	Milestone   string
	Parts       []learningPart
	Failures    []learningFailure
	Corrections []string
}

type learningEdit struct {
	Name   string `json:"name"`
	Body   string `json:"body"`
	Reason string `json:"reason"`
}

type learningTurn struct {
	Edits []learningEdit `json:"edits"`
	New   []skillDraft   `json:"new_skills"`
}

type learningJob struct {
	ProjectID, ChannelID, RequesterID string
	Snapshot                          learningSnapshot
	Result                            *learningTurn
	Done                              bool
	Try                               int
	Next                              time.Time
}

func infrastructureEvidence(text string) bool {
	text = strings.ToLower(text)
	for _, marker := range []string{
		"offline check preparation", "package-lock.json", "npm-install", "npm ci", "npm setup",
		"cannot find module", "err_module_not_found", "sandbox", "operation not permitted",
		"rate limit", "usage allowance", "provider", "credential", "network",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func filterLearningEvidence(snapshot *learningSnapshot) {
	snapshot.Failures = slices.DeleteFunc(snapshot.Failures, func(f learningFailure) bool {
		return !f.Behavioral || infrastructureEvidence(f.Command+"\n"+f.Stdout+"\n"+f.Stderr)
	})
	snapshot.Corrections = slices.DeleteFunc(snapshot.Corrections, infrastructureEvidence)
}

func learningTail(text string) string {
	const limit = 1600
	if len(text) > limit {
		return text[len(text)-limit:]
	}
	return text
}

type skillReadKey struct{}

func (e *Engine) recordSkillOutcome(ctx context.Context, s *projectState, result partResult, reads []string) {
	if result.check.TreeID == "" {
		return
	}
	attemptID := safeID(fmt.Sprintf("%s:%d:%d:%s:%s:%d", s.ProjectID, s.Plan.Milestone.Number, s.Plan.Revision, result.part.ID, result.tree.Path, result.attempt))
	for _, pinned := range s.PartSkills[result.part.ID] {
		var observed []string
		if path, err := filepath.EvalSymlinks(pinned.Path); err == nil && slices.Contains(reads, path) {
			observed = []string{filepath.Base(path)}
		}
		_ = e.cfg.Skills.RecordUse(ctx, skills.Use{
			ID: pinned.ID, Version: pinned.Version, AttemptID: attemptID, ObservedFiles: observed,
			FirstTryPass: result.attempt == 1 && result.check.Passed,
		})
	}
}

func (e *Engine) learningRoot() string { return filepath.Join(e.cfg.ContextDir, "learning") }

func (e *Engine) queueLearning(s *projectState, commit string, members ...learningMember) error {
	if e.cfg.Skills == nil {
		return nil
	}
	dir := filepath.Join(e.learningRoot(), safeID(s.ProjectID+":"+commit))
	path := filepath.Join(dir, "job.json")
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	job := learningJob{
		ProjectID: s.ProjectID, ChannelID: s.ChannelID, RequesterID: s.RequesterID,
		Snapshot: learningSnapshot{Milestone: s.Plan.Milestone.Title, Members: members,
			Failures: s.LearningEvidence, Corrections: s.LearningCorrections},
	}
	for _, spec := range s.Plan.Parts {
		receipt := s.Completed[spec.ID]
		job.Snapshot.Parts = append(job.Snapshot.Parts, learningPart{
			ID: spec.ID, Folder: spec.Folder, Goal: spec.Goal, Summary: receipt.Summary, Attempts: receipt.AttemptNumber, Skills: s.PartSkills[spec.ID],
		})
	}
	filterLearningEvidence(&job.Snapshot)
	return saveLearning(path, job)
}

func saveLearning(path string, job learningJob) error {
	data, err := json.Marshal(job)
	if err != nil {
		return err
	}
	return writeStateFile(path, data)
}

func (e *Engine) learningLoop(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.tryLearning(ctx)
		}
	}
}

func (e *Engine) tryLearning(ctx context.Context) {
	e.activeMu.Lock()
	if len(e.active) > 0 {
		e.activeMu.Unlock()
		return
	}
	learningCtx, stop := context.WithCancel(ctx)
	e.learningCancel = stop
	e.activeMu.Unlock()
	defer func() {
		stop()
		e.activeMu.Lock()
		e.learningCancel = nil
		e.activeMu.Unlock()
	}()

	dirs, err := os.ReadDir(e.learningRoot())
	if err != nil {
		return
	}
	for _, entry := range dirs {
		if learningCtx.Err() != nil {
			return
		}
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(e.learningRoot(), entry.Name(), "job.json")
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var job learningJob
		if err := json.Unmarshal(raw, &job); err != nil || job.Done || job.Try >= 3 || job.Next.After(time.Now()) {
			continue
		}
		if err := e.learn(learningCtx, path, &job); err != nil && learningCtx.Err() == nil {
			job.Try++
			job.Next = time.Now().Add(time.Duration(job.Try) * time.Minute)
			_ = saveLearning(path, job)
		}
		return
	}
}

func (e *Engine) learn(ctx context.Context, path string, job *learningJob) error {
	evidenceCount := len(job.Snapshot.Failures) + len(job.Snapshot.Corrections)
	filterLearningEvidence(&job.Snapshot)
	if evidenceCount != len(job.Snapshot.Failures)+len(job.Snapshot.Corrections) {
		job.Result = nil
	}
	if len(job.Snapshot.Failures) == 0 && len(job.Snapshot.Corrections) == 0 {
		job.Result, job.Done = nil, true
		return saveLearning(path, *job)
	}
	if err := saveLearning(path, *job); err != nil {
		return err
	}
	known := make(map[string]skills.Selection)
	for _, part := range job.Snapshot.Parts {
		for _, pinned := range part.Skills {
			known[pinned.Name] = pinned
		}
	}
	if job.Result == nil {
		selection := make([]skills.Selection, 0, len(known))
		for _, pinned := range known {
			selection = append(selection, pinned)
		}
		channel, err := e.open(ctx, filepath.Dir(path), "learning", "low", "", false, turnScope{ProjectID: job.ProjectID, Picks: selection})
		if err != nil {
			return err
		}
		defer closeChannel(channel)
		var output learningTurn
		prompt := "Read the settled milestone snapshot at " + path + ". Suggest only concrete changes supported by the logged failures, fixes and corrections. Edit only named, mutable skills listed in the snapshot. Never revise pinned third-party skills. Infrastructure failures are not lessons. Preserve behavior assertions and never replace them with syntax or source checks. Empty lists are appropriate when no change is supported."
		if err := e.askValid(ctx, channel, nil, "Learning", prompt, &output, func() error { return validateLearning(output, known) }); err != nil {
			return err
		}
		job.Result = &output
		if err := saveLearning(path, *job); err != nil {
			return err
		}
	}
	notices := []string{}
	for _, edit := range job.Result.Edits {
		old := known[edit.Name]
		if old.ID == "" || old.Immutable {
			continue
		}
		selected, err := e.cfg.Skills.ApplyLearning(ctx, skills.Learning{ID: old.ID, BaseVersion: old.Version, Body: skillBody(edit.Body)})
		if errors.Is(err, store.ErrInvalid) || errors.Is(err, store.ErrNotFound) {
			continue // A newer operator edit or archived skill stays intact.
		}
		if err != nil {
			return err
		}
		if selected.Version != old.Version {
			notices = append(notices, "Updated skill "+selected.Name+": "+strings.TrimSpace(edit.Reason))
		}
	}
	for _, draft := range job.Result.New {
		selected, err := e.cfg.Skills.Create(ctx, skills.Draft{
			Name: draft.Name, Description: draft.Description, Body: skillBody(draft.Body), SourceLabel: "Milestone learning",
		})
		if errors.Is(err, store.ErrInvalid) {
			continue
		}
		if err != nil {
			return err
		}
		notices = append(notices, "Created provisional skill "+selected.Name+".")
	}
	for _, line := range notices {
		if _, err := e.cfg.Store.SendAppMessage(ctx, job.RequesterID, store.AppMessageInput{
			ChannelID: job.ChannelID, RequesterID: job.RequesterID,
			ClientID: "learning:" + filepath.Base(filepath.Dir(path)) + ":" + safeID(line), Text: line,
		}); err != nil {
			return err
		}
	}
	job.Done = true
	return saveLearning(path, *job)
}

func validateLearning(output learningTurn, known map[string]skills.Selection) error {
	seen := map[string]bool{}
	for _, edit := range output.Edits {
		if known[edit.Name].ID == "" || known[edit.Name].Immutable || seen[edit.Name] || skillBody(edit.Body) == "" || strings.TrimSpace(edit.Reason) == "" {
			return fmt.Errorf("learning edit %q needs a unique used skill, revised body and specific reason", edit.Name)
		}
		seen[edit.Name] = true
	}
	for _, draft := range output.New {
		if draft.Name == "" || known[draft.Name].ID != "" || seen[draft.Name] || strings.TrimSpace(draft.Description) == "" || skillBody(draft.Body) == "" {
			return fmt.Errorf("new skill %q needs a unique name, description and body", draft.Name)
		}
		seen[draft.Name] = true
	}
	return nil
}
