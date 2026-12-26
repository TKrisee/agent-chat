package project

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TKrisee/slop-machine/internal/checks"
	"github.com/TKrisee/slop-machine/internal/costprofile"
	"github.com/TKrisee/slop-machine/internal/githubpr"
	"github.com/TKrisee/slop-machine/internal/mcpproxy"
	"github.com/TKrisee/slop-machine/internal/runner"
	"github.com/TKrisee/slop-machine/internal/skills"
	"github.com/TKrisee/slop-machine/internal/store"
	"github.com/TKrisee/slop-machine/internal/workspace"
)

type CheckExecutor interface {
	Run(context.Context, checks.Request) (checks.Result, error)
	RunWorkerCommand(context.Context, checks.Request) (checks.Result, error)
}

type Config struct {
	PullRequests            githubpr.Service
	ProgramsWriting         func(ctx context.Context, folders []string) []string // names the programs that have files there open
	MCPProxy                *mcpproxy.Proxy
	MCPProxyURL             string
	Store                   *store.Store
	Runner                  runner.Runner
	Checks                  CheckExecutor
	Workspaces              *workspace.Manager
	ProjectsDir, ContextDir string
	Schemas, Prompts        fs.FS
	WorkerLimit             int
	Skills                  *skills.Library
	Programs                Programs
	WorkActivity            func(bool)
	AdmitWork               func(path string) error
	CostPolicy              func(context.Context, string) (costprofile.Policy, error)
	CostUsage               func(context.Context) []store.ProviderUsage
}

type Engine struct {
	cfg       Config
	schemas   map[string][]byte
	prompts   map[string]string
	wake      chan struct{}
	slots     chan struct{}
	heavy     chan struct{} // places for commands that may take long
	leadMu    sync.Mutex
	leads     map[string]runner.Channel
	leadMCP   map[string]string
	activeMu  sync.Mutex
	active    map[string]func(command string) // passes a control to a project's running job
	live      map[string]*liveTurn            // running turns by member
	given     map[string]bool                 // waiting messages an agent has, by message
	unheard   map[string]bool                 // the customer's messages a busy Lead didn't hear in time: true until answerOnce has answered
	patience  time.Duration                   // how long the customer waits for that
	seats     map[string]bool                 // projects whose Lead is at work, by channel
	handed    map[string][]stateChange        // changes for the job that writes the project's state, by channel
	builds    map[string]chan struct{}        // running builds, by channel
	tests     map[string]*testRun             // the Tester's runs since the app started, by project
	reviews   map[string]int                  // parts the Reviewer looks at now, by project
	idle      map[string]idling               // projects with free workers, by channel; only the run loop uses it
	settling  time.Duration                   // how long GitHub gets to start a new commit's checks
	publishAt map[string]time.Time            // when finished work that isn't online yet is tried again, by channel
	behind    map[string]int                  // finished changes the customer's folder doesn't have, by project
}

type projectState struct {
	Wait                 *operatorWait `json:",omitempty"`
	BranchMode           *onlineMode   `json:",omitempty"`
	Members              []memberState `json:",omitempty"`
	mu                   sync.Mutex
	copied               bool // read by a talk; only the project's own job saves
	ProjectID, ChannelID string
	Request              string
	Repository           workspace.Project
	Brief                string
	Requirements         []requirement
	Roadmap              []milestone
	Assumptions          []string
	Plan                 plan
	Completed            map[string]partReceipt
	Attempts             map[string]workspace.Worktree
	LearningEvidence     []learningFailure
	LearningCorrections  []string
	Delivery             *deliveryIntent
	Turns, Allowance     int
	Starting             bool `json:",omitempty"` // the customer hasn't pressed Start yet
	Done                 bool
	Control              string                        // "stop" or "pause", as the customer pressed
	ControlSeq           int64                         // where in the chat they did
	Repairs              int                           // failures of the milestone as a whole
	Failures             int                           // parts that failed since the last one finished
	limited              map[string]*modelOutcomeError // a part's usage limit, for its next attempt only
	held                 []string                      // the parts that waited for an answer or the Lead when this was loaded
	allHeld              bool                          // all of them did
	left                 []partReceipt                 // whose folders the plan has no use for any more
	dropping             sync.RWMutex                  // read-locked while a folder is being removed
}

