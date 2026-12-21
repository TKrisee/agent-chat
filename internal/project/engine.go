package project

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TKrisee/agent-chat/internal/checks"
	"github.com/TKrisee/agent-chat/internal/mcpproxy"
	"github.com/TKrisee/agent-chat/internal/runner"
	"github.com/TKrisee/agent-chat/internal/skills"
	"github.com/TKrisee/agent-chat/internal/store"
	"github.com/TKrisee/agent-chat/internal/workspace"
)

type CheckExecutor interface {
	Run(context.Context, checks.Request) (checks.Result, error)
	Prepare(context.Context, checks.PrepareRequest) (checks.Result, error)
}

type Config struct {
	MCPProxy                *mcpproxy.Proxy
	MCPProxyURL             string
	Store                   *store.Store
	Runner                  runner.Runner
	Checks                  CheckExecutor
	Workspaces              *workspace.Manager
	ProjectsDir, ContextDir string
	Schemas, Prompts        fs.FS
	WorkerLimit             int
	SkillPaths              []string
	Skills                  *skills.Manager
	WorkActivity            func(bool)
	AdmitWork               func(path string) error
	CostPolicy              func(context.Context, string) (store.CostProfile, error)
	CostCatalog             func() []store.ProviderStatus
}

type Engine struct {
	cfg            Config
	schemas        map[string][]byte
	prompts        map[string]string
	wake           chan struct{}
	slots          chan struct{}
	leadMu         sync.Mutex
	leads          map[string]runner.Channel
	leadMCP        map[string]string
	activeMu       sync.Mutex
	active         map[string]context.CancelFunc
	steerable      map[string]*runner.Turn
	steerChatter   map[string]*workerChatter
	recentProgress []progressNote
	waveWake       map[string]chan struct{}
	learningCancel context.CancelFunc
	consults       *consultRegistry
}

type projectState struct {
	Members                           []memberState                  `json:",omitempty"`
	MultiDelivery                     *multiDeliveryIntent           `json:",omitempty"`
	MultiScratch                      *workspace.Composite           `json:",omitempty"`
	WorkerHostScratch                 map[string]workspace.Composite `json:",omitempty"`
	MultiChecking                     bool                           `json:",omitempty"`
	ActiveComposites                  map[string]workspace.Composite `json:",omitempty"`
	CompositeCleanup                  []workspace.Composite          `json:",omitempty"`
	RetainedComposites                []workspace.Composite          `json:",omitempty"`
	ConsultClaims                     map[string]bool                `json:",omitempty"`
	mu                                sync.Mutex
	ProjectID, ChannelID, RequesterID string
	Request                           string
	Repository                        workspace.Project
	Brief                             string
	Requirements                      []requirement
	Roadmap                           []milestone
	Assumptions                       []string
	Questions                         map[string]bool
	Plan                              plan
	Anchor                            string
	Completed                         map[string]partReceipt
	Attempts                          map[string]workspace.Worktree
	PartSkills                        map[string][]skills.Selection
	LearningEvidence                  []learningFailure
	LearningCorrections               []string
	Retained, Cleanup                 []workspace.Worktree
	Advance                           *partReceipt
	RevisionAdvance                   *revisionAdvance
	WaveUpdate                        *waveUpdate
	RestartedParts                    map[string]string  `json:",omitempty"`
	RoutedResults                     []routedPartResult `json:",omitempty"`
	Narrow                            *narrowCapture
	NarrowEvidence                    *narrowCapture
	Delivery                          *deliveryIntent
	Turns, Allowance                  int
	Done, Parked                      bool
	RecheckRequested                  bool
	AllowCheckedDelivery              bool `json:",omitempty"`
	CorrectMilestone                  int  `json:",omitempty"`
	Control, Hold                     string
	CleanupNotice                     string
	InFlight                          map[string]string
	Quarantine                        string
	WakeAt                            time.Time
	StallRestarts                     int
	MechanicalRepairs                 int
}

