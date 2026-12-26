package project

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// deliveryIntent is a checked milestone on its way into the folders it
// changes. Git decides what is delivered already: a folder whose branch
// contains its candidate. Review stays empty until the Lead accepts it.
type deliveryIntent struct {
	Members []memberDelivery
	Review  leadTurn
	// Check proves the combined work: the worker's run of the one part every
	// other part leads to, or its run again on the operator's newest state. It
	// is nil when the parts were only checked on their own.
	Check *checks.Result `json:",omitempty"`
	// Aside are the operator's files in the delivery's way that go to Git's
	// stash for it, and PutAside where they are there until bringBack pops
	// them. Left holds the delivery.
	Aside    []string          `json:",omitempty"`
	PutAside []workspace.Stash `json:",omitempty"`
	Left     *leftFiles        `json:",omitempty"`
}

// leftFiles are files in the delivery's way the operator chose to leave.
// CardID is their question's, which holds while they stay as they are.
type leftFiles struct {
	Files  []string
	CardID string
}

// memberDelivery is one changed folder's candidate.
type memberDelivery struct {
	ID        string
	Candidate workspace.Delivery
}

func (intent *deliveryIntent) member(id string) *memberDelivery {
	for i := range intent.Members {
		if intent.Members[i].ID == id {
			return &intent.Members[i]
		}
	}
	return nil
}

// describe names each folder's candidate for the Lead.
func (intent *deliveryIntent) describe(s *projectState) string {
	var details []string
	for _, m := range intent.Members {
		name := m.ID
		if member, err := s.member(m.ID); err == nil {
			name = member.Name
		}
		details = append(details, fmt.Sprintf("%s at %s (commit %s)%s", name, m.Candidate.Worktree.Path, m.Candidate.Candidate, submoduleReviewContext(m.Candidate)))
	}
	return strings.Join(details, "; ")
}

// sinks are the parts no other part depends on. A lone part is its own
// sink. An integration part that depends on all the others is the only
// one: it starts once they are combined, so its check runs on the combined
// work. Several sinks mean the merged check was skipped.
func (p plan) sinks() []partSpec {
	return slices.DeleteFunc(slices.Clone(p.Parts), func(part partSpec) bool {
		return slices.ContainsFunc(p.Parts, func(other partSpec) bool { return slices.Contains(other.Dependencies, part.ID) })
	})
}

func (p plan) isSink(id string) bool {
	return slices.ContainsFunc(p.sinks(), func(part partSpec) bool { return part.ID == id })
}

func (s *projectState) setAnchor(id, base string) { s.setStart(id, base, "") }

func (s *projectState) setStart(id, base, carried string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.Members {
		if s.Members[i].ID == id {
			s.Members[i].Anchor, s.Members[i].Carried = base, carried
		}
	}
}

// prepareDelivery makes the milestone one commit in every folder it changed,
// or takes the parts' own commits when they go online, and saves them as one
// draft, which the Lead then reviews. They hold the files the workers checked.
func (e *Engine) prepareDelivery(ctx context.Context, s *projectState) error {
	intent := &deliveryIntent{}
	var folders []workspace.Checkout
	for _, member := range s.Members {
		id := member.ID
		tip, err := e.cfg.Workspaces.InternalTip(ctx, member.Repository)
		if err != nil {
			return err
		}
		if tip == member.Anchor && !s.gaveFiles(member) {
			continue // the milestone didn't change this folder
		}
		var candidate workspace.Delivery
		if s.online() || tip == member.Anchor {
			candidate, err = e.cfg.Workspaces.DeliverAsIs(ctx, member.Repository, member.Anchor, tip, tip)
		} else {
			candidate, err = e.cfg.Workspaces.PrepareDelivery(ctx, member.Repository, member.Anchor, tip, s.Plan.Milestone.Title)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", member.Name, err)
		}
		folders = append(folders, workspace.Checkout{Project: member.Repository, Commit: candidate.Candidate, Submodules: candidate.ChangedSubmodules()})
		intent.Members = append(intent.Members, memberDelivery{ID: id, Candidate: candidate})
	}
	if len(intent.Members) == 0 {
		// Nothing was built: every part runs again, also after a pause.
		clear(s.Completed)
		if err := e.save(ctx, s); err != nil {
			return err
		}
		return &workFailure{cause: errors.New("every part passed its check, but none of them changed a file")}
	}
	trees, err := e.cfg.Workspaces.PrepareFolders(ctx, folders)
	if err != nil {
		return err
	}
	for i, tree := range trees {
		intent.Members[i].Candidate.Worktree = tree
	}
	if sinks := s.Plan.sinks(); len(sinks) == 1 {
		receipt := s.Completed[sinks[0].ID].Check
		intent.Check = &receipt
	}
	s.Delivery = intent
	return e.save(ctx, s)
}

