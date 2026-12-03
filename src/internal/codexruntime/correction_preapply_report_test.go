package codexruntime

import (
	"testing"
)

func TestCorrectionPreapplyReportIsTextOnly(t *testing.T) {
	_, req, _ := setup(t)
	req.AgentID, req.Role, req.Kind = "root", "root", "task_blocked"
	req.ProjectID, req.TaskID = "project", "parent"
	req.CorrectionPreapplyReport = true
	req.Context = nil
	req.Instructions = "Return only the pinned facts."
	if err := validate(req); err != nil {
		t.Fatal(err)
	}
	req.TaskID = ""
	if err := validate(req); err != nil {
		t.Fatalf("taskless correction assessment: %v", err)
	}
	schemaCheck(t, newJobSchema(req), `.properties.actions.maxItems == 0 and .properties.attachments.maxItems == 0`)
	if got := prompt(req); got != req.Instructions+"\n\n"+rootOperatorLanguage {
		t.Fatalf("unexpected report prompt %q", got)
	}
	if got, err := readRaw(t, req, `{"text":"Assessment.","actions":[],"attachments":[]}`); err != nil || got.Text != "Assessment." {
		t.Fatalf("report result=%+v err=%v", got, err)
	}
	for _, disallowed := range []string{
		`{"text":"Assessment.","actions":[{"type":"request_approval","project":"project","title":"Question","body":"Review this?","recipient":"","task":"","reply_to":"","depends_on":[]}],"attachments":[]}`,
		`{"text":"Assessment.","actions":[],"attachments":[{"path":"file.txt","name":"file.txt","media_type":"text/plain"}]}`,
	} {
		if _, err := readRaw(t, req, disallowed); err == nil {
			t.Fatal("out-of-scope correction report accepted")
		}
	}
	req.CorrectionPreapplyReport = false
	schemaCheck(t, newJobSchema(req), `.properties.actions.maxItems == 1`)
}