type partReceipt struct {
	Inputs              []workspace.Worktree `json:",omitempty"`
	ID, Summary         string
	Provider, Model     string
	WorkerName          string
	AttemptHead         string
	AttemptNumber       int
	Attempt             workspace.Worktree
	Integration         workspace.Integration
	Check               checks.Result
	NarrowWorkerCheck   *checks.Result
	CombinedCheckSpec   *checkSpec `json:",omitempty"`
	WorkerObservedProof bool       `json:",omitempty"`
}

type deliveryIntent struct {
	NoMergedCheck  bool           `json:",omitempty"`
	WorkerProof    *checks.Result `json:",omitempty"`
	NarrowVerified bool
	Candidate      workspace.Delivery
	Review         leadTurn
	Check          checks.Result
}

type narrowCapture struct {
	SingleTurn bool
	Tree       workspace.Worktree
	Commit     string
	PartID     string
}

type provisioning struct {
	ExtraAttachments []workspace.Project
	Narrow           *narrowCapture
	Intake           intake
	Folder           string
	Attached         *workspace.Project
	DefaultFolder    string
	ExplicitFolder   string
	FolderAnswer     string
	FolderQuestion   string
}

var slugPattern = regexp.MustCompile(`[^a-z0-9]+`)

func New(cfg Config) (*Engine, error) {
	if cfg.Store == nil || cfg.Runner == nil || cfg.Checks == nil || cfg.Workspaces == nil || cfg.Schemas == nil ||
		!filepath.IsAbs(cfg.ProjectsDir) || !filepath.IsAbs(cfg.ContextDir) || cfg.WorkerLimit < 1 {
		return nil, errors.New("project engine requires store, runner, checks, workspaces, schemas, owned directories and a worker limit")
	}
	for _, path := range []string{cfg.ProjectsDir, cfg.ContextDir} {
		actual, err := filepath.EvalSymlinks(path)
		if err != nil || actual != filepath.Clean(path) {
			return nil, fmt.Errorf("project engine directory must exist at a canonical path: %s", path)
		}
	}
	engine := &Engine{cfg: cfg, schemas: map[string][]byte{}, prompts: map[string]string{}, wake: make(chan struct{}, 1), slots: make(chan struct{}, cfg.WorkerLimit), leads: map[string]runner.Channel{}, leadMCP: map[string]string{}, active: map[string]context.CancelFunc{}, steerable: map[string]*runner.Turn{}, consults: newConsultRegistry()}
	schemas := []string{"Intake", "LeadTurn", "WorkerReport", "LiveCorrection"}
	if cfg.Skills != nil {
		schemas = append(schemas, "Learning")
	}
	// Consultations are optional: an embedding without the schema simply
	// offers no consult or review tools.
	if schema, err := fs.ReadFile(cfg.Schemas, "Consult.json"); err == nil && json.Valid(schema) {
		engine.schemas["Consult"] = schema
	}
	for _, file := range schemas {
		schema, err := fs.ReadFile(cfg.Schemas, file+".json")
		if err != nil {
			return nil, err
		}
		if !json.Valid(schema) {
			return nil, fmt.Errorf("invalid schema %s", file)
		}
		engine.schemas[file] = schema
	}
	if cfg.Prompts != nil {
		for _, role := range []string{"intake", "intake-named", "lead", "worker", "learn", "live-correction"} {
			raw, err := fs.ReadFile(cfg.Prompts, role+".md")
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			engine.prompts[role] = string(raw)
		}
	}
	return engine, nil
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
	if message.ChannelID != store.ShopID && stopsWork(messageControl(message)) {
		// An idempotent HTTP retry may return a control message whose effect
		// was already applied. It must not cancel a later, resumed run.
		e.activeMu.Lock()
		if cancel := e.active[message.ChannelID]; cancel != nil {
			pending, err := e.cfg.Store.PendingProjectInputs(ctx)
			if err != nil {
				e.activeMu.Unlock()
				e.signal()
				return err
			}
			for _, input := range pending {
				if input.ID == message.ID {
					cancel()
					break
				}
			}
		}
		e.activeMu.Unlock()
	}
	e.signal()
	return nil
}

