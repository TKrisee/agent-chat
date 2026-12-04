package codexruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agentchat/src/internal/runtimeapi"
)

// Opt-in release check. Both requests are synthetic, use a temporary native
// journal and cannot apply a service action or see a real project.
func TestPinnedActionProviderSmoke(t *testing.T) {
	binary := os.Getenv("AGENT_CHAT_PINNED_CODEX")
	if binary == "" || os.Getenv("AGENT_CHAT_ACTION_PROVIDER_SMOKE") != "1" {
		t.Skip("explicit pinned-provider smoke not requested")
	}
	if !filepath.IsAbs(binary) {
		t.Fatal("AGENT_CHAT_PINNED_CODEX must be an absolute path")
	}
	version, err := exec.Command(binary, "--version").Output()
	if err != nil || strings.TrimSpace(string(version)) != "codex-cli 0.173.0" {
		t.Fatalf("incorrect native CLI binary: %q, %v", version, err)
	}
	for _, name := range []string{"accepted-feedback", "supplemental-assignment"} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			ws := filepath.Join(base, "empty")
			if err := os.Mkdir(ws, 0700); err != nil {
				t.Fatal(err)
			}
			runner, err := New(Config{StateDir: filepath.Join(base, "journal"), CodexPath: binary, MaxDuration: 75 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			req := runtimeapi.Request{ID: name, AgentID: "synthetic-owner", Role: "po", ProjectID: "synthetic-project", Workspace: ws, Model: "gpt-6.2-sol", Effort: "high"}
			const first = "aaaaaaaa-1111-4111-8111-111111111111"
			const second = "bbbbbbbb-2222-4222-8222-222222222222"
			const bad = "bbbbbbbb-2222-4222-8111-111111111111"
			if name == "accepted-feedback" {
				req.Kind = runtimeapi.AcceptedReportFeedbackKind
				req.Instructions = "This synthetic accepted report needs an informational single-choice question for Red or Blue. Cite both offered current image IDs, exactly. Historical references are context only. Return a short private explanation."
				inline := "Historical text reference. Never cite it in the new question."
				refs := []runtimeapi.AttachmentRef{}
				for i, id := range []string{first, second} {
					name := []string{"Red.png", "Blue.png"}[i]
					path := filepath.Join(base, name)
					img := image.NewRGBA(image.Rect(0, 0, 64, 64))
					colors := []color.RGBA{{R: 255, A: 255}, {B: 255, A: 255}}
					draw.Draw(img, img.Bounds(), image.NewUniform(colors[i]), image.Point{}, draw.Src)
					var data bytes.Buffer
					if err := png.Encode(&data, img); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, data.Bytes(), 0600); err != nil {
						t.Fatal(err)
					}
					refs = append(refs, runtimeapi.AttachmentRef{ID: id, Name: name, MediaType: "image/png", Path: path})
				}
				req.Context = []runtimeapi.Message{
					{ID: "new-report", Sender: "synthetic-owner", Role: "po", Text: "Two current alternatives.", Attachments: refs},
					{ID: "historical-report", Sender: "service", Role: "system", Text: "Historical earlier question.", Attachments: []runtimeapi.AttachmentRef{{ID: bad, Name: "Historical.txt", MediaType: "text/plain", InlineText: &runtimeapi.AttachmentText{Text: inline, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(inline)))}}}},
				}
			} else {
				req.Kind, req.TaskID = "assignment", "synthetic-task"
				req.Instructions = "Assign both approved independent synthetic rows. Assign row-red to worker-red and row-blue to worker-blue. No dependencies or files are required."
				req.IsolatedOperatorIntake, req.IsolatedDirectAssignment, req.ActionOffersPinned = true, true, true
				req.LocalCandidateIssueKeys = []string{"row-red", "row-blue"}
				req.ActionPlanKeys = slices.Clone(req.LocalCandidateIssueKeys)
				req.Context = []runtimeapi.Message{
					{ID: "assignment", Sender: "root", Role: "root", Text: "Coordinate two fixture rows."},
					{ID: "intake", Sender: "operator", Role: "operator", Text: "Approve both independent fixture rows."},
					{ID: "notice", Sender: "service", Role: "system", Text: "Keep earlier checkout fenced."},
					{ID: "worker-red", Sender: "service", Role: "system", Text: "Red worker"},
					{ID: "worker-blue", Sender: "service", Role: "system", Text: "Blue worker"},
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			result, err := runner.Execute(ctx, req)
			if err != nil {
				diagnostic, _ := runner.Diagnostic(req)
				t.Fatalf("provider turn: %v; retained diagnostic: %s", err, diagnostic)
			}
			catalog, ok := runtimeapi.NativeActionContract(req)
			if !ok || !catalog.ValidateResult(result) {
				t.Fatal("returned result violates the current action catalog")
			}
			if name == "accepted-feedback" {
				if len(result.Actions) != 1 || result.Actions[0].Project != req.ProjectID || !slices.Contains(result.Actions[0].ReferenceIDs, first) || !slices.Contains(result.Actions[0].ReferenceIDs, second) || slices.Contains(result.Actions[0].ReferenceIDs, bad) {
					t.Fatalf("wrong feedback action scope or references")
				}
				return
			}
			if len(result.Actions) != 2 {
				t.Fatalf("expected two exact row assignments, got %d", len(result.Actions))
			}
			for _, action := range result.Actions {
				if action.Project != req.ProjectID || action.Recipient != strings.Replace(action.PlanKey, "row-", "worker-", 1) {
					t.Fatal("wrong supplemental assignment binding")
				}
			}
		})
	}
}
