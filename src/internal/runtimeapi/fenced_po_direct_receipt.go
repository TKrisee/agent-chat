package runtimeapi

import (
	"slices"
	"strings"
)

const FencedPODirectReceiptKind = "po_direct_receipt"
const FencedPODirectReceiptLinkAction = "link_direct_receipt"

type FencedPODirectReceiptTask struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type FencedPODirectReceiptIssue struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Revision string `json:"revision"`
}

func FencedPODirectReceiptValid(req Request) bool {
	if !req.FencedPODirectReceipt || req.Kind != FencedPODirectReceiptKind || req.Role != "po" ||
		req.AgentID == "" || req.ProjectID == "" || req.TaskID != "" || req.Scratch != "" || req.Provider != "" ||
		req.ProviderID != "" || req.ProviderPort != 0 || req.StandingSource != nil || req.RetainedCheckoutWork ||
		req.LocalCandidateWork || req.LocalCandidateIntake || req.FencedPOEvidence || req.IndependentReviewIsolation ||
		req.IndependentPOContinuationIsolation || req.BacklogPlan != nil || len(req.Context) != 1 ||
		len(req.FencedPODirectReceiptTasks) > 12 || len(req.FencedPODirectReceiptIssues) > 24 ||
		(len(req.FencedPODirectReceiptIssues) != 0 && len(req.FencedPODirectReceiptTasks) == 0) {
		return false
	}
	message := req.Context[0]
	if message.ID == "" || message.Sender != "operator" || message.Role != "operator" ||
		strings.TrimSpace(message.Text) == "" || message.GroupRecipient != "" || len(message.Attachments) != 0 {
		return false
	}
	var tasks []string
	for _, task := range req.FencedPODirectReceiptTasks {
		if strings.TrimSpace(task.ID) == "" || strings.TrimSpace(task.Title) == "" || slices.Contains(tasks, task.ID) {
			return false
		}
		tasks = append(tasks, task.ID)
	}
	var issues []string
	for _, issue := range req.FencedPODirectReceiptIssues {
		if strings.TrimSpace(issue.ID) == "" || strings.TrimSpace(issue.Title) == "" ||
			strings.TrimSpace(issue.Revision) == "" || slices.Contains(issues, issue.ID) {
			return false
		}
		issues = append(issues, issue.ID)
	}
	return true
}
