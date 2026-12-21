package project

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

type waveSteerKey struct{}

type steerableWorker interface {
	Steer(context.Context, string) error
}

type waveSteer struct {
	mu          sync.Mutex
	turn        steerableWorker
	chatter     *workerChatter
	closed      atomic.Bool
	replacement *partSpec
	marker      string
	reuse       atomic.Bool
	terminal    atomic.Bool
}

func (w *waveSteer) bind(turn steerableWorker, chatter *workerChatter) {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Only the first turn in this worker lifetime can adopt a correction.
	if w.turn == nil {
		w.turn, w.chatter = turn, chatter
	}
}

func (w *waveSteer) active() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.turn != nil && !w.closed.Load()
}

func (w *waveSteer) workerName() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.chatter == nil {
		return ""
	}
	return w.chatter.author.Name
}

func (w *waveSteer) requestRestart(reuse bool) {
	w.reuse.Store(reuse)
}

func (w *waveSteer) accept(ctx context.Context, update *waveUpdate, old partSpec) bool {
	replacement, ok := steerReplacement(update, old)
	if !ok {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.turn == nil || w.closed.Load() {
		return false
	}
	marker := "[correction " + rand.Text() + "]"
	provider := ""
	if w.chatter != nil {
		provider = w.chatter.author.Provider

	}
	// The installed Claude protocol cannot bind a writable steer to this
	// same turn. The revised worker will open its own approved check script.
	if provider == "claude" {
		return false
	}
	input := fmt.Sprintf("The app accepted a correction to this same assignment. Finish the revised goal: %s\n%s\nIn the final summary include the exact receipt %s only after implementing this correction.", replacement.Goal, workerCheckInstruction(provider, replacement.Check.Command, replacement.Check), marker)
	steerCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if w.chatter != nil {
		w.chatter.muted.Store(true)
	}
	if err := w.turn.Steer(steerCtx, input); err != nil || w.closed.Load() {
		return false
	}
	w.replacement, w.marker = &replacement, marker
	return true
}

func (w *waveSteer) checkCommand() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.replacement == nil {
		return ""
	}
	return w.replacement.Check.Command
}

func (w *waveSteer) corrected(summary string) (*partSpec, string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.replacement == nil || !strings.Contains(summary, w.marker) {
		return nil, summary, w.replacement != nil
	}
	return w.replacement, strings.TrimSpace(strings.ReplaceAll(summary, w.marker, "")), true
}

func ordinaryWaveCorrection(message store.Message) bool {
	return !message.Deleted && message.TargetMemberID == "" && message.ThreadOf == "" && message.Skill == "" &&
		message.Action == nil && message.ReplyTo == nil && len(message.Attachments) == 0 && !isAnswer(message) && messageControl(message) == ""
}

func steerReplacement(update *waveUpdate, old partSpec) (partSpec, bool) {
	if update == nil || !update.Ordinary || update.Output.Plan == nil || len(update.Output.Questions) != 0 {
		return partSpec{}, false
	}
	next := update.Output.Plan
	if !slices.Contains(next.Changes.Cancel, old.ID) || !slices.Contains(next.Changes.Add, old.ID) {
		return partSpec{}, false
	}
	var part partSpec
	for _, spec := range next.Parts {
		if spec.ID == old.ID {
			part = spec
			break
		}
	}
	// Do not change filesystem scope, permissions, routing or dependencies of
	// an already running worker. Only the goal and its proof can change.
	if part.ID != old.ID || part.Narrow != old.Narrow || part.Image != old.Image ||
		!sameSteerOption(part.Model, old.Model) || !sameSteerOption(part.Effort, old.Effort) ||
		!sameSteerOption(part.Prepare, old.Prepare) || part.NewSkill != nil || old.NewSkill != nil ||
		!slices.Equal(part.Skills, old.Skills) ||
		!slices.Equal(part.Dependencies, old.Dependencies) {
		return partSpec{}, false
	}
	return part, true
}

