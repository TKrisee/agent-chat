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

	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// Before a milestone starts, the Lead looks at the operator's uncommitted
// files the way a developer reads git status. Agents work from commits
// only, so real work the milestone needs is committed first, editor churn is
// left alone, and files the Lead can't judge are asked about once. The card
// is the record: saving the same unchanged files again returns the answered
// card, so a "leave them" answer holds until the files change. The same look
// runs at delivery on exactly the files Git refused to overwrite.

type operatorChangesTurn struct {
	Commit        []string `json:"commit"`
	Ask           []string `json:"ask"`
	CommitMessage string   `json:"commit_message"`
	Question      *string  `json:"question"`
}

const (
	operatorChangesPrefix  = "operator-changes:"
	operatorDeliveryPrefix = operatorChangesPrefix + "delivery:"
	leaveChanges           = "leave"
	leaveLabel             = "Leave them"
)

func (s *projectState) operatorChangeTrailer() string {
	return fmt.Sprintf("Agent-Chat-Change: %s milestone %d", s.ProjectID, s.Plan.Milestone.Number)
}

// fileName names a member's file for the operator, the Lead and Git's
// refusals: under the folder's name in a project with several folders.
func (s *projectState) fileName(member memberState, path string) string {
	if len(s.Members) > 1 {
		return member.Name + "/" + path
	}
	return path
}

// filesIn are the member's own among the named files, by their paths there.
func (s *projectState) filesIn(member memberState, names []string) []string {
	var own []string
	for _, name := range names {
		if path, ok := strings.CutPrefix(name, s.fileName(member, "")); ok {
			own = append(own, path)
		}
	}
	return own
}

// operatorChanges lists the uncommitted changes in every folder, or only
// those of the named files, and counts the ones past the listing cap.
func (e *Engine) operatorChanges(ctx context.Context, s *projectState, only ...string) ([]workspace.OperatorChange, int, error) {
	var all []workspace.OperatorChange
	omitted := 0
	for _, member := range s.Members {
		own := s.filesIn(member, only)
		if len(only) != 0 && len(own) == 0 {
			continue
		}
		changes, more, err := e.cfg.Workspaces.OperatorChanges(ctx, member.Repository, own...)
		if err != nil {
			return nil, 0, fmt.Errorf("%s: %w", member.Name, err)
		}
		for _, change := range changes {
			change.Path = s.fileName(member, change.Path)
			all = append(all, change)
		}
		omitted += more
	}
	return all, omitted, nil
}

// judgeOperatorChanges reports whether the milestone waits for the
// operator's answer.
func (e *Engine) judgeOperatorChanges(ctx context.Context, s *projectState) (bool, error) {
	changes, omitted, err := e.operatorChanges(ctx, s)
	if err != nil || len(changes) == 0 {
		return false, err
	}
	judged, err := e.judgeChanges(ctx, s, changes, omitted, fmt.Sprintf("Milestone %d is about to start. "+
		"The agents start from the last commit, so they see none of the operator's uncommitted changes unless they are committed.", s.Plan.Milestone.Number))
	if err != nil || len(judged.Ask) == 0 {
		return false, err
	}
	return e.askOperatorChanges(ctx, s, changes, judged, false)
}

