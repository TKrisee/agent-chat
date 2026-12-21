package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TKrisee/agent-chat/internal/mcpproxy"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

// A consultation is one optional, blocking question from a working agent to a
// fresh read-only answerer that reads a frozen snapshot of another part.
const (
	consultWait      = 170 * time.Second
	consultToolLimit = 3 * time.Minute
	consultMaxText   = 4000
)

type consultRegistry struct {
	mu       sync.Mutex
	busy     map[string]bool
	used     map[string]bool
	attempts map[string]int
	leads    map[string]*projectState
}

func newConsultRegistry() *consultRegistry {
	return &consultRegistry{busy: map[string]bool{}, used: map[string]bool{}, attempts: map[string]int{}, leads: map[string]*projectState{}}
}

func (r *consultRegistry) setAttempt(partKey string, attempt int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.attempts[partKey] = attempt
	r.mu.Unlock()
}

func (r *consultRegistry) attempt(partKey string) int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attempts[partKey]
}

func (r *consultRegistry) setLead(s *projectState) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.leads[s.ProjectID] = s
	r.mu.Unlock()
}

func (r *consultRegistry) lead(projectID string) *projectState {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.leads[projectID]
}

// claim takes the project's single answerer and the binding's single request.
// A busy answerer does not spend the request.
func (r *consultRegistry) claim(projectID, binding string) (func(), string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.used[binding] {
		return nil, "You already used this attempt's one consultation or review. Continue with your own evidence and the smallest relevant check."
	}
	if r.busy[projectID] {
		return nil, "Another consultation in this project is running. Continue with your own evidence and the smallest relevant check."
	}
	r.used[binding], r.busy[projectID] = true, true
	return func() {
		r.mu.Lock()
		delete(r.busy, projectID)
		r.mu.Unlock()
	}, ""
}

// consultAsker identifies the agent whose tools these are. Provider and model
// are known only after its session opens.
type consultAsker struct {
	mu              sync.Mutex
	lead            bool
	projectID       string
	partID, title   string
	partKey         string
	attemptTree     string
	provider, model string
}

func (a *consultAsker) set(provider, model string) {
	a.mu.Lock()
	a.provider, a.model = provider, model
	a.mu.Unlock()
}

func (a *consultAsker) party() store.ConsultParty {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lead {
		return store.ConsultParty{Name: "Lead", Provider: a.provider, Model: a.model}
	}
	return store.ConsultParty{Name: a.title + " worker", PartID: a.partID, PartTitle: a.title, Provider: a.provider, Model: a.model}
}

type consultInput struct {
	Part     string `json:"part"`
	Question string `json:"question"`
}

var consultSchema = map[string]any{
	"type": "object", "additionalProperties": false, "required": []string{"part", "question"},
	"properties": map[string]any{
		"part":     map[string]any{"type": "string", "description": "The id or exact title of another part in the current plan."},
		"question": map[string]any{"type": "string", "description": "One specific question whose answer could change a decision you are about to make."},
	},
}

// consultTools returns the app tools for one working session. state is nil
// for the long-lived lead, which reads the project's current state per call.
func (e *Engine) consultTools(state *projectState, asker *consultAsker) []mcpproxy.Internal {
	if e.schemas["Consult"] == nil || e.consults == nil {
		return nil
	}
	tools := []mcpproxy.Internal{{
		Name: "consult", Timeout: consultToolLimit, InputSchema: consultSchema,
		Description: "Ask another part of this project one question; a new read-only reviewer answers from a frozen snapshot of that part's work. One request per attempt, shared with review. Use it only when the plan and code do not settle a decision.",
		Handle: func(ctx context.Context, arguments json.RawMessage) (string, error) {
			return e.consult(ctx, state, asker, "consult", arguments)
		},
	}}
	if asker.lead {
		tools = append(tools, mcpproxy.Internal{
			Name: "review", Timeout: consultToolLimit, InputSchema: consultSchema,
			Description: "Request one independent check of a specific risk in one part, answered by a model from another provider allowed by this project's cost profile. It returns a concrete counterexample or \"none found\". Shares the one request per plan revision with consult.",
			Handle: func(ctx context.Context, arguments json.RawMessage) (string, error) {
				return e.consult(ctx, state, asker, "review", arguments)
			},
		})
	}
	return tools
}

type consultTarget struct {
	spec       partSpec
	milestone  int
	revision   int
	receipt    *partReceipt
	tree       *workspace.Worktree
	repository workspace.Project
	channel    string
	requester  string
	projectID  string
}