func sameSteerOption(a, b *string) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func routedWaveUpdate(s *projectState, message store.Message, live []partSpec, decision liveCorrection) *waveUpdate {
	if decision.Route != "steer" || len(decision.Assignments) == 0 {
		return nil
	}
	active := make(map[string]partSpec, len(live))
	for _, part := range live {
		active[part.ID] = part
	}
	affected := make(map[string]liveCorrectionAssignment, len(decision.Assignments))
	for _, assignment := range decision.Assignments {
		if _, ok := active[assignment.PartID]; !ok || strings.TrimSpace(assignment.Instruction) == "" {
			return nil
		}
		if _, exists := affected[assignment.PartID]; exists {
			return nil
		}
		affected[assignment.PartID] = assignment
	}
	old := s.Plan
	next := old
	next.Parts = slices.Clone(old.Parts)
	next.Changes = planChanges{}
	next.Revision++
	next.BasedOn = &old.Revision
	keepEdits := make(map[string]bool, len(affected))
	for i, part := range next.Parts {
		// If another part depends on a revised part, the full lead must
		// decide its disposition rather than keeping a potentially stale result.
		if slices.ContainsFunc(part.Dependencies, func(id string) bool { _, hit := affected[id]; return hit }) {
			return nil
		}
		assignment, changes := affected[part.ID]
		if !changes {
			next.Changes.Keep = append(next.Changes.Keep, part.ID)
			continue
		}
		next.Parts[i].Goal = assignment.Instruction
		if assignment.Check != nil {
			next.Parts[i].Check = *assignment.Check
			if len(next.Parts) == 1 && old.Check == part.Check {
				next.Check = *assignment.Check
			}
		}
		keepEdits[part.ID] = assignment.KeepEdits
		next.Changes.Cancel = append(next.Changes.Cancel, part.ID)
		next.Changes.Add = append(next.Changes.Add, part.ID)
	}
	if len(keepEdits) != len(affected) || validatePlan(next, &old, s.Roadmap[old.Milestone.Number-1]) != nil {
		return nil
	}
	return &waveUpdate{MessageID: message.ID, Correction: message.Text, Revision: old.Revision,
		Ordinary: true, Routed: true, KeepEdits: keepEdits, Output: leadTurn{Plan: &next}}
}

type restartedWorkerKey struct{}

type restartedWorker struct {
	source string
	partID string
	name   string
}

func (e *Engine) postWorkerRestart(ctx context.Context, s *projectState, restart restartedWorker) {
	if s == nil || restart.name == "" {
		return
	}
	_, _ = e.cfg.Store.SendAppMessage(ctx, s.RequesterID, store.AppMessageInput{
		ChannelID: s.ChannelID, RequesterID: s.RequesterID,
		ClientID: "restart:" + restart.source + ":" + restart.partID,
		Text:     "Restarted " + restart.name + " on the revised assignment.",
	})
}

func (e *Engine) canReuseStoppedAttempt(ctx context.Context, s *projectState, result partResult) bool {
	member, err := s.member(result.part.Folder)
	if err != nil || !result.reusable || result.tree.Project != member.Repository || s.Attempts[result.part.ID] != result.tree {
		return false
	}
	tip, err := e.cfg.Workspaces.InternalTip(ctx, member.Repository)
	if err != nil || tip != result.tree.Base {
		return false
	}
	head, err := e.cfg.Workspaces.WorktreeHead(ctx, result.tree)
	return err == nil && head == tip
}

type routedPartResult struct {
	Revision, Attempt           int
	ID, Commit, Summary         string
	WorkerName, Provider, Model string
	Tree                        workspace.Worktree
	Check                       checks.Result
	WorkerObservedProof         bool `json:",omitempty"`
}

// The revised plan and its adopted results are saved together. Replay verifies
// the exact captured commit and resumes integration without another model turn.
func (e *Engine) finishRoutedResults(ctx context.Context, s *projectState, packet string) error {
	for len(s.RoutedResults) > 0 {
		receipt := s.RoutedResults[0]
		if _, done := s.Completed[receipt.ID]; !done {
			index := slices.IndexFunc(s.Plan.Parts, func(part partSpec) bool { return part.ID == receipt.ID })
			if !receipt.WorkerObservedProof || index < 0 || s.Plan.Revision != receipt.Revision || s.Attempts[receipt.ID] != receipt.Tree ||
				!successfulNarrowCheck(receipt.Check, receipt.Commit, s.Plan.Parts[index].Check.Command) {
				return workspace.ErrStale
			}
			member, err := s.member(s.Plan.Parts[index].Folder)
			if err != nil || receipt.Tree.Project != member.Repository {
				return workspace.ErrStale
			}
			if err := e.verifyPartSiblings(ctx, s, receipt.ID, receipt.Tree); err != nil {
				return err
			}
			tip, err := e.cfg.Workspaces.InternalTip(ctx, member.Repository)
			if err != nil {
				return err
			}
			if err := e.cfg.Workspaces.VerifyRetained(ctx, receipt.Tree, receipt.Commit, tip); err != nil {
				return err
			}
			if err := e.combine(ctx, s, partResult{
				part: s.Plan.Parts[index], tree: receipt.Tree, commit: receipt.Commit, check: receipt.Check,
				attempt: receipt.Attempt, provider: receipt.Provider, model: receipt.Model,
				workerName: receipt.WorkerName, summary: receipt.Summary, observedProof: true,
			}, packet); err != nil {
				return err
			}
		}
		s.RoutedResults = s.RoutedResults[1:]
		if err := e.save(ctx, s, ""); err != nil {
			return err
		}
	}
	return nil
}