// judgeChanges is the Lead's look at the operator's uncommitted changes.
// Real work is committed when it returns, Ask needs the operator, and what
// is in neither list is churn.
func (e *Engine) judgeChanges(ctx context.Context, s *projectState, changes []workspace.OperatorChange, omitted int, situation string) (operatorChangesTurn, error) {
	var out operatorChangesTurn
	dir := filepath.Join(e.cfg.ContextDir, "project-"+safeID(s.ProjectID), "operator-changes")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return out, err
	}
	answers, err := e.answers(ctx, s)
	if err != nil {
		return out, err
	}
	rules, err := e.cfg.Store.Rules(ctx, s.ProjectID)
	if err != nil {
		return out, err
	}
	data, err := json.MarshalIndent(map[string]any{"changes": changes, "not_listed": omitted, "rules": rules, "earlier_answers": append(answers, s.Assumptions...)}, "", "  ")
	if err != nil {
		return out, err
	}
	file := filepath.Join(dir, "operator-changes.json")
	if err := os.WriteFile(file, data, 0600); err != nil {
		return out, err
	}
	if err := e.inputQueued(ctx, s); err != nil {
		return out, err
	}
	at := e.takeLead(s)
	if at == nil {
		return out, errInputPending
	}
	defer e.leave(at)
	// A session of its own: Claude keeps one answer format for a whole session,
	// so the Lead's can't give this one.
	channel, err := e.openLead(ctx, s, dir, nil)
	if err != nil {
		return out, err
	}
	defer closeChannel(channel)
	prompt := situation + " The uncommitted changes are listed with their diffs in " + file + ". Judge each change the way a careful developer would:\n" +
		"- Editor or tool churn, such as settings an editor rewrites, caches, generated metadata or lock-file noise: leave it out of both lists.\n" +
		"- The operator's own real work that the project needs, such as documents, code or art they made: put its path in commit and write commit_message in the project's style.\n" +
		"- When you can't tell, put its path in ask and write one plain question. The operator then chooses to commit, put aside, throw away or leave those files.\n" +
		"Never commit a file whose contents are withheld. Respect the project's rules and the operator's earlier answers in the file. Use only paths from the file."
	turnCtx, clear := e.activity(ctx, "Lead", "Lead is looking at your uncommitted files", s.ChannelID)
	defer clear()
	if err := e.askValid(turnCtx, channel, s, "OperatorChanges", prompt, &out, func() error {
		seen := map[string]bool{}
		for _, path := range slices.Concat(out.Commit, out.Ask) {
			i := slices.IndexFunc(changes, func(c workspace.OperatorChange) bool { return c.Path == path })
			switch {
			case i < 0:
				return fmt.Errorf("%q is not a path from the file", path)
			case seen[path]:
				return fmt.Errorf("%q is listed twice", path)
			case changes[i].Withheld != "" && slices.Contains(out.Commit, path):
				return fmt.Errorf("%q has withheld contents; ask instead of committing it", path)
			}
			seen[path] = true
		}
		if len(seen) > 0 && strings.TrimSpace(out.CommitMessage) == "" {
			return errors.New("commit_message is empty")
		}
		if len(out.Ask) > 0 && (out.Question == nil || strings.TrimSpace(*out.Question) == "") {
			return errors.New("question is empty")
		}
		return nil
	}); err != nil {
		return out, err
	}
	if len(out.Commit) > 0 {
		if _, err := e.saveOperatorChanges(turnCtx, s, "commit", out.Commit, out.CommitMessage); err != nil {
			question := "I couldn't commit some of your files: " + gitReason(err) + " What should happen to them?"
			out.Ask, out.Question = append(out.Ask, out.Commit...), &question
		}
	}
	return out, nil
}

// saveOperatorChanges runs one choice for the named files, and returns what
// it put in Git's stash, also on an error.
func (e *Engine) saveOperatorChanges(ctx context.Context, s *projectState, action string, files []string, message string) ([]workspace.Stash, error) {
	message = strings.TrimSpace(message)
	if action == "commit" {
		message += "\n\n" + s.operatorChangeTrailer()
	}
	var stashes []workspace.Stash
	for _, member := range s.Members {
		made, err := e.cfg.Workspaces.SaveOperatorChanges(ctx, member.Repository, action, s.filesIn(member, files), message)
		stashes = append(stashes, made...)
		if err != nil {
			return stashes, fmt.Errorf("%s: %w", member.Name, err)
		}
	}
	return stashes, nil
}

