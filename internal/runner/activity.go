package runner

// Activity says what kind of step a turn is on. The app turns the kind
// into the line under the chat. Terminal events end any activity still
// shown for a turn.
type Activity struct {
	Kind   string
	Active bool
}

func (t *codexTurn) observeCodexActivity(f frame) {
	if f.item == "" {
		return
	}
	switch f.method {
	case "item/started":
		if activity := codexActivity(f.kind); activity != nil {
			if t.activities == nil {
				t.activities = make(map[string]Activity)
			}
			t.activities[f.item] = *activity
			t.emitLocked(Event{Kind: EventActivity, ItemID: f.item, Activity: activity})
		}
	case "item/completed":
		activity, found := t.activities[f.item]
		delete(t.activities, f.item)
		if found {
			activity.Active = false
			t.emitLocked(Event{Kind: EventActivity, ItemID: f.item, Activity: &activity})
		}
	}
}

// codexActivity leaves out calls of the app's connection, which the app sees
// itself.
func codexActivity(kind string) *Activity {
	switch kind {
	case "fileChange":
		return &Activity{Kind: "editing", Active: true}
	case "commandExecution":
		return &Activity{Kind: "command", Active: true}
	case "webSearch":
		return &Activity{Kind: "web", Active: true}
	}
	return nil
}

func (s *claudeChannel) startClaudeActivityLocked(r *claudeRun, id, tool string) {
	if id == "" {
		return
	}
	activity := Activity{Active: true}
	switch tool {
	case "Read", "Glob", "Grep":
		activity.Kind = "reading"
	case "Bash":
		activity.Kind = "command"
	case "Edit", "Write":
		activity.Kind = "editing"
	case "WebSearch", "WebFetch":
		activity.Kind = "web"
	default:
		return
	}
	if r.activityTools == nil {
		r.activityTools = make(map[string]Activity)
	}
	r.activityTools[id] = activity
	s.emitLocked(r, Event{Kind: EventActivity, ItemID: id, Activity: &activity})
}

func (s *claudeChannel) finishClaudeActivitiesLocked(r *claudeRun, results []claudeToolResult) {
	for _, block := range results {
		activity, found := r.activityTools[block.ID]
		if !found {
			continue
		}
		delete(r.activityTools, block.ID)
		activity.Active = false
		s.emitLocked(r, Event{Kind: EventActivity, ItemID: block.ID, Activity: &activity})
	}
}