// gaveFiles says whether the customer got files out of this folder's parts.
func (s *projectState) gaveFiles(member memberState) bool {
	for _, receipt := range s.Completed {
		if len(receipt.Files) != 0 && receipt.Attempt.Project.Equal(member.Repository) {
			return true
		}
	}
	return false
}

// catchUp is what happens when the operator's branches moved while the
// agents worked. Right before the delivery, Git puts the work on the newest
// state of every folder that moved, and the check of every sink part runs
// once more there, with the folders the milestone didn't change as the
// operator has them now. Work that no longer fits goes to the Lead. Parts that
// are online already stay as they are: they only join what the operator has.
func (e *Engine) catchUp(ctx context.Context, s *projectState) error {
	if s.online() {
		return e.joinFolders(ctx, s)
	}
	intent := s.Delivery
	caughtUp, others := map[string]workspace.Delivery{}, map[string]string{}
	moved, commits := map[string]string{}, map[string]string{}
	for _, member := range s.Members {
		id, commit := member.ID, member.Anchor
		if d := intent.member(id); d != nil {
			candidate := d.Candidate
			state, err := e.cfg.Workspaces.DeliveryState(ctx, member.Repository, candidate)
			if err == nil && state == workspace.Moved {
				candidate, err = e.cfg.Workspaces.CatchUp(ctx, member.Repository, candidate, s.Plan.Milestone.Title)
				caughtUp[id] = candidate
			}
			if conflict := (*workspace.ConflictError)(nil); errors.As(err, &conflict) {
				return e.restart(ctx, s, map[string]string{id: conflict.Onto}, "", fmt.Errorf("the operator's branch moved and the milestone no longer fits it: %w", err))
			}
			if err != nil {
				return err
			}
			if commit = candidate.Candidate; candidate.Parent != member.Anchor {
				moved[id] = candidate.Parent
			}
		} else {
			var err error
			if commit, err = e.cfg.Workspaces.TargetTip(ctx, member.Repository); err != nil {
				return err
			}
			if commit != member.Anchor {
				moved[id], others[id] = commit, commit
			}
		}
		commits[member.Repository.CommonDir] = commit
	}
	if len(caughtUp) == 0 && len(others) == 0 {
		return nil
	}
	sinks := s.Plan.sinks()
	var check *checks.Result
	for _, part := range sinks {
		if err := e.admitWork(s.Repository.Folder); err != nil {
			return err
		}
		result, err := e.checkAgain(ctx, s, part, commits)
		if ctx.Err() != nil {
			return ctx.Err() // a Stop, not a failing check
		}
		if err == nil && !result.Passed {
			err = checkFailure(result)
		}
		if err != nil {
			return e.restart(ctx, s, moved, part.ID, fmt.Errorf("the milestone was checked again on the operator's moved branches and failed there: %w", err))
		}
		if len(sinks) == 1 {
			check = &result
		}
	}
	intent.Check = check
	for id, candidate := range caughtUp {
		intent.member(id).Candidate = candidate
	}
	for id, base := range others {
		if err := e.follow(ctx, s, id, base); err != nil {
			return err
		}
	}
	return e.save(ctx, s)
}

