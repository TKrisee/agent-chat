package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func (e *Engine) projectPlan(ctx context.Context, state *projectState) error {
	current := state.Plan
	projection := store.ProjectPlan{Revision: current.Revision, Milestone: current.Milestone.Number, Brief: state.Brief, Assumptions: state.Assumptions}
	for _, spec := range state.Roadmap {
		status := "next"
		if spec.Number < projection.Milestone || (spec.Number == projection.Milestone && state.Done) {
			status = "done"
		} else if spec.Number == projection.Milestone {
			status = "current"
		}
		projection.Milestones = append(projection.Milestones, store.Milestone{
			Index: spec.Number, Title: spec.Title, State: status,
		})
	}
	for _, part := range current.Parts {
		id := store.ProjectPartID(state.ProjectID, projection.Milestone, part.ID)
		status := "queued"
		if _, ok := state.Completed[part.ID]; ok {
			status = "merged"
		}
		projection.Parts = append(projection.Parts, store.Part{
			ID: id, ProjectID: state.ProjectID, Title: part.Title, Status: status,
			CheckCommand: part.Check.Command, Milestone: projection.Milestone, MaxTries: 3,
			Requirements: partRequirements(state.Requirements, part.Requirements), Skills: part.Skills,
		})
	}
	for _, id := range current.Changes.Keep {
		projection.Keep = append(projection.Keep, store.ProjectPartID(state.ProjectID, projection.Milestone, id))
	}
	return e.cfg.Store.SaveProjectPlan(ctx, state.RequesterID, state.ProjectID, projection)
}

func partRequirements(requirements []requirement, ids []string) []string {
	text := make(map[string]string, len(requirements))
	for _, requirement := range requirements {
		text[requirement.ID] = requirement.Text
	}
	result := make([]string, 0, len(ids))
	for _, id := range ids {
		if description := text[id]; description != "" {
			result = append(result, id+": "+description)
		} else {
			result = append(result, id)
		}
	}
	return result
}

func (e *Engine) partProgress(ctx context.Context, state *projectState, part partSpec, status string, attempt int, detail string, tree workspace.Worktree, selected ...string) error {
	provider := "codex"
	var worker, model string
	if attempt > 0 {
		worker = partRole(part)
		if part.Model != nil {
			provider, model = modelChoice(*part.Model)
		}
	}
	if len(selected) == 2 && selected[0] != "" {
		provider, model = selected[0], selected[1]
	}
	effort := ""
	if part.Narrow {
		effort = "low"
	} else if part.Effort != nil {
		effort = *part.Effort
	}
	update := store.Part{
		ID:        store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, part.ID),
		ProjectID: state.ProjectID, Status: status, Try: attempt, Worker: worker,
		Provider: provider, Model: model, Effort: effort, Note: detail, Worktree: tree.Path,
	}
	if status == "blocked" && detail != "" {
		update.Note = "The check or work needs attention."
		update.Detail = learningTail(detail)
	}

	if err := e.cfg.Store.UpdatePart(ctx, state.RequesterID, update); err != nil {
		return err
	}
	return nil
}

func partRole(_ partSpec) string {
	return "Worker"
}

func (e *Engine) partCheck(ctx context.Context, state *projectState, part partSpec, stage string, result checks.Result, mergeCommit string) error {
	check := e.deliveryCheck(result)
	check.MergeCommit = mergeCommit
	key, err := json.Marshal([]any{stage, result.Duration, result.Signal, check})
	if err != nil {
		return err
	}
	hash := sha256.Sum256(key)
	return e.cfg.Store.RecordPartCheck(ctx, state.RequesterID, store.PartCheckInput{
		ProjectID: state.ProjectID, PartID: store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, part.ID),
		ReceiptID: hex.EncodeToString(hash[:]), Stage: stage, Check: *check,
	})
}

func (e *Engine) deliveryCheck(result checks.Result) *store.CheckSummary {
	output := strings.TrimSpace(strings.TrimSpace(result.Stdout) + "\n" + strings.TrimSpace(result.Stderr))
	const tailLimit = 12 << 10
	if len(output) > tailLimit {
		output = "…\n" + strings.ToValidUTF8(output[len(output)-tailLimit:], "�")
	}
	return &store.CheckSummary{
		Command: result.Command, TreeID: result.TreeID, OutputTail: output, ExitCode: result.ExitCode, Passed: result.Passed,
	}
}

func (e *Engine) leadProgress(ctx context.Context, state *projectState, status, doing string, selected ...string) error {
	provider, model := "codex", ""
	if len(selected) == 2 && selected[0] != "" {
		provider, model = selected[0], selected[1]
	}
	return e.cfg.Store.UpdateMember(ctx, state.RequesterID, store.Member{
		ID: "lead:" + state.ProjectID, ProjectID: state.ProjectID, Name: "Lead", Kind: "lead",
		Provider: provider, Model: model, State: status, Doing: doing,
	})
}

func (e *Engine) partReport(ctx context.Context, state *projectState, part partSpec, attempt int, summary string, selected ...string) error {
	if strings.TrimSpace(summary) == "" {
		return nil
	}
	id := store.ProjectPartID(state.ProjectID, state.Plan.Milestone.Number, part.ID)
	name, err := e.cfg.Store.PartWorkerName(ctx, state.RequesterID, state.ProjectID, id)
	if err != nil {
		return err
	}
	author := store.Author{ID: "worker:" + id, Name: name, Kind: "worker", Provider: "codex"}
	if part.Model != nil {
		author.Provider, author.Model = modelChoice(*part.Model)
	}
	if len(selected) == 2 && selected[0] != "" {
		author.Provider, author.Model = selected[0], selected[1]
	}
	return e.cfg.Store.SendPartMessage(ctx, state.RequesterID, store.PartMessageInput{
		ProjectID: state.ProjectID, PartID: id, ClientID: "report:" + strconv.Itoa(attempt), Text: summary, Author: author,
	})
}

func (e *Engine) finishPartWorker(ctx context.Context, state *projectState, partID string) {
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = e.cfg.Store.FinishPartWorker(finish, state.RequesterID, state.ProjectID, partID)
}
