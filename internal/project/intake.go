package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// The Shop only finds out where a message goes: to a project that exists, to
// a new one, or back to the customer as an answer or one question. What a new
// project is gets worked out in its own chat, on its start card.

func (e *Engine) intake(ctx context.Context, message store.Message, states map[string]*projectState) error {
	started := time.Now()
	defer func() { slog.Info("Shop intake finished", "duration_ms", time.Since(started).Milliseconds()) }()
	ctx, clear := e.activity(ctx, "Shop", "Shop is reading your request", message.ChannelID)
	defer clear()
	request, err := e.shopRequest(ctx, message)
	if errors.Is(err, store.ErrInvalid) {
		return e.shopReply(ctx, message, "That question is already answered.")
	}
	if err != nil {
		return err
	}
	picks, input, err := e.invocation(ctx, request)
	if err != nil {
		return e.rejectSkillCommand(ctx, message, err)
	}
	names, err := e.cfg.Store.ProjectNames(ctx)
	if err != nil {
		return err
	}
	byID, known, catalog := map[string]*projectState{}, map[string]bool{}, []string{}
	for _, state := range states {
		byID[state.ProjectID], known[state.ProjectID] = state, true
		var folders []string
		for _, member := range state.Members {
			folders = append(folders, member.Repository.Folder)
		}
		catalog = append(catalog, state.ProjectID+" "+names[state.ProjectID]+": "+strings.Join(folders, ", "))
	}
	slices.Sort(catalog)
	dir, err := os.MkdirTemp(e.cfg.ContextDir, "intake-turn-")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	channel, err := e.open(ctx, dir, "intake", "medium", "", false, turnScope{Picks: picks})
	if err != nil {
		return e.inputError(ctx, message, err)
	}
	defer closeChannel(channel)
	var out intake
	var repos []workspace.Project
	prompt := "Customer's request:\n" + input + e.attachedTo("", request.Attachments) + "\nManaged projects (ID name: folders):\n" + strings.Join(catalog, "\n")
	if err := e.askValid(ctx, channel, nil, "Intake", prompt, &out, func() (err error) {
		if err := validateIntake(out, known); err != nil {
			return err
		}
		if out.Route == "image" && request.Skill != "" {
			return errors.New("use a normal project route for work targeting a skill")
		}
		repos, err = e.namedFolders(ctx, out, request.Text)
		return err
	}); err != nil {
		return e.inputError(ctx, message, err)
	}
	switch out.Route {
	case "image":
		return e.operatorImage(ctx, nil, message, *out.Image)
	case "answer":
		return e.shopReply(ctx, message, *out.Reply)
	case "existing":
		return e.forwardIntake(ctx, message, byID[*out.ProjectID], *out.ForwardText, request.Attachments)
	case "ask":
		if _, err := e.cfg.Store.SaveQuestion(ctx, store.QuestionInput{
			ChannelID: store.ShopID, ClientID: "ask:" + message.ID, ReplyTo: message.ID,
			Question: out.Question.Text, Options: questionOptions(out.Question.Options), Blocking: true, FolderPicker: true,
		}); err != nil {
			return err
		}
		return e.cfg.Store.MarkProjectInput(ctx, message.ID)
	}
	for _, repo := range repos {
		if previous := sameRepository(states, repo); previous != nil {
			return e.forwardIntake(ctx, message, previous, request.Text, request.Attachments)
		}
	}
	if err := e.openProject(ctx, message, out, input, request.Attachments, repos); err != nil {
		return e.inputError(ctx, message, err)
	}
	return nil
}

// shopRequest is the request a Shop message is about: the message itself or,
// for an answer, the request the question was about with what was asked and
// answered since. The question's card is the only record of it.
func (e *Engine) shopRequest(ctx context.Context, message store.Message) (store.Message, error) {
	if !isAnswer(message) {
		return message, nil
	}
	card, err := e.cfg.Store.ResolveQuestion(ctx, message.Action.SourceMessageID, message.ID)
	if err != nil {
		return message, err
	}
	if card.ReplyTo == nil {
		return message, nil
	}
	source, err := e.cfg.Store.Message(ctx, card.ReplyTo.MessageID)
	if err != nil {
		return message, err
	}
	request, err := e.shopRequest(ctx, source)
	request.Text += fmt.Sprintf("\nWe asked: %s\nThe customer answered: %s", card.Card.Question, message.Text)
	return request, err
}

func (e *Engine) shopReply(ctx context.Context, message store.Message, text string) error {
	if _, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{
		ChannelID: store.ShopID, ClientID: "shop-answer:" + message.ID, Text: text,
	}); err != nil {
		return err
	}
	return e.cfg.Store.MarkProjectInput(ctx, message.ID)
}

func questionOptions(choices []choice) []store.QuestionOption {
	var options []store.QuestionOption
	for i, choice := range choices {
		options = append(options, store.QuestionOption{ID: fmt.Sprintf("option-%d", i+1), Label: choice.Label, Detail: choice.Detail})
	}
	return options
}

