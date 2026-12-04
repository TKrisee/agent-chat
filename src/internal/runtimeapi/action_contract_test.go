package runtimeapi

import (
	"os/exec"
	"strings"
	"testing"
)

func requireActionSchema(t *testing.T, c TurnActionContract, expression string) {
	t.Helper()
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Skip("jq is required to inspect the action schema")
	}
	cmd := exec.Command(jq, "-e", expression)
	cmd.Stdin = strings.NewReader(c.OutputSchema())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("schema: %v\n%s\n%s", err, out, c.OutputSchema())
	}
}

func testProductChoice() *ProductChoice {
	return &ProductChoice{Mode: "single", MinSelections: 1, MaxSelections: 1,
		Options: []ProductChoiceOption{{ID: "one", Label: "First option"}, {ID: "two", Label: "Second option"}}}
}

func TestActionContractAcceptedFeedback(t *testing.T) {
	req := Request{Role: "po", Kind: AcceptedReportFeedbackKind, ProjectID: "sample", Context: []Message{
		{ID: "accepted", Attachments: []AttachmentRef{{ID: "first"}, {ID: "second"}}},
		{ID: "historical", Attachments: []AttachmentRef{{ID: "older"}}},
	}}
	c, ok := NativeActionContract(req)
	if !ok {
		t.Fatal("missing accepted feedback contract")
	}
	requireActionSchema(t, c, `.properties as $p | $p.attachments.maxItems==0 and $p.actions.maxItems==1 and
   ($p.actions.items.properties | keys)==["body","product_choice","reference_ids","title","type"] and
   $p.actions.items.properties.reference_ids.items.enum==["first","second"]`)
	a := Action{Type: RequestProductChoiceAction, Title: "Choose a direction", Body: "Choose one option.", ReferenceIDs: []string{"first"}, ProductChoice: testProductChoice()}
	result := Result{Text: "The old answer did not choose between these options.", Actions: []Action{a}}
	normalized, ok := c.Normalize(a)
	if !ok || normalized.Project != req.ProjectID || !c.ValidateResult(result) {
		t.Fatalf("valid choice did not normalize: %+v", normalized)
	}
	a.Project = req.ProjectID
	if _, ok = c.Normalize(a); !ok {
		t.Fatal("matching explicit project changed compatibility")
	}
	for _, bad := range []Action{
		{Type: a.Type, Project: "different", Title: a.Title, Body: a.Body, ProductChoice: a.ProductChoice, ReferenceIDs: a.ReferenceIDs},
		{Type: a.Type, Title: a.Title, Body: a.Body, ProductChoice: a.ProductChoice, ReferenceIDs: []string{"older"}},
		{Type: a.Type, Title: a.Title, Body: a.Body, ProductChoice: a.ProductChoice, ReferenceIDs: []string{"first", "first"}},
		{Type: a.Type, Title: a.Title, Body: a.Body, ProductChoice: a.ProductChoice, ReferenceIDs: a.ReferenceIDs, Recipient: "operator"},
	} {
		if _, ok = c.Normalize(bad); ok {
			t.Fatalf("accepted out-of-contract action %+v", bad)
		}
	}
	a.ProductChoice.SelectedIDs = []string{"one"}
	if _, ok = c.Normalize(a); ok {
		t.Fatal("a proposer preselected an option")
	}
	req.ActionOffersPinned, req.ActionReferenceIDs = true, []string{"second", "older", "unoffered"}
	pinned, _ := NativeActionContract(req)
	requireActionSchema(t, pinned, `.properties.actions.items.properties.reference_ids.items.enum==["second"]`)
	req.Kind = AcceptedReportFeedbackAnswerKind
	ack, _ := NativeActionContract(req)
	if ack.ValidateResult(result) || !ack.ValidateResult(Result{Text: "The operator chose the second option."}) {
		t.Fatal("feedback acknowledgment did not remain text-only")
	}
	req.Kind, req.Role = AcceptedReportFeedbackKind, "root"
	foreign, _ := NativeActionContract(req)
	if len(foreign.ActionTypes()) != 0 {
		t.Fatal("offered a project-owner action to Root")
	}
}

