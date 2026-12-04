package service

import (
	"agentchat/src/internal/runtimeapi"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

type AttachmentRef struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	URL       string `json:"url"`
}

type MessageCommand struct {
	Kind    string `json:"kind"`
	Project string `json:"project_id,omitempty"`
	Task    string `json:"task_id,omitempty"`
}

type Message struct {
	HistoricalChoice     *HistoricalReportChoice   `json:"historical_choice,omitempty"`
	ApprovalDecisionEcho bool                      `json:"approval_decision_echo,omitempty"`
	Choice               *runtimeapi.ProductChoice `json:"choice,omitempty"`
	hasChoice            bool
	ForwardedWorker      string          `json:"forwarded_worker,omitempty"`
	ForwardReplyStatus   string          `json:"forward_reply_status,omitempty"`
	ForwardReplyReason   string          `json:"forward_reply_reason,omitempty"`
	Position             int64           `json:"position"`
	ApprovalID           string          `json:"approval_id,omitempty"`
	NoticeDetail         string          `json:"notice_detail,omitempty"`
	Command              *MessageCommand `json:"command,omitempty"`
	RoomID               string          `json:"room_id"`
	ID                   string          `json:"id"`
	Sender               string          `json:"sender"`
	Recipient            string          `json:"recipient"`
	Role                 string          `json:"role"`
	Text                 string          `json:"text"`
	At                   time.Time       `json:"at"`
	Task                 string          `json:"task_id"`
	Project              string          `json:"project_id"`
	Attachments          []AttachmentRef `json:"attachments"`
	MentionIDs           []string        `json:"mention_ids,omitempty"`
	ReplyTo              string          `json:"reply_to,omitempty"`
	OperatorReadAt       *time.Time      `json:"operator_read_at,omitempty"`

	ProductQuestionStatus string `json:"product_question_status,omitempty"`
}

type Project struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Status             string `json:"status"`
	PO                 string `json:"po_id"`
	UnsettledEffects   int    `json:"unsettled_effects"`
	GoalObjective      string `json:"goal_objective,omitempty"`
	GoalStatus         string `json:"goal_status,omitempty"`
	WorkspaceRoot      string `json:"workspace_root"`
	WorkspaceBudgetMiB int64  `json:"workspace_budget_mib"`
}

type Task struct {
	Position              int64  `json:"position"`
	ID                    string `json:"id"`
	Project               string `json:"project_id"`
	Title                 string `json:"title"`
	Status                string `json:"status"`
	Owner                 string `json:"owner_id"`
	RetryHandoffEligible  bool   `json:"retry_handoff_eligible"`
	ContinuePOEligible    bool   `json:"continue_po_eligible"`
	ResolveHoldEligible   bool   `json:"resolve_hold_eligible"`
	WaitingOnDependencies bool   `json:"waiting_on_dependencies"`
	WaitingOnApproval     bool   `json:"waiting_on_approval,omitempty"`
	Retired               bool   `json:"retired,omitempty"`
}

type Agent struct {
	Position           int64  `json:"position"`
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Role               string `json:"role"`
	Project            string `json:"project_id"`
	Parent             string `json:"parent_id,omitempty"`
	Status             string `json:"status"`
	Model              string `json:"model"`
	ModelProvider      string `json:"model_provider,omitempty"`
	ModelProviderLabel string `json:"model_provider_label,omitempty"`
	OneShot            bool   `json:"one_shot,omitempty"`
	OneShotRetired     bool   `json:"one_shot_retired,omitempty"`
	Retired            bool   `json:"retired,omitempty"`
}

type Approval struct {
	MessageID    string          `json:"message_id,omitempty"`
	RoomID       string          `json:"room_id,omitempty"`
	Attachments  []AttachmentRef `json:"attachments,omitempty"`
	Retired      bool            `json:"retired,omitempty"`
	Position     int64           `json:"position"`
	DecisionNote string          `json:"decision_note,omitempty"`
	ID           string          `json:"id"`
	Project      string          `json:"project_id"`
	Task         string          `json:"task_id"`
	RequestedBy  string          `json:"requested_by"`
	Title        string          `json:"title"`
	Body         string          `json:"body"`
	Status       string          `json:"status"`
}