// operatorWait is the one thing a project waits for besides Stop and Pause:
// a card the operator answers, or a pause the app put on. Payload holds only
// what resuming needs. Lead questions and the operator-changes question are
// read from their store cards, their one record.
type operatorWait struct {
	Kind    holdKind
	CardID  string `json:",omitempty"`
	Payload waitPayload
}

// holdKind is the one allow-list of waits.
type holdKind string

const (
	waitAccess          holdKind = "access"           // a project setting the operator must allow
	waitPersonalSkill   holdKind = "personal-skill"   // one of the operator's own skills, for the library
	waitOperatorChanges holdKind = "operator-changes" // files the operator chose to leave where the delivery goes
	waitPaused          holdKind = "paused"           // a failure, provider limit or full disk; Resume retries
)

type waitPayload struct {
	// access and personal-skill: the card's grant and words, the parts that
	// need it, and those that need something else and ask once it is answered.
	// The rest run on.
	Grant                store.PermissionRequest `json:",omitzero"`
	Question, Assumption string                  `json:",omitempty"`
	Parts, Later         []string                `json:",omitempty"`
	// When the wait ends by itself (paused, operator-changes), or for a card
	// when the work it interrupted wakes again, such as at a provider reset.
	Until time.Time `json:",omitzero"`
	Why   string    `json:",omitempty"` // what paused the work, for the Lead
	// Whose allowance the wait is for. One can be back before Until.
	Providers []string `json:",omitempty"`
}

// asks reports whether the operator answers the wait on a card.
func (w *operatorWait) asks() bool {
	return w != nil && (w.Kind == waitAccess || w.Kind == waitPersonalSkill)
}

// showWait posts the open wait's card once.
func (e *Engine) showWait(ctx context.Context, s *projectState) error {
	w := s.Wait
	if !w.asks() || w.CardID != "" {
		return nil
	}
	return e.showPermissionQuestion(ctx, s, w)
}

// parked is derived: Stop or Pause, a wait no card answers or with a known
// end, or open cards that hold all the work that is left.
func (e *Engine) parked(ctx context.Context, s *projectState) bool {
	return s.onHold() || e.hasOpenQuestion(ctx, s)
}

// onHold reports that nothing of the project goes on: a Stop, a pause, or an
// access card the whole project waits for.
func (s *projectState) onHold() bool {
	return s.Control != "" || s.Wait != nil && (!s.Wait.asks() || !s.until().IsZero() || len(s.Wait.Payload.Providers) != 0 || len(s.Wait.Payload.Parts) == 0)
}

// paused reports a failure, a provider limit or a full disk.
func (s *projectState) paused() bool { return s.Wait != nil && s.Wait.Kind == waitPaused }

// goOn starts the work again because the customer asked for it. What they
// wrote before they stopped it doesn't.
func (s *projectState) goOn(asked store.Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Control != "" && asked.Seq < s.ControlSeq {
		return
	}
	s.Control = ""
	s.Turns, s.Repairs, s.Failures = 0, 0, 0
	s.resume()
}

// until is when the project wakes by itself; zero when only the operator
// ends its wait.
func (s *projectState) until() time.Time {
	if s.Wait == nil {
		return time.Time{}
	}
	return s.Wait.Payload.Until
}

// pause holds the project until the operator resumes, or until a known time
// or one of the providers is back. A card the operator is asked stays the
// wait: the whole project waits for its answer then, or for those.
func (s *projectState) pause(until time.Time, why string, providers ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.Wait.asks() {
		s.Wait = &operatorWait{Kind: waitPaused, Payload: waitPayload{Until: until, Why: why, Providers: providers}}
	} else if s.Wait.Payload.Until, s.Wait.Payload.Providers = until, providers; until.IsZero() && len(providers) == 0 {
		s.Wait.Payload.Parts = nil
	}
}

