package store

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTheCustomerChangesARule(t *testing.T) {
	s := newStore(t)
	ctx := t.Context()
	project, channel, err := s.CreateProject(ctx, "", ProjectInput{Name: "Shop", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	set := func(id, text, want string) {
		t.Helper()
		message, err := s.SetRule(ctx, project.ID, id, text)
		if err != nil || message.Text != want || message.TargetMemberID != "lead:"+project.ID || message.ChannelID != channel.ID {
			t.Fatalf("got %+v, %v; want %q for the Lead", message, err, want)
		}
	}
	set("", " Prices are in euros. ", "New rule: Prices are in euros.")
	set("", "No pop-ups.", "New rule: No pop-ups.")
	set("rule1", "Prices are in forints.", "Rule changed: Prices are in forints.\nBefore: Prices are in euros.")
	set("rule2", "", "No longer a rule: No pop-ups.")
	for _, wrong := range [][2]string{{"", ""}, {"", "Prices are in forints."}, {"rule2", "No pop-ups."}, {"", strings.Repeat("a", 301)}} {
		if _, err := s.SetRule(ctx, project.ID, wrong[0], wrong[1]); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q was taken: %v", wrong, err)
		}
	}
	snapshot, err := s.Snapshot(ctx)
	if want := []Rule{{ID: "rule1", Text: "Prices are in forints."}}; err != nil || !slices.Equal(snapshot.Projects[0].Rules, want) {
		t.Fatalf("the page sees %+v, %v", snapshot.Projects[0].Rules, err)
	}
}

// A database made before there were rules opens and takes one.
func TestAnEarlierDatabaseGetsTheRules(t *testing.T) {
	path := filepath.Join(t.TempDir(), "earlier.sqlite3")
	s, err := Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	project, _, err := s.CreateProject(t.Context(), "", ProjectInput{Name: "Shop", Folder: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DROP TABLE project_rules"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path, nil); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.SetRule(t.Context(), project.ID, "", "No pop-ups."); err != nil {
		t.Fatal(err)
	}
}