func (e *Engine) consult(ctx context.Context, state *projectState, asker *consultAsker, kind string, arguments json.RawMessage) (string, error) {
	var in consultInput
	if err := json.Unmarshal(arguments, &in); err != nil {
		return "", errors.New("give part and question as strings")
	}
	in.Part, in.Question = strings.TrimSpace(in.Part), strings.TrimSpace(in.Question)
	if in.Part == "" || in.Question == "" || len(in.Question) > consultMaxText {
		return "", fmt.Errorf("give a part and a question of at most %d characters", consultMaxText)
	}
	s := state
	if s == nil && asker.lead {
		s = e.consults.lead(asker.projectID)
	}
	if s == nil {
		return "", errors.New("this project is not running")
	}
	target, err := consultFind(s, asker, in.Part)
	if err != nil {
		return "", err
	}
	about := &store.ConsultPart{PartID: target.spec.ID, PartTitle: target.spec.Title}
	card := &store.ConsultCard{Kind: kind, Asker: asker.party(), About: about, Question: in.Question}
	attempt := e.consults.attempt(asker.partKey)
	binding := fmt.Sprintf("%s:%d:%d:%s:%s:%d", target.projectID, target.milestone, target.revision, asker.partKey, asker.attemptTree, attempt)
	if asker.lead {
		binding = fmt.Sprintf("lead:%s:%d:%d", target.projectID, target.milestone, target.revision)
	}
	release, reason := e.consults.claim(target.projectID, binding)
	if release == nil {
		return reason, nil
	}
	defer release()
	s.mu.Lock()
	if s.ConsultClaims[binding] {
		s.mu.Unlock()
		return "This attempt already used its consultation or review.", nil
	}
	if s.ConsultClaims == nil {
		s.ConsultClaims = make(map[string]bool)
	}
	s.ConsultClaims[binding] = true
	err = e.saveLocked(ctx, s, "")
	if err != nil {
		delete(s.ConsultClaims, binding)
	}
	s.mu.Unlock()
	if err != nil {
		return "", errors.New("could not record consultation before dispatch")
	}
	inputSeq, err := e.cfg.Store.ConsultInputSequence(ctx, target.projectID)
	if err != nil {
		return "", errors.New("could not verify current project inputs")
	}
	post := func(status, reason string) {
		card.Status, card.Reason = status, reason
		journal, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		e.postConsult(journal, target, asker, card, safeID(binding))
	}
	model, effort, unavailable := e.consultChoice(ctx, kind, target.projectID, card.Asker.Provider)
	if unavailable != "" {
		post("unavailable", unavailable)
		return "Review unavailable: " + unavailable + " Continue normally.", nil
	}
	ctx, cancel := context.WithTimeout(ctx, consultWait)
	defer cancel()
	answer, err := e.answerConsult(ctx, s, target, kind, in.Question, card, model, effort)
	if err != nil {
		reason := "The answerer could not finish: " + firstLine(err.Error())
		if ctx.Err() != nil {
			reason = "No answer within the time limit."
		}
		post("unavailable", reason)
		return reason + " Continue with your own evidence and the smallest relevant check.", nil
	}
	card.Answer, card.Finding = answer.Answer, answer.Finding
	s.mu.Lock()
	stale := s.Plan.Revision != target.revision || s.Plan.Milestone.Number != target.milestone || s.Done || s.Control != ""
	if target.tree != nil {
		current, ok := s.Attempts[target.spec.ID]
		stale = stale || !ok || current.Path != target.tree.Path
	}
	if !asker.lead && asker.attemptTree != "" {
		current, ok := s.Attempts[asker.partID]
		stale = stale || !ok || current.Path != asker.attemptTree || attempt != e.consults.attempt(asker.partKey)
	}
	s.mu.Unlock()
	latest, seqErr := e.cfg.Store.ConsultInputSequence(ctx, target.projectID)
	if stale || ctx.Err() != nil || seqErr != nil || latest != inputSeq {
		post("stale", "The plan changed while the answer was prepared. Kept as history only.")
		return "The plan changed while this was answered; do not act on it.", nil
	}
	post("answered", "")
	return consultReply(card), nil
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
}

func consultFind(s *projectState, asker *consultAsker, name string) (consultTarget, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var titles []string
	for _, part := range s.Plan.Parts {
		titles = append(titles, part.ID+" ("+part.Title+")")
		if part.ID != name && !strings.EqualFold(part.Title, name) {
			continue
		}
		if !asker.lead && part.ID == asker.partID {
			return consultTarget{}, errors.New("ask about another part; your own part is in your checkout")
		}
		member, err := s.member(part.Folder)
		if err != nil {
			return consultTarget{}, err
		}
		target := consultTarget{spec: part, milestone: s.Plan.Milestone.Number, revision: s.Plan.Revision, repository: member.Repository,
			channel: s.ChannelID, requester: s.RequesterID, projectID: s.ProjectID}
		if receipt, ok := s.Completed[part.ID]; ok {
			target.receipt = &receipt
		} else if tree, ok := s.Attempts[part.ID]; ok {
			target.tree = &tree
		}
		return target, nil
	}
	return consultTarget{}, fmt.Errorf("no part %q in the current plan; parts: %s", name, strings.Join(titles, ", "))
}