// joinFolders brings the milestone together with the operator's own commits
// in every folder that has some. The project's private branch stays without
// them: only the operator puts those online.
func (e *Engine) joinFolders(ctx context.Context, s *projectState) error {
	moved := false
	for i := range s.Delivery.Members {
		d := &s.Delivery.Members[i].Candidate
		member, err := s.member(s.Delivery.Members[i].ID)
		if err != nil {
			return err
		}
		repo := member.Repository
		state, err := e.cfg.Workspaces.DeliveryState(ctx, repo, *d)
		if err != nil {
			return err
		}
		if state != workspace.Moved {
			continue
		}
		mine, err := e.cfg.Workspaces.TargetTip(ctx, repo)
		if err != nil {
			return err
		}
		both, err := e.join(ctx, s, repo, mine, d.Candidate, "They come from the operator's own commits in the project's folder. Keep what both sides are for.")
		if err != nil {
			return err
		}
		tree := d.Worktree
		if *d, err = e.cfg.Workspaces.DeliverAsIs(ctx, repo, d.Anchor, d.Tip, both); err != nil {
			return err
		}
		d.Worktree, moved = tree, true
	}
	if !moved {
		return nil
	}
	return e.save(ctx, s)
}

// follow moves a folder's private ref and base to target.
func (e *Engine) follow(ctx context.Context, s *projectState, id, target string) error {
	member, err := s.member(id)
	if err != nil {
		return err
	}
	expected, err := e.cfg.Workspaces.InternalTip(ctx, member.Repository)
	if err == nil {
		err = e.cfg.Workspaces.Advance(ctx, member.Repository, expected, target)
	}
	if err == nil {
		s.setAnchor(id, target)
	}
	return err
}

// restart starts the milestone over on the operator's moved branches when
// the work no longer fits them: Git can't re-apply it, or its check fails on
// the operator's moved branches. The delivery is dropped, each moved folder's
// private ref moves to the operator's branch, the failed part, the parts
// combined in those folders and the ones that built on them no longer count, and the Lead
// revises the milestone from the cause, like any failed work. Once a folder
// has the milestone, the project pauses with the cause instead.
func (e *Engine) restart(ctx context.Context, s *projectState, moved map[string]string, failed string, cause error) error {
	if e.deliveryStarted(ctx, s) {
		return cause
	}
	s.Delivery = nil
	s.reopen(s.Plan, failed)
	for id, target := range moved {
		if err := e.follow(ctx, s, id, target); err != nil {
			return errors.Join(err, e.save(ctx, s))
		}
		member, err := s.member(id)
		if err != nil {
			return errors.Join(err, e.save(ctx, s))
		}
		for part, receipt := range s.Completed {
			if len(s.Members) < 2 || receipt.Integration.Worktree.Project.Equal(member.Repository) {
				s.reopen(s.Plan, part)
			}
		}
	}
	if err := e.save(ctx, s); err != nil {
		return err
	}
	return &workFailure{cause: cause}
}

// reviewDelivery asks the Lead to review the checked candidates. On rework
// the delivery is dropped and the revised plan runs; on acceptance the
// review is saved with the delivery.
func (e *Engine) reviewDelivery(ctx context.Context, s *projectState) error {
	intent := s.Delivery
	if err := e.progress(ctx, s, "running", "Reviewing checked milestone"); err != nil {
		return err
	}
	packet, err := e.contextPacket(ctx, s)
	if err != nil {
		return err
	}
	var roots []string
	for _, m := range intent.Members {
		roots = append(roots, m.Candidate.Worktree.Path)
	}
	channel, at, err := e.lead(ctx, s, filepath.Dir(packet), roots...)
	if err != nil {
		return err
	}
	defer e.leave(at)
	// The lead was opened with these candidates' folders; the next turn opens afresh.
	defer e.releaseLead(s.ProjectID)

	evidence := "Each part passed its own check, and no part checked the combined work; do not claim it was checked."
	if intent.Check != nil {
		evidence = fmt.Sprintf("The verified check %q succeeded; output:\n%s\n%s", intent.Check.Command, intent.Check.Stdout, intent.Check.Stderr)
	}
	var unchanged []string
	for _, part := range s.Plan.Parts {
		if files := s.Completed[part.ID].Files; len(files) != 0 {
			evidence += fmt.Sprintf("\nThe customer has these files of %s in the folder %s of their project folder: %s.", part.ID, workspace.FinishedFolder, strings.Join(files, ", "))
		} else if s.Completed[part.ID].Integration.Commit == "" {
			unchanged = append(unchanged, fmt.Sprintf("%s (%s)", part.ID, part.Title))
		}
	}
	if len(unchanged) != 0 {
		evidence += "\nThese parts changed no file, whatever their summary says: " + strings.Join(unchanged, ", ") + ". That is right for a part that only tests the others. If one was meant to change something, ask for rework."
	}
	evidence += s.reviews()
	prompt := fmt.Sprintf("Review milestone %d revision %d against the candidate: %s. Context: %s. %s\nReturn review with the exact current revision. On acceptance include launch when the project can be tried: kind open with the path of a file to open, or kind run with the start command as argv (run in the project folder) and the local http://127.0.0.1:PORT URL it serves, and the folder it is in. Otherwise set launch to null. On accept and remaining milestones, return the very next plan with revision+1, current based_on_revision and empty changes lists. On final success use done=true and plan=null. On rework return a new revision of the same milestone.",
		s.Plan.Milestone.Number, s.Plan.Revision, intent.describe(s), packet, evidence)
	var output leadTurn
	key := fmt.Sprintf("review:%d:%s", s.Plan.Revision, intent.Members[0].Candidate.Candidate)
	if err := e.askLead(ctx, channel, s, at, "Reviewing milestone", prompt, &output, func() error {
		if err := validateReview(s, output); err != nil {
			return err
		}
		return s.validateLaunch(intent, output.Review)
	}); err != nil {
		return err
	}
	// The review is saved with the delivery, which a rework drops.
	intent.Review = output
	if err := e.applyLead(ctx, s, output, leadSource{key: key, messages: at.heard}); err != nil {
		return err
	}
	if s.Delivery == nil {
		return e.flushCleanup(ctx, s)
	}
	return nil
}

