package project

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func (e *Engine) flushMultiChecks(ctx context.Context, s *projectState) error {
	if s.MultiScratch != nil {
		if s.MultiChecking {
			return errors.New("a prior combined check did not confirm shutdown; its composite remains protected")
		}
		s.CompositeCleanup = append(s.CompositeCleanup, *s.MultiScratch)
		s.MultiScratch = nil
		if err := e.save(ctx, s, ""); err != nil {
			return err
		}
	}
	return e.flushCleanup(ctx, s)
}

func (e *Engine) checkCompositeDelivery(ctx context.Context, s *projectState, intent *multiDeliveryIntent) (checks.Result, error) {
	if s.Plan.MergedCheckSkipped || superficialCheck(s.Plan.Check.Command) {
		return checks.Result{}, errors.New("multi-folder delivery requires a combined behavior check")
	}
	if err := e.flushMultiChecks(ctx, s); err != nil {
		return checks.Result{}, err
	}
	selected, err := s.member(s.Plan.CheckFolder)
	if err != nil {
		return checks.Result{}, err
	}
	members := make([]workspace.CompositeMember, len(intent.Members))
	slot := -1
	for i, entry := range intent.Members {
		member := s.Members[i]
		members[i] = workspace.CompositeMember{Project: member.Repository, Base: entry.Checked}
		if member.ID == selected.ID {
			slot = i
		}
	}
	if slot < 0 {
		return checks.Result{}, workspace.ErrUnsafe
	}
	composite, err := e.cfg.Workspaces.PrepareComposite(ctx, members, func(tree workspace.Composite) error {
		s.MultiScratch = &tree
		return e.save(ctx, s, "")
	})
	if err != nil {
		return checks.Result{}, err
	}
	// Preparation has finished and no check process owns the checkout yet.
	queueCleanup := func(cleanup context.Context, settled bool) error {
		if settled {
			for i := range composite.Members {
				composite.Members[i].SettledHead = composite.Members[i].Base
				composite.Members[i].SettledCheck = i == slot
			}
		}
		s.MultiScratch, s.MultiChecking = nil, false
		s.CompositeCleanup = append(s.CompositeCleanup, composite)
		if err := e.save(cleanup, s, ""); err != nil {
			return err
		}
		return e.flushCleanup(cleanup, s)
	}
	links, err := e.cfg.Workspaces.OutsideLinks(ctx, composite)
	if err != nil || len(links) != 0 {
		return checks.Result{}, errors.Join(err, fmt.Errorf("composite contains paths pointing outside its enrolled folders"), queueCleanup(ctx, false))
	}
	tree := composite.Members[slot]
	config, roots, err := e.prepareDeliveryCheckWorkspace(ctx, s, tree)
	if err != nil {
		return checks.Result{}, errors.Join(err, queueCleanup(ctx, false))
	}
	siblings := make([]string, 0, len(members)-1)
	for i, member := range composite.Members {
		if i != slot {
			siblings = append(siblings, member.Path)
		}
	}
	s.MultiChecking = true
	if err := e.save(ctx, s, ""); err != nil {
		return checks.Result{}, err
	}
	request := checks.Request{Worktree: tree.Path, TreeID: intent.vector(), Command: s.Plan.Check.Command, Toolchain: toolchain(tree.Path, s.Plan.Check.Command), Timeout: time.Duration(s.Plan.Check.Timeout) * time.Second, AllowNetwork: true, Warm: true, UseHomeFolder: config.UseHomeFolder, WarmReadRoots: roots, CompositeReadRoots: siblings}
	e.bindOutsideCheck(s, &request, config.ChecksOutsideSandbox, composite.Members)
	result, runErr := e.cfg.Checks.Run(ctx, request)
	if request.ChecksOutsideSandbox && result.Passed && !result.OutsideSandbox {
		result.Passed = false
		runErr = errors.Join(runErr, errors.New("planned outside check did not run in its approved mode"))
	}

	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	for _, member := range composite.Members {
		if err := e.requireSettledScratch(cleanup, s, member); err != nil {
			return result, errors.Join(runErr, err)
		}
	}
	if result.TreeID != intent.vector() {
		runErr = errors.Join(runErr, workspace.ErrStale)
	}
	if err := queueCleanup(cleanup, true); err != nil {
		return result, errors.Join(runErr, err)
	}
	return result, runErr
}