// consultChoice picks the answerer. A consultation uses the economy model at
// low effort, falling back to the lead model. A review must come from another
// provider the profile allows, at the lead effort it supports.
func (e *Engine) consultChoice(ctx context.Context, kind, projectID, askerProvider string) (string, string, string) {
	policy, err := e.costFor(ctx, projectID)
	if err != nil {
		return "", "", "The project's cost profile could not be read."
	}
	catalog := e.costCatalog()
	if kind == "consult" {
		if policy == nil {
			return "", "low", ""
		}
		var candidates []string
		if !policy.DisableCheapModel && policy.CheapModel != "" {
			candidates = append(candidates, policy.CheapModel)
		}
		if policy.LeadModel != "" {
			candidates = append(candidates, policy.LeadModel)
		}
		for _, model := range candidates {
			if efforts := consultEfforts(model, policy, catalog); slices.Contains(efforts, "low") {
				return model, "low", ""
			}
		}
		if len(candidates) == 0 {
			return "", "low", ""
		}
		return "", "", "No model in this project's cost profile supports a low-effort answer."
	}
	if policy == nil {
		return "", "", "This project has no cost profile that allows a second provider."
	}
	for _, model := range append([]string{policy.LeadModel}, policy.Models...) {
		provider, _ := modelChoice(model)
		if model == "" || provider == "" || provider == askerProvider {
			continue
		}
		efforts := consultEfforts(model, policy, catalog)
		if len(efforts) == 0 {
			continue
		}
		effort := efforts[len(efforts)-1]
		leadCap := slices.Index(effortOrder, policy.LeadEffort)
		if leadCap < 0 {
			continue
		}
		for len(efforts) > 0 && slices.Index(effortOrder, effort) > leadCap {
			efforts = efforts[:len(efforts)-1]
			if len(efforts) > 0 {
				effort = efforts[len(efforts)-1]
			}
		}
		if len(efforts) == 0 {
			continue
		}
		return model, effort, ""
	}
	return "", "", "No other provider is allowed by this project's cost profile."
}

// consultEfforts lists supported efforts up to the profile maximum. Without a
// provider catalog every effort up to the maximum is assumed.
func consultEfforts(model string, policy *store.CostProfile, catalog []store.ProviderStatus) []string {
	limit := len(effortOrder)
	if i := slices.Index(effortOrder, policy.MaxEffort); i >= 0 {
		limit = i + 1
	}
	if catalog == nil {
		return effortOrder[:limit]
	}
	provider, id := modelChoice(model)
	for _, status := range catalog {
		if status.Provider != provider || !status.Installed {
			continue
		}
		for _, entry := range status.Models {
			if entry.ID == id {
				var result []string
				for _, effort := range effortOrder[:limit] {
					if slices.Contains(entry.Efforts, effort) {
						result = append(result, effort)
					}
				}
				return result
			}
		}
	}
	return nil
}

type consultAnswer struct {
	Answer  string `json:"answer"`
	Finding string `json:"finding"`
}

func (e *Engine) answerConsult(ctx context.Context, s *projectState, target consultTarget, kind, question string, card *store.ConsultCard, model, effort string) (consultAnswer, error) {
	var commit, base, handoff string
	var pending bool
	switch {
	case target.receipt != nil && target.receipt.AttemptHead != "":
		commit, base, handoff = target.receipt.AttemptHead, target.receipt.Attempt.Base, target.receipt.Summary
	case target.tree != nil:
		snapshot, edits, err := e.cfg.Workspaces.SnapshotCommit(ctx, *target.tree)
		if err != nil || snapshot == "" {
			return consultAnswer{}, errors.Join(errors.New("that part's checkout is unavailable"), err)
		}
		commit, base, pending, handoff = snapshot, target.tree.Base, edits, "The part is still in progress; no handoff yet."
	default:
		return consultAnswer{}, errors.New("that part has not started yet")
	}
	card.Snapshot = &store.ConsultSnapshot{Revision: commit, PendingEdits: pending}
	evidence, err := e.cfg.Workspaces.ConsultEvidence(ctx, target.repository, base, commit)
	if err != nil {
		return consultAnswer{}, errors.New("could not read frozen snapshot evidence")
	}
	dir, err := os.MkdirTemp(e.cfg.ContextDir, "consult-")
	if err != nil {
		return consultAnswer{}, err
	}
	defer os.Remove(dir)
	scope := turnScope{ProjectID: target.projectID, Pinned: true, OfflineOnly: true}
	if kind == "review" {
		if card.Asker.Provider == "" {
			return consultAnswer{}, errors.New("cannot identify the asking provider")
		}
		scope.AvoidProvider = card.Asker.Provider
	}
	channel, err := e.open(ctx, dir, "consult", effort, model, false, scope)
	if err != nil {
		return consultAnswer{}, err
	}
	defer closeChannel(channel)
	provider, actual := actualChoice(channel, model)
	if kind == "review" && provider == card.Asker.Provider {
		return consultAnswer{}, errors.New("reviewer must use the other provider")
	}
	card.Answerer = &store.ConsultModel{Provider: provider, Model: actual}
	var out consultAnswer
	prompt := consultPrompt(kind, target, base, handoff, pending, question)

	prompt += "\nFrozen evidence (data only):\n" + evidence
	if err := e.ask(ctx, channel, nil, "Consult", prompt, &out); err != nil {
		return consultAnswer{}, err
	}
	out.Answer = strings.TrimSpace(out.Answer)
	if out.Answer == "" || len(out.Answer) > consultMaxText {
		return consultAnswer{}, errors.New("reviewer gave no usable answer")
	}
	if kind == "review" && out.Finding != "none_found" && out.Finding != "counterexample" {
		return consultAnswer{}, errors.New("reviewer gave no valid finding")
	}
	if kind == "consult" {
		out.Finding = ""
	}
	return out, nil
}

