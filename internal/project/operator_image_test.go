package project

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

func imageFixturePNG(t *testing.T) []byte {
	t.Helper()
	var data bytes.Buffer
	raster := image.NewRGBA(image.Rect(0, 0, 2, 2))
	raster.Set(0, 0, color.RGBA{R: 220, A: 255})
	if err := png.Encode(&data, raster); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

type imageTestRunner struct {
	t             *testing.T
	data          []byte
	omitEvidence  bool
	unavailable   bool
	roles         []string
	generatedRoot string
}

func (r *imageTestRunner) Open(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
	r.roles = append(r.roles, opts.Role)
	if opts.Role == "worker" {
		if !opts.Image || opts.WritableRoot != opts.CWD || opts.Provider != "codex" {
			r.t.Fatalf("image task reached the wrong worker scope: role %s", opts.Role)
		}
		if opts.Narrow && opts.AllowWorkerNetwork {
			r.t.Fatal("operator-only image worker has shell network access")
		}
		if r.unavailable {
			return nil, runner.ErrProviderUnavailable
		}
		r.generatedRoot = opts.CWD
	} else if opts.WritableRoot != "" || opts.Image {
		r.t.Fatalf("planner got image or write access: role %s", opts.Role)
	}
	return imageTestChannel{fixture: r, opts: opts}, nil
}

func (*imageTestRunner) Close() error { return nil }

type imageTestChannel struct {
	fixture *imageTestRunner
	opts    runner.SessionOptions
}

func (c imageTestChannel) Start(ctx context.Context, opt runner.TurnOptions) (*runner.Turn, error) {
	var response any
	end := runner.Event{Kind: runner.EventEnd, Outcome: runner.OutcomeCompleted}
	events := make(chan runner.Event, 4)
	request := &imageRequest{Prompt: "Draw a red tile."}
	switch c.opts.Role {
	case "intake":
		response = intake{Route: "image", Image: request}
	case "lead":
		response = leadTurn{Image: request}
	case "routing":
		response = liveCorrection{Route: "image", Image: request}
	case "worker":
		source, target := "generated_images/tile.png", "generated_images/tile.png"
		if opt.PlannedCheck != nil {
			target = "docs/art/tile.png"
		}
		file := filepath.Join(c.opts.CWD, target)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			c.fixture.t.Fatal(err)
		}
		if err := os.WriteFile(file, c.fixture.data, 0600); err != nil {
			c.fixture.t.Fatal(err)
		}
		if !c.fixture.omitEvidence {
			end.GeneratedImages = []string{source}
			end.GeneratedImageDigests = map[string][32]byte{source: sha256.Sum256(c.fixture.data)}
		}
		if opt.PlannedCheck != nil {
			check := opt.PlannedCheck.Command
			observation := runner.CommandObservation{Phase: "started", Command: check, CWD: c.opts.CWD}
			events <- runner.Event{Kind: runner.EventCommand, ItemID: "check", Command: &observation}
			command := exec.CommandContext(ctx, "/bin/sh", "-c", check)
			command.Dir = c.opts.CWD
			if err := command.Run(); err != nil {
				c.fixture.t.Fatal(err)
			}
			code := command.ProcessState.ExitCode()
			completed := observation
			completed.Phase, completed.ExitCode = "completed", &code
			events <- runner.Event{Kind: runner.EventCommand, ItemID: "check", Command: &completed}
		}
		response = workerReport{Status: "done", Summary: "A red tile.", Attachments: []workerAttachment{{RelativePath: target}}}
	default:
		c.fixture.t.Fatalf("unexpected operator image role %s", c.opts.Role)
	}
	data, err := json.Marshal(response)
	if err != nil {
		c.fixture.t.Fatal(err)
	}
	events <- runner.Event{Kind: runner.EventFinal, Data: data}
	events <- end
	close(events)
	return &runner.Turn{Events: events}, nil
}

func (imageTestChannel) Close(context.Context) error { return nil }

func setImageTestRunner(t *testing.T, e *Engine, omitEvidence, unavailable bool) *imageTestRunner {
	t.Helper()
	r := &imageTestRunner{t: t, data: imageFixturePNG(t), omitEvidence: omitEvidence, unavailable: unavailable}
	e.cfg.Runner = &runner.Router{Providers: map[string]runner.Runner{"codex": r}}
	e.slots = make(chan struct{}, 2)
	e.leads = make(map[string]runner.Channel)
	e.leadMCP = make(map[string]string)
	t.Cleanup(e.closeLeads)
	return r
}

