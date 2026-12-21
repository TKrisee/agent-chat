package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/TKrisee/agent-chat/internal/store"
)

type folderRequest struct {
	SourceID, Principal, Text string
}

func (e *Engine) folderQuestionPath(questionID string) string {
	return filepath.Join(e.cfg.ContextDir, "folder-"+safeID(questionID)+".json")
}

func saveFolderState(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return writeStateFile(path, data)
}

func (e *Engine) defaultProjectFolder(ctx context.Context, principal, name string) (string, error) {
	settings, err := e.cfg.Store.Settings(ctx, principal)
	if err != nil {
		return "", err
	}
	slug := strings.Trim(slugPattern.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if slug == "" {
		slug = "project"
	}
	if len(slug) > 48 {
		slug = strings.TrimRight(slug[:48], "-")
	}
	return filepath.Join(settings.ProjectsDir, slug), nil
}

func (e *Engine) chooseIntakeDefault(ctx context.Context, principal string, staged *provisioning) error {
	if !staged.Intake.UseDefaultFolder {
		return nil
	}
	folder, err := e.defaultProjectFolder(ctx, principal, *staged.Intake.Name)
	if err != nil {
		return err
	}
	if err := prepareFolderParent(folder, true); err != nil {
		return err
	}
	staged.Folder, staged.DefaultFolder = folder, folder
	return nil
}

func (e *Engine) askProjectFolder(ctx context.Context, message store.Message, pending string, staged provisioning) error {
	if staged.DefaultFolder == "" {
		folder, err := e.defaultProjectFolder(ctx, message.Author.ID, *staged.Intake.Name)
		if err != nil {
			return err
		}
		staged.DefaultFolder = folder
		if err := saveFolderState(pending, staged); err != nil {
			return err
		}
	}
	card, err := e.cfg.Store.SaveQuestion(ctx, message.Author.ID, store.QuestionInput{
		ChannelID: store.ShopID, RequesterID: message.Author.ID,
		ClientID: "folder-choice:" + message.ID, Question: "Where should I put " + *staged.Intake.Name + "?",
		Blocking: true, Continuing: "Work starts once you choose the project folder.",
		Options: []store.QuestionOption{
			{ID: "default", Label: "Use " + staged.DefaultFolder + " (default)"},
			{ID: "other", Label: "Another folder…", Detail: "Reply with the full path."},
		},
	})
	if err != nil {
		return err
	}
	staged.FolderQuestion = card.ID
	if err := saveFolderState(pending, staged); err != nil {
		return err
	}
	if err := saveFolderState(e.folderQuestionPath(card.ID), folderRequest{SourceID: message.ID, Principal: message.Author.ID, Text: message.Text}); err != nil {
		return err
	}
	return e.cfg.Store.MarkProjectInput(ctx, message.ID)
}

func (e *Engine) answerProjectFolder(ctx context.Context, answer store.Message, states map[string]*projectState) error {
	key := e.folderQuestionPath(answer.Action.SourceMessageID)
	raw, err := os.ReadFile(key)
	if errors.Is(err, os.ErrNotExist) {
		return e.rejectFolderAnswer(ctx, answer, "This folder question is no longer waiting for an answer.")
	}
	if err != nil {
		return err
	}
	var request folderRequest
	if err := json.Unmarshal(raw, &request); err != nil || request.Principal != answer.Author.ID || request.SourceID == "" {
		return errors.New("saved folder question does not match the operator")
	}
	source := store.Message{ID: request.SourceID, ChannelID: store.ShopID, Text: request.Text, Author: answer.Author}
	pending := filepath.Join(e.cfg.ContextDir, "intake-"+safeID(source.ID)+".json")
	raw, err = os.ReadFile(pending)
	if err != nil {
		return err
	}
	var staged provisioning
	if err := json.Unmarshal(raw, &staged); err != nil || staged.FolderQuestion != answer.Action.SourceMessageID ||
		staged.Intake.Route != "new" || absent(staged.Intake.Name) || staged.Intake.Plan == nil || staged.Attached != nil {
		return errors.New("saved folder choice does not match the new project plan")
	}
	if staged.FolderAnswer != "" && staged.FolderAnswer != answer.ID {
		return e.rejectFolderAnswer(ctx, answer, "A folder was already chosen for this project.")
	}
	if staged.FolderAnswer == "" {
		folder := staged.DefaultFolder
		if answer.Action.OptionID != "default" {
			folder, err = operatorFolder(answer.Text)
			if err != nil {
				return e.rejectFolderAnswer(ctx, answer, "Reply with an absolute path for a new project folder.")
			}
		}
		if err := prepareFolderParent(folder, answer.Action.OptionID == "default"); err != nil {
			return e.rejectFolderAnswer(ctx, answer, "That folder is unavailable. Choose a new folder under an accessible parent.")
		}
		staged.Folder, staged.FolderAnswer = folder, answer.ID
		if err := saveFolderState(pending, staged); err != nil {
			return err
		}
	}
	if _, err := e.cfg.Store.ResolveQuestion(ctx, request.Principal, staged.FolderQuestion, answer.ID); err != nil {
		return err
	}
	ctx, clear := e.activity(ctx, "Shop", "Shop is setting up the project", store.ShopID)
	defer clear()
	return e.provisionIntake(ctx, source, states, pending, staged)
}

func (e *Engine) rejectFolderAnswer(ctx context.Context, answer store.Message, text string) error {
	_, err := e.cfg.Store.SendAppMessage(ctx, answer.Author.ID, store.AppMessageInput{
		ChannelID: store.ShopID, RequesterID: answer.Author.ID, ClientID: "folder-reply:" + answer.ID, Text: text,
	})
	if err != nil {
		return err
	}
	return e.cfg.Store.MarkProjectInput(ctx, answer.ID)
}

func explicitNewProjectFolder(text string) string {
	paths := namedPaths(text)
	if len(paths) != 1 || expectsExistingTarget(text) {
		return ""
	}
	path, err := operatorFolder(paths[0])
	if err != nil || path != paths[0] {
		return ""
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return path
	}
	return ""
}

func operatorFolder(text string) (string, error) {
	path := strings.TrimSpace(text)
	if len(path) >= 2 && ((path[0] == '"' && path[len(path)-1] == '"') || (path[0] == '\'' && path[len(path)-1] == '\'')) {
		path = path[1 : len(path)-1]
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
	}
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "\x00\r\n") || filepath.Clean(path) == string(filepath.Separator) {
		return "", errors.New("expected an absolute project folder")
	}
	return filepath.Clean(path), nil
}

func prepareFolderParent(folder string, create bool) error {
	if _, err := os.Lstat(folder); !errors.Is(err, os.ErrNotExist) {
		return errors.New("project folder is already in use or inaccessible")
	}
	parent := filepath.Dir(folder)
	actual, err := filepath.EvalSymlinks(parent)
	if errors.Is(err, os.ErrNotExist) && create {
		ancestor := filepath.Dir(parent)
		canonical, ancestorErr := filepath.EvalSymlinks(ancestor)
		if ancestorErr != nil || canonical != ancestor {
			return errors.New("default projects folder has an inaccessible parent")
		}
		if err := os.Mkdir(parent, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		actual, err = filepath.EvalSymlinks(parent)
	}
	if err != nil || actual != parent {
		return fmt.Errorf("project folder parent must be an accessible canonical directory")
	}
	return nil
}
