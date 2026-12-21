package store

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestSkillSendPinsExactVersionAndAllowsReplyOnly(t *testing.T) {
	ctx := t.Context()
	st, err := Open(filepath.Join(t.TempDir(), "command.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	item := SkillStatus{ID: "one", Name: "fixture", Version: "v1", State: "active"}
	if err := st.SaveSkillVersion(ctx, item, []byte("first")); err != nil {
		t.Fatal(err)
	}
	quoted, err := st.Send(ctx, OperatorID, SendInput{ChannelID: ShopID, ClientID: "quote", Text: "The complete source to quote."})
	if err != nil {
		t.Fatal(err)
	}
	input := SendInput{ChannelID: ShopID, ClientID: "command", Skill: "fixture", ReplyTo: quoted.ID}
	sent, err := st.Send(ctx, OperatorID, input)
	if err != nil || sent.SkillID != item.ID || sent.SkillVersion != "v1" || sent.Text != "" {
		t.Fatalf("invalid skill: %+v %v", sent, err)
	}
	item.Version = "v2"
	if err := st.SaveSkillVersion(ctx, item, []byte("second")); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetSkillState(ctx, item.ID, "archived"); err != nil {
		t.Fatal(err)
	}
	retry, err := st.Send(ctx, OperatorID, input)
	if err != nil || retry.ID != sent.ID || retry.SkillVersion != "v1" {
		t.Fatalf("retry was repinned: %+v %v", retry, err)
	}
	input.ClientID = "archived"
	if _, err := st.Send(ctx, OperatorID, input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("archived accepted: %v", err)
	}
	input.Skill = "unknown"
	if _, err := st.Send(ctx, OperatorID, input); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown accepted: %v", err)
	}
	reply, err := st.InvocationReply(ctx, OperatorID, retry)
	if err != nil || reply != quoted.Text {
		t.Fatalf("wrong reply: %q %v", reply, err)
	}
}
