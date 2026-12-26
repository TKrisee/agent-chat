package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// The Reviewer tries a finished part out while its worker can still fix it.
// What it finds is the worker's next turn, and then it looks once more. It
// never holds the work up: when it can't work, the part goes on without it,
// and the Lead reads that when it reviews the milestone.

func reviewerID(projectID string) string { return "reviewer:" + projectID }

// finding is what the Reviewer says after a look: what it tried, and what it
// writes in the chat. Without a message it found nothing.
type finding struct {
	Tried, Message, Detail string
	Files                  []string
	files                  []store.WorkerAttachment // what Files names, from before the folder is put back
}

func (f finding) String() string {
	return strings.TrimSpace(f.Message + "\n" + f.Detail)
}

type partReview struct {
	*Engine
	state        *projectState
	result       *partResult
	scope        turnScope
	member, file string // the part's worker, and what the part changed
	about        string // the part and where its folder and context are
}

// reviewPart has the Reviewer look at a part whose check has passed, and fix
// have its worker answer. What came of it is the result's review. A small
// part's check is enough, and a part that changed and packed nothing has
// nothing to see.
func (e *Engine) reviewPart(ctx context.Context, s *projectState, result *partResult, packet string, scope turnScope, fix func(input string) error) error {
	part, tree := result.part, result.tree
	files, err := e.cfg.Workspaces.Finished(tree)
	if err != nil || part.Narrow || result.commit == tree.Base && len(files) == 0 {
		return err
	}
	dir, err := e.contextDir(s.ProjectID)
	if err != nil {
		return err
	}
	r := &partReview{Engine: e, state: s, result: result, member: workerID(s.partID(part.ID)), file: filepath.Join(dir, "review-"+part.ID+".diff")}
	scope.Image, scope.AllowOutsideWorkerCommands, scope.KeepSession, scope.AvoidProvider, scope.Picks = false, false, false, "", nil
	scope.ReadRoots, scope.appTools = append(scope.ReadRoots, dir), e.chatTools(s.ProjectID, reviewerID(s.ProjectID))[1:] // to read the chat
	r.scope = scope
	defer os.Remove(r.file)

	result.review = "The Reviewer couldn't look at it, so nobody has tried this part besides its worker."
	r.about = fmt.Sprintf("Try part %s (%s), which %s has finished. You are in its folder, %s.\nGoal: %s\nRequirements:\n- %s\nWhat the customer asked for is in %s. It is long, so search it for what you miss here.",
		part.ID, part.Title, result.workerName, tree.Path, part.Goal, s.needs(part), packet)
	if roots := siblingRoots(tree); len(roots) != 0 {
		r.about += "\nThe project's other folders, read-only: " + strings.Join(roots, ", ") + "."
	}
	if len(files) != 0 {
		r.about += fmt.Sprintf("\nThe customer gets these files of it, which are in its folder %s: %s. Try exactly those, and leave that folder as it is.", workspace.FinishedFolder, strings.Join(files, ", "))
	}
	found, err := r.look(ctx, "")
	if err != nil || found == nil {
		return err
	}
	result.failures = append(result.failures, learningFailure{Part: part.ID, Command: "The Reviewer tried the part", Stdout: learningTail(found.String())})
	written, err := r.write(ctx, r.member, found)
	if err != nil {
		return err
	}
	if err := fix("The Reviewer has tried your part and wrote to you in the project chat:\n" + written +
		"\n\nFix what is right. Where it is wrong or not about your part, change nothing and say why. Your report's `message` is your answer to the Reviewer in the chat, in a sentence or two."); errors.Is(err, errAllowance) {
		result.review = "The Reviewer found this, and the milestone has no turn left for its worker: " + found.String()
		return nil
	} else if err != nil {
		return err
	}
	result.review = "The Reviewer found this, its worker answered, and nobody has looked again: " + found.String()
	found, err = r.look(ctx, "You have tried it before, and "+result.workerName+" has answered: the chat below has both. Try once more, but only what you named and what the fix changed. A good reason is an answer too.")
	if err != nil || found == nil {
		return err
	}
	result.review = "Still open after the worker's fix: " + found.String()
	_, err = r.write(ctx, leadID(s.ProjectID), found)
	return err
}

