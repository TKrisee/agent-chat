package server

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/TKrisee/slop-machine/internal/store"
)

type manualLaunchRecorder struct {
	targets []store.LaunchTarget
}

func (r *manualLaunchRecorder) Launch(_ context.Context, target store.LaunchTarget) (store.LaunchResult, error) {
	r.targets = append(r.targets, target)
	return store.LaunchResult{}, nil
}

func (*manualLaunchRecorder) Stop(context.Context, store.LaunchTarget) (store.LaunchResult, error) {
	return store.LaunchResult{}, nil
}

func (*manualLaunchRecorder) Status(string) store.LaunchResult { return store.LaunchResult{} }

func TestExplicitlySkippedCheckPreviewRequiresManualLaunch(t *testing.T) {
	ctx := t.Context()
	st := openStore(t, nil)
	folder := t.TempDir()
	project, _, err := st.CreateProject(ctx, "", store.ProjectInput{Name: "Fixture", Folder: folder})
	if err != nil {
		t.Fatal(err)
	}
	handler := newHandler(t, st, "127.0.0.1:61000")
	controller := &manualLaunchRecorder{}
	handler.Launches = controller
	cookie := signIn(t, handler)
	input := store.DeliveryInput{ProjectID: project.ID,
		Commit: "candidate", Title: "Ready", Milestone: 1, Total: 2,
		Launch: &store.LaunchSpec{Kind: "open", Path: "site/index.html"}, MergedCheckSkipped: true}
	if _, err := st.SaveDelivery(ctx, input); err != nil {
		t.Fatal(err)
	}
	snapshot := apiCall(t, handler, cookie, "GET", "/api/snapshot", "", 200)
	if !strings.Contains(snapshot.Body.String(), `"launch":{"kind":"open","label":"Open project","mergedCheckSkipped":true}`) ||
		len(controller.targets) != 0 {
		t.Fatal("latest skipped-check launch preview missing or auto-launched")
	}
	command := fmt.Sprintf(`{"projectId":%q}`, project.ID)
	apiCall(t, handler, cookie, "POST", "/api/launch", command, 200)
	if len(controller.targets) != 1 || !controller.targets[0].MergedCheckSkipped {
		t.Fatal("manual launch did not use latest explicit skipped-check receipt")
	}
	input.Commit, input.Milestone, input.MergedCheckSkipped, input.Launch = "newer", 2, false, nil
	if _, err := st.SaveDelivery(ctx, input); err != nil {
		t.Fatal(err)
	}
	apiCall(t, handler, cookie, "POST", "/api/launch", command, 404)
	if len(controller.targets) != 1 {
		t.Fatal("latest unknown check reused the previous launch")
	}
}
