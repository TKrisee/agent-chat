package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

func IsStatusSkill(message Message) bool {
	return IsSeedSkill(message, "status")
}

func IsSeedSkill(message Message, name string) bool {
	return message.Skill == name && message.SkillID == SeedSkillID(name)
}

func SeedSkillID(name string) string {
	id := sha256.Sum256([]byte("seed\x00" + name))
	return hex.EncodeToString(id[:])
}

type StatusPartEvidence struct {
	ID, Title, State, Check string
}

type ProjectStatusEvidence struct {
	State, LatestDelivery string
	Parts                 []StatusPartEvidence
	Worker                *Member
}

// ReadProjectStatus selects current projected parts and authoritative receipts,
// independent of chat pagination. It returns no command or transcript text.
func (s *Store) ReadProjectStatus(ctx context.Context, principal, projectID string, milestone int, target string) (ProjectStatusEvidence, error) {
	var out ProjectStatusEvidence
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	project, _, err := lookupProjectChannel(ctx, tx, principal, projectID)
	if err != nil {
		return out, err
	}
	out.State = project.Status
	partID := ""
	if target != "" {
		member, err := projectMember(ctx, tx, projectID, target)
		if errors.Is(err, ErrNotFound) || (err == nil && (member.Kind != "worker" || member.State == "offline")) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		out.Worker = &member
		partID = strings.TrimPrefix(target, "worker:")
	}
	parts, err := readRecords[Part](ctx, tx, `SELECT data FROM project_parts
WHERE project_id=? AND milestone=? AND (?='' OR id=?) ORDER BY rowid`, projectID, milestone, partID, partID)
	if err != nil {
		return out, err
	}
	for _, part := range parts {
		item := StatusPartEvidence{ID: part.ID, Title: part.Title, State: part.Status}
		card, err := latestStatusCard(ctx, tx, `SELECT m.card FROM part_checks c JOIN messages m ON m.id=c.message_id
WHERE c.part_id=? ORDER BY m.seq DESC LIMIT 1`, part.ID)
		if err != nil {
			return out, err
		}
		if card.PartCheckCard != nil {
			item.Check = "failed"
			if card.PartCheckCard.Passed {
				item.Check = "passed"
			}
		}
		out.Parts = append(out.Parts, item)
	}
	card, err := latestStatusCard(ctx, tx, `SELECT m.card FROM deliveries d JOIN messages m ON m.id=d.message_id
WHERE d.project_id=? ORDER BY m.seq DESC LIMIT 1`, projectID)
	if err != nil {
		return out, err
	}
	if card.DeliveryCard != nil {
		out.LatestDelivery = card.DeliveryCard.Title
		if out.LatestDelivery == "" && card.DeliveryCard.Milestone > 0 {
			index := card.DeliveryCard.Milestone
			item, err := readRecord[Milestone](tx.QueryRowContext(ctx,
				"SELECT data FROM project_milestones WHERE project_id=? AND id=?", projectID, milestoneID(projectID, index)))
			if err != nil && !errors.Is(err, ErrNotFound) {
				return out, err
			}
			out.LatestDelivery = item.Title
			if out.LatestDelivery == "" {
				out.LatestDelivery = fmt.Sprintf("Milestone %d delivered", index)
			}
		}
	}
	return out, tx.Commit()
}

func latestStatusCard(ctx context.Context, tx *sql.Tx, query, id string) (MessageCard, error) {
	var card MessageCard
	var raw []byte
	err := tx.QueryRowContext(ctx, query, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return card, nil
	}
	if err != nil {
		return card, err
	}
	err = json.Unmarshal(raw, &card)
	return card, err
}
