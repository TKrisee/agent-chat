package project

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// memberState is one of the project's folders; the project's own folder is
// always the first.
type memberState struct {
	ID, Name   string
	Repository workspace.Project
	// Anchor is what the milestone's own changes are measured from.
	Anchor string
	// Carried is the commit the workers start from when the operator's chosen
	// commits travel on top of Anchor.
	Carried string
}

// start is the commit the milestone's first part builds on.
func (m memberState) start() string { return cmp.Or(m.Carried, m.Anchor) }

func mainMember(repo workspace.Project, anchor string) memberState {
	return memberState{ID: store.MainFolderID, Name: filepath.Base(repo.Folder), Repository: repo, Anchor: anchor}
}

func (s *projectState) member(folder string) (*memberState, error) {
	for i := range s.Members {
		member := &s.Members[i]
		if folder == member.ID || folder == member.Name || (folder == "" && len(s.Members) == 1) || filepath.Clean(folder) == member.Repository.Folder {
			return member, nil
		}
	}
	return nil, fmt.Errorf("unknown project folder %q; name one member from the plan context", folder)
}

func (s *projectState) validateMemberPlan(next *plan) error {
	if next == nil {
		return nil
	}
	for i, part := range next.Parts {
		member, err := s.member(part.Folder)
		if err != nil {
			return fmt.Errorf("part %s: %w", part.ID, err)
		}
		if err := validateSubmodulePart(member.Repository, part); err != nil {
			return fmt.Errorf("part %s: %w", part.ID, err)
		}
		if part.Folder != "" { // the names the Lead uses for one folder count as the same
			next.Parts[i].Folder = member.ID
		}
	}
	return nil
}

// syncMembers takes in the folders the operator added or removed since.
func (e *Engine) syncMembers(ctx context.Context, s *projectState) error {
	records, err := e.cfg.Store.ProjectFolders(ctx, s.ProjectID)
	if err != nil {
		return err
	}
	next, changed := s.Members[:1:1], len(records) != len(s.Members)
	for _, record := range records[1:] {
		if at := slices.IndexFunc(s.Members, func(m memberState) bool { return m.ID == record.ID }); at >= 0 {
			next = append(next, s.Members[at])
			continue
		}
		repo, err := e.cfg.Workspaces.Attach(ctx, record.Path, safeID(s.ProjectID+":"+record.ID))
		if err != nil {
			return err
		}
		next, changed = append(next, memberState{ID: record.ID, Name: record.Name, Repository: repo, Anchor: repo.InitialTip}), true
	}
	if !changed {
		return nil
	}
	s.Members = next
	return e.save(ctx, s)
}

type memberView struct {
	ID, Name, Folder, TargetRef string
	Submodules                  []submoduleView `json:"submodules,omitempty"`
}

func (s *projectState) memberViews() []memberView {
	// One plain folder needs no member list in the Lead's context.
	members := s.Members
	if len(members) == 1 && len(members[0].Repository.Submodules) == 0 {
		return nil
	}
	out := make([]memberView, 0, len(members))
	for _, member := range members {
		out = append(out, memberView{ID: member.ID, Name: member.Name, Folder: member.Repository.Folder,
			TargetRef: member.Repository.TargetRef, Submodules: submoduleViews(member.Repository)})
	}
	return out
}