// resume ends a wait no card answers, a pause or files left in the way, and
// an open card's wake time.
func (s *projectState) resume() {
	if !s.Wait.asks() {
		s.Wait = nil
	} else {
		s.Wait.Payload.Until, s.Wait.Payload.Providers = time.Time{}, nil
	}
}

type partReceipt struct {
	ID, Summary     string
	Provider, Model string
	WorkerName      string
	Attempt         workspace.Worktree
	Integration     workspace.Integration
	Check           checks.Result
	Review          string   // what came of the Reviewer's look
	Files           []string `json:",omitempty"` // what the customer got of it in their Finished folder
}

func New(cfg Config) (*Engine, error) {
	engine := newEngine(cfg)
	schemas := []string{"Intake", "LeadTurn", "WorkerReport", "OperatorChanges", "Answer", "Tester", "Reviewer"}
	for _, file := range schemas {
		schema, err := fs.ReadFile(cfg.Schemas, file+".json")
		if err != nil {
			return nil, err
		}
		engine.schemas[file] = schema
	}
	if cfg.Prompts != nil {
		for _, role := range []string{"intake", "lead", "worker", "chat", "tester", "reviewer", "picture"} {
			raw, err := fs.ReadFile(cfg.Prompts, role+".md")
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			engine.prompts[role] = string(raw)
		}
	}
	return engine, nil
}

func newEngine(cfg Config) *Engine {
	return &Engine{
		cfg: cfg, schemas: map[string][]byte{}, prompts: map[string]string{},
		wake: make(chan struct{}, 1), slots: make(chan struct{}, cfg.WorkerLimit), heavy: make(chan struct{}, max(2, runtime.NumCPU()/2)),
		leads: map[string]runner.Channel{}, leadMCP: map[string]string{}, active: map[string]func(string){},
		live: map[string]*liveTurn{}, given: map[string]bool{}, unheard: map[string]bool{}, patience: 20 * time.Second, seats: map[string]bool{},
		handed: map[string][]stateChange{}, builds: map[string]chan struct{}{}, reviews: map[string]int{}, idle: map[string]idling{},
		settling: 15 * time.Second, publishAt: map[string]time.Time{}, behind: map[string]int{},
	}
}

func (e *Engine) signal() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Submit wakes the durable outbox. The database, not the HTTP retry, owns delivery.
func (e *Engine) Submit(ctx context.Context, message store.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if message.ID == "" || message.Author.Kind != "operator" {
		return errors.New("project input must be a saved operator message")
	}
	e.signal()
	return nil
}