// changesCardID identifies the question about these files as they are now.
func (e *Engine) changesCardID(ctx context.Context, s *projectState, files []string, delivery bool) (string, error) {
	contents := ""
	for _, member := range s.Members {
		digest, err := e.cfg.Workspaces.FileContents(ctx, member.Repository, s.filesIn(member, files))
		if err != nil {
			return "", err
		}
		contents += digest
	}
	if delivery {
		return operatorDeliveryPrefix + safeID(contents), nil
	}
	return operatorChangesPrefix + safeID(contents), nil
}

// askOperatorChanges saves the one card about the files the Lead asks about,
// and reports whether the project waits for it. A "leave" answer holds while
// the files stay as they are; any other answer whose files are still here,
// such as a failed commit, gets a fresh card.
func (e *Engine) askOperatorChanges(ctx context.Context, s *projectState, changes []workspace.OperatorChange, judged operatorChangesTurn, delivery bool) (bool, error) {
	var paths, created []string
	var files []store.ChangedFile
	pointer := false
	for _, change := range changes {
		if !slices.Contains(judged.Ask, change.Path) {
			continue
		}
		paths = append(paths, change.Path)
		files = append(files, store.ChangedFile{Path: change.Path, State: change.State})
		if change.State == "untracked" || change.State == "added" {
			created = append(created, change.Path)
		}
		pointer = pointer || change.State == "pointer"
	}
	reset := fmt.Sprintf("Undoes your changes to these %d files.", len(paths))
	if len(created) > 0 {
		reset += fmt.Sprintf(" Deletes %d new files that were never saved: %s.", len(created), strings.Join(created, ", "))
	}
	options := []store.QuestionOption{
		{ID: "commit", Label: "Commit them", Detail: "Saves them as a commit on your branch. The agents will use them."},
		{ID: "stash", Label: "Put them aside", Detail: "Puts them in Git's stash. You can bring them back later."},
		{ID: "reset", Label: "Throw them away", Detail: reset + " This can't be undone."},
		{ID: leaveChanges, Label: leaveLabel, Detail: "Your files stay as they are. The agents won't see them."},
	}
	continuing := "The milestone starts after you choose."
	if delivery {
		continuing = "The delivery continues after you choose."
		options[0].Detail = "Saves them as a commit on your branch. The milestone is delivered on top of it."
		options[1].Detail = "Puts them in Git's stash for the delivery, then brings them back."
		options[3].Detail = "Your files stay as they are. Git won't deliver over them, so the delivery waits until they change."
	}
	if pointer {
		options = []store.QuestionOption{options[0], options[3]}
	}
	clientID, err := e.changesCardID(ctx, s, paths, delivery)
	for err == nil {
		var card store.Message
		if card, err = e.cfg.Store.SaveQuestion(ctx, store.QuestionInput{
			ChannelID: s.ChannelID, ClientID: clientID, Blocking: true,
			Question: *judged.Question, Assumption: "Files: " + strings.Join(paths, ", "),
			Continuing: continuing, Options: options, Changes: files, CommitMessage: judged.CommitMessage,
		}); err != nil {
			break
		}
		switch question := card.Card.QuestionCard; question.Answered {
		case "":
			return true, e.save(ctx, s)
		case leaveLabel:
			return false, nil
		default:
			clientID += ":" + question.AnswerMessageID
		}
	}
	return false, err
}

