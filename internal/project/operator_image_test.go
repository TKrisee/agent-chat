package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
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
	input         string            // of the image worker
	references    map[string][]byte // the files in its folder when it starts
	hold          chan struct{}     // a picture waits for it
	unsure        bool              // reports that it has no picture
	limited       bool              // reaches its limit before it reports
}

func (r *imageTestRunner) Open(_ context.Context, opts runner.SessionOptions) (runner.Channel, error) {
	if opts.DisableImages {
		return nil, runner.ErrProviderUnavailable // no Reviewer here
	}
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
	return scriptedChannel(func(ctx context.Context, turn runner.TurnOptions) (*runner.Turn, error) {
		return r.turn(ctx, opts, turn.Input)
	}), nil
}

func (*imageTestRunner) Close() error { return nil }

func (r *imageTestRunner) turn(ctx context.Context, opts runner.SessionOptions, input string) (*runner.Turn, error) {
	var response any
	end := runner.Event{Kind: runner.EventEnd, Outcome: runner.OutcomeCompleted}
	request := &imageRequest{Prompt: "Draw a red tile."}
	switch opts.Role {
	case "intake":
		response = intake{Route: "image", Image: request}
	case "worker":
		r.input, r.references = input, map[string][]byte{}
		files, _ := filepath.Glob(filepath.Join(opts.CWD, "reference-*"))
		for _, file := range files {
			r.references[filepath.Base(file)], _ = os.ReadFile(file)
		}
		if r.hold != nil {
			select {
			case <-r.hold:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		source, target := "generated_images/tile.png", "generated_images/tile.png"
		_, projectPart := ctx.Value(workerRunCheckKey{}).(*workerCheckTool)
		if projectPart {
			target = "docs/art/tile.png"
		}
		file := filepath.Join(opts.CWD, target)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(file, r.data, 0600); err != nil {
			r.t.Fatal(err)
		}
		if !r.omitEvidence {
			end.GeneratedImages = []string{source}
		}
		if projectPart {
			if err := callRunCheck(ctx); err != nil {
				r.t.Fatal(err)
			}
		}
		response = workerReport{Status: "done", Summary: "A red tile.", Attachments: []workerAttachment{{RelativePath: target}}}
		if r.unsure {
			response = workerReport{Status: "blocked", Summary: "Nothing.", Blocker: &blocker{Detail: "no tool for it"}}
		}
		if r.limited {
			end.Outcome = runner.OutcomeLimited
			return scriptedTurn(end), nil
		}
	default:
		r.t.Fatalf("unexpected operator image role %s", opts.Role)
	}
	data, err := json.Marshal(response)
	if err != nil {
		r.t.Fatal(err)
	}
	return scriptedTurn(runner.Event{Kind: runner.EventFinal, Data: data}, end), nil
}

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

// A picture asked for in the Shop goes by the ones that came with the message.
func TestShopPictureGoesByTheAttachedOnes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, _, _ := checkedDelivery(t)
	r := setImageTestRunner(t, e, false, false)
	attached, err := e.cfg.Store.SaveAttachment(ctx, store.ShopID, "tile.png", "image/png", "image", r.data)
	if err != nil {
		t.Fatal(err)
	}
	msg := say(t, e, store.ShopID, "Draw this in red and show it here.", attached.ID)
	if err := e.intake(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(r.roles, ",") != "intake,worker" || len(r.references) != 1 || !bytes.Equal(r.references["reference-1.png"], r.data) {
		t.Fatalf("roles %v, references %v", r.roles, len(r.references))
	}
	messages, err := e.cfg.Store.FilterMessages(ctx, store.ShopID, "", false, 0, 1)
	if err != nil || len(messages) != 1 || messages[0].Author.Kind != "worker" || len(messages[0].Attachments) != 1 {
		t.Fatalf("the picture isn't in the chat: %+v %v", messages, err)
	}
	if _, err := os.Stat(r.generatedRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the image worker's folder is still there")
	}
}

// A picture that its worker reports as missing is posted without that report.
func TestShopPictureComesWithoutAWrongReport(t *testing.T) {
	t.Parallel()
	e, _, _ := checkedDelivery(t)
	setImageTestRunner(t, e, false, false).unsure = true
	if err := e.intake(t.Context(), say(t, e, store.ShopID, "Draw this in red and show it here."), nil); err != nil {
		t.Fatal(err)
	}
	messages, err := e.cfg.Store.FilterMessages(t.Context(), store.ShopID, "", false, 0, 1)
	if err != nil || len(messages) != 1 || len(messages[0].Attachments) != 1 || messages[0].Text != "" {
		t.Fatalf("the picture's message: %+v %v", messages, err)
	}
}

func TestProjectImagePartReachesCheckedDelivery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, state, _ := checkedDelivery(t)
	r := setImageTestRunner(t, e, false, false)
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
	result := e.runPart(ctx, state, *part, tree, false, filepath.Join(e.cfg.ContextDir, "packet"))
	if result.err != nil || result.commit == "" || !result.check.Passed {
		t.Fatalf("project image did not reach checked capture: %v", result.err)
	}
	if err := e.combine(ctx, state, result, ""); err != nil {
		t.Fatal(err)
	}
	state.waitForDrops()
	tip := state.Completed[part.ID].Integration.Commit
	combined, err := e.cfg.Workspaces.Prepare(ctx, state.Repository, tip)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(combined.Path, "docs/art/tile.png"))
	if err != nil || !bytes.Equal(got, r.data) {
		t.Fatalf("combined work does not contain the image: %v", err)
	}
}

func TestOperatorImageWithoutCodexGivesActionableNotice(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	e, _, _ := checkedDelivery(t)
	r := setImageTestRunner(t, e, false, true)
	msg, err := e.cfg.Store.Send(ctx, store.SendInput{ClientID: "unavailable-image", ChannelID: store.ShopID, Text: "Draw a red tile."})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.intake(ctx, msg, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(r.roles, ",") != "intake,worker" {
		t.Fatalf("unavailable image triggered fallback or replanning: %v", r.roles)
	}
	messages, err := e.cfg.Store.FilterMessages(ctx, store.ShopID, "", false, 0, 20)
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
