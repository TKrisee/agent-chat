package runtimeapi

import (
	"reflect"
	"strings"
)

// RequestReceiptEvidenceAction asks the original worker for clarification of
// an exact receipt file. The question and response confer no work authority.
const RequestReceiptEvidenceAction = "request_receipt_evidence"

func ReceiptEvidenceActionValid(action Action, project string) bool {
	if action.Type != RequestReceiptEvidenceAction || project == "" || action.Project != project ||
		!ReceiptEvidenceFactAllowed(action.Body) ||
		strings.TrimSpace(action.ReplyTo) == "" || len(action.ReferenceIDs) != 1 ||
		strings.TrimSpace(action.ReferenceIDs[0]) == "" || len(action.DependsOn) != 0 {
		return false
	}
	action.Type, action.Project, action.Body, action.ReplyTo = "", "", "", ""
	action.ReferenceIDs, action.DependsOn = nil, nil
	return reflect.DeepEqual(action, Action{})
}

const ReceiptEvidenceReplyKind = "worker_receipt_evidence_reply"

// File facts are deliberately limited to values the app verifies directly
// from the exact stored original, without inspecting its domain content.
func ReceiptEvidenceFactAllowed(fact string) bool {
	switch fact {
	case "identity", "name", "size", "sha256":
		return true
	default:
		return false
	}
}
