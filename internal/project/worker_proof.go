package project

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

type workerProofKey struct{}

type workerCheckProof struct {
	workspace *workspace.Manager
	worktree  workspace.Worktree
	expected  func(string) bool
	planned   checkSpec
	active    map[string]checkCommandStart
	proof     checks.Result
	tree      string
}

type checkCommandStart struct {
	command, tree string
}

func workerPartInput(packet, worktree string, part partSpec) string {
	input := fmt.Sprintf("Read the project context at %s. Your part is %s (%s). Goal: %s. Requirements: %s. Work only in %s.",
		packet, part.ID, part.Title, part.Goal, strings.Join(part.Requirements, ", "), worktree)
	if part.Image {
		input += "\nUse the native image generation tool for this part. Move the app-imported image to the project's requested path without changing its bytes, then run the check. Include images to show the operator in attachments."
	}
	return input
}

func workerCheckInstruction(provider, invocation string, spec checkSpec) string {
	instruction := "After the last edit, run only the exact check line below as a separate foreground tool call in the worktree:"
	if provider == "claude" {
		instruction = fmt.Sprintf("After the last edit, run only the exact line below as the whole foreground Bash input with timeout %d milliseconds:", spec.Timeout*1000)
	}
	return instruction + "\n" + invocation
}

func (p *workerCheckProof) snapshot(ctx context.Context) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tree, err := p.workspace.ProspectiveTree(ctx, p.worktree)
	if err != nil {
		return ""
	}
	return tree
}

func (p *workerCheckProof) reset() {
	p.active = make(map[string]checkCommandStart)
	p.invalidate()
}

func (p *workerCheckProof) invalidate() {
	p.tree, p.proof = "", checks.Result{}
	for id := range p.active {
		p.active[id] = checkCommandStart{}
	}
}

func (p *workerCheckProof) observe(ctx context.Context, event runner.Event) {
	switch event.Kind {
	case runner.EventSession:
		p.reset()
	case runner.EventFile:
		p.invalidate()
	case runner.EventCommand:
		command := event.Command
		if command == nil || event.ItemID == "" || command.CWD != p.worktree.Path {
			p.invalidate()
			return
		}
		switch command.Phase {
		case "started":
			var tree string
			if len(p.active) > 0 {
				p.invalidate()
			} else if p.expected(command.Command) {
				p.invalidate()
				tree = p.snapshot(ctx)
			}
			p.active[event.ItemID] = checkCommandStart{command.Command, tree}
		case "completed":
			before, observed := p.active[event.ItemID]
			delete(p.active, event.ItemID)
			if !observed || before.command != command.Command || len(p.active) > 0 {
				p.invalidate()
				return
			}
			if !p.expected(command.Command) {
				if p.tree != "" && p.snapshot(ctx) != p.tree {
					p.invalidate()
				}
				return
			}
			p.invalidate()
			if command.ExitCode != nil && before.tree != "" && p.snapshot(ctx) == before.tree {
				p.tree = before.tree
				p.proof = checks.Result{Command: command.Command, ExitCode: command.ExitCode,
					Passed: *command.ExitCode == 0, Stdout: command.Output}
			}
		}
	}
}

func (p *workerCheckProof) result(ctx context.Context, spec checkSpec) (string, checks.Result) {
	if p.tree == "" || len(p.active) != 0 || p.proof.Command != spec.Command || superficialCheck(spec.Command) ||
		p.snapshot(ctx) != p.tree {
		return "", checks.Result{}
	}
	return p.tree, p.proof
}
