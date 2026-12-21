package project

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

type memberState struct {
	Attached   bool
	ID, Name   string
	Repository workspace.Project
	Anchor     string
}

func (s *projectState) member(folder string) (*memberState, error) {
	if len(s.Members) == 0 {
		name := filepath.Base(s.Repository.Folder)
		if folder == "" || folder == store.MainFolderID || folder == name {
			return &memberState{ID: store.MainFolderID, Name: name, Repository: s.Repository, Anchor: s.Anchor}, nil
		}
	} else {
		for i := range s.Members {
			member := &s.Members[i]
			if folder == member.ID || folder == member.Name || (folder == "" && len(s.Members) == 1) {
				return member, nil
			}
		}
	}
	return nil, fmt.Errorf("unknown project folder %q; name one member from the plan context", folder)
}

func (s *projectState) validateMemberPlan(next *plan) error {
	if next == nil {
		return nil
	}
	for _, part := range next.Parts {
		if _, err := s.member(part.Folder); err != nil {
			return fmt.Errorf("part %s: %w", part.ID, err)
		}
	}
	if !next.MergedCheckSkipped {
		if _, err := s.member(next.CheckFolder); err != nil {
			return fmt.Errorf("milestone check: %w", err)
		}
	}
	return nil
}

// syncMembers runs at the project input boundary. A planned attachment is
// journaled before creating the private ref so interrupted attachment can replay.
func (e *Engine) syncMembers(ctx context.Context, s *projectState) error {
	records, err := e.cfg.Store.ProjectFolders(ctx, s.RequesterID, s.ProjectID)
	if err != nil {
		return err
	}
	if len(records) == 1 && len(s.Members) == 0 {
		return nil
	}
	previous := map[string]memberState{}
	for _, member := range s.Members {
		previous[member.ID] = member
	}
	next := make([]memberState, 0, len(records))
	next = append(next, memberState{ID: store.MainFolderID, Name: records[0].Name, Repository: s.Repository, Anchor: s.Anchor, Attached: true})
	changed := len(records) != len(s.Members)
	for _, record := range records[1:] {
		member, ok := previous[record.ID]
		if !ok {
			if !s.Done && s.Plan.Revision > 0 {
				return store.ErrFolderBusy
			}
			repo, err := e.cfg.Workspaces.PlanAttachment(ctx, record.Path, safeID(s.ProjectID+":"+record.ID))
			if err != nil {
				return err
			}
			if repo.Folder != record.Path || repo.CommonDir != record.CommonDir {
				return workspace.ErrStale
			}
			member = memberState{ID: record.ID, Name: record.Name, Repository: repo, Anchor: repo.InitialTip}
			changed = true
		}
		if member.Repository.Folder != record.Path || member.Repository.CommonDir != record.CommonDir {
			return workspace.ErrStale
		}
		next = append(next, member)
	}
	if changed {
		s.Members = next
		if err := e.save(ctx, s, ""); err != nil {
			return err
		}
	}
	for i := 1; i < len(s.Members); i++ {
		member := &s.Members[i]
		if member.Attached {
			continue
		}
		if err := e.cfg.Workspaces.AttachExisting(ctx, member.Repository); err != nil {
			return err
		}
		member.Attached = true
		if err := e.save(ctx, s, ""); err != nil {
			return err
		}
	}
	return nil
}

type memberView struct{ ID, Name, Folder, TargetRef string }

func (s *projectState) memberViews() []memberView {
	out := make([]memberView, 0, len(s.Members))
	for _, member := range s.Members {
		out = append(out, memberView{member.ID, member.Name, member.Repository.Folder, member.Repository.TargetRef})
	}
	return out
}

func intakeMemberName(folder string, used map[string]bool) string {
	base := filepath.Base(folder)
	name := base
	for i := 2; used[strings.ToLower(name)]; i++ {
		name = fmt.Sprintf("%s-%d", base, i)
	}
	used[strings.ToLower(name)] = true
	return name
}

func (e *Engine) provisionMembers(ctx context.Context, project store.Project, main workspace.Project, extras []workspace.Project, sourceID string) ([]memberState, error) {
	if len(extras) == 0 {
		return nil, nil
	}
	members := []memberState{{ID: store.MainFolderID, Name: filepath.Base(main.Folder), Repository: main, Anchor: main.InitialTip, Attached: true}}
	for _, repo := range extras {
		rows, err := e.cfg.Store.ProjectFolders(ctx, project.OwnerID, project.ID)
		if err != nil {
			return nil, err
		}
		var bound store.ProjectFolder
		for _, row := range rows {
			if row.Path == repo.Folder {
				bound = row
				break
			}
		}
		if bound.ID == "" {
			updated, err := e.cfg.Store.AddIntakeProjectFolder(ctx, project.OwnerID, project.ID, repo.Folder, repo.CommonDir, main.CommonDir, sourceID)
			if err != nil {
				return nil, err
			}
			for _, row := range updated.Folders {
				if row.Path == repo.Folder {
					bound = row
					break
				}
			}
		}
		if bound.ID == "" || bound.CommonDir != repo.CommonDir {
			return nil, workspace.ErrStale
		}
		if err := e.cfg.Workspaces.AttachExisting(ctx, repo); err != nil {
			return nil, err
		}
		members = append(members, memberState{ID: bound.ID, Name: bound.Name, Repository: repo, Anchor: repo.InitialTip, Attached: true})
	}
	return members, nil
}