// validateLaunch checks the Lead's launch against the candidate of the
// folder it names.
func (s *projectState) validateLaunch(intent *deliveryIntent, review *review) error {
	if review == nil || review.Launch == nil {
		return nil
	}
	member, err := s.member(review.Launch.Folder)
	if err != nil {
		return err
	}
	d := intent.member(member.ID)
	if d == nil {
		return errors.New("launch must name a folder this milestone changes")
	}
	review.Launch.Folder = member.ID
	return validateLaunchReview(d.Candidate.Worktree.Path, review)
}

// deliveryStarted reports whether Git shows the candidate in some folder
// already. A started delivery finishes before new chat is handled, so all
// folders change or none.
func (e *Engine) deliveryStarted(ctx context.Context, s *projectState) bool {
	return s.Delivery != nil && slices.ContainsFunc(s.Delivery.Members, func(m memberDelivery) bool {
		return m.Candidate.Tip != m.Candidate.Anchor && e.delivered(ctx, s, m)
	})
}

// delivered reports whether Git shows the candidate in the folder.
func (e *Engine) delivered(ctx context.Context, s *projectState, m memberDelivery) bool {
	member, err := s.member(m.ID)
	if err != nil {
		return false
	}
	state, err := e.cfg.Workspaces.DeliveryState(ctx, member.Repository, m.Candidate)
	return err == nil && state == workspace.Delivered
}

// deliver brings the reviewed milestone into every folder it changes, all
// or none. The work catches up with branches the operator moved, then Git's
// dry run runs in every folder, and only then does each branch move. A folder
// that already has its candidate, from before a crash or a hold, is left as
// it is.
func (e *Engine) deliver(ctx context.Context, s *projectState) error {
	if s.Delivery.Review.Review == nil {
		if err := e.reviewDelivery(ctx, s); err != nil || s.Delivery == nil || e.hasOpenQuestion(ctx, s) {
			return err
		}
	}
	intent := s.Delivery
	started := e.deliveryStarted(ctx, s)
	if err := e.catchUp(ctx, s); err != nil {
		return err
	}
	// Git's own dry run in every folder before the first write.
	refused := &workspace.DeliveryRefusedError{}
	for _, m := range intent.Members {
		member, err := s.member(m.ID)
		if err != nil {
			return err
		}
		err = e.cfg.Workspaces.CheckDelivery(ctx, member.Repository, m.Candidate)
		var folder *workspace.DeliveryRefusedError
		switch {
		case errors.As(err, &folder) && len(s.Members) > 1:
			refused.AddFolder(member.Name, folder)
		case errors.As(err, &folder):
			refused = folder
		case err != nil:
			return err
		}
	}
	if len(refused.Paths) != 0 || refused.Detail != "" {
		return refused
	}
	if !started {
		if e.parked(ctx, s) {
			return errInputPending
		}
		if err := e.inputQueued(ctx, s); err != nil {
			return err
		}
	}
	programs := e.programsIn(ctx, s)
	for _, m := range intent.Members {
		member, err := s.member(m.ID)
		if err != nil {
			return err
		}
		if err := e.cfg.Workspaces.Deliver(ctx, member.Repository, m.Candidate); err != nil {
			return fmt.Errorf("%s: %w", member.Name, err)
		}
	}
	return e.finishDelivery(ctx, s, programs)
}

