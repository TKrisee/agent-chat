package project

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/TKrisee/slop-machine/internal/store"
)

// One flow asks for access. Work needs a project setting that is off: a
// connector for the lead or workers, the operator's home folder, commands
// outside the sandbox, or pushing. Or it needs one of the operator's own
// skills that isn't in the library, or a program that isn't installed. The
// Lead states it on a plan part, or a worker reports it. One card asks Allow or Deny, in words that say
// what it means for the customer, and the store applies the answer and keeps
// it on the card.
// A part's need makes only that part wait: the rest of the milestone runs on
// while the card is open. Allow resumes the work. Deny hands the milestone
// back to the Lead to plan around it.

type connectorNeed struct {
	Server string `json:"server"`
	Role   string `json:"role"`
}

// accessNeed is what a part or turn returns when it needs a setting that is
// off. access is home_folder, outside_sandbox, program, push, skill or mcp; a skill
// need names the skill, an mcp need the server by name or registry ID, and
// the role that needs it. what is the need in the agent's plain words, such as
// "Unity on your computer".
type accessNeed struct {
	access, server, role, what string
}

func (n *accessNeed) Error() string {
	return strings.TrimSpace(fmt.Sprintf("the work needs access: %s %s %s", n.access, n.server, n.role))
}

func connectorOff(server store.MCPPermissionServer, role string) bool {
	return role == "lead" && !server.Roles.Lead || role == "worker" && !server.Roles.Worker
}

func connectorPlanningNote(servers []store.MCPPermissionServer) string {
	var offers []connectorNeed
	for _, server := range servers {
		for _, role := range []string{"lead", "worker"} {
			if connectorOff(server, role) {
				offers = append(offers, connectorNeed{Server: server.Name, Role: role})
			}
		}
	}
	if len(offers) == 0 {
		return "\nNo disabled project connectors are offered for a plan need."
	}
	data, _ := json.Marshal(offers)
	return "\nConfigured project connectors currently off, by exact name and role: " + string(data)
}

// partAccess returns the first need the Lead stated for the part that is off.
func (e *Engine) partAccess(ctx context.Context, s *projectState, part partSpec) error {
	needs := make([]*accessNeed, 0, len(part.AccessNeeds)+len(part.Needs))
	for _, need := range part.AccessNeeds {
		if need.Program != "" && !e.cfg.Programs.Missing(ctx, need.Program) {
			continue
		}
		needs = append(needs, &accessNeed{access: need.Access, what: need.What})
	}
	for _, need := range part.Needs {
		needs = append(needs, &accessNeed{access: "mcp", server: need.Server, role: need.Role})
	}
	for _, need := range needs {
		wait, err := e.accessWait(ctx, s, need)
		if err != nil {
			return err
		}
		if wait != nil {
			return need
		}
	}
	return nil
}

// accessWait builds the card for a need, or nil when the setting is on or
// the need names nothing the operator could turn on.
func (e *Engine) accessWait(ctx context.Context, s *projectState, need *accessNeed) (*operatorWait, error) {
	grant := store.PermissionRequest{ProjectID: s.ProjectID}
	wait := &operatorWait{Kind: waitAccess}
	card := &wait.Payload
	what := need.what
	switch need.access {
	case "home_folder":
		what = cmp.Or(what, "to read your home folder")
		grant.Kind = "useHomeFolder"
		card.Assumption = "The agents can read the files in your home folder and use your sign-ins and licences. They can't change anything there."
	case "outside_sandbox":
		what = cmp.Or(what, "the programs on your computer")
		grant.Kind = "workerCommandsOutsideSandbox"
		card.Assumption = "The agents can use the programs on your computer and read your files. They can only change their own copy of the project."
	case "program":
		names, all := e.missingPrograms(ctx, s) // one card for all of them
		if len(names) == 0 {
			return nil, nil
		}
		what, grant.Kind, grant.Programs = all, "program", strings.Join(names, " ")
		card.Assumption = "The app installs " + strings.Join(names, " and ") + " in its own folder. Nothing else on your computer changes."
	case "push":
		what = "to upload its work to where you keep it online"
		grant.Kind = "push"
		card.Assumption = "Finished work goes online from now on. If you deny it, the work stays on this computer."
	case "skill":
		grant.Kind, grant.SkillName = "skillImport", need.server
		wait.Kind = waitPersonalSkill
		card.Question = fmt.Sprintf("An agent wants to use your own skill %s. Allow it?", need.server)
		card.Assumption = "Allow copies the skill into Slop Machine. Your own copy stays as it is."
	case "mcp":
		servers, err := e.cfg.Store.MCPPermissionServers(ctx, s.ProjectID)
		if err != nil {
			return nil, err
		}
		index := slices.IndexFunc(servers, func(server store.MCPPermissionServer) bool {
			return (server.Name == need.server || server.ID == need.server) && connectorOff(server, need.role)
		})
		if index < 0 {
			return nil, nil
		}
		server := servers[index]
		grant.Kind, grant.ServerID, grant.ServerRevision, grant.Role = "mcp", server.ID, server.Revision, need.role
		what = "your connection to " + server.Name
		card.Assumption = "The agents can see and change there whatever that connection lets you see and change."
	default:
		return nil, nil
	}
	if wait.Kind == waitAccess {
		if on, err := e.cfg.Store.PermissionOn(ctx, grant); on || err != nil {
			return nil, err
		}
		card.Question = "This project needs " + what + ". Allow it?"
	}
	card.Grant = grant
	return wait, nil
}

