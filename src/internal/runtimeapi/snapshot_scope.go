package runtimeapi

import (
	"reflect"
	"strings"
)

const FulfillSnapshotScopeAction = "fulfill_snapshot_scope"

func SnapshotEvidenceKind(kind string) bool {
	return kind == "implementation" || kind == "validation"
}

func SnapshotFulfillmentAllowed(req Request) bool {
	return SnapshotTransferAllowed(req) && req.InitialProjectPlan && req.ParentPlanning
}

func SnapshotFulfillmentShape(action Action) bool {
	if action.Type != FulfillSnapshotScopeAction || action.Project == "" || action.Task == "" ||
		action.SavedSnapshotID == "" || action.SavedSnapshotRevision == "" ||
		len(action.SavedSnapshotIdentity) != 64 || len(action.SavedSnapshotCriteria) != 64 ||
		strings.TrimSpace(action.Body) == "" || len(action.Body) > 16*1024 ||
		len(action.DependsOn) != 2 || action.DependsOn[0] == "" || action.DependsOn[1] == "" ||
		action.DependsOn[0] == action.DependsOn[1] || len(action.ReferenceIDs) != 0 {
		return false
	}
	action.Type, action.Project, action.Task, action.Body = "", "", "", ""
	action.SavedSnapshotID, action.SavedSnapshotRevision = "", ""
	action.SavedSnapshotIdentity, action.SavedSnapshotCriteria = "", ""
	action.DependsOn, action.ReferenceIDs = nil, nil
	return reflect.DeepEqual(action, Action{})
}
