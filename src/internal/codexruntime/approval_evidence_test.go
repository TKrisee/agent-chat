package codexruntime

import (
	"agentchat/src/internal/runtimeapi"
	"testing"
)

func TestApprovalInputUsesCanonicalMetadata(t *testing.T) {
	req := runtimeapi.Request{Role: "po", Context: []runtimeapi.Message{{Attachments: []runtimeapi.AttachmentRef{{ID: "id", Path: "/managed/id", Name: "Actual name", MediaType: "image/png"}}}}}
	got, ok := approvalInput(req, "/managed/id", "image/png")
	if !ok || got.Name != "Actual name" {
		t.Fatalf("canonical: %+v %v", got, ok)
	}
	if _, ok = approvalInput(req, "/managed/other", "image/png"); ok {
		t.Fatal("unknown path")
	}
	if _, ok = approvalInput(req, "/managed/id", "image/jpeg"); ok {
		t.Fatal("wrong MIME")
	}
	req.Role = "worker"
	if _, ok = approvalInput(req, "/managed/id", "image/png"); ok {
		t.Fatal("worker accepted")
	}
}
