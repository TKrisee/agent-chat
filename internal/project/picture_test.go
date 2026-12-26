package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/costprofile"
	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/store"
)

// drawFor calls make_picture as an agent that works in folder.
func drawFor(ctx context.Context, e *Engine, project, folder string, args map[string]any) (string, error) {
	data, err := json.Marshal(args)
	if err != nil {
		return "", err
	}
	return e.pictureTool(project).Handle(context.WithValue(ctx, workplaceKey{}, workplace{folders: []string{folder}}), data)
}

// An agent gets the picture it describes in its own folder, made with the
// pictures it points to.
func TestAnAgentHasAPictureMade(t *testing.T) {
	t.Parallel()
	ctx, folder := t.Context(), t.TempDir()
	e, state, _ := checkedDelivery(t)
	r := setImageTestRunner(t, e, false, false)
	if err := errors.Join(os.WriteFile(filepath.Join(folder, "Style.PNG"), r.data, 0o600), os.WriteFile(filepath.Join(folder, "notes.txt"), []byte("red"), 0o600)); err != nil {
		t.Fatal(err)
	}
	ask := func(saveAs, reference string) (string, error) {
		return drawFor(ctx, e, state.ProjectID, folder, map[string]any{"prompt": "A red tile.", "save_as": saveAs,
			"references": []any{map[string]any{"path": reference, "use": "the style only"}}})
	}
	for _, refused := range [][2]string{{"../tile.png", "Style.PNG"}, {"Style.PNG", "Style.PNG"}, {".git/tile.png", "Style.PNG"}, {"tile.txt", "Style.PNG"}, {"", "Style.PNG"}, {"tile.png", "notes.txt"}, {"tile.png", "missing.png"}} {
		if said, err := ask(refused[0], refused[1]); err == nil {
			t.Errorf("saved as %q from %s: %s", refused[0], refused[1], said)
		}
	}
	if len(r.roles) != 0 {
		t.Fatal("a refused picture was made")
	}
	said, err := ask("art/tile.png", "Style.PNG")
	if err != nil || !strings.Contains(said, filepath.Join(folder, "art", "tile.png")) {
		t.Fatalf("%q %v", said, err)
	}
	if got, err := os.ReadFile(filepath.Join(folder, "art", "tile.png")); err != nil || !bytes.Equal(got, r.data) {
		t.Fatalf("the saved picture: %v", err)
	}
	if !strings.Contains(r.input, "A red tile.") || !strings.Contains(r.input, "reference-1.png: the style only") || !bytes.Equal(r.references["reference-1.png"], r.data) {
		t.Fatalf("the image worker got %q and %d references", r.input, len(r.references))
	}
}

// A picture counts whether the worker drew it or had it generated, also when
// its report doesn't know the generated one or never came. Without any the
// agent hears why.
func TestAPictureCountsHoweverItWasMade(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ drawn, unsure, limited, ok bool }{
		"drawn with code": {drawn: true, ok: true}, "generated but not listed": {unsure: true, ok: true},
		"generated just before the limit": {limited: true, ok: true}, "none": {drawn: true, unsure: true},
	} {
		e, state, _ := checkedDelivery(t)
		r := setImageTestRunner(t, e, tc.drawn, false)
		r.unsure, r.limited = tc.unsure, tc.limited
		said, err := drawFor(t.Context(), e, state.ProjectID, t.TempDir(), map[string]any{"prompt": "A red tile.", "save_as": "tile.png"})
		if tc.ok != (err == nil) || !tc.ok && !strings.Contains(err.Error(), "no tool for it") {
			t.Errorf("%s: %q %v", name, said, err)
		}
	}
}

// A message reaches the agent while its picture is being made, and the next
// call brings the picture.
func TestAMessageDoesNotWaitForAPicture(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	e, state, _ := checkedDelivery(t)
	r := setImageTestRunner(t, e, false, false)
	r.hold = make(chan struct{})
	at := e.takeLead(state)
	defer at.commands.Open(t.Context())()
	ctx := context.WithValue(t.Context(), seatKey{}, at)
	at.commands.Message()()
	if said, err := drawFor(ctx, e, state.ProjectID, folder, map[string]any{"prompt": "A red tile.", "save_as": "tile.png"}); err != nil || !strings.HasPrefix(said, messageCame) {
		t.Fatalf("%q %v", said, err)
	}
	close(r.hold)
	if said, err := drawFor(ctx, e, state.ProjectID, folder, map[string]any{}); err != nil || !strings.HasPrefix(said, "Saved as ") {
		t.Fatalf("%q %v", said, err)
	}
	if _, err := os.Stat(filepath.Join(folder, "tile.png")); err != nil {
		t.Fatal(err)
	}
}

// Only Codex makes pictures, so without it the Lead isn't offered the tool.
func TestPicturesNeedCodex(t *testing.T) {
	t.Parallel()
	e, state, _ := checkedDelivery(t)
	for signIn, want := range map[string]bool{"signed_in": true, "signed_out": false} {
		e.cfg.CostPolicy = func(context.Context, string) (costprofile.Policy, error) {
			return costprofile.New("balanced", "", store.CostProfile{}, []store.ProviderStatus{
				{Provider: "claude", SignInState: "signed_in", Models: []store.ProviderModel{{ID: "sonnet", IsDefault: true, Efforts: []string{"low"}}}},
				{Provider: "codex", SignInState: signIn, Models: []store.ProviderModel{{ID: "gpt-main", IsDefault: true, Efforts: []string{"low"}}}},
			}), nil
		}
		if got := slices.ContainsFunc(e.leadTools(t.Context(), state), func(tool mcpproxy.Internal) bool { return tool.Name == "make_picture" }); got != want {
			t.Errorf("Codex %s: offered %v", signIn, got)
		}
	}
}