// Run executes at most one writer per project while other projects keep running.
func (e *Engine) Run(stop context.Context) (runErr error) {
	ctx, cancel := context.WithCancel(stop)
	var workers sync.WaitGroup
	foreground := 0
	defer func() {
		// A stop is a clean stop, whatever step it interrupted.
		if stop.Err() != nil && errors.Is(runErr, context.Canceled) {
			runErr = nil
		}
		cancel()
		workers.Wait()
		if foreground > 0 && e.cfg.WorkActivity != nil {
			e.cfg.WorkActivity(false)
		}
		e.closeLeads()
		cleanup, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancelCleanup()
		runErr = errors.Join(runErr, e.reconcileCleanup(cleanup))
	}()
	if err := e.cfg.Store.ResetPresence(ctx); err != nil {
		return err
	}
	if err := e.reconcileCleanup(ctx); err != nil {
		return err
	}
	states, err := e.load(ctx)
	if err != nil {
		return err
	}
	for _, state := range states {
		e.noteFolders(ctx, state)
	}
	type done struct {
		key, id    string
		err        error
		foreground bool
	}
	finished := make(chan done)
	busy := map[string]bool{}
	failed := map[string]bool{}
	resting := map[string]*leadRests{} // the Leads out of allowance, by channel
	deferred := map[string]bool{}      // jobs whose next step needs the Lead, which still has messages to read
	talks := 0
	start := func(key, id string, interruptible bool, job func(context.Context) error) {
		busy[key] = true
		if interruptible {
			foreground++
			if foreground == 1 && e.cfg.WorkActivity != nil {
				e.cfg.WorkActivity(true)
			}
		}
		pausable, pause := withPause(ctx)
		jobCtx, jobCancel := context.WithCancel(pausable)
		e.activeMu.Lock()
		if interruptible {
			e.active[key] = func(command string) {
				if command == "pause" {
					pause.turn(true)
				} else {
					jobCancel()
				}
			}
		}
		e.activeMu.Unlock()
		workers.Add(1)
		go func() {
			defer workers.Done()
			err := job(jobCtx)
			jobCancel()
			e.activeMu.Lock()
			delete(e.active, key)
			e.activeMu.Unlock()
			select {
			case finished <- (done{key: key, id: id, err: err, foreground: interruptible}):
			case <-ctx.Done():
			}
		}()
	}
	e.signal()
	wakeTimer := time.NewTimer(time.Hour)
	wakeTimer.Stop()
	defer wakeTimer.Stop()
	checkIns := time.NewTicker(time.Minute)
	defer checkIns.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-wakeTimer.C:
			e.signal()
		case now := <-checkIns.C:
			e.checkIn(ctx, now)
			if err := errors.Join(e.offerWork(ctx, now), e.wakeEarly(ctx, resting)); err != nil {
				return err
			}
		case <-e.cfg.Store.ProjectAccessChanges():
			e.activeMu.Lock()
			building := slices.Collect(maps.Keys(e.builds))
			clear(e.publishAt)
			e.activeMu.Unlock()
			for _, channel := range building { // the others look below
				e.hand(channel, e.reconcileManualAccessQuestions)
			}
			e.signal()
		case result := <-finished:
			delete(busy, result.key)
			if result.foreground {
				foreground--
				if foreground == 0 && e.cfg.WorkActivity != nil {
					e.cfg.WorkActivity(false)
				}
			}
			if rest := (*leadRests)(nil); errors.As(result.err, &rest) {
				resting[rest.channelID] = rest
			} else if result.err != nil && !errors.Is(result.err, errInputPending) && !errors.Is(result.err, context.Canceled) {
				failed[result.id] = true
			}
			deferred[result.key] = errors.Is(result.err, errInputPending)
			e.signal()
		case <-e.wake:
			states, err := e.load(ctx)
			if err != nil {
				return err
			}
			for key, state := range states {
				if !busy[key] {
					if err := e.reconcileManualAccessQuestions(ctx, state); err != nil {
						return err
					}
				}
			}
			inputs, err := e.cfg.Store.PendingProjectInputs(ctx)
			if err != nil {
				return err
			}
			controls := map[string]bool{}
			removals := map[string]bool{}
			for _, message := range inputs {
				if !failed[message.ID] && messageControl(message) == "remove" {
					removals[message.ChannelID] = true
				}
			}
			for _, message := range inputs {
				cmd := messageControl(message)
				state := states[message.ChannelID]
				if cmd == "" || failed[message.ID] || removals[message.ChannelID] && cmd != "remove" || state == nil && cmd != "remove" {
					continue
				}
				if controls[message.ChannelID] {
					if cmd == "stop" { // also while an earlier Pause waits
						e.preempt(message.ChannelID, cmd)
					}
					continue
				}
				if state != nil && cmd == "resume" {
					delete(failed, state.ProjectID)
					delete(failed, leadID(state.ProjectID))
					delete(resting, state.ChannelID)
					for _, queued := range inputs {
						if queued.ChannelID == message.ChannelID {
							delete(failed, queued.ID)
						}
					}
				}
				if (cmd == "pause" || cmd == "resume") && e.toBuild(state, message, func(ctx context.Context, s *projectState) error {
					return e.handleControl(ctx, s, message, cmd)
				}) {
					if cmd == "pause" {
						e.preempt(message.ChannelID, cmd)
					}
					continue
				}
				controls[message.ChannelID] = true
				testerEnds := (cmd == "stop" || cmd == "remove") && busy[testerKey(message.ChannelID)]
				if testerEnds {
					e.preempt(testerKey(message.ChannelID), "stop")
				}
				if busy[message.ChannelID] {
					if slices.Contains([]string{"stop", "pause", "remove"}, cmd) && state != nil {
						e.preempt(message.ChannelID, cmd)
					}
					continue
				}
				if testerEnds {
					continue
				}
				if cmd == "remove" {
					waits := busy[store.ShopID]
					for key := range busy { // answers being written beside the work
						if strings.HasSuffix(key, ":"+message.ChannelID) {
							e.preempt(key, "stop")
							waits = true
						}
					}
					if waits {
						continue
					}
				}
				start(message.ChannelID, message.ID, false, func(jobCtx context.Context) error {
					return e.handleControl(jobCtx, state, message, cmd)
				})
			}
			waiting := map[string][]store.Message{}
			for _, message := range inputs {
				if removals[message.ChannelID] || message.ChannelID == store.ShopID && len(removals) > 0 {
					continue
				}
				if e.isUnheard(message) || isNonWorkInput(message) && !e.workerAnswers(states[message.ChannelID], message) {
					key := "reply:" + message.Skill + ":" + message.ChannelID
					if !busy[key] && !failed[message.ID] {
						state := states[message.ChannelID]
						start(key, message.ID, false, func(jobCtx context.Context) error {
							return e.answerOnce(jobCtx, state, message)
						})
					}
					continue
				}
				if controls[message.ChannelID] || failed[message.ID] {
					continue
				}
				state := states[message.ChannelID]
				switch {
				case message.ChannelID == store.ShopID:
					if busy[store.ShopID] {
						continue
					}
					start(message.ChannelID, message.ID, true, func(jobCtx context.Context) error {
						return e.intake(jobCtx, message, states)
					})
				case state == nil:
				case isAnswer(message):
					answer := func(ctx context.Context, s *projectState) error { return e.answerCard(ctx, s, message) }
					if !e.toBuild(state, message, answer) && !busy[message.ChannelID] {
						start(message.ChannelID, message.ID, true, func(jobCtx context.Context) error { return answer(jobCtx, state) })
					}
				default:
					waiting[message.ChannelID] = append(waiting[message.ChannelID], message)
				}
			}
			now := time.Now()
			var nextWake time.Time
			wakeAt := func(at time.Time) {
				if nextWake.IsZero() || at.Before(nextWake) {
					nextWake = at
				}
			}
			for key, state := range states {
				talk, err := e.handOver(ctx, state, waiting[key])
				if err != nil {
					return err
				}
				rest := resting[key]
				rests := rest != nil && rest.until.After(now)
				if talk && rests {
					wakeAt(rest.until)
				}
				if talk && !rests && !failed[leadID(state.ProjectID)] {
					if at := e.takeLead(state); at != nil {
						talks++
						start(fmt.Sprintf("talk%d:%s", talks, key), leadID(state.ProjectID), true, func(jobCtx context.Context) error { return e.talk(jobCtx, at) })
					}
				}
				if controls[key] || removals[key] {
					continue
				}
				if !busy[testerKey(key)] {
					if run := e.newTest(ctx, state); run != nil {
						start(testerKey(key), testerKey(key), true, func(jobCtx context.Context) error { return e.tryOut(jobCtx, run) })
					}
				}
				if busy[key] {
					continue
				}
				e.activeMu.Lock()
				handed := len(e.handed[key]) != 0
				e.activeMu.Unlock()
				if handed {
					delete(failed, state.ProjectID)
					start(key, state.ProjectID, true, func(jobCtx context.Context) error { return e.applyHanded(jobCtx, state) })
					continue
				}
				// A milestone's parts go on beside the Lead's answers, also after a
				// restart. Other work starts once it has answered what waits for it.
				if e.inputQueued(ctx, state) != nil && (deferred[key] || !state.building()) {
					continue
				}
				w := state.Wait
				unpostedQuestion := w.asks() && w.CardID == ""
				runnable := state.Control == "" && (unpostedQuestion || !state.Done && !e.parked(ctx, state))
				if until := state.until(); !failed[state.ProjectID] && state.Control == "" && !until.IsZero() {
					if !until.After(now) {
						runnable = true
					} else {
						wakeAt(until)
					}
				}
				if !failed[state.ProjectID] && runnable {
					start(key, state.ProjectID, true, func(jobCtx context.Context) error { return e.execute(jobCtx, state) })
				} else if state.online() && state.BranchMode.Left && !state.onHold() {
					if at := e.publishesAt(state); at.After(now) {
						wakeAt(at)
						continue
					}
					start(key, state.ProjectID, true, func(jobCtx context.Context) error {
						e.publish(jobCtx, state, func(step func() error) error { return step() })
						return nil
					})
				}
			}
			wakeTimer.Stop()
			if !nextWake.IsZero() {
				wakeTimer.Reset(max(time.Until(nextWake), time.Millisecond))
			}
		}
	}
}

