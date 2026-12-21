package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestConsultCardRoundTripsFlatBesideOtherCards(t *testing.T) {
	ctx := context.Background()
	database := filepath.Join(t.TempDir(), "consult.sqlite3")
	st := openStore(t, database)
	defer func() { _ = st.Close() }()
	card := &ConsultCard{Kind: "review", Asker: ConsultParty{Name: "Lead", Provider: "codex"}, About: &ConsultPart{PartID: "p1", PartTitle: "Refunds"},
		Answerer: &ConsultModel{Provider: "claude", Model: "sonnet"}, Question: "Can a retry double-refund?", Answer: "No.", Status: "answered",
		Finding: "none_found", Snapshot: &ConsultSnapshot{Revision: "abc1234", PendingEdits: true}}
	sent, err := st.SendAppMessage(ctx, OperatorID, AppMessageInput{ChannelID: ShopID, Text: "Cross-model review of Refunds.", Consult: card})
	if err != nil {
		t.Fatal(err)
	}
	if sent.Kind != "consult" {
		t.Fatalf("kind %q", sent.Kind)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st = openStore(t, database)
	messages, err := st.Messages(ctx, OperatorID, ShopID, 0, 10)
	if err != nil || len(messages) != 1 || messages[0].Card == nil || messages[0].Card.Consult == nil {
		t.Fatalf("consult card did not survive: %+v %v", messages, err)
	}
	got := messages[0].Card.Consult
	if got.Question != card.Question || got.Kind != "review" || got.Snapshot == nil || !got.Snapshot.PendingEdits || got.About.PartTitle != "Refunds" {
		t.Fatalf("consult fields lost: %+v", got)
	}
	raw, err := json.Marshal(messages[0].Card)
	if err != nil || !strings.Contains(string(raw), `"type":"consult"`) || !strings.Contains(string(raw), `"question":"Can a retry double-refund?"`) {
		t.Fatalf("consult card is not flat: %s %v", raw, err)
	}
	question := MessageCard{Type: "question", QuestionCard: &QuestionCard{Question: "Which address?", Assumption: "a", Continuing: "b"}}
	raw, err = json.Marshal(&question)
	var back MessageCard
	if err != nil || json.Unmarshal(raw, &back) != nil || back.QuestionCard == nil || back.QuestionCard.Question != "Which address?" {
		t.Fatalf("question cards changed: %s %+v %v", raw, back, err)
	}
}