func TestActionContractIsolatedIntakeUsesPinnedOffers(t *testing.T) {
	req := Request{Role: "po", Kind: "assignment", ProjectID: "sample", TaskID: "approved", IsolatedOperatorIntake: true, IsolatedDirectAssignment: true,
		LocalCandidateIssueKeys: []string{"row1", "row2", "conflict"}, LocalCandidateReportIDs: []string{"report"},
		ActionOffersPinned: true, ActionPlanKeys: []string{"row1", "row2", "invented"}, ActionReferenceIDs: []string{"file1"},
		Context: []Message{{ID: "assignment"}, {ID: "operator"}, {ID: "fence"}, {ID: "worker1", Sender: "service", Role: "system"}, {ID: "worker2", Sender: "service", Role: "system"}},
	}
	c, ok := NativeActionContract(req)
	if !ok {
		t.Fatal("missing isolated intake contract")
	}
	requireActionSchema(t, c, `.properties.actions | .maxItems==2 and (.items.properties | keys)==["depends_on","plan_key","recipient","reference_ids","type"] and
   .items.properties.recipient.enum==["worker1","worker2"] and .items.properties.plan_key.enum==["row1","row2"] and
   .items.properties.reference_ids.items.enum==["file1"]`)
	first := Action{Type: "queue_work_item", Recipient: "worker1", PlanKey: "row1", ReferenceIDs: []string{"file1"}}
	second := Action{Type: "queue_work_item", Recipient: "worker2", PlanKey: "row2", DependsOn: []string{"row1"}}
	normalized, ok := c.Normalize(first)
	if !ok || normalized.Project != req.ProjectID || !c.ValidateResult(Result{Actions: []Action{first, second}}) {
		t.Fatalf("valid rows did not normalize: %+v", normalized)
	}
	for _, bad := range []Action{
		{Type: first.Type, Recipient: "fence", PlanKey: "row1"},
		{Type: first.Type, Recipient: first.Recipient, PlanKey: "conflict"},
		{Type: first.Type, Recipient: first.Recipient, PlanKey: "invented"},
		{Type: first.Type, Recipient: first.Recipient, PlanKey: "row1", Project: "different"},
		{Type: first.Type, Recipient: first.Recipient, PlanKey: "row1", ReferenceIDs: []string{"outside"}},
		{Type: first.Type, Recipient: first.Recipient, PlanKey: "row1", Body: "I added work"},
	} {
		if _, ok = c.Normalize(bad); ok {
			t.Fatalf("accepted out-of-contract action %+v", bad)
		}
	}
	if c.ValidateResult(Result{Actions: []Action{second, first}}) || c.ValidateResult(Result{Actions: []Action{first, first}}) {
		t.Fatal("accepted incorrect prerequisite order or duplicate row")
	}
	req.ActionPlanKeys = nil
	noRows, _ := NativeActionContract(req)
	if len(noRows.ActionTypes()) != 0 {
		t.Fatal("reoffered unavailable rows")
	}
	req.LocalCandidateIssueKeys = nil
	single, _ := NativeActionContract(req)
	if !single.ValidateResult(Result{Actions: []Action{{Type: first.Type, Recipient: first.Recipient, ReferenceIDs: []string{"file1"}}}}) ||
		single.ValidateResult(Result{Actions: []Action{{Type: first.Type, Recipient: first.Recipient}}}) {
		t.Fatal("single intake must select an exact reference when required")
	}
}

func TestActionContractUsesSavedScopeWithoutEchoingIt(t *testing.T) {
	req := Request{Role: "po", Kind: PlanRowAnswerKind, TaskID: "parent", ProjectID: "sample"}
	answer, _ := NativeActionContract(req)
	if len(answer.ActionTypes()) != 0 {
		t.Fatal("offered work without an approving answer")
	}
	req.PlanRowAnswerAuthorized = true
	answer, _ = NativeActionContract(req)
	requireActionSchema(t, answer, `.properties.actions.items.properties | keys == ["type"]`)
	normalized, ok := answer.Normalize(Action{Type: "queue_work_item"})
	if !ok || normalized.Project != "sample" || normalized.Recipient != "" || normalized.Task != "" {
		t.Fatalf("saved row did not normalize: %+v", normalized)
	}
	req = Request{Role: "root", Kind: "operator_message", ProjectID: "sample", LocalCandidateIntake: true}
	root, _ := NativeActionContract(req)
	requireActionSchema(t, root, `.properties.actions.items.properties | keys == ["title","type"]`)
	if !root.ValidateResult(Result{Actions: []Action{{Type: "delegate", Title: "Assign reviewed work"}}}) {
		t.Fatal("root intake could not delegate its already saved brief")
	}
	if _, ok := NativeActionContract(Request{Role: "po", Kind: "review", ProjectID: "sample"}); ok {
		t.Fatal("ordinary review was narrowed without an exact scope")
	}
}