// namedFolders checks the folders a new project works in, main folder first:
// each is written in the customer's words, so no agent guesses one, and is a
// Git repository or doesn't exist yet.
func (e *Engine) namedFolders(ctx context.Context, out intake, written string) ([]workspace.Project, error) {
	var repos []workspace.Project
	for _, named := range out.Folders {
		if out.Route != "new" || !strings.Contains(written, named) {
			return nil, fmt.Errorf("folder %q isn't written in the customer's message; ask when you can't tell which folder they mean", named)
		}
		path, err := operatorFolder(named)
		if err != nil {
			return nil, err
		}
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) && len(out.Folders) == 1 {
			return []workspace.Project{{Folder: path}}, nil
		}
		repo, err := e.cfg.Workspaces.InspectContaining(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("folder %q isn't a Git repository, so the app can't work there; ask the customer for another folder and say why", named)
		}
		if !slices.ContainsFunc(repos, func(seen workspace.Project) bool { return seen.CommonDir == repo.CommonDir }) {
			repos = append(repos, repo)
		}
	}
	return repos, nil
}

// sameRepository is the project that already works in repo's repository,
// also through another path or worktree.
func sameRepository(states map[string]*projectState, repo workspace.Project) *projectState {
	for _, state := range states {
		if slices.ContainsFunc(state.Members, func(member memberState) bool { return member.Repository.CommonDir == repo.CommonDir }) {
			return state
		}
	}
	return nil
}

func (e *Engine) forwardIntake(ctx context.Context, message store.Message, state *projectState, text string, files []store.Attachment) error {
	var ids []string
	for _, file := range files {
		_, data, err := e.cfg.Store.AttachmentContent(ctx, file.ID)
		if err != nil {
			return err
		}
		if file, err = e.cfg.Store.SaveAttachment(ctx, state.ChannelID, file.Name, file.MIME, file.Kind, data); err != nil {
			return err
		}
		ids = append(ids, file.ID)
	}
	if _, err := e.cfg.Store.Send(ctx, store.SendInput{ClientID: "shop-forward-" + safeID(message.ID), ChannelID: state.ChannelID, Text: text, Skill: message.Skill, AttachmentIDs: ids}); err != nil {
		return err
	}
	return e.cfg.Store.MarkProjectInput(ctx, message.ID)
}

// openProject makes the project and its chat at once, in a new folder or in
// the folders the customer named. Its first state is saved with it, so the
// Lead goes on from there also after a restart.
func (e *Engine) openProject(ctx context.Context, message store.Message, out intake, request string, files []store.Attachment, repos []workspace.Project) error {
	setActor(ctx, "Shop", "is setting up the project")
	if len(repos) == 0 || repos[0].CommonDir == "" {
		folder := ""
		if len(repos) != 0 {
			folder = repos[0].Folder
		} else {
			var err error
			if folder, err = e.freeFolder(ctx, *out.Name); err != nil {
				return err
			}
		}
		if err := e.admitWork(folder); err != nil {
			return err
		}
		repo, err := e.cfg.Workspaces.Create(ctx, folder)
		if err != nil {
			return err
		}
		repos = []workspace.Project{repo}
	}
	paths, extra := []string{}, []store.ProjectFolder{}
	for i, repo := range repos {
		paths = append(paths, repo.Folder)
		if i > 0 {
			extra = append(extra, store.ProjectFolder{Path: repo.Folder, CommonDir: repo.CommonDir})
		}
	}
	if len(repos) > 1 {
		if _, err := workspace.CompositeLayout(paths); err != nil {
			return err
		}
	}
	for i, repo := range repos {
		if repo.AppCreated {
			continue
		}
		if err := e.admitWork(repo.Folder); err != nil {
			return err
		}
		var err error
		if repos[i], err = e.cfg.Workspaces.Attach(ctx, repo.Folder, safeID(message.ID+"\n"+repo.Folder)); err != nil {
			return err
		}
	}
	project, _, err := e.cfg.Store.CreateProject(ctx, message.ID, store.ProjectInput{
		Name: *out.Name, Folder: repos[0].Folder, CommonDir: repos[0].CommonDir, Extra: extra,
		State: func(project store.Project, channel store.Channel) ([]byte, error) {
			state := &projectState{
				ProjectID: project.ID, ChannelID: channel.ID, Request: request + e.attachedTo(project.ID, files), Starting: true, Repository: repos[0],
				Completed: map[string]partReceipt{}, Attempts: map[string]workspace.Worktree{},
			}
			for i, folder := range project.Folders {
				state.Members = append(state.Members, memberState{ID: folder.ID, Name: folder.Name,
					Repository: repos[i], Anchor: repos[i].InitialTip})
			}
			return json.Marshal(state)
		},
	})
	if err == nil {
		e.keepFiles(ctx, project.ID, files)
	}
	return err
}

var slugPattern = regexp.MustCompile(`[^a-z0-9]+`)

// freeFolder is a new folder in the operator's projects folder, named after
// the project.
func (e *Engine) freeFolder(ctx context.Context, name string) (string, error) {
	settings, err := e.cfg.Store.Settings(ctx)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(settings.ProjectsDir, 0700); err != nil {
		return "", err
	}
	slug := strings.Trim(slugPattern.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if slug == "" {
		slug = "project"
	}
	if len(slug) > 48 {
		slug = strings.TrimRight(slug[:48], "-")
	}
	folder := filepath.Join(settings.ProjectsDir, slug)
	for n := 2; ; n++ {
		if _, err := os.Lstat(folder); err != nil {
			return folder, nil
		}
		folder = filepath.Join(settings.ProjectsDir, fmt.Sprintf("%s-%d", slug, n))
	}
}

func operatorFolder(text string) (string, error) {
	path := strings.TrimSpace(text)
	if len(path) >= 2 && ((path[0] == '"' && path[len(path)-1] == '"') || (path[0] == '\'' && path[len(path)-1] == '\'')) {
		path = path[1 : len(path)-1]
	}
	return store.AbsoluteFolder(path)
}