type Job struct {
	Retired               bool                        `json:"retired,omitempty"`
	Position              int64                       `json:"position"`
	ID                    string                      `json:"id"`
	Agent                 string                      `json:"agent_id"`
	Project               string                      `json:"project_id"`
	Task                  string                      `json:"task_id"`
	Kind                  string                      `json:"kind"`
	Source                string                      `json:"source_id"`
	Status                string                      `json:"status"`
	Diagnostic            string                      `json:"diagnostic,omitempty"`
	Superseded            bool                        `json:"superseded,omitempty"`
	ProviderUnavailable   bool                        `json:"provider_unavailable,omitempty"`
	SavedScopeFulfillment *savedScopeReportReferences `json:"saved_scope_fulfillment,omitempty"`
	WorkspaceStorage      *WorkspaceStorage           `json:"workspace_storage,omitempty"`
}

type savedScopeReportReferences struct {
	Implementation string `json:"implementation_report_id"`
	Validation     string `json:"validation_report_id"`
}

type State struct {
	Cursor    string     `json:"cursor"`
	Messages  []Message  `json:"messages"`
	Projects  []Project  `json:"projects"`
	Tasks     []Task     `json:"tasks"`
	Agents    []Agent    `json:"agents"`
	Approvals []Approval `json:"approvals"`
	Jobs      []Job      `json:"jobs"`
}

type querier interface {
	Query(string, ...any) (*sql.Rows, error)
}

