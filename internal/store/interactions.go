package store

import (
	"context"
	"database/sql"
)

type messageInteraction struct {
	Skill          string
	TargetMemberID string
	Action         *ProjectAction
	Collection     []Attachment `json:",omitempty"`
	Folder         string       `json:",omitempty"`
}

func validateRouting(ctx context.Context, tx *sql.Tx, channel Channel, input SendInput) error {
	if input.TargetMemberID == "" && input.Action == nil {
		return nil
	}
	if channel.Kind != "project" && !(channel.Kind == "shop" && input.Action != nil && input.Action.Kind == "answer") {
		return ErrInvalid
	}
	if input.TargetMemberID != "" {
		if _, err := projectMember(ctx, tx, channel.ProjectID, input.TargetMemberID); err != nil {
			return err
		}
	}
	if input.Action == nil {
		return nil
	}
	if input.TargetMemberID != "" {
		return ErrInvalid
	}
	switch input.Action.Kind {
	case "answer":
		return validateQuestionAnswer(ctx, tx, channel.ID, input)
	case "remove":
		if channel.Kind == "project" && channel.ProjectID == input.Action.SourceMessageID && input.Action.OptionID == "" {
			return nil
		}
	case "pause", "resume", "stop":
		if input.Action.SourceMessageID == "" && input.Action.OptionID == "" {
			return nil
		}
	}
	return ErrInvalid
}

func projectMember(ctx context.Context, q querier, projectID, memberID string) (Member, error) {
	return readRecord[Member](q.QueryRowContext(ctx,
		"SELECT data FROM project_members WHERE id=? AND project_id=?", memberID, projectID))
}
