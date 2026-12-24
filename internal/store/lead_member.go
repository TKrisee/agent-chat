package store

func idleLead(projectID string) Member {
	return Member{ID: "lead:" + projectID, ProjectID: projectID, Name: "Lead", Kind: "lead", State: "idle"}
}