// pauseForPermission turns a failure that needs access into the one card.
// A part's failure (part names it) makes only that part wait for the card.
func (e *Engine) pauseForPermission(ctx context.Context, s *projectState, cause error, part string) (bool, error) {
	var need *accessNeed
	if !errors.As(cause, &need) {
		return false, nil
	}
	wait, err := e.accessWait(ctx, s, need)
	if err != nil || wait == nil && !s.Wait.asks() {
		return false, err
	}
	// One card at a time: it replaces a pause, and a part with the same need
	// joins an open card. One with another need asks once that is answered.
	// What held the whole project still does.
	s.mu.Lock()
	all := s.paused() || s.Wait.asks() && len(s.Wait.Payload.Parts) == 0
	if !s.Wait.asks() {
		s.Wait = wait
	}
	parts := &s.Wait.Payload.Parts
	if wait == nil || wait.Payload.Grant != s.Wait.Payload.Grant {
		parts = &s.Wait.Payload.Later
	}
	if part != "" && !all && !slices.Contains(*parts, part) {
		*parts = append(*parts, part)
	}
	s.mu.Unlock()
	if err := e.save(ctx, s); err != nil {
		return true, err
	}
	return true, e.showWait(ctx, s)
}

// dropCard ends an access card's wait when the new plan has none of the parts
// that wait for it, and returns the card. Work that still needs the access
// asks again.
func (s *projectState) dropCard() string {
	if !s.Wait.asks() {
		return ""
	}
	s.Wait.Payload.Parts = slices.DeleteFunc(s.Wait.Payload.Parts, func(id string) bool {
		return !slices.ContainsFunc(s.Plan.Parts, func(part partSpec) bool { return part.ID == id })
	})
	if len(s.Wait.Payload.Parts) != 0 {
		return ""
	}
	card := s.Wait.CardID
	s.Wait = nil
	return card
}

func (e *Engine) showPermissionQuestion(ctx context.Context, s *projectState, wait *operatorWait) error {
	card := wait.Payload
	grant := card.Grant
	// One card per need and milestone: a need asked again reuses a Deny. A
	// new card, keyed after the last one, asks again after an Allow whose
	// setting is off again, and after a card that was closed unanswered.
	need := fmt.Sprintf("access:%d:%s:%s:%s:%s:%s", s.Plan.Milestone.Number, grant.Kind, grant.ServerID, grant.Role, grant.ServerRevision, grant.SkillName+grant.Programs)
	if grant.Programs != "" { // no switch in Settings: a new plan may ask again after a Deny
		need += fmt.Sprintf(":%d", s.Plan.Revision)
	}
	key := need
	for {
		card, err := e.cfg.Store.SaveQuestion(ctx, store.QuestionInput{
			ChannelID: s.ChannelID, ClientID: key, Blocking: true,
			Question: card.Question, Assumption: card.Assumption, Continuing: "The work that needs this waits for your answer.", Permission: &grant,
			Options: []store.QuestionOption{{ID: "allow_permission", Label: "Allow"}, {ID: "decline_permission", Label: "Deny"}},
		})
		if errors.Is(err, store.ErrNotFound) {
			// The setting is on already, or the connector is gone: nothing to ask.
			return e.settleAccess(ctx, s, true)
		}
		if err != nil {
			return err
		}
		q := card.Card.QuestionCard
		if q.Answered != "" && (q.PermissionGranted || q.AnswerMessageID == "") {
			key = need + ":" + card.ID
			continue
		}
		s.mu.Lock()
		wait.CardID = card.ID
		s.mu.Unlock()
		if q.Answered != "" {
			return e.settleAccess(ctx, s, false)
		}
		return e.save(ctx, s)
	}
}