// finishDelivery runs once every folder has its candidate: the next
// milestone starts from what was delivered, and one delivery message says it
// all, also which of the customer's programs had the project open.
func (e *Engine) finishDelivery(ctx context.Context, s *projectState, programs []string) error {
	intent := s.Delivery
	if err := e.bringBack(ctx, s, intent); err != nil {
		return err
	}
	review := intent.Review.Review
	summary := review.Summary
	var files []string
	var folders []store.DeliveryFolder // a one-folder delivery lists none
	submodules := false
	for i := range intent.Members {
		m := &intent.Members[i]
		member, err := s.member(m.ID)
		if err != nil {
			return err
		}
		submodules = submodules || !s.online() && slices.ContainsFunc(m.Candidate.Children, func(c workspace.ChildDelivery) bool { return c.Parent != c.Candidate })
		changed, err := e.cfg.Workspaces.ChangedFiles(ctx, member.Repository, m.Candidate.Anchor, m.Candidate.Tip)
		if err != nil {
			return err
		}
		// The next milestone starts from what was delivered, or from the parts
		// as they are online.
		base := m.Candidate.Tip
		if !s.online() {
			if base, err = e.cfg.Workspaces.AdoptDelivery(ctx, member.Repository, m.Candidate); err != nil {
				return fmt.Errorf("%s: %w", member.Name, err)
			}
		}
		s.setAnchor(m.ID, base)
		if len(s.Members) == 1 {
			files = changed
			continue
		}
		folders = append(folders, store.DeliveryFolder{ID: member.ID, Name: member.Name, Path: member.Repository.Folder, Commit: m.Candidate.Candidate})
		for _, path := range changed {
			files = append(files, member.Name+"/"+path)
		}
	}
	if again := loadAgain(programs); again != "" {
		summary += "\n\n" + strings.TrimSpace(again)
	}
	if submodules {
		summary += "\n\nPush the submodule branches before you push the main repository."
	}
	var check *store.CheckSummary
	if intent.Check != nil {
		check = checkSummary(*intent.Check)
	}
	p := s.Plan
	done := intent.Review.Done
	s.Requirements, s.Roadmap = s.changedRoadmap(intent.Review.Roadmap)
	commit := intent.Members[0].Candidate.Candidate
	if _, err := e.cfg.Store.SaveDelivery(ctx, store.DeliveryInput{
		ProjectID: s.ProjectID, Commit: commit, Name: p.Milestone.Name, Title: p.Milestone.Title, Text: summary, Folders: folders,
		Milestone: p.Milestone.Number, Total: len(s.Roadmap), TryIt: []string{p.Milestone.TryIt}, Done: done,
		Check: check, ChangedFiles: files, Launch: review.Launch, MergedCheckSkipped: len(p.sinks()) > 1,
	}); err != nil {
		return err
	}
	if err := e.learnFrom(ctx, s); err != nil {
		return err
	}
	s.Delivery = nil
	e.noteFolders(ctx, s)
	s.Done = done
	if intent.Review.Plan != nil {
		applyRevision(s, *intent.Review.Plan)
	}
	s.resume()
	if err := e.save(ctx, s); err != nil {
		return err
	}
	if intent.Review.Plan != nil {
		if err := e.projectPlan(ctx, s); err != nil {
			return err
		}
	}
	if s.Done || e.parked(ctx, s) {
		e.releaseLead(s.ProjectID)
	}
	if !s.Done && e.hasOpenQuestion(ctx, s) {
		// The next milestone waits for the customer, who sees that now.
		if err := e.showQuestion(ctx, s); err != nil {
			return err
		}
	}
	return e.flushCleanup(ctx, s)
}
