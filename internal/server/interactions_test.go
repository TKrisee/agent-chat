package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/TKrisee/agent-chat/internal/store"
)

func TestProjectInteractionHTTP(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "service.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	project, channel, err := database.CreateProject(t.Context(), store.OperatorID, store.ProjectInput{Name: "Project", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	const origin = "http://127.0.0.1:8412"
	handler, err := New(database, "127.0.0.1:8412", fstest.MapFS{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	var cookie *http.Cookie
	do := func(method, path, contentType string, body io.Reader, status int, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, origin+path, body)
		req.Header.Set("Origin", origin)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		if out.Code != status {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, out.Code, status, out.Body.String())
		}
		return out
	}
	post := func(path string, data any, status int) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		return do(http.MethodPost, path, "application/json", bytes.NewReader(raw), status, nil)
	}
	output := func(out *httptest.ResponseRecorder, key string, dst any) {
		t.Helper()
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(out.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(envelope[key], dst); err != nil {
			t.Fatal(err)
		}
	}
	post("/api/settings", map[string]any{"workerLimit": 2}, 401)
	token := strings.TrimPrefix(launchURL(t, handler).Fragment, "t=")
	session := do("POST", "/api/session", "", nil, 200, map[string]string{"Authorization": "Bearer " + token})
	cookie = session.Result().Cookies()[0]
	question, err := database.SaveQuestion(t.Context(), store.OperatorID, store.QuestionInput{
		ChannelID: channel.ID, RequesterID: store.OperatorID, ClientID: "ask-1", Question: "Choose an aisle?", Blocking: true,
		Options: []store.QuestionOption{{ID: "aisle", Label: "Group by aisle"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var item store.InboxItem
	output(post("/api/inbox", map[string]any{"id": question.ID}, 200), "item", &item)
	if item.Unread || item.Resolved {
		t.Fatalf("opening a question resolved it: %+v", item)
	}
	post("/api/answer", map[string]any{"messageId": question.ID, "clientId": "answer", "optionId": "wrong"}, 400)
	var answer store.Message
	output(post("/api/answer", map[string]any{"messageId": question.ID, "clientId": "answer", "optionId": "aisle"}, 200), "message", &answer)
	if answer.Action == nil || answer.Text != "Group by aisle" {
		t.Fatalf("answer was not queued: %+v", answer)
	}
	if _, err := database.ResolveQuestion(t.Context(), store.OperatorID, question.ID, answer.ID); err != nil {
		t.Fatal(err)
	}
	output(post("/api/inbox", map[string]any{"id": question.ID}, 200), "item", &item)
	if !item.Resolved {
		t.Fatal("consumed answer did not clear Inbox")
	}
	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	if err := form.WriteField("channelId", channel.ID); err != nil {
		t.Fatal(err)
	}
	file, err := form.CreateFormFile("file", "inventory.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(file, "item,aisle\napple,1\n"); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	var attachment store.Attachment
	output(do("POST", "/api/attachments", form.FormDataContentType(), &upload, 200, nil), "attachment", &attachment)
	if attachment.Kind != "csv" {
		t.Fatalf("incorrect attachment kind: %+v", attachment)
	}
	var message store.Message
	output(post("/api/send", store.SendInput{ClientID: "file", ChannelID: channel.ID, Text: "Inventory", AttachmentIDs: []string{attachment.ID}}, 200), "message", &message)
	if len(message.Attachments) != 1 {
		t.Fatal("attachment was not linked atomically")
	}
	post("/api/send", store.SendInput{ClientID: "reuse", ChannelID: channel.ID, AttachmentIDs: []string{attachment.ID}}, 404)
	if got := do("GET", attachment.URL, "", nil, 200, nil).Body.String(); got != "item,aisle\napple,1\n" {
		t.Fatalf("wrong attachment payload %q", got)
	}
	var hits []store.SearchHit
	output(do("GET", "/api/search?q=inventory.csv", "", nil, 200, nil), "hits", &hits)
	if len(hits) != 1 || hits[0].File != "inventory.csv" || hits[0].MessageID != message.ID {
		t.Fatalf("wrong file search hits: %+v", hits)
	}
	post("/api/pin", map[string]any{"messageId": message.ID, "on": true}, 200)
	var pins []store.Message
	output(do("GET", "/api/messages?channel="+channel.ID+"&pinned=1", "", nil, 200, nil), "messages", &pins)
	if len(pins) != 1 || !pins[0].Pinned {
		t.Fatalf("wrong pins: %+v", pins)
	}
	post("/api/react", map[string]any{"messageId": message.ID, "emoji": "👍", "on": true}, 200)
	output(post("/api/edit", map[string]any{"messageId": message.ID, "text": "Edited inventory"}, 200), "message", &message)
	if message.Edited == nil || len(message.Reactions) != 1 {
		t.Fatalf("edit/reaction not projected: %+v", message)
	}
	post("/api/read", map[string]any{"channelId": channel.ID, "seq": message.Seq}, 200)
	var unread store.Channel
	output(post("/api/unread", map[string]any{"messageId": message.ID}, 200), "channel", &unread)
	if unread.LastReadSeq != message.Seq-1 || unread.Unread != 1 {
		t.Fatalf("wrong unread cursor: %+v", unread)
	}
	post("/api/delete", map[string]any{"messageId": message.ID}, 200)
	do("GET", attachment.URL, "", nil, 404, nil)
	post("/api/settings", map[string]any{"storage": map[string]any{"freeGB": 100}}, 400)
	post("/api/settings", map[string]any{"workerLimit": 2, "projectsDir": "/private/tmp/synthetic-projects-choice"}, 200)
	post("/api/project", map[string]any{"projectId": project.ID, "modelOverrides": map[string]any{"worker": map[string]any{"provider": "claude", "model": "", "effort": "medium"}}}, 400)
	persisted, err := database.Snapshot(t.Context(), store.OperatorID)
	if err != nil || persisted.Settings.WorkerLimit != 2 || persisted.Settings.ProjectsDir != "/private/tmp/synthetic-projects-choice" {
		t.Fatalf("settings were not persisted: %+v %v", persisted.Settings, err)
	}
	handler.SetRuntimeView(func(context.Context) store.RuntimeView {
		return store.RuntimeView{Providers: []store.ProviderStatus{
			{Provider: "codex", Installed: true, Models: []store.ProviderModel{{ID: "gpt-6.1-terra", Efforts: []string{"low", "medium"}}, {ID: "catalog-default", IsDefault: true, Efforts: []string{"low", "medium", "high"}}}},
		}}
	})
	var configured store.Settings
	output(post("/api/settings", map[string]any{"profile": "budget", "profiles": map[string]any{
		"budget": map[string]any{"models": []string{"codex:gpt-6.1-terra"}, "leadEffort": "low", "leadModel": "codex:gpt-6.1-terra", "cheapModel": "codex:gpt-6.1-terra"},
	}}, 200), "settings", &configured)
	if configured.Profile != "budget" || configured.Profiles["budget"].CheapModel != "codex:gpt-6.1-terra" ||
		configured.Profiles["budget"].LeadModel != "codex:gpt-6.1-terra" || configured.Profiles["budget"].LeadModelAuto ||
		configured.Profiles["balanced"].LeadModel != "codex:catalog-default" || !configured.Profiles["balanced"].LeadModelAuto {
		t.Fatalf("missing effective profiles: %+v", configured.Profiles)
	}
	post("/api/settings", map[string]any{"profiles": map[string]any{"budget": map[string]any{"models": []string{"codex:invented"}}}}, 400)
	post("/api/settings", map[string]any{"profiles": map[string]any{"budget": map[string]any{"leadEffort": "xhigh"}}}, 400)
	output(post("/api/settings", map[string]any{"profiles": map[string]any{"budget": map[string]any{"cheapModel": nil}}}, 200), "settings", &configured)
	if configured.Profiles["budget"].CheapModel != "codex:gpt-6.1-terra" || !configured.Profiles["budget"].CheapModelAuto || configured.Profiles["budget"].LeadModelAuto || configured.Profiles["budget"].LeadEffort != "low" {
		t.Fatalf("partial patch lost prior fields: %+v", configured.Profiles)
	}
	post("/api/settings", map[string]any{"profiles": map[string]any{"budget": map[string]any{"leadModel": "codex:default"}}}, 400)
	if rejected := post("/api/settings", map[string]any{"profiles": map[string]any{"budget": map[string]any{"models": []string{"codex:default"}}}}, 400); !strings.Contains(rejected.Body.String(), "Switch the Lead model") {
		t.Fatal("missing lead-switch guidance")
	}
	output(post("/api/settings", map[string]any{"profiles": map[string]any{"budget": map[string]any{"leadModel": nil, "models": []string{"codex:default"}}}}, 200), "settings", &configured)
	budget := configured.Profiles["budget"]
	if budget.LeadModel != "codex:catalog-default" || !budget.LeadModelAuto || len(budget.Models) != 1 || budget.Models[0] != "codex:catalog-default" {
		t.Fatalf("explicit reset or provider default normalization failed: %+v", budget)
	}
	var workspace store.Project
	if project.UseHomeFolder {
		t.Fatal("home access enabled by default")
	}
	req := map[string]any{"projectId": project.ID, "useHomeFolder": true}
	output(post("/api/project", req, 200), "project", &workspace)
	if !workspace.UseHomeFolder {
		t.Fatal("operator workspace switch was not applied")
	}
	post("/api/project", map[string]any{"projectId": project.ID, "warmFolders": []any{}}, 400)
	saved, err := database.ProjectWorkspace(t.Context(), store.OperatorID, project.ID)
	if err != nil || !saved.UseHomeFolder {
		t.Fatalf("invalid update affected workspace: %+v %v", saved, err)
	}
	var access store.Project
	output(post("/api/project", map[string]any{"projectId": project.ID, "checksOutsideSandbox": true}, 200), "project", &access)
	if !access.ChecksOutsideSandbox || !access.UseHomeFolder {
		t.Fatal("outside check switch changed independent HOME approval")
	}
	output(post("/api/project", map[string]any{"projectId": project.ID, "useHomeFolder": false}, 200), "project", &access)
	if !access.ChecksOutsideSandbox || access.UseHomeFolder {
		t.Fatal("HOME switch changed independent outside check approval")
	}
	post("/api/project", map[string]any{"projectId": project.ID, "checksOutsideSandbox": "true"}, 400)
	output(post("/api/project", map[string]any{"projectId": project.ID, "checksOutsideSandbox": false}, 200), "project", &access)
	if access.ChecksOutsideSandbox {
		t.Fatal("outside checks remained enabled")
	}

	var changed store.Project
	output(post("/api/project", map[string]any{"projectId": project.ID, "profile": "all_in"}, 200), "project", &changed)
	if changed.Profile != "all_in" {
		t.Fatalf("project profile was not applied: %+v", changed)
	}
	changed = store.Project{}
	output(post("/api/project", map[string]any{"projectId": project.ID, "profile": nil}, 200), "project", &changed)
	if changed.Profile != "" {
		t.Fatalf("project profile did not clear: %+v", changed)
	}
	effective, err := database.ProjectProfile(t.Context(), store.OperatorID, project.ID)
	if err != nil || effective != "budget" {
		t.Fatalf("project did not inherit budget: %s %v", effective, err)
	}

	handler.SetStartPort(store.DefaultPort)
	var ports store.Settings
	output(do("GET", "/api/snapshot", "", nil, 200, nil), "settings", &ports)
	if ports.Port != store.DefaultPort || ports.ActivePort != 8412 || ports.StartPort != store.DefaultPort {
		t.Fatalf("default/actual port: %+v", ports)
	}
	post("/api/settings", map[string]any{"activePort": 49000}, 400)
	post("/api/settings", map[string]any{"startPort": 49000}, 400)
	for _, bad := range []any{1023, 65536, 1024.5, nil} {
		post("/api/settings", map[string]any{"port": bad}, 400)
	}
	output(post("/api/settings", map[string]any{"port": 49000}, 200), "settings", &ports)
	if ports.Port != 49000 || ports.ActivePort != 8412 || ports.StartPort != store.DefaultPort {
		t.Fatalf("preference changed actual listener: %+v", ports)
	}
	output(post("/api/settings", map[string]any{"workerLimit": 3}, 200), "settings", &ports)
	if ports.Port != 49000 || ports.ActivePort != 8412 || ports.StartPort != store.DefaultPort {
		t.Fatalf("unrelated save changed ports: %+v", ports)
	}
	stored, err := database.Settings(t.Context(), store.OperatorID)
	if err != nil || stored.Port != 49000 || stored.ActivePort != 0 || stored.StartPort != 0 {
		t.Fatalf("runtime port leaked to storage: %+v %v", stored, err)
	}

}