func TestOperatorImageExistingTurnReturnsAttachmentWithoutChangingPlan(t *testing.T) {
	for _, route := range []string{"shop", "project", "live"} {
		t.Run(route, func(t *testing.T) {
			ctx := t.Context()
			e, state, _ := checkedDelivery(t)
			r := setImageTestRunner(t, e, false, false)
			channel := store.ShopID
			role := "intake"
			if route != "shop" {
				channel, role = state.ChannelID, "lead"
				state.Delivery, state.Done, state.Allowance = nil, false, 10
			}
			msg, err := e.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{ClientID: "draw", ChannelID: channel, Text: "Draw a red tile and show it here."})
			if err != nil {
				t.Fatal(err)
			}
			before, err := e.cfg.Store.Snapshot(ctx, store.OperatorID)
			if err != nil {
				t.Fatal(err)
			}
			oldHead, err := e.cfg.Workspaces.InternalTip(ctx, state.Repository)
			if err != nil {
				t.Fatal(err)
			}
			initialRevision := state.Plan.Revision
			switch route {
			case "shop":
				err = e.intake(ctx, msg, nil)
			case "project":
				err = e.followUp(ctx, state, msg)
			case "live":
				role = "routing"
				e.prompts = map[string]string{"live-correction": "fixture routing"}
				e.schemas = map[string][]byte{"LiveCorrection": []byte("{}")}
				err = e.reviewWaveInput(ctx, state, "unused", state.Plan.Parts)
			}
			if err != nil {
				t.Fatal(err)
			}
			if route == "shop" {
				if err := e.operatorImage(ctx, nil, msg, imageRequest{Prompt: "Draw a red tile."}); err != nil {
					t.Fatal(err)
				}
			}
			if strings.Join(r.roles, ",") != role+",worker" {
				t.Fatalf("used extra planning turns: %v", r.roles)
			}
			messages, err := e.cfg.Store.Messages(ctx, store.OperatorID, channel, 0, 20)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, m := range messages {
				if m.Author.Kind == "worker" && len(m.Attachments) == 1 {
					count++
				}
			}
			if count != 1 {
				t.Fatal("expected one worker reply with the generated image")
			}
			if _, err := os.Stat(r.generatedRoot); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("operator-only worktree remained after a successful attachment")
			}
			after, err := e.cfg.Store.Snapshot(ctx, store.OperatorID)
			if err != nil || len(after.Projects) != len(before.Projects) || state.Plan.Revision != initialRevision {
				t.Fatalf("operator-only image changed project planning: %v", err)
			}
			if head, err := e.cfg.Workspaces.InternalTip(ctx, state.Repository); err != nil || head != oldHead {
				t.Fatalf("operator-only image changed project Git state: %v", err)
			}
			pending, err := e.cfg.Store.PendingProjectInputs(ctx)
			if err != nil || len(pending) != 0 {
				t.Fatalf("operator-only input was not consumed: %v", err)
			}
		})
	}
}

func TestProjectImagePartRequiresEvidenceBeforeCheckedIntegration(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "native-proof"
		if missing {
			name = "missing-proof"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			e, state, _ := checkedDelivery(t)
			r := setImageTestRunner(t, e, missing, false)
			state.Delivery, state.Allowance = nil, 10
			state.Plan.Parts = state.Plan.Parts[:1]
			part := &state.Plan.Parts[0]
			part.Image, part.Narrow, part.Model, part.Effort = true, false, nil, nil
			part.Check = checkSpec{Command: "test -s docs/art/tile.png", Timeout: 10}
			if err := e.projectPlan(ctx, state); err != nil {
				t.Fatal(err)
			}
			tree, err := e.cfg.Workspaces.Prepare(ctx, state.Repository, "")
			if err != nil {
				t.Fatal(err)
			}
			state.Attempts = map[string]workspace.Worktree{part.ID: tree}
			state.Completed = map[string]partReceipt{}
			result := e.runPart(ctx, state, *part, tree, filepath.Join(e.cfg.ContextDir, "packet"))
			if missing {
				if result.err == nil || result.commit != "" || !strings.Contains(result.err.Error(), "verified image") {
					t.Fatalf("part without image-tool proof reached checked capture: %v", result.err)
				}
				return
			}
			if result.err != nil || result.commit == "" || !result.observedProof {
				t.Fatalf("project image did not reach checked capture: %v", result.err)
			}
			if err := e.combine(ctx, state, result, ""); err != nil {
				t.Fatal(err)
			}
			tip := state.Completed[part.ID].Integration.Commit
			candidate, err := e.cfg.Workspaces.PrepareDelivery(ctx, state.Repository, state.Anchor, tip, "Image milestone")
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(candidate.Worktree.Path, "docs/art/tile.png"))
			if err != nil || !bytes.Equal(got, r.data) {
				t.Fatalf("checked delivery candidate does not contain the image: %v", err)
			}
		})
	}
}

func TestOperatorImageWithoutCodexGivesActionableNotice(t *testing.T) {
	ctx := t.Context()
	e, _, _ := checkedDelivery(t)
	r := setImageTestRunner(t, e, false, true)
	msg, err := e.cfg.Store.Send(ctx, store.OperatorID, store.SendInput{ClientID: "unavailable-image", ChannelID: store.ShopID, Text: "Draw a red tile."})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.intake(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(r.roles, ",") != "intake,worker" {
		t.Fatalf("unavailable image triggered fallback or replanning: %v", r.roles)
	}
	messages, err := e.cfg.Store.Messages(ctx, store.OperatorID, store.ShopID, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range messages {
		if m.Author.Kind == "app" && strings.Contains(m.Text, "Codex") && strings.Contains(m.Text, "model settings") {
			return
		}
	}
	t.Fatal("no actionable Codex availability notice reached the operator")
}
