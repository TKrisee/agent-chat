package project

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

const howFar = "has read nothing new"

// stuckSteer is a turn that never gets to its next step.
type stuckSteer struct{ asked, end chan struct{} }

func (s stuckSteer) Steer(context.Context, string) error {
	s.asked <- struct{}{}
	<-s.end
	return errors.New("the turn ended")
}

func TestASilentAgentSaysHowFarItIs(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	runningWorker(t, f.Engine, f.state, "codex", "gpt-main")
	start := time.Now()
	stuck, works := stuckSteer{make(chan struct{}, 9), make(chan struct{})}, &recordedSteer{}
	leaveStuck := f.listen(&seat{member: f.worker("p-main"), name: "Worker 1", channelID: f.state.ChannelID}, stuck)
	leaveWorks := f.listen(&seat{member: f.worker("p-tests"), name: "Worker 2", channelID: f.state.ChannelID}, works)
	first, second := f.live[f.worker("p-main")], f.live[f.worker("p-tests")]
	first.spoke, second.spoke = start, start.Add(time.Minute)
	checkIn := func(after time.Duration, askedFirst, askedSecond int) {
		t.Helper()
		f.checkIn(t.Context(), start.Add(after))
		second.giving.Wait()
		if askedFirst > 0 {
			<-stuck.asked
		}
		if len(stuck.asked) != 0 || strings.Count(strings.Join(works.inputs, ""), howFar) != askedSecond {
			t.Fatalf("after %v the wrong agent was asked: %q", after, works.inputs)
		}
	}
	complained := func() bool {
		messages, err := f.cfg.Store.FilterMessages(t.Context(), f.state.ChannelID, "", false, 0, 50)
		return err == nil && slices.ContainsFunc(messages, func(message store.Message) bool {
			return message.MentionsMe && strings.Contains(message.Text, "Worker 1 hasn't answered for 10 minutes.")
		})
	}
	checkIn(silence, 0, 0) // the second worker wrote less than that ago
	checkIn(silence+time.Minute, 1, 0)
	checkIn(silence+2*time.Minute, 0, 0)
	if complained() {
		t.Fatal("the app complained before the time was up")
	}
	checkIn(2*silence+time.Minute, 0, 0)
	waitFor(t, "the app to say that nothing came", complained)
	checkIn(2*silence+2*time.Minute, 0, 1) // the next one speaks for the project
	if !first.mute || second.mute || !second.asked.IsZero() || second.spoke.Equal(start.Add(time.Minute)) {
		t.Fatal("an agent that took the question counts as stuck, or a stuck one doesn't")
	}
	if _, _, err := f.say(t.Context(), store.ChatPost{ProjectID: f.state.ProjectID, From: f.worker("p-main"), Text: "Two of three levels are done."}); err != nil {
		t.Fatal(err)
	}
	if first.mute || !first.asked.IsZero() {
		t.Fatal("a message is no sign of life")
	}
	close(stuck.end)
	leaveStuck()
	leaveWorks()
}

// When workers are free while more waits than is being done, the Lead looks at
// its plan again, once for the same state. When that starts more work and
// workers are still free, it looks once more.
func TestTheLeadHearsThatWorkersAreFree(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	ctx, start := t.Context(), time.Now()
	told := func(after time.Duration) int {
		t.Helper()
		if err := f.offerWork(ctx, start.Add(after)); err != nil {
			t.Fatal(err)
		}
		return len(f.waiting())
	}
	leave := f.listen(&seat{member: f.worker("p-main"), name: "Worker 1", channelID: f.state.ChannelID}, &recordedSteer{})
	defer leave()
	if told(0) != 0 || told(time.Hour) != 0 {
		t.Fatal("one part at work and one that waits is no reason to plan again")
	}
	for number := 2; number <= 5; number++ {
		f.state.Roadmap = append(f.state.Roadmap, milestone{Number: number, Title: "Later"})
	}
	if err := f.save(ctx, f.state); err != nil {
		t.Fatal(err)
	}
	if told(2*time.Hour) != 0 || told(2*time.Hour+idleFor-time.Second) != 0 {
		t.Fatal("told before the time was up")
	}
	if told(2*time.Hour+idleFor) != 1 || told(4*time.Hour) != 1 {
		t.Fatal("not told once")
	}
	if note := f.waiting()[0]; note.TargetMemberID != leadID(f.state.ProjectID) || !strings.HasPrefix(note.Text, "Workers are free") {
		t.Fatalf("told %q to %s", note.Text, note.TargetMemberID)
	}
	defer f.listen(&seat{member: f.worker("p-tests"), name: "Worker 2", channelID: f.state.ChannelID}, &recordedSteer{})()
	if told(5*time.Hour) != 1 || told(5*time.Hour+idleFor) != 2 || told(7*time.Hour) != 2 {
		t.Fatal("not told once more after the Lead started work")
	}
}

func TestShortUpdatesMeanNoCheckIn(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	runningWorker(t, f.Engine, f.state, "codex", "gpt-main")
	brief := "brief"
	if _, err := f.cfg.Store.UpdateSettingsWithCatalog(t.Context(), store.SettingsPatch{Chatter: &brief}, nil); err != nil {
		t.Fatal(err)
	}
	turn := &recordedSteer{}
	leave := f.listen(&seat{member: f.worker("p-main"), channelID: f.state.ChannelID}, turn)
	f.checkIn(t.Context(), time.Now().Add(time.Hour))
	leave()
	if len(turn.inputs) != 0 {
		t.Fatal("a customer who wants short updates got one more")
	}
}

// The line shows what the agent says a command does, in both chats.
func TestTheLineShowsWhatACommandDoes(t *testing.T) {
	t.Parallel()
	f := newChatFixture(t)
	partID, name := runningWorker(t, f.Engine, f.state, "claude", "opus")
	ctx, clear := f.activity(t.Context(), name, name+" is working on the part", f.state.ChannelID, "thread:"+partID)
	defer clear()
	shows := func(want string) {
		t.Helper()
		waitFor(t, want, func() bool {
			lines, _, err := f.cfg.Store.VisibleActivity(t.Context())
			return err == nil && lines[f.state.ChannelID].Text == want && lines["thread:"+partID] == lines[f.state.ChannelID] && !lines[f.state.ChannelID].Since.IsZero()
		})
	}
	running, end := make(chan struct{}), make(chan struct{})
	f.cfg.Checks = workerHostFixture{host: func(context.Context, checks.Request) (checks.Result, error) {
		close(running)
		<-end
		return checks.Result{}, nil
	}}
	on := true
	if _, err := f.cfg.Store.UpdateProjectSettings(ctx, f.state.ProjectID, nil, nil, nil, &on, nil); err != nil {
		t.Fatal(err)
	}
	tool := &workerCheckTool{engine: f.Engine, project: f.state.ProjectID,
		tree: workspace.Worktree{Project: workspace.Project{CommonDir: t.TempDir()}}}
	defer tool.commands.Open(ctx)()
	shows(name + " is working on the part")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = tool.runHostCommand(ctx, json.RawMessage(`{"command":"play","doing":"Playing the second level"}`))
	}()
	<-running
	shows(name + ": Playing the second level")
	close(end)
	<-done
	shows(name + " is working on the part")
}