func querySlice[T any](db querier, query string, scan func(*sql.Rows) (T, error), args ...any) ([]T, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]T, 0)
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Service) Handler(static http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/model-preferences", s.getModelPreferences)
	mux.HandleFunc("POST /api/model-preferences", s.setModelPreferences)
	mux.HandleFunc("POST /api/model-providers/local", s.setLocalModelProvider)
	mux.HandleFunc("POST /api/agents/{id}/operator-previews", s.setOperatorPreviews)
	mux.HandleFunc("GET /api/usage", s.usageStatus)
	mux.HandleFunc("GET /api/jobs/{id}/timing", s.jobTiming)
	mux.HandleFunc("GET /api/debug/command-jobs", s.debugCommandJobs)
	mux.HandleFunc("POST /api/tasks/{id}/recover-review-batch-member", s.recoverReviewBatchMember)
	mux.HandleFunc("POST /api/usage/settings", s.usageSettings)
	mux.HandleFunc("GET /api/concurrency/settings", s.getConcurrencySettings)
	mux.HandleFunc("POST /api/concurrency/settings", s.setConcurrencySettings)
	mux.HandleFunc("GET /api/workflow-notices/{id}/scope-request", s.scopeRequest)
	mux.HandleFunc("GET /api/codex-setup", s.codexSetupStatus)
	mux.HandleFunc("POST /api/codex-setup/retry", s.codexSetupRetry)
	mux.HandleFunc("POST /api/codex-setup/source", s.codexSetupSource)
	mux.HandleFunc("GET /api/state/changes", s.stateChanges)
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		view, err := s.state()
		if err != nil {
			httpFailure(w, err)
			return
		}
		respond(w, http.StatusOK, view)
	})
	mux.HandleFunc("POST /api/tasks/{id}/continue-po", s.continuePO)
	mux.HandleFunc("POST /api/tasks/{id}/standing-guidance", s.recoverStandingDirection)
	mux.HandleFunc("POST /api/tasks/{id}/share-operator-reference", s.shareOperatorTaskReference)
	mux.HandleFunc("POST /api/tasks/{id}/review-uncertain-evidence", s.reviewUncertainEvidence)
	mux.HandleFunc("POST /api/tasks/{id}/decide-uncertain-po-job", s.decideUncertainPOJob)
	mux.HandleFunc("POST /api/tasks/{id}/recover-retained-receipt", s.recoverRetainedReceipt)
	mux.HandleFunc("POST /api/tasks/{id}/recover-po-attachment", s.recoverParentAttachment)
	mux.HandleFunc("POST /api/tasks/{id}/recover-po-attachment-again", s.recoverParentAttachmentAgain)
	mux.HandleFunc("POST /api/tasks/{id}/resolve-hold", s.operatorResolveHold)
	mux.HandleFunc("POST /api/tasks/{id}/isolate-operator-intake", s.isolateOperatorIntake)
	mux.HandleFunc("POST /api/tasks/{id}/review-hold-decision", s.reviewLocalHoldDecision)
	mux.HandleFunc("POST /api/tasks/{id}/refresh-root-hold-evidence", s.refreshRootHoldEvidence)
	mux.HandleFunc("POST /api/tasks/{id}/review-plan-row-decision", s.reviewPlanRowDecision)
	mux.HandleFunc("POST /api/tasks/{id}/retire", s.operatorRetireTask)
	mux.HandleFunc("POST /api/projects/{id}/workspace", s.setProjectWorkspace)
	mux.HandleFunc("POST /api/projects/{id}/backlog-snapshot", s.createBacklogSnapshot)
	mux.HandleFunc("POST /api/projects/{id}/backlog-source", s.registerStandingBacklogSource)
	mux.HandleFunc("POST /api/projects/{id}/backlog-distinct-scope", s.reconcileBacklogDistinctScope)
	mux.HandleFunc("POST /api/projects/{id}/backlog-snapshot/identity", s.attestBacklogIdentity)
	mux.HandleFunc("POST /api/projects/{id}/backlog-snapshot/reconcile", s.reconcileBacklogPlan)
	mux.HandleFunc("GET /api/projects/{id}/backlog-snapshot", s.getBacklogSnapshot)
	mux.HandleFunc("POST /api/projects/{id}/workspace-budget", s.setWorkspaceBudget)
	mux.HandleFunc("POST /api/projects/{id}/team-reset", s.resetProjectTeam)
	mux.HandleFunc("POST /api/projects/{id}/archive-duplicate-staffing", s.archiveDuplicateStaffing)
	mux.HandleFunc("GET /api/local-candidate/reports", s.listLocalCandidateReports)
	mux.HandleFunc("POST /api/projects/{id}/supplemental-intake-proposals", s.proposeSupplementalIntake)
	mux.HandleFunc("POST /api/projects/{id}/supplemental-reoffers/{row}", s.associateSupplementalReoffer)
	mux.HandleFunc("GET /api/projects/{id}/supplemental-intake-proposals/{approval}", s.getSupplementalIntakeProposal)
	mux.HandleFunc("POST /api/projects/{id}/supplemental-intake-proposals/{approval}/recover-assignment", s.recoverSupplementalIntakeAssignment)
	mux.HandleFunc("POST /api/projects/{id}/receipt-file-evidence", s.associateReceiptFileEvidence)
	mux.HandleFunc("POST /api/messages", s.postMessage)
	mux.HandleFunc("POST /api/messages/{id}/choose", s.chooseProductOptions)
	mux.HandleFunc("POST /api/product-questions/{id}/resolve-elsewhere", s.resolveProductQuestionElsewhere)
	mux.HandleFunc("POST /api/product-questions/{id}/adopt-reply", s.adoptProductQuestionReply)
	mux.HandleFunc("GET /api/product-questions", s.listProductQuestions)
	mux.HandleFunc("POST /api/messages/upload", s.postMessageUpload)
	mux.HandleFunc("POST /api/messages/read", s.postOperatorRead)
	mux.HandleFunc("GET /api/attachments/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.serveAttachment(w, r, false)
	})
	mux.HandleFunc("GET /api/attachments/{id}/preview", func(w http.ResponseWriter, r *http.Request) {
		s.serveAttachment(w, r, true)
	})
	mux.HandleFunc("POST /api/projects/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		s.setStop(w, r.PathValue("id"), true)
	})
	mux.HandleFunc("POST /api/projects/{id}/resume", func(w http.ResponseWriter, r *http.Request) {
		s.setStop(w, r.PathValue("id"), false)
	})
	mux.HandleFunc("POST /api/approvals/{id}/allow-existing-work", s.allowPendingApprovalWork)
	mux.HandleFunc("POST /api/approvals/{id}", s.decideApproval)
	mux.HandleFunc("POST /api/approvals/{id}/associate-retained-checkout", s.associateLegacyRetainedCheckout)
	mux.HandleFunc("POST /api/approvals/{id}/associate-accepted-report", s.associateLegacyReportDecision)
	mux.HandleFunc("POST /api/approvals/{id}/label-historical-choice", s.labelHistoricalReportChoice)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		respond(w, http.StatusNotFound, map[string]string{"error": "API route not found"})
	})
	if static != nil {
		mux.Handle("/", static)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			if err != nil || u.Host != r.Host || u.Scheme != "http" && u.Scheme != "https" {
				respond(w, http.StatusForbidden, map[string]string{"error": "cross-origin request refused"})
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Service) postMessage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID             string               `json:"id"`
		Recipient      *string              `json:"recipient"`
		Project        *string              `json:"project_id"`
		Text           string               `json:"text"`
		ReplyTo        string               `json:"reply_to"`
		MentionIDs     json.RawMessage      `json:"mention_ids"`
		CleanHandoff   *rootCleanHandoff    `json:"clean_handoff"`
		LocalCandidate *localCandidateInput `json:"local_candidate"`
	}
	if err := requestJSON(w, r, &body); err != nil {
		httpFailure(w, err)
		return
	}
	if !clientID.MatchString(body.ID) || strings.TrimSpace(body.Text) == "" || len(body.Text) > 64*1024 {
		httpFailure(w, fmt.Errorf("%w: expected UUID and nonempty text up to 64 KiB", errInvalid))
		return
	}
	if (body.Recipient == nil) == (body.Project == nil) {
		httpFailure(w, fmt.Errorf("%w: supply exactly one of recipient or project_id", errInvalid))
		return
	}
	var to, project string
	if body.Project != nil {
		project = *body.Project
		if !projectID.MatchString(project) {
			httpFailure(w, fmt.Errorf("%w: expected a project ID", errInvalid))
			return
		}
	} else {
		to = *body.Recipient
		if to == "" || strings.HasPrefix(to, groupPrefix) {
			httpFailure(w, fmt.Errorf("%w: expected an agent recipient", errInvalid))
			return
		}
	}
	if body.ReplyTo != "" && !clientID.MatchString(body.ReplyTo) {
		httpFailure(w, fmt.Errorf("%w: reply_to must be a message UUID", errInvalid))
		return
	}
	var mentions []string
	if body.MentionIDs != nil {
		if project == "" {
			httpFailure(w, fmt.Errorf("%w: mention_ids are available only for project group messages", errInvalid))
			return
		}
		if err := json.Unmarshal(body.MentionIDs, &mentions); err != nil || mentions == nil || len(mentions) > 32 {
			httpFailure(w, fmt.Errorf("%w: mention_ids must be an array with at most 32 agent UUIDs", errInvalid))
			return
		}
		for _, id := range mentions {
			if !clientID.MatchString(id) {
				httpFailure(w, fmt.Errorf("%w: mention_ids must contain only agent UUIDs", errInvalid))
				return
			}
		}
	}
	if body.CleanHandoff != nil && (to != root || project != "" || !body.CleanHandoff.validate()) {
		httpFailure(w, fmt.Errorf("%w: clean handoff requires Root and exact scope IDs", errInvalid))
		return
	}
	if body.LocalCandidate != nil {
		if to != root || body.ReplyTo != "" || body.CleanHandoff != nil {
			httpFailure(w, fmt.Errorf("%w: a local candidate is a standalone message to Root", errInvalid))
			return
		}
		created, err := s.storeLocalCandidate(r.Context(), body.ID, body.Text, *body.LocalCandidate)
		if err != nil {
			httpFailure(w, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		respond(w, status, map[string]string{"id": body.ID})
		return
	}
	created, err := s.userMessageWithCleanHandoff(r.Context(), body.ID, to, project, body.Text, body.ReplyTo, mentions, nil, body.CleanHandoff)
	if err != nil {
		httpFailure(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	respond(w, status, map[string]string{"id": body.ID})
}

const maxOperatorReadBatch = 128

func (s *Service) postOperatorRead(w http.ResponseWriter, r *http.Request) {
	var body struct {
		MessageIDs []string `json:"message_ids"`
	}
	if err := requestJSON(w, r, &body); err != nil {
		httpFailure(w, err)
		return
	}
	if body.MessageIDs == nil || len(body.MessageIDs) > maxOperatorReadBatch {
		httpFailure(w, fmt.Errorf("%w: message_ids must contain at most %d UUIDs", errInvalid, maxOperatorReadBatch))
		return
	}
	for _, id := range body.MessageIDs {
		if !clientID.MatchString(id) {
			httpFailure(w, fmt.Errorf("%w: message_ids must contain only UUIDs", errInvalid))
			return
		}
	}
	if err := s.markOperatorRead(body.MessageIDs); err != nil {
		httpFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) serveAttachment(w http.ResponseWriter, r *http.Request, preview bool) {
	id := r.PathValue("id")
	if !clientID.MatchString(id) {
		httpFailure(w, errAbsent)
		return
	}
	var name, mediaType string
	var content []byte
	if err := s.db.QueryRow(`SELECT a.name,a.media_type,a.content FROM attachments a WHERE a.id=? AND EXISTS (
        SELECT 1 FROM message_attachments link JOIN messages m ON m.id=link.message_id
        WHERE link.attachment_id=a.id AND `+operatorMessageRoomSQL+`)`, id).
		Scan(&name, &mediaType, &content); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = errAbsent
		}
		httpFailure(w, err)
		return
	}
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	disposition, contentType := "attachment", "application/octet-stream"
	if preview {
		contentType = attachmentPreviewType(mediaType, content)
		if contentType == "" {
			respond(w, http.StatusUnsupportedMediaType, map[string]string{"error": "attachment preview is unavailable"})
			return
		}
		disposition = "inline"
	} else if r.URL.Query().Get("download") != "1" {
		switch mediaType {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
			if http.DetectContentType(content) == mediaType {
				disposition, contentType = "inline", mediaType
			}
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": name}))
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(content))
}

func (s *Service) setStop(w http.ResponseWriter, id string, stopped bool) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	var unsettled int
	err := s.write(func(tx *sql.Tx) error {
		var err error
		unsettled, err = updateStop(tx, id, stopped)
		if err == nil && !stopped {
			return s.reconcileProjectWakes(tx, id)
		}
		return err
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	interruptions := 0
	if stopped {
		interruptions = s.cancelProject(id)
	}
	s.signal()
	respond(w, http.StatusOK, map[string]any{"id": id, "admission_stopped": stopped, "unsettled_effects": unsettled, "interruption_requests": interruptions})
}

func updateStop(tx *sql.Tx, id string, stopped bool) (int, error) {
	var wasStopped bool
	if err := tx.QueryRow("SELECT stopped FROM projects WHERE id=?", id).Scan(&wasStopped); errors.Is(err, sql.ErrNoRows) {
		return 0, errAbsent
	} else if err != nil {
		return 0, err
	}
	res, err := tx.Exec("UPDATE projects SET stopped=? WHERE id=?", stopped, id)
	if err != nil {
		return 0, err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, errAbsent
	}
	var unsettled int
	err = tx.QueryRow(`SELECT COUNT(*) FROM jobs j WHERE project_id=? AND status IN ('submitted','running','uncertain')
		AND NOT EXISTS(SELECT 1 FROM project_team_retired x WHERE x.kind='job' AND x.id=j.id)`, id).
		Scan(&unsettled)
	if err != nil {
		return 0, err
	}
	if stopped && !wasStopped {
		if err = stopNotice(tx, id, unsettled); err != nil {
			return 0, err
		}
	}
	return unsettled, nil
}

func (s *Service) decideApproval(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Decision string `json:"decision"`
		Note     string `json:"note"`
	}
	if err := requestJSON(w, r, &body); err != nil {
		httpFailure(w, err)
		return
	}
	if body.Decision != "approved" && body.Decision != "denied" {
		httpFailure(w, fmt.Errorf("%w: decision must be approved or denied", errInvalid))
		return
	}
	body.Note = strings.TrimSpace(body.Note)
	if !utf8.ValidString(body.Note) || len(body.Note) > 4096 {
		httpFailure(w, fmt.Errorf("%w: decision note must be at most 4096 UTF-8 bytes", errInvalid))
		return
	}
	id := r.PathValue("id")
	err := s.writeCurrentRow("approval", id, func(tx *sql.Tx) error {
		var who, project, task, title, request, status string
		err := tx.QueryRow("SELECT requested_by,COALESCE(project_id,''),COALESCE(task_id,''),title,body,status FROM approvals WHERE id=?", id).
			Scan(&who, &project, &task, &title, &request, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return errAbsent
		}
		if err != nil {
			return err
		}
		if status == body.Decision {
			if body.Note != "" {
				var saved string
				err := tx.QueryRow("SELECT note FROM approval_decision_notes WHERE approval_id=?", id).Scan(&saved)
				if errors.Is(err, sql.ErrNoRows) || (err == nil && saved != body.Note) {
					return fmt.Errorf("%w: approval decision note already recorded", errConflict)
				}
				if err != nil {
					return err
				}
			}
			return nil
		}
		if status != "pending" {
			return fmt.Errorf("%w: approval already decided", errConflict)
		}
		if err := persistApprovalDecision(tx, id, body.Decision, body.Note); err != nil {
			return err
		}
		if handled, err := recordSupplementalIntakeDecision(tx, id, body.Decision); handled || err != nil {
			return err
		}
		if handled, err := s.recordPlanRowOperatorDecision(tx, id, body.Decision, body.Note); handled || err != nil {
			return err
		}
		if handled, err := s.recordLocalHoldOperatorDecision(tx, id, body.Decision, body.Note); handled || err != nil {
			return err
		}
		if handled, err := s.resolveRootHoldApproval(tx, id, body.Decision, body.Note); handled || err != nil {
			return err
		}
		a, err := getAgent(tx, who)
		if err != nil {
			return err
		}
		messageID := newID()
		text := rootApprovalAnswerText(body.Decision, title, request, body.Note)
		if err := addMessage(tx, messageID, operator, who, "operator", text, project, task); err != nil {
			return err
		}
		if who == root && project == "" && task == "" {
			if _, err := tx.Exec("INSERT INTO detached_root_decision_receipts(approval_id,decision_message_id) VALUES(?,?)", id, messageID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`UPDATE approval_origins SET decision_id=? WHERE approval_id=? AND decision_id IS NULL`, messageID, id); err != nil {
			return err
		}
		if err := linkProjectApprovalAnswer(tx, id, messageID, body.Decision, body.Note); err != nil {
			return err
		}
		if who == root {
			if handled, err := s.relayReportDecisionAnswer(tx, id, messageID, project, task, text); handled || err != nil {
				return err
			}
			// A detached chat answer carries no project or host authority.
			if project == "" {
				return nil
			}
		}
		kind := "approval_" + body.Decision
		return s.enqueue(tx, a, project, task, messageID, kind, text)
	})
	if err != nil {
		httpFailure(w, err)
		return
	}
	s.signal()
	respond(w, http.StatusOK, map[string]string{"id": id, "status": body.Decision})
}

func requestJSON(w http.ResponseWriter, r *http.Request, value any) error {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return fmt.Errorf("%w: expected application/json", errInvalid)
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 72<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return fmt.Errorf("%w: %v", errInvalid, err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: expected one JSON value", errInvalid)
	}
	return nil
}

func httpFailure(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	var text string
	switch {
	case errors.Is(err, errInvalid):
		status, text = http.StatusBadRequest, err.Error()
	case errors.Is(err, errAbsent):
		status, text = http.StatusNotFound, err.Error()
	case errors.Is(err, errConflict):
		status, text = http.StatusConflict, err.Error()
	default:
		text = "internal service error"
	}
	respond(w, status, map[string]string{"error": text})
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
