package runtimeapi

import "reflect"

const SnapshotStaffingKind = "po_snapshot_staffing"
const ReassignSnapshotRowAction = "reassign_snapshot_row"

func SnapshotStaffingActionShape(a Action) bool {
	if a.Type != ReassignSnapshotRowAction || a.Project == "" || a.Title == "" || a.Body == "" || a.Task == "" || a.Recipient == "" {
		return false
	}
	if len(a.DependsOn) != 0 || len(a.ReferenceIDs) != 0 {
		return false
	}
	a.Type, a.Project, a.Title, a.Body, a.Task, a.Recipient = "", "", "", "", "", ""
	a.DependsOn, a.ReferenceIDs = nil, nil
	return reflect.DeepEqual(a, Action{})
}
