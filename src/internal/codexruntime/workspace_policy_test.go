package codexruntime

import (
	"strings"
	"testing"

	"agentchat/src/internal/runtimeapi"
)

func TestTaskWorkspacePolicyAppliesToPOAndWorker(t *testing.T) {
	for role, required := range map[string][]string{
		"po":     {"is read-only", "Delegate all project deliverable creation", "registered worker"},
		"worker": {"not an instruction to copy the project", "same owner, repository and work lane", "keep concurrent work isolated", "Preserve unmerged, dirty, uncertain and evidence-bearing work", "Clean only scratch explicitly designated disposable"},
	} {
		t.Run(role, func(t *testing.T) {
			text := prompt(runtimeapi.Request{Role: role, Kind: "work", ProjectID: "project", TaskID: "task"})
			for _, phrase := range required {
				if !strings.Contains(text, phrase) {
					t.Errorf("missing workspace policy %q", phrase)
				}
			}
		})
	}
}