// Run executes at most one writer per project while other projects keep running.
func (e *Engine) Run(ctx context.Context) (runErr error) {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	foreground := 0
	defer func() {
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
	if err := e.cfg.Store.ResetWorkerPresence(ctx, store.OperatorID); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	if err := e.reconcileCleanup(ctx); err != nil {
		return err
	}
	if e.cfg.Skills != nil {
		workers.Add(1)
		go func() {
			defer workers.Done()
			e.learningLoop(ctx)
		}()
	}
	type done struct {
		key, id    string
		err        error
		foreground bool
	}
	finished := make(chan done)
	busy := map[string]bool{}
	failed := map[string]bool{}
	announced := map[string]bool{}
	quarantineReported := map[string]bool{}
	start := func(key, id string, interruptible bool, job func(context.Context) error) {
		busy[key] = true
		if interruptible {
			foreground++
			if foreground == 1 && e.cfg.WorkActivity != nil {
				e.cfg.WorkActivity(true)
			}
		}
		jobCtx, jobCancel := context.WithCancel(ctx)
		e.activeMu.Lock()
		if interruptible {
			e.active[key] = jobCancel
			if e.learningCancel != nil {
				e.learningCancel()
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
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-wakeTimer.C:
			e.signal()
		case result := <-finished:
			delete(busy, result.key)
			if result.foreground {
				foreground--
				if foreground == 0 && e.cfg.WorkActivity != nil {
					e.cfg.WorkActivity(false)
				}
			}
			if result.err != nil && !errors.Is(result.err, errInputPending) && !errors.Is(result.err, context.Canceled) {
				failed[result.id] = true
			}
			e.signal()
		case <-e.wake:
			states, err := e.load(ctx)
			if err != nil {
				return err
			}
			for key, state := range states {
				if !busy[key] && !quarantineReported[key] && unsafeOnRestart(state) {
					state.Parked = true
					if err := e.save(ctx, state, ""); err != nil {
						return err
					}
					if err := e.progress(ctx, state, "blocked", "Provider worktree quarantined"); err != nil {
						return err
					}
					quarantineReported[key] = true
				}
			}
			inputs, err := e.cfg.Store.PendingProjectInputs(ctx)
			if err != nil {
				return err
			}
			controls := map[string]bool{}
			for _, message := range inputs {
				cmd := messageControl(message)
				state := states[message.ChannelID]
				if cmd == "" || failed[message.ID] || controls[message.ChannelID] {
					continue
				}
				if state == nil && message.ChannelID != store.ShopID {
					continue
				}
				controls[message.ChannelID] = true
				if busy[message.ChannelID] {
					if stopsWork(cmd) && state != nil {
						e.preempt(message.ChannelID)
					}
					continue
				}
				if state != nil && cmd == "resume" {
					delete(failed, state.ProjectID)
					for _, queued := range inputs {
						if queued.ChannelID == message.ChannelID {
							delete(failed, queued.ID)
						}
					}
				}
				start(message.ChannelID, message.ID, false, func(jobCtx context.Context) error {
					return e.handleControl(jobCtx, state, message, cmd)
				})
			}
			for _, message := range inputs {
				if isStatus(message) {
					key := "status:" + message.ChannelID
					if !busy[key] && !failed[message.ID] {
						state := states[message.ChannelID]
						start(key, message.ID, false, func(jobCtx context.Context) error {
							return e.projectStatus(jobCtx, state, message)
						})
					}
					continue
				}
				if isPstackExplanation(message) {
					key := "explain:" + message.ChannelID
					if !busy[key] && !failed[message.ID] {
						state := states[message.ChannelID]
						start(key, message.ID, false, func(jobCtx context.Context) error {
							return e.pstackExplanation(jobCtx, state, message)
						})
					}
					continue
				}
				if controls[message.ChannelID] || failed[message.ID] {
					continue
				}
				state := states[message.ChannelID]
				if state != nil && state.MultiDelivery != nil && ordinaryDeliveryInput(message) &&
					(state.Hold == "input" || state.MultiDelivery.deferInput(message)) {
					continue
				}
				if busy[message.ChannelID] {
					e.wakeWave(message.ChannelID)
					if state != nil && !announced[message.ID] && !isPstackCorrect(message) {
						announced[message.ID] = true
						if err := e.queueNotice(ctx, state, message); err != nil {
							return err
						}
					}
					continue
				}
				if message.ChannelID == store.ShopID {
					start(message.ChannelID, message.ID, true, func(jobCtx context.Context) error {
						if isPstackCorrect(message) {
							return e.inputError(jobCtx, message, errors.New("open a project chat and send /correct there"))
						}
						if isAnswer(message) {
							return e.answerProjectFolder(jobCtx, message, states)
						}
						return e.intake(jobCtx, message, states)
					})
				} else if state != nil && isAnswer(message) {
					start(message.ChannelID, message.ID, true, func(jobCtx context.Context) error { return e.runProjectMessage(jobCtx, state, message, e.answer) })
				} else if state != nil && state.Control == "" && state.Quarantine == "" && !hasOpenQuestion(state) && state.WakeAt.IsZero() {
					start(message.ChannelID, message.ID, true, func(jobCtx context.Context) error {
						return e.runProjectMessage(jobCtx, state, message, e.routeProjectMessage)
					})
				}
			}
			now := time.Now()
			var nextWake time.Time
			for key, state := range states {
				runnable := state.Control == "" && state.Quarantine == "" && (!state.Done && !state.Parked || len(state.Cleanup) > 0)
				if !busy[key] && !failed[state.ProjectID] && state.Control == "" && state.Quarantine == "" && !hasOpenQuestion(state) && !state.WakeAt.IsZero() {
					if !state.WakeAt.After(now) {
						runnable = true
					} else if nextWake.IsZero() || state.WakeAt.Before(nextWake) {
						nextWake = state.WakeAt
					}
				}
				if !busy[key] && !failed[state.ProjectID] && runnable {
					start(key, state.ProjectID, true, func(jobCtx context.Context) error { return e.execute(jobCtx, state) })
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
	states := map[string]*projectState{}
	for _, raw := range rows {
		var state projectState
		if err := json.Unmarshal(raw, &state); err != nil {
			return nil, fmt.Errorf("read durable project state: %w", err)
		}
		if state.ChannelID == "" || state.ProjectID == "" {
			return nil, errors.New("invalid durable project state")
		}
		states[state.ChannelID] = &state
	}
	return states, nil
}

func (e *Engine) save(ctx context.Context, state *projectState, input string) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	return e.saveLocked(ctx, state, input)
}

func (e *Engine) saveLocked(ctx context.Context, state *projectState, input string) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if state.Plan.Workspace != nil {
		return e.cfg.Store.SaveProjectStateWithWorkspace(ctx, state.ProjectID, input, data, state.Plan.Workspace.Folders)
	}
	if input != "" {
		return e.cfg.Store.SaveProjectStateForInput(ctx, state.ProjectID, input, data)
	}
	return e.cfg.Store.SaveProjectState(ctx, state.ProjectID, data)
}

func safeID(id string) string {
	digest := sha256.Sum256([]byte(id))
	return hex.EncodeToString(digest[:])
}

func (e *Engine) intake(ctx context.Context, message store.Message, states map[string]*projectState) error {
	picks, operatorInput, invocationErr := e.invocation(ctx, message)
	if invocationErr != nil {
		return e.rejectSkillCommand(ctx, message, invocationErr)
	}
	started := time.Now()
	defer func() { slog.Info("Shop intake finished", "duration_ms", time.Since(started).Milliseconds()) }()
	ctx, clear := e.activity(ctx, "Shop", "Shop is reading your request", message.ChannelID)
	defer clear()
	pending := filepath.Join(e.cfg.ContextDir, "intake-"+safeID(message.ID)+".json")
	known := map[string]bool{}
	byID := map[string]*projectState{}
	catalog := []string{}
	for _, state := range states {
		known[state.ProjectID] = true
		byID[state.ProjectID] = state
		catalog = append(catalog, state.ProjectID+" "+filepath.Base(state.Repository.Folder)+" ("+state.Repository.Folder+")")
	}
	explicit := explicitNewProjectFolder(message.Text)
	var repos []namedRepository
	var err error
	if explicit == "" {
		repos, err = e.inspectNamed(ctx, message.Text)
		if err != nil {
			return e.inputError(ctx, message, err)
		}
	}

	validate := func(in intake) error {
		if err := validateIntake(in, known); err != nil {
			return err
		}
		if explicit != "" {
			if in.Route != "new" || in.UseDefaultFolder || (in.Folder != nil && *in.Folder != explicit) {
				return errors.New("use the exact requested fresh project folder")
			}
			return nil
		}
		if in.Route == "image" && len(repos) == 0 && message.Skill == "" {
			return nil
		}
		if in.Route == "image" {
			return errors.New("use the normal project route for work targeting a named repository or skill")
		}
		if err := validateIntakeTarget(in, byID, repos, message.Text); err != nil {
			return err
		}
		if in.Route == "new" && len(repos) > 1 {
			var members projectState
			names := map[string]bool{}
			for _, named := range repos {
				name := intakeMemberName(named.repo.Folder, names)
				members.Members = append(members.Members, memberState{ID: name, Name: name, Repository: named.repo})
			}
			return members.validateMemberPlan(in.Plan)
		}
		return nil
	}
	var staged provisioning
	raw, err := os.ReadFile(pending)
	if err == nil {
		if err := json.Unmarshal(raw, &staged); err != nil {
			return err
		}
		if staged.ExplicitFolder != "" {
			paths := namedPaths(message.Text)
			if len(paths) != 1 || paths[0] != staged.ExplicitFolder || staged.Folder != staged.ExplicitFolder {
				return e.inputError(ctx, message, errors.New("saved explicit folder does not match the operator request"))
			}
			explicit = staged.ExplicitFolder
		}
		if err := validate(staged.Intake); err != nil || staged.Intake.Route != "new" {
			return e.inputError(ctx, message, errors.New("saved project provisioning intent is invalid"))
		}
		if staged.Intake.Folder == nil {
			explicitDefault := staged.Intake.UseDefaultFolder && staged.Folder != "" && staged.Folder == staged.DefaultFolder
			if staged.Attached != nil || (staged.Intake.UseDefaultFolder && !explicitDefault) ||
				(staged.Folder != "" && staged.FolderAnswer == "" && !explicitDefault && staged.Folder != explicit && staged.Folder != e.projectFolder(*staged.Intake.Name, message.ID)) {
				return e.inputError(ctx, message, errors.New("saved new-project path is invalid"))
			}
		} else {
			named, err := namedTarget(repos, *staged.Intake.Folder)
			if err != nil || !matchesAttachment(staged.Attached, named, message.ID) || staged.Folder != named.Folder {
				return e.inputError(ctx, message, errors.New("named repository changed after intake; work is pending"))
			}
			if len(staged.ExtraAttachments) != len(repos)-1 {
				return e.inputError(ctx, message, errors.New("the named repository membership changed after intake"))
			}
			for _, extra := range staged.ExtraAttachments {
				if !slices.ContainsFunc(repos, func(named namedRepository) bool {
					return named.repo.Folder != staged.Folder && named.repo.Folder == extra.Folder && named.repo.CommonDir == extra.CommonDir &&
						named.repo.FolderIdentity == extra.FolderIdentity && named.repo.CommonIdentity == extra.CommonIdentity &&
						extra.AttachmentID == safeID(message.ID+"\n"+extra.Folder)
				}) {
					return e.inputError(ctx, message, errors.New("an extra repository changed after intake; work is pending"))
				}
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else {
		if _, err := os.Lstat(pending + ".worktree"); err == nil {
			return e.inputError(ctx, message, errors.New("a legacy intake checkout has an unconfirmed outcome and was preserved"))
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		dir, err := os.MkdirTemp(e.cfg.ContextDir, "intake-turn-")
		if err != nil {
			return err
		}
		defer os.Remove(dir)
		role, query, prompt := e.intakePrompt(message, operatorInput, repos, states, catalog)
		if len(repos) == 1 {
			if folders := e.cfg.Workspaces.WarmDirectoryCandidates(ctx, repos[0].repo); len(folders) > 0 {
				data, _ := json.Marshal(folders)
				prompt += "\nGit-ignored warm folder candidates (names only): " + string(data)
			}
		}
		channel, err := e.open(ctx, dir, role, "high", "", false, turnScope{SkillQuery: query, Picks: picks})
		if err != nil {
			return e.inputError(ctx, message, err)
		}
		defer closeChannel(channel)
		policy, err := e.costFor(ctx, "")
		if err != nil {
			return e.inputError(ctx, message, err)
		}
		setActivity(ctx, "Shop is planning your request")
		if err := e.askValid(ctx, channel, nil, "Intake", prompt+costGuidance(policy, e.costCatalog()), &staged.Intake, func() error {
			if err := validate(staged.Intake); err != nil {
				return err
			}
			return validatePlanCost(staged.Intake.Plan, policy, e.costCatalog())
		}); err != nil {
			return e.inputError(ctx, message, err)
		}
		if staged.Intake.Route == "image" {
			return e.operatorImage(ctx, nil, message, *staged.Intake.Image)
		}
		if staged.Intake.Route == "existing" {
			return e.forwardIntake(ctx, message, byID[*staged.Intake.ProjectID], *staged.Intake.ForwardText)
		}
		if explicit != "" {
			if err := prepareFolderParent(explicit, false); err != nil {
				return e.inputError(ctx, message, err)
			}
			staged.ExplicitFolder, staged.Folder, staged.Intake.Folder = explicit, explicit, nil
		} else if staged.Intake.Folder != nil {
			named, err := namedTarget(repos, *staged.Intake.Folder)
			if err != nil {
				return e.inputError(ctx, message, err)
			}
			previous, err := e.sameRepository(states, named, message.Author.ID)
			if err != nil {
				return e.inputError(ctx, message, err)
			}
			if previous != nil {
				for _, target := range repos {
					if !sameMemberRepository(previous.Repository, target.repo) && !slices.ContainsFunc(previous.Members, func(member memberState) bool { return sameMemberRepository(member.Repository, target.repo) }) {
						return e.inputError(ctx, message, errors.New("one repository already belongs to this project; add the other folders in Project settings while idle"))
					}
				}
				return e.forwardIntake(ctx, message, previous, message.Text)
			}
			if len(repos) > 1 {
				paths := make([]string, 0, len(repos))
				common := map[string]bool{}
				for _, candidate := range repos {
					if common[candidate.repo.CommonDir] {
						return e.inputError(ctx, message, errors.New("the named folders include two checkout aliases of one Git repository"))
					}
					common[candidate.repo.CommonDir] = true
					paths = append(paths, candidate.repo.Folder)
				}
				if _, err := workspace.CompositeLayout(paths); err != nil {
					return e.inputError(ctx, message, err)
				}
			}
			var planned workspace.Project
			if staged.Narrow != nil {
				planned = staged.Narrow.Tree.Project
			} else {
				planned, err = e.cfg.Workspaces.PlanAttachment(ctx, *staged.Intake.Folder, safeID(message.ID))
			}
			if err != nil {
				return e.inputError(ctx, message, err)
			}
			if !matchesAttachment(&planned, named, message.ID) {
				return e.inputError(ctx, message, workspace.ErrStale)
			}
			for _, extra := range repos {
				if extra.repo.Folder == planned.Folder || extra.mentioned {
					continue
				}
				if existing, err := e.sameRepository(states, extra.repo, message.Author.ID); err != nil || existing != nil {
					return e.inputError(ctx, message, errors.New("an extra repository already belongs to a managed project"))
				}
				bind, err := e.cfg.Workspaces.PlanAttachment(ctx, extra.repo.Folder, safeID(message.ID+"\n"+extra.repo.Folder))
				if err != nil {
					return e.inputError(ctx, message, err)
				}
				staged.ExtraAttachments = append(staged.ExtraAttachments, bind)
			}
			staged.Attached = &planned
			staged.Folder = planned.Folder
		} else if err := e.chooseIntakeDefault(ctx, message.Author.ID, &staged); err != nil {
			return e.inputError(ctx, message, err)
		}
		data, err := json.Marshal(staged)
		if err != nil {
			return err
		}
		if err := writeStateFile(pending, data); err != nil {
			return err
		}
	}

	if staged.Folder == "" {
		return e.askProjectFolder(ctx, message, pending, staged)
	}
	return e.provisionIntake(ctx, message, states, pending, staged)
}

func (e *Engine) intakePrompt(message store.Message, input string, repos []namedRepository, states map[string]*projectState, catalog []string) (role, query, prompt string) {
	prompt = "Operator request:\n" + input
	if e.prompts["intake-named"] != "" && len(repos) == 1 && message.Skill == "" && message.ReplyTo == nil && len(message.Attachments) == 0 {
		named := repos[0]
		prompt += "\nVerified Git target: " + named.path
		for _, state := range states {
			if state.RequesterID == message.Author.ID && state.Repository.CommonDir == named.repo.CommonDir &&
				state.Repository.CommonIdentity != "" && state.Repository.CommonIdentity == named.repo.CommonIdentity {
				return "intake-named", "", prompt + "\nMatching managed project ID: " + state.ProjectID
			}
		}
		return "intake-named", "", prompt + "\nNo verified matching managed project."
	}
	return "intake", message.Text, prompt + "\nAlready managed projects (IDs, labels and folders):\n" + strings.Join(catalog, "\n") +
		"\nUse route=existing with a managed project ID for follow-ups. For a new project chat over a named Git repository, use route=new with the exact operator-specified folder. For a fresh project without a named folder set folder=null. Begin at revision 1, every new part in changes.add."
}

func (e *Engine) provisionIntake(ctx context.Context, message store.Message, states map[string]*projectState, pending string, staged provisioning) error {
	setActivity(ctx, "Shop is setting up the project")
	var repo workspace.Project
	if err := e.admitWork(staged.Folder); err != nil {
		return e.inputError(ctx, message, err)
	}
	if staged.Attached != nil {
		repo = *staged.Attached
		previous, err := e.sameRepository(states, repo, message.Author.ID)
		if err != nil {
			return e.inputError(ctx, message, err)
		}
		if previous != nil {
			if err := e.forwardIntake(ctx, message, previous, message.Text); err != nil {
				return err
			}
			_ = os.Remove(pending)
			return nil
		}
		if err := e.cfg.Workspaces.AttachExisting(ctx, repo); err != nil {
			if staged.Narrow != nil {
				err = fmt.Errorf("%w; captured edits retained in %s for this pending intake", err, staged.Narrow.Tree.Path)
			}
			return e.inputError(ctx, message, err)
		}
	} else if _, err := os.Lstat(staged.Folder); errors.Is(err, os.ErrNotExist) {
		repo, err = e.cfg.Workspaces.Create(ctx, staged.Folder)
		if err != nil {
			return e.inputError(ctx, message, err)
		}
	} else if err == nil {
		repo, err = e.cfg.Workspaces.Reopen(ctx, staged.Folder, "")
		if err != nil {
			return e.inputError(ctx, message, err)
		}
	} else {
		return err
	}
	if err := e.verifyPlanWarmFolders(ctx, repo, staged.Intake.Plan); err != nil {
		return e.inputError(ctx, message, err)
	}
	project, channel, err := e.cfg.Store.CreateProjectForInput(ctx, message.Author.ID, message.ID, store.ProjectInput{
		Name: *staged.Intake.Name, Folder: repo.Folder})
	if err != nil {
		return err
	}
	members, err := e.provisionMembers(ctx, project, repo, staged.ExtraAttachments, message.ID)
	if err != nil {
		return e.inputError(ctx, message, err)
	}

	p := staged.Intake.Plan
	state := &projectState{
		ProjectID: project.ID, ChannelID: channel.ID, RequesterID: message.Author.ID, Request: message.Text,
		Repository: repo, Members: members, Brief: *staged.Intake.Brief, Requirements: staged.Intake.Requirements, Roadmap: staged.Intake.Milestones,
		Assumptions: staged.Intake.Assumptions, Plan: *p, Anchor: repo.InitialTip,
		AllowCheckedDelivery: staged.Attached != nil && staged.Intake.AllowCheckedDelivery,
		Completed:            map[string]partReceipt{}, Attempts: map[string]workspace.Worktree{},
		Narrow: staged.Narrow, NarrowEvidence: staged.Narrow, Allowance: 3*len(p.Parts) + 6,
	}
	if err := state.validateMemberPlan(&state.Plan); err != nil {
		return e.inputError(ctx, message, err)
	}

	if err := e.saveQuestions(ctx, state, staged.Intake.Questions, "intake:"+message.ID); err != nil {
		return err
	}
	handled := message.ID
	if staged.FolderAnswer != "" {
		handled = staged.FolderAnswer
	}
	if err := e.save(ctx, state, handled); err != nil {
		return err
	}
	_ = os.Remove(pending)
	if staged.FolderQuestion != "" {
		_ = os.Remove(e.folderQuestionPath(staged.FolderQuestion))
	}
	_ = os.Remove(pending + ".worktree")
	if err := e.projectPlan(ctx, state); err != nil {
		return err
	}
	label := "Set up "
	if staged.Attached != nil {
		label = "Connected "
	}
	if err := e.post(ctx, state, label+project.Name+"."); err != nil {
		return err
	}

	return nil
}

func (e *Engine) projectFolder(name, messageID string) string {
	slug := strings.Trim(slugPattern.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if slug == "" {
		slug = "project"
	}
	if len(slug) > 48 {
		slug = slug[:48]
	}
	return filepath.Join(e.cfg.ProjectsDir, slug+"-"+safeID(messageID)[:10])
}

func writeStateFile(path string, data []byte) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".state-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.Write(data)
	if err == nil {
		err = temp.Sync()
	}
	err = errors.Join(err, temp.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func (e *Engine) inputError(ctx context.Context, message store.Message, cause error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_, err := e.cfg.Store.SendAppMessage(ctx, message.Author.ID, store.AppMessageInput{
		ChannelID: message.ChannelID, RequesterID: message.Author.ID, Text: "Your request needs attention before work can continue.", Detail: learningTail(cause.Error()), MentionOperator: true})
	return errors.Join(cause, err)
}

func (e *Engine) post(ctx context.Context, state *projectState, text string) error {
	_, err := e.cfg.Store.SendAppMessage(ctx, state.RequesterID, store.AppMessageInput{
		ChannelID: state.ChannelID, RequesterID: state.RequesterID, Text: text})
	return err
}

func isNonWorkInput(message store.Message) bool {
	return isStatus(message) || isPstackExplanation(message)
}
