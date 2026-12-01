package codexruntime

import (
	"agentchat/src/internal/runtimeapi"
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestTechnicalHoldNativeContract(t *testing.T) {
	req := runtimeapi.Request{Role: "po", Kind: "assignment", ProjectID: "project", TaskID: "task", TechnicalHoldSelection: true}
	check := exec.Command("jq", "-e", `.properties.actions.items.properties.technical_hold.type == "boolean" and (.properties.actions.items.required | index("technical_hold") != null)`)
	check.Stdin = strings.NewReader(newJobSchema(req))
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("selection schema %s: %v", out, err)
	}
	legacy := req
	legacy.TechnicalHoldSelection = false
	if strings.Contains(newJobSchema(legacy), "technical_hold") {
		t.Fatal("legacy schema changed")
	}
	if fingerprint(req) == fingerprint(legacy) {
		t.Fatal("capability not fingerprinted")
	}
	r := &Runner{cfg: Config{JQPath: "jq", MaxOutputBytes: 1 << 20}}
	dir := t.TempDir()
	writeRoutingResult(t, dir, []map[string]any{{"type": "hold_task", "project": "project", "title": "", "body": "waiting", "recipient": "", "task": "", "reply_to": "", "depends_on": []string{}, "technical_hold": true}})
	got, err := r.readResult(context.Background(), dir, req)
	if err != nil || len(got.Actions) != 1 || !got.Actions[0].TechnicalHold {
		t.Fatalf("technical hold %v %+v", err, got.Actions)
	}
	if _, err = r.readResult(context.Background(), dir, legacy); err == nil {
		t.Fatal("unoffered classification accepted")
	}
	progress := map[string]any{"type": "report_progress", "project": "project", "title": "", "body": "Progress.", "recipient": "", "task": "", "reply_to": "", "depends_on": []string{}, "technical_hold": true}
	writeRoutingResult(t, dir, []map[string]any{progress})
	got, err = r.readResult(context.Background(), dir, req)
	if err != nil || len(got.Actions) != 1 || got.Actions[0].TechnicalHold {
		t.Fatalf("stray offered boolean not neutralized: %v %+v", err, got.Actions)
	}
	if _, err = r.readResult(context.Background(), dir, legacy); err == nil {
		t.Fatal("unoffered stray boolean accepted")
	}
	req.Kind = "po_hold_investigation"
	req.TechnicalHoldSelection = false
	req.AllowTechnicalHoldResolution = true
	check = exec.Command("jq", "-e", `.properties.actions.maxItems == 1 and .properties.actions.items.properties.type.enum == ["resolve_hold"] and .properties.attachments.maxItems == 0`)
	check.Stdin = strings.NewReader(newJobSchema(req))
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("resolution schema %s: %v", out, err)
	}
	writeRoutingResult(t, dir, []map[string]any{{"type": "resolve_hold", "project": "project", "title": "", "body": "Evidence verifies the blocker is gone.", "recipient": "", "task": "task", "reply_to": "", "depends_on": []string{}}})
	if _, err = r.readResult(context.Background(), dir, req); err != nil {
		t.Fatalf("valid resolution: %v", err)
	}
	bad := map[string]any{"type": "resolve_hold", "project": "project", "title": "", "body": "Evidence verifies the blocker is gone.", "recipient": "", "task": "foreign", "reply_to": "", "depends_on": []string{}}
	writeRoutingResult(t, dir, []map[string]any{bad})
	if _, err = r.readResult(context.Background(), dir, req); err == nil {
		t.Fatal("foreign task accepted")
	}
	bad["task"] = "task"
	writeRoutingResult(t, dir, []map[string]any{bad, bad})
	if _, err = r.readResult(context.Background(), dir, req); err == nil {
		t.Fatal("multiple resolutions accepted")
	}
	writeRoutingResult(t, dir, []map[string]any{})
	if _, err = r.readResult(context.Background(), dir, req); err != nil {
		t.Fatalf("text-only assessment rejected: %v", err)
	}
	writeRoutingResult(t, dir, []map[string]any{bad})
	req.AllowTechnicalHoldResolution = false
	if _, err = r.readResult(context.Background(), dir, req); err == nil {
		t.Fatal("legacy investigation widened")
	}
}