// look is one session of the Reviewer in the worker's folder, which is as the
// worker left it afterwards: what the Reviewer started ends with the session.
// It returns what the Reviewer found, or nil when there is nothing, also when
// the Reviewer couldn't work.
func (r *partReview) look(ctx context.Context, input string) (*finding, error) {
	setActor(ctx, "Reviewer", "is trying what "+r.result.workerName+" made")
	select {
	case <-pausing(ctx):
		return nil, nil // the finished part counts, and the Lead reads that nobody tried it
	default:
	}
	if err := r.cfg.Workspaces.PointGit(r.result.tree); err != nil {
		return nil, err
	}
	var found finding
	var failed error
	err := r.cfg.Workspaces.Check(ctx, r.result.tree, r.result.part.subject(), func(commit string) error {
		found, failed = r.try(ctx, commit, input)
		return nil
	})
	switch err = errors.Join(ctx.Err(), err); {
	case err != nil:
		return nil, err
	case failed != nil:
		slog.Warn("The Reviewer could not work", "project", r.state.ProjectID, "part", r.result.part.ID, "error", failed)
		return nil, nil
	case strings.TrimSpace(found.Message) == "":
		r.result.review = "The Reviewer has nothing left to fix. What it tried: " + found.Tried
		return nil, nil
	}
	return &found, nil
}

func (r *partReview) try(ctx context.Context, commit, input string) (found finding, err error) {
	ctx, cancel := context.WithTimeout(ctx, tryLimit)
	defer cancel()
	changes, diffErr := r.cfg.Workspaces.Diff(ctx, r.result.tree, commit)
	chat, chatErr := r.chatLog(ctx, r.state.ProjectID, r.member, "", nil)
	rules, rulesErr := r.rulesText(ctx, r.state.ProjectID, false)
	settings, settingsErr := r.cfg.Store.ProjectWorkspace(ctx, r.state.ProjectID)
	if err := errors.Join(diffErr, chatErr, rulesErr, settingsErr, os.WriteFile(r.file, changes, 0o600)); err != nil {
		return found, err
	}
	scope := r.scope
	scope.UseHomeFolder = settings.UseHomeFolder // it may have changed since the worker began
	if ctx, err = r.letOutside(ctx, &scope, r.result.tree, settings); err != nil {
		return found, err
	}
	channel, err := r.openTrying(ctx, r.result.tree.Path, "reviewer", r.result.provider+":"+r.result.model, scope)
	if err != nil {
		return found, err
	}
	defer closeChannel(channel)
	if err := r.reviewing(ctx, r.state.ProjectID, 1, channel); err != nil {
		return found, err
	}
	defer r.reviewing(context.WithoutCancel(ctx), r.state.ProjectID, -1, nil)
	check := r.result.check
	input = strings.TrimSpace(r.about+rules+"\n"+input) + fmt.Sprintf("\nEverything the part changed: %s\nIts check %q passed. The end of its output:\n%s\n\nThe chat with %s so far:\n%s",
		r.file, check.Command, check.Stdout+check.Stderr, r.result.workerName, chat)
	if err := r.askValid(ctx, channel, nil, "Reviewer", input, &found, func() error { return nil }); err != nil {
		return found, err
	}
	if found.files, err = (workplace{folders: []string{r.result.tree.Path}}).read(found.Files); err != nil {
		slog.Warn("What the Reviewer found goes out without its files", "error", err) // its words count
	}
	return found, nil
}

// write posts what the Reviewer found and returns it as agents read it. The
// member it is for has it from the app: the worker in its next turn, the Lead
// in its milestone review.
func (r *partReview) write(ctx context.Context, to string, found *finding) (string, error) {
	message, _, err := r.say(ctx, store.ChatPost{ProjectID: r.state.ProjectID, From: reviewerID(r.state.ProjectID), To: to,
		Text: found.Message, Detail: found.Detail, Files: found.files, Given: true})
	return r.chatLine(ctx, r.state.ProjectID, message, message.Text), err
}

// reviewing shows the Reviewer at work while it looks at one or more parts,
// with the model of the session it opened last.
func (e *Engine) reviewing(ctx context.Context, projectID string, change int, channel runner.Channel) error {
	member, err := e.cfg.Store.Member(ctx, projectID, reviewerID(projectID))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if channel != nil {
		member.Provider, member.Model, member.Effort = actualChoice(channel, "")
	}
	e.activeMu.Lock()
	e.reviews[projectID] += change
	state := "offline"
	if e.reviews[projectID] > 0 {
		state = "running"
	}
	e.activeMu.Unlock()
	member.ID, member.ProjectID, member.Name, member.Kind, member.State = reviewerID(projectID), projectID, "Reviewer", "reviewer", state
	member.Doing = "tries what the workers finish"
	return e.cfg.Store.UpdateMember(ctx, member)
}

// reviews is what came of the milestone's parts with the Reviewer, for the
// Lead's review.
func (s *projectState) reviews() string {
	var text strings.Builder
	for _, part := range s.Plan.Parts {
		if review := s.Completed[part.ID].Review; review != "" {
			fmt.Fprintf(&text, "\n%s (%s): %s", part.ID, part.Title, review)
		}
	}
	if text.Len() == 0 {
		return ""
	}
	return "\nThe Reviewer and the parts:" + text.String()
}
