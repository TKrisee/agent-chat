package runtimeapi

// RootExistingTaskOffer is an app-verified continuation candidate. Confirmed
// identifies an explicit authenticated continuation control, not a title hit.
type RootExistingTaskOffer struct {
	TaskID    string `json:"task_id"`
	ProjectID string `json:"project_id"`
	Title     string `json:"title"`
	Confirmed bool   `json:"confirmed,omitempty"`
}
