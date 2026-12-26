package project

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

// A milestone that only packs what the one before built changes no source
// file. It is delivered all the same, and the customer gets what was packed.
func TestAMilestoneThatOnlyPacksIsDelivered(t *testing.T) {
	t.Parallel()
	for name, push := range map[string]bool{"on this computer": false, "online": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			var p anyRemoteProject
			if push {
				p = newOnlineProject(t, "ssh://git@github.com/acme/app.git").anyRemoteProject
			} else {
				p = newAnyRemoteProject(t, false, nil)
			}
			p.run(t)
			p.next(t)
			p.state.Plan.Parts[0].Check.Command = "echo ran >> Finished/.runs; printf 'the game' > Finished/Game.zip"
			workers, review, started := 0, "", false
			p.engine.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": scriptedRunner(func(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
				channel, err := p.fake(ctx, opts)
				return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
					if strings.HasPrefix(turn.Input, "Review milestone") {
						review, started = turn.Input, p.engine.deliveryStarted(ctx, p.state)
					}
					if opts.Role == "lead" {
						return channel.Start(ctx, turn)
					}
					workers++
					packed := filepath.Join(opts.CWD, workspace.FinishedFolder, "Game.zip")
					if err := os.MkdirAll(filepath.Dir(packed), 0o700); err != nil {
						return nil, err
					}
					// Git can't tell that the check has something new to look at, or to pack.
					if err := errors.Join(callRunCheck(ctx), os.Remove(packed), callRunCheck(ctx)); err != nil {
						return nil, err
					}
					return jsonTurn(workerReport{Status: "done", Summary: "Packed it."})
				}), err
			})}}
			p.run(t)
			if workers != 1 || !strings.Contains(review, "the folder Finished of their project folder: Game.zip") || strings.Contains(review, "changed no file") {
				t.Fatalf("%d worker turns, and the Lead reviewed:\n%s", workers, review)
			}
			if started {
				t.Fatal("the delivery counts as begun before anything of it is in the folder")
			}
			messages, err := p.db.FilterMessages(ctx, p.state.ChannelID, "", false, 0, 100)
			if err != nil {
				t.Fatal(err)
			}
			given, delivered := "", 0
			for _, m := range messages {
				given = cmp.Or(m.Folder, given)
				if m.Kind == "delivery" {
					delivered++
				}
			}
			if runs, _ := os.ReadFile(filepath.Join(given, ".runs")); string(runs) != "ran\nran\n" || delivered != 2 {
				t.Fatalf("%d deliveries in the chat, and the check ran as %q", delivered, runs)
			}
			if data, err := os.ReadFile(filepath.Join(given, "Game.zip")); err != nil || string(data) != "the game" || filepath.Dir(given) != filepath.Join(p.folder, "Finished") {
				t.Fatalf("the chat leads to %q with %q: %v", given, data, err)
			}
		})
	}
}

// The Reviewer tries what the customer gets, also when no source file changed.
func TestTheReviewerTriesWhatWasPacked(t *testing.T) {
	t.Parallel()
	m := newReviewedMilestone(t, func(int, string) (finding, error) { return finding{}, nil })
	m.state.Plan.Parts[0].Check.Command = "test -s Finished/page.txt"
	worker := m.engine.cfg.Runner
	m.engine.cfg.Runner = scriptedRunner(func(ctx context.Context, opts runner.SessionOptions) (runner.Channel, error) {
		if opts.Role != "lead" && !strings.HasPrefix(opts.DeveloperInstructions, "# Reviewer turn") {
			opts.CWD = filepath.Join(opts.CWD, workspace.FinishedFolder)
			if err := os.MkdirAll(opts.CWD, 0o700); err != nil {
				return nil, err
			}
		}
		return worker.Open(ctx, opts)
	})
	m.run(t)
	if len(m.looks) != 1 || !strings.Contains(m.looks[0], "in its folder Finished: page.txt.") {
		t.Fatalf("the Reviewer was asked: %q", m.looks)
	}
}
