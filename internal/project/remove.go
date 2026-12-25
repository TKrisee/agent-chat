package project

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/TKrisee/slop-machine/internal/platform"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// RemoveProject queues Remove. The engine does it once the project's work
// has stopped, also after a restart, and says in the chat how it went.
func (e *Engine) RemoveProject(ctx context.Context, projectID string) error {
	message, err := e.cfg.Store.QueueProjectRemoval(ctx, projectID, "remove-"+rand.Text())
	if err != nil {
		return err
	}
	return e.Submit(context.WithoutCancel(ctx), message)
}

// handleRemoval removes the project, or says in its chat why it stays.
func (e *Engine) handleRemoval(ctx context.Context, s *projectState, message store.Message) error {
	if s == nil { // its setup stopped before any work: there is nothing to undo
		return e.cfg.Store.DeleteProject(ctx, message.Action.SourceMessageID)
	}
	stays, err := e.remove(ctx, s)
	if err != nil && ctx.Err() == nil {
		stays = "Slop Machine could not remove the project: " + err.Error()
	} else if stays == "" {
		return err
	}
	return errors.Join(e.post(ctx, s, stays), e.cfg.Store.MarkProjectInput(ctx, message.ID))
}

func (e *Engine) remove(ctx context.Context, s *projectState) (stays string, err error) {
	names, err := e.cfg.Store.ProjectNames(ctx)
	if err != nil {
		return "", err
	}
	inside, err := e.projectWithin(ctx, s)
	if err != nil {
		return "", err
	}
	if inside != "" {
		return "Slop Machine did not remove the project because the project " + names[inside] + " is in its folder too. Nothing was changed.", nil
	}
	s.Control = "stop"
	if err := e.save(ctx, s); err != nil {
		return "", err
	}
	e.releaseLead(s.ProjectID)
	if !s.Done {
		if err := e.progress(ctx, s, "paused", "Stopped"); err != nil {
			return "", err
		}
	}
	text := "Removed " + names[s.ProjectID] + "."
	// Slop Machine's own copies go first, their unsaved work saved on archive
	// refs; then the folders go back.
	if err := e.cleanCopies(ctx, s, nil); err != nil {
		text += "\nKept some of Slop Machine's copies of the project because Git could not save or remove them: " + learningTail(err.Error())
	}
	if ctx.Err() != nil {
		return "", ctx.Err() // the next start goes on with it
	}
	ctx = context.WithoutCancel(ctx) // quitting the app doesn't leave this half done
	undone, failed := e.undoProjectFolders(ctx, s)
	if failed {
		return "Slop Machine did not remove the project." + undone + "\nThe project stays in Slop Machine. Press Remove again once that is fixed.", nil
	}
	if err := e.cfg.Store.DeleteProject(ctx, s.ProjectID); err != nil {
		return "", err
	}
	if dir, err := e.contextDir(s.ProjectID); err != nil || os.RemoveAll(dir) != nil {
		slog.Warn("Slop Machine's notes for a removed project's agents stayed", "project", s.ProjectID)
	}
	_, err = e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{ChannelID: store.ShopID,
		ClientID: "project-removed-" + s.ProjectID, Text: text + undone})
	return "", err
}

// projectWithin is another project with a folder in or inside one of this
// project's, which must not go with it.
func (e *Engine) projectWithin(ctx context.Context, s *projectState) (string, error) {
	others, err := e.load(ctx)
	for _, other := range others {
		for _, theirs := range other.Members {
			if other.ProjectID != s.ProjectID && slices.ContainsFunc(s.Members, func(m memberState) bool {
				return platform.Inside(m.Repository.Folder, theirs.Repository.Folder)
			}) {
				return other.ProjectID, nil
			}
		}
	}
	return "", err
}

// undoProjectFolders deletes the folder the app created, or puts an imported
// one back to how it was at import, and says what happened. failed
// says Git could not put a folder back.
func (e *Engine) undoProjectFolders(ctx context.Context, s *projectState) (text string, failed bool) {
	backup := store.RemoveBackupBranch(s.ProjectID)
	var lines []string
	var restored []workspace.Project
	for _, member := range s.Members {
		repo := member.Repository
		if repo.AppCreated {
			switch err := e.cfg.Workspaces.DeleteCreatedFolder(ctx, repo); {
			case errors.Is(err, workspace.ErrStale) || errors.Is(err, workspace.ErrUnsafe):
				lines = append(lines, "Kept the folder "+repo.Folder+" because it is no longer the folder Slop Machine created.")
			case err != nil:
				failed = true
				lines = append(lines, "Could not delete all of the folder "+repo.Folder+": "+err.Error())
			default:
				lines = append(lines, "Deleted the folder "+repo.Folder+".")
			}
			continue
		}
		var branches []workspace.MilestoneBranch
		for _, record := range s.BranchHistory[repo.CommonDir] {
			branches = append(branches, record.Branch)
		}
		saved, kept, err := e.cfg.Workspaces.RestoreImport(ctx, repo, backup, branches)
		if err == nil && len(saved) != 0 {
			restored = append(restored, repo)
		}
		switch {
		case errors.Is(err, workspace.ErrStale):
			lines = append(lines, "Kept "+repo.Folder+" as it is because it is no longer the folder you added.")
		case err != nil:
			failed = true
			lines = append(lines, "Git could not put "+repo.Folder+" back to the version from when you added it. Anything already saved is on the branch "+backup+". Git says:\n"+err.Error())
		case len(saved) == 0:
			lines = append(lines, "Put "+repo.Folder+" back to the version from when you added it. Nothing had changed there.")
		default:
			lines = append(lines, "Put "+repo.Folder+" back to the version from when you added it. What you had there is saved on the branch "+backup+" in "+strings.Join(saved, ", ")+".")
		}
		for _, name := range kept {
			lines = append(lines, "Kept the branch "+name+" because it has commits Slop Machine didn't make.")
		}
	}
	if failed {
		return "\n" + strings.Join(lines, "\n"), true
	}
	for _, repo := range restored {
		found, left, err := e.cfg.Workspaces.PutBackUncommitted(ctx, repo, backup)
		switch {
		case err != nil:
			lines = append(lines, "Git could not put the files you hadn't committed back in "+repo.Folder+". They are on the branch "+backup+". Git says:\n"+err.Error())
		case len(left) != 0:
			lines = append(lines, "The files you hadn't committed are still in "+repo.Folder+", except the ones the project changed too. Those are on the branch "+backup+": "+strings.Join(left, ", ")+".")
		case found:
			lines = append(lines, "The files you hadn't committed are still in "+repo.Folder+".")
		}
	}
	return "\n" + strings.Join(lines, "\n"), false
}