// acceptOperatorChangesAnswer runs the operator's choice at once, like any
// grant button. A failure is reported in plain words; the next look
// asks again.
func (e *Engine) acceptOperatorChangesAnswer(ctx context.Context, s *projectState, card, answer store.Message) error {
	question, action := card.Card.QuestionCard, answer.Action.OptionID
	delivery := strings.HasPrefix(card.ClientID, operatorDeliveryPrefix)
	files := make([]string, len(question.Changes))
	for i, file := range question.Changes {
		files[i] = file.Path
	}
	now, err := e.changesCardID(ctx, s, files, delivery)
	note := ""
	switch {
	case err != nil:
	case action == leaveChanges, delivery && action == "stash":
		// These apply around the delivery itself.
		if delivery && s.Delivery != nil && action == leaveChanges {
			s.Delivery.Left = &leftFiles{Files: files, CardID: now}
		} else if delivery && s.Delivery != nil {
			s.Delivery.Aside = append(s.Delivery.Aside, files...)
		}
	case action == "reset" && !strings.HasPrefix(card.ClientID, now):
		note = "Some of those files changed after you were asked, so I left them all as they are. I'll look at them again."
	default:
		message := question.CommitMessage
		if action == "stash" {
			message = fmt.Sprintf("Slop Machine: before milestone %d", s.Plan.Milestone.Number)
		}
		_, err = e.saveOperatorChanges(ctx, s, action, files, message)
	}
	if err != nil {
		note = "That didn't work: " + gitReason(err) + " I'll ask again."
	}
	if note != "" {
		if err := e.post(ctx, s, note); err != nil {
			return err
		}
	}
	s.assume(fmt.Sprintf("For %s the operator chose %q.", strings.TrimPrefix(question.Assumption, "Files: "), question.Answered))
	s.resume()
	return e.save(ctx, s, answer.ID)
}

// carryOperatorChanges puts the operator's chosen commits on the base the
// agents start from. When Git can't apply them there, the agents start
// without them and misfit says so in Git's words, for the Lead to plan how
// the change is carried, like any failed work. The commit stays in the
// operator's branch either way.
func (e *Engine) carryOperatorChanges(ctx context.Context, s *projectState, repo workspace.Project, name, base string) (carried string, misfit, err error) {
	carried, err = e.cfg.Workspaces.CarryOperatorCommits(ctx, repo, base, s.operatorChangeTrailer())
	if errors.Is(err, workspace.ErrConflict) {
		return base, fmt.Errorf("the operator's commit for milestone %d in %s doesn't apply where the agents start (%s); they start without it, so plan how its change is carried", s.Plan.Milestone.Number, name, gitReason(err)), nil
	}
	return carried, nil, err
}

func gitReason(err error) string {
	text := err.Error()
	if _, detail, ok := strings.Cut(text, ": exit status "); ok {
		if _, rest, ok := strings.Cut(detail, ": "); ok && strings.TrimSpace(rest) != "" {
			text = rest
		}
	}
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return strings.TrimSuffix(line, ".") + "."
}

// settleRefusedDelivery does what a developer does when `git merge --ff-only`
// refuses because of their own uncommitted files. The Lead judges
// exactly those files: real work is committed and the milestone re-applied
// on top, leftovers are put aside for the delivery and brought back after
// it, and only files the Lead can't judge are asked about. Then the delivery
// runs again. Any other refusal is the milestone's work failing.
func (e *Engine) settleRefusedDelivery(ctx context.Context, s *projectState, refused *workspace.DeliveryRefusedError) error {
	var changes []workspace.OperatorChange
	if len(refused.Paths) != 0 {
		var err error
		if changes, _, err = e.operatorChanges(ctx, s, refused.Paths...); err != nil {
			return err
		}
	}
	if len(changes) == 0 {
		return e.deliveryFailure(ctx, s, refused)
	}
	intent := s.Delivery
	if left := intent.Left; left != nil {
		now, err := e.changesCardID(ctx, s, left.Files, true)
		if err != nil {
			return err
		}
		if now == left.CardID {
			return e.waitForLeftFiles(ctx, s)
		}
		intent.Left = nil
	}
	open := slices.DeleteFunc(changes, func(c workspace.OperatorChange) bool { return slices.Contains(intent.Aside, c.Path) })
	if len(open) != 0 {
		judged, err := e.judgeChanges(ctx, s, open, 0, fmt.Sprintf("Milestone %d is checked, but Git won't bring it into the operator's folder because it would overwrite these uncommitted changes. "+
			"Real work you commit stays, and the milestone is re-applied on top of it. Changes you leave out of both lists are put aside with git stash for the delivery and brought back right after it.", s.Plan.Milestone.Number))
		if err != nil {
			return err
		}
		for _, change := range open {
			if !slices.Contains(judged.Commit, change.Path) && !slices.Contains(judged.Ask, change.Path) {
				intent.Aside = append(intent.Aside, change.Path)
			}
		}
		if len(judged.Ask) != 0 {
			if waiting, err := e.askOperatorChanges(ctx, s, open, judged, true); err != nil || waiting {
				return err
			}
			// Answered Leave before, for these files as they are.
			intent.Left = &leftFiles{Files: judged.Ask}
			if intent.Left.CardID, err = e.changesCardID(ctx, s, judged.Ask, true); err != nil {
				return err
			}
			return e.waitForLeftFiles(ctx, s)
		}
	}
	return e.deliverAround(ctx, s)
}