func (e *Engine) load(ctx context.Context) (map[string]*projectState, error) {
	rows, err := e.cfg.Store.ProjectStates(ctx)
	if err != nil {
		return nil, err
	}
	pending, err := e.cfg.Store.PendingProjectInputs(ctx)
	if err != nil {
		return nil, err
	}
	states := map[string]*projectState{}
	for _, raw := range rows {
		state := &projectState{}
		if err := json.Unmarshal(raw, state); err != nil {
			return nil, fmt.Errorf("read durable project state: %w", err)
		}
		state.held, state.allHeld = e.heldParts(ctx, state)
		state.held = append(state.held, state.stopped(pending)...)
		states[state.ChannelID] = state
	}
	return states, nil
}

// save keeps the state. The messages in inputs count as handled with it.
func (e *Engine) save(ctx context.Context, state *projectState, inputs ...string) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	return e.saveLocked(ctx, state, inputs...)
}

func (e *Engine) saveLocked(ctx context.Context, state *projectState, inputs ...string) error {
	if state.copied {
		return nil
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	var folders *[]store.WarmFolder
	if state.Plan.Workspace != nil {
		folders = &state.Plan.Workspace.Folders
	}
	return e.cfg.Store.SaveProjectState(ctx, state.ProjectID, inputs, data, folders)
}

func safeID(id string) string {
	digest := sha256.Sum256([]byte(id))
	return hex.EncodeToString(digest[:])
}

// writeStateFile replaces a file in one step, so an agent never reads half.
// The Lead's talk and the work may write the same one at once, and an agent
// may be reading it: on Windows only a rename through os.Root allows that.
func writeStateFile(path string, data []byte) error {
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	name := filepath.Base(path)
	temp := name + "." + rand.Text()
	if err := dir.WriteFile(temp, data, 0600); err != nil {
		return err
	}
	return dir.Rename(temp, name)
}

// inputError says in the Shop that a request couldn't be read, and why.
func (e *Engine) inputError(ctx context.Context, message store.Message, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(cause, errInputPending) {
		return cause // the message waits for Resume
	}
	if _, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{
		ChannelID: store.ShopID, ClientID: "shop-attention:" + message.ID, ReplyTo: message.ID,
		Text: shopAttentionText, Detail: learningTail(cause.Error()), MentionOperator: true}); err != nil {
		return errors.Join(cause, err)
	}
	return errors.Join(cause, e.cfg.Store.MarkProjectInput(ctx, message.ID))
}

const shopAttentionText = "Your request needs attention before work can continue."

func (e *Engine) post(ctx context.Context, state *projectState, text string) error {
	_, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{
		ChannelID: state.ChannelID, Text: text})
	return err
}
