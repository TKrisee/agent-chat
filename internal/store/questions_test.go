package store

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestShopFolderPickerAcceptsPathOrProjectName(t *testing.T) {
	ctx := t.Context()
	s := newStore(t)
	input := QuestionInput{ChannelID: ShopID, Question: "Which project?", Blocking: true}
	input.ClientID = "plain"
	plain, err := s.SaveQuestion(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := json.Marshal(plain.Card); err != nil || bytes.Contains(data, []byte("folderPicker")) {
		t.Fatal("ordinary questions must omit the folder picker")
	}
	input.FolderPicker = true
	for _, text := range []string{filepath.Join(t.TempDir(), "Sample Project"), "Sample Project"} {
		input.ClientID = "pick-" + text
		q, err := s.SaveQuestion(ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		answer, err := s.QueueAnswer(ctx, q.ID, "answer-"+q.ID, text, "")
		if err != nil {
			t.Fatal(err)
		}
		resolved, err := s.ResolveQuestion(ctx, q.ID, answer.ID)
		if err != nil || !resolved.Card.FolderPicker || resolved.Card.Answered != text {
			t.Fatalf("picker answer did not round-trip: %v", err)
		}
		if data, err := json.Marshal(resolved.Card); err != nil || !bytes.Contains(data, []byte(`"folderPicker":true`)) {
			t.Fatal("missing picker in question payload")
		}
	}
}