// leftFilesLook is how often a delivery waiting on files the operator chose
// to leave looks whether they changed.
const leftFilesLook = 15 * time.Second

func (e *Engine) waitForLeftFiles(ctx context.Context, s *projectState) error {
	s.Wait = &operatorWait{Kind: waitOperatorChanges, Payload: waitPayload{Until: time.Now().Add(leftFilesLook)}}
	return errors.Join(e.save(ctx, s), e.progress(ctx, s, "waiting", "The delivery waits until these files change: "+strings.Join(s.Delivery.Left.Files, ", ")))
}

// deliverAround runs the delivery again with the files that go aside in
// Git's stash, and pops them back after it, the way it is done by hand. The
// stash is saved with the delivery, so after a crash the next pass brings it
// back. A refusal meanwhile is settled like the first one, and a file it
// names again, such as one an editor wrote again, is judged again.
func (e *Engine) deliverAround(ctx context.Context, s *projectState) error {
	intent := s.Delivery
	stashes, err := e.saveOperatorChanges(context.WithoutCancel(ctx), s, "stash", intent.Aside, putAsideName(s))
	intent.PutAside = stashes
	if err := errors.Join(err, e.save(ctx, s)); err != nil {
		return errors.Join(err, e.bringBack(ctx, s, intent))
	}
	delivery := e.deliver(ctx, s)
	if err := e.bringBack(ctx, s, intent); err != nil {
		return errors.Join(delivery, err)
	}
	if refused := (*workspace.DeliveryRefusedError)(nil); errors.As(delivery, &refused) && ctx.Err() == nil {
		intent.Aside = slices.DeleteFunc(intent.Aside, func(file string) bool { return slices.Contains(refused.Paths, file) })
		return e.settleRefusedDelivery(ctx, s, refused)
	}
	return delivery
}

func putAsideName(s *projectState) string {
	return fmt.Sprintf("Slop Machine: put aside for milestone %d", s.Plan.Milestone.Number)
}

// bringBack pops the files put aside for the delivery, even after a Stop.
func (e *Engine) bringBack(ctx context.Context, s *projectState, intent *deliveryIntent) error {
	if len(intent.PutAside) == 0 {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	for _, stash := range intent.PutAside {
		clash, err := e.cfg.Workspaces.BringBack(ctx, stash)
		if err != nil {
			return err
		}
		if clash {
			if err := e.post(ctx, s, fmt.Sprintf("The files I put aside in %s clash with milestone %d, so Git keeps them in its stash as “%s”.", stash.Folder, s.Plan.Milestone.Number, putAsideName(s))); err != nil {
				return err
			}
		}
	}
	intent.PutAside = nil
	return e.save(ctx, s)
}

// deliveryFailure hands a refusal that isn't about the operator's files to
// the Lead with Git's own message, like any failing work. Once a
// folder has the milestone, the delivery holds instead: the project
// pauses with Git's message, and Resume finishes the other folders.
func (e *Engine) deliveryFailure(ctx context.Context, s *projectState, refused error) error {
	if e.deliveryStarted(ctx, s) {
		return refused
	}
	s.Delivery = nil
	return &workFailure{cause: fmt.Errorf("Git refused to deliver the checked milestone: %s", refused.Error())}
}
