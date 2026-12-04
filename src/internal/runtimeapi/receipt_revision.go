package runtimeapi

import (
	"reflect"
	"strings"
)

// ReceiptRevisionOffer pins the original worker and saved issue. The service
// establishes the binding before offering the action and rechecks it on apply.
type ReceiptRevisionOffer struct {
	ReceiptID string `json:"receipt_id"`
	WorkerID  string `json:"worker_id"`
	IssueID   string `json:"issue_id"`
}

const RequestReceiptRevisionAction = "request_receipt_revision"

const ReceiptRevisionBodyLimit = 4096

func ReceiptRevisionActionValid(action Action, project string) bool {
	if action.Type != RequestReceiptRevisionAction || project == "" || action.Project != project ||
		strings.TrimSpace(action.Body) == "" || len(action.Body) > ReceiptRevisionBodyLimit ||
		len(action.ReceiptRevisionExpectedResult) > ReceiptRevisionBodyLimit ||
		len(action.ReceiptRevisionObserved) > ReceiptRevisionBodyLimit || len(action.ReceiptRevisionRequired) > ReceiptRevisionBodyLimit ||
		len(action.ReferenceIDs) != 0 || len(action.DependsOn) != 0 {
		return false
	}
	action.Type, action.Project, action.Body, action.ReceiptRevisionExpectedResult = "", "", "", ""
	action.ReceiptRevisionObserved, action.ReceiptRevisionRequired = "", ""
	action.ReferenceIDs, action.DependsOn = nil, nil
	return reflect.DeepEqual(action, Action{})
}