// answerPermissionQuestion applies the operator's button. The store takes
// only Allow or Deny on an access card.
func (e *Engine) answerPermissionQuestion(ctx context.Context, s *projectState, message store.Message, wait *operatorWait) error {
	resolved, err := e.cfg.Store.ResolveQuestion(ctx, wait.CardID, message.ID)
	if err != nil {
		return err
	}
	return e.settleAccess(ctx, s, resolved.Card.QuestionCard.PermissionGranted, message.ID)
}

// reconcileManualAccessQuestions settles the card the operator answered by
// turning the setting on in Project settings instead.
func (e *Engine) reconcileManualAccessQuestions(ctx context.Context, s *projectState) error {
	wait := s.Wait
	if wait == nil || wait.CardID == "" {
		return nil
	}
	message, err := e.cfg.Store.Message(ctx, wait.CardID)
	if err != nil || message.Card == nil || message.Card.QuestionCard == nil || !message.Card.PermissionGranted || message.Card.AnswerMessageID != "" {
		return err
	}
	return e.settleAccess(ctx, s, true)
}

// settleAccess ends the wait. Allow resumes the work. Deny goes to the
// Lead to plan around. A no on pushing during a delivery delivers the
// milestone locally, a pull request follow-up too, as by hand; the Lead plans
// on knowing it.
func (e *Engine) settleAccess(ctx context.Context, s *projectState, allowed bool, answers ...string) error {
	wait := s.Wait
	if wait.Kind == waitPersonalSkill {
		return e.settleSkillImport(ctx, s, allowed, answers...)
	}
	s.mu.Lock()
	s.Wait = nil
	s.mu.Unlock()
	s.setPause(ctx) // the Lead may get a turn for it below
	if allowed {
		if programs := wait.Payload.Grant.Programs; programs != "" {
			e.cfg.Programs.Allow(strings.Fields(programs)...)
		}
		return e.save(ctx, s, answers...)
	}
	card := wait.Payload
	declined := fmt.Sprintf("Answer to %q: Deny. The work goes on without it.", card.Question)
	s.assume(declined)
	var delivering *review
	if card.Grant.Kind == "push" && s.Delivery != nil {
		delivering = s.Delivery.Review.Review
	}
	if delivering != nil {
		local := false
		delivering.Push, s.Plan.FollowUpPR = &local, ""
	}
	if err := e.save(ctx, s, answers...); err != nil {
		return err
	}
	if _, err := e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{ChannelID: s.ChannelID, ClientID: "without:" + wait.CardID,
		Text: "OK, I'll do the work without it."}); err != nil || delivering != nil {
		return err
	}
	if len(card.Parts) != 0 { // the rest goes on
		var err error
		for _, part := range s.Plan.Parts {
			if slices.Contains(card.Parts, part.ID) {
				err = errors.Join(err, e.partStopped(ctx, s, partResult{part: part,
					err: errors.New(declined + " Return a revised plan in which the part neither needs nor names it.")}))
			}
		}
		return err
	}
	cause := &workFailure{cause: errors.New(declined)}
	handled, err := e.repairWorkFailure(ctx, s, cause)
	if errors.Is(err, errInputPending) { // the Lead is busy: it reads this next
		_, err = e.cfg.Store.SendAppMessage(ctx, store.AppMessageInput{ChannelID: s.ChannelID, ClientID: stoppedNote + ":" + rand.Text(), TargetMemberID: leadID(s.ProjectID),
			Text: "The Lead is still busy with something else and plans around this next.", Detail: declined + " Return a revised plan that neither needs nor names it."})
		e.signal()
	}
	if handled {
		return err
	}
	s.pause(time.Time{}, declined)
	return errors.Join(e.save(ctx, s), e.progress(ctx, s, "paused", "Paused. Write in the chat how to go on, or turn it on in the project's settings and press Resume."))
}