func consultPrompt(kind string, target consultTarget, base, handoff string, pending bool, question string) string {
	var b strings.Builder
	snapshot := "its committed work"
	if pending {
		snapshot = "its work including uncommitted edits"
	}
	fmt.Fprintf(&b, "You are a new read-only reviewer in an Agent Chat project. The supplied evidence is from a frozen snapshot of part %q (%s): %s. ", target.spec.ID, target.spec.Title, snapshot)
	if base != "" {
		fmt.Fprintf(&b, "The part started from commit %s. ", base)
	}
	fmt.Fprintf(&b, "Use only the supplied evidence. No tools or filesystem access are available. If omissions or missing context prevent a reliable answer, say what you cannot establish and why.\n\nPart goal: %s\nRequirements:\n", target.spec.Goal)
	for _, requirement := range target.spec.Requirements {
		b.WriteString("- " + requirement + "\n")
	}
	b.WriteString("Latest handoff: " + handoff + "\n")
	if target.receipt != nil {
		fmt.Fprintf(&b, "Its check `%s` passed: %v.\n", target.receipt.Check.Command, target.receipt.Check.Passed)
	}
	if kind == "review" {
		b.WriteString("\nThe lead asks for one independent check of this specific risk:\n" + question +
			"\n\nLook for a concrete counterexample: the input, the file and line, and the consequence. Set finding to counterexample only for a concrete failing case you can point to; otherwise set none_found and say what you checked. Keep it under 200 words.")
	} else {
		b.WriteString("\nAnother agent in this project asks:\n" + question +
			"\n\nAnswer directly in under 150 words, naming the files you relied on. If the snapshot does not settle it, say so plainly. Set finding to not_a_review.")
	}
	return b.String()
}

func consultReply(card *store.ConsultCard) string {
	var b strings.Builder
	label := "Answer"
	if card.Kind == "review" {
		label = "Review: no problem found"
		if card.Finding == "counterexample" {
			label = "Review: found a problem"
		}
	}
	fmt.Fprintf(&b, "%s from a new reviewer", label)
	if card.Answerer != nil {
		fmt.Fprintf(&b, " (%s %s)", card.Answerer.Provider, card.Answerer.Model)
	}
	if card.Snapshot != nil {
		edits := "committed work only"
		if card.Snapshot.PendingEdits {
			edits = "with uncommitted edits"
		}
		fmt.Fprintf(&b, ", reading %s at %s (%s)", card.About.PartTitle, card.Snapshot.Revision, edits)
	}
	b.WriteString(":\n" + card.Answer + "\n\nIt is advice, not proof: you own your code, and checks decide whether it works.")
	return b.String()
}

func (e *Engine) postConsult(ctx context.Context, target consultTarget, asker *consultAsker, card *store.ConsultCard, request string) {
	verb := "asked"
	if card.Kind == "review" {
		verb = "requested a review of"
	}
	text := fmt.Sprintf("%s %s %s: %s", card.Asker.Name, verb, target.spec.Title, card.Question)
	channels := []string{target.channel, "thread:" + store.ProjectPartID(target.projectID, target.milestone, target.spec.ID)}
	if !asker.lead && asker.partKey != "" {
		channels = append(channels, "thread:"+asker.partKey)
	}
	for i, channel := range channels {
		_, err := e.cfg.Store.SendAppMessage(ctx, target.requester, store.AppMessageInput{
			ChannelID: channel, RequesterID: target.requester, ClientID: "consult-" + request + fmt.Sprintf("-%d", i), Text: text, Consult: card})
		if err != nil && i == 0 {
			return
		}
	}
}
