package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/TKrisee/agent-chat/internal/store"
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
	st, err := store.Open(filepath.Join(t.TempDir(), "launch.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	folder := t.TempDir()
	project, channel, err := st.CreateProject(ctx, store.OperatorID, store.ProjectInput{Name: "Fixture", Folder: folder})
	if err != nil {
		t.Fatal(err)
	}
	host := "127.0.0.1:61000"
	origin := "http://" + host
	handler, err := New(st, host, fstest.MapFS{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	controller := &manualLaunchRecorder{}
	handler.SetLaunchController(controller)
	session := httptest.NewRequest(http.MethodPost, origin+"/api/session", nil)
	session.Header.Set("Origin", origin)
	session.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(launchURL(t, handler).Fragment, "t="))
	signedIn := httptest.NewRecorder()
	handler.ServeHTTP(signedIn, session)
	cookies := signedIn.Result().Cookies()
	if signedIn.Code != http.StatusOK || len(cookies) != 1 {
		t.Fatal("fixture authentication failed")
	}
	send := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookies[0])
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}
	input := store.DeliveryInput{ProjectID: project.ID, ChannelID: channel.ID, RequesterID: store.OperatorID,
		Folder: folder, Commit: "candidate", Title: "Ready", Milestone: 1, Total: 2,
		Launch: &store.LaunchSpec{Kind: "open", Path: "site/index.html"}, MergedCheckSkipped: true}
	if _, err := st.SaveDelivery(ctx, store.OperatorID, input); err != nil {
		t.Fatal(err)
	}
	snapshot := send(http.MethodGet, "/api/snapshot", "")
	if snapshot.Code != http.StatusOK || !strings.Contains(snapshot.Body.String(), `"launch":{"kind":"open","label":"Open project","mergedCheckSkipped":true}`) ||
		len(controller.targets) != 0 {
		t.Fatal("latest skipped-check launch preview missing or auto-launched")
	}
	command := fmt.Sprintf(`{"projectId":%q}`, project.ID)
	launch := send(http.MethodPost, "/api/launch", command)
	if launch.Code != http.StatusOK || len(controller.targets) != 1 ||
		controller.targets[0].Commit != input.Commit || !controller.targets[0].MergedCheckSkipped {
		t.Fatal("manual launch did not use latest explicit skipped-check receipt")
	}
	input.Commit, input.Milestone, input.MergedCheckSkipped, input.Launch = "newer", 2, false, nil
	if _, err := st.SaveDelivery(ctx, store.OperatorID, input); err != nil {
		t.Fatal(err)
	}
	launch = send(http.MethodPost, "/api/launch", command)
	if launch.Code != http.StatusNotFound || len(controller.targets) != 1 {
		t.Fatal("latest unknown check reused the previous launch")
	}
}
