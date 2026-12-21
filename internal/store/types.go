package store

import (
	"encoding/json"
	"errors"
	"time"
)

const OperatorID = "operator"
const ShopID = "shop"

var (
	ErrInvalid     = errors.New("invalid request")
	ErrNotFound    = errors.New("record not found")
	ErrUnsupported = errors.New("unsupported request")
)

type User struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Initials string `json:"initials"`
}

type MilestoneSummary struct {
	Index int    `json:"index"`
	Total int    `json:"total"`
	Title string `json:"title"`
}

type Project struct {
	ProjectWorkspace
	MCPServers map[string]MCPRoles `json:"mcpServers,omitempty"`
	Profile    string              `json:"profile,omitempty"`
	Launch     *LaunchPreview      `json:"launch,omitempty"`
	Detail     string              `json:"detail,omitempty"`
	// Folders lists every member, the main folder first, once a project has
	// more than one. It is omitted for single-folder projects.
	Folders    []ProjectFolder   `json:"folders,omitempty"`
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Initials   string            `json:"initials"`
	Color      int               `json:"color"`
	Folder     string            `json:"folder"`
	Status     string            `json:"status"`
	StatusText string            `json:"statusText"`
	Milestone  *MilestoneSummary `json:"milestone"`
	Rev        int               `json:"rev"`
	OwnerID    string            `json:"ownerId"`
}

type Channel struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	ProjectID   string `json:"projectId,omitempty"`
	PartID      string `json:"partId,omitempty"`
	Title       string `json:"title"`
	Unread      int    `json:"unread"`
	Mentions    int    `json:"mentions"`
	LastReadSeq int64  `json:"lastReadSeq"`
}

type Author struct {
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

type ReplyRef struct {
	MessageID      string `json:"messageId"`
	AuthorName     string `json:"authorName"`
	AuthorInitials string `json:"authorInitials"`
	AuthorKind     string `json:"authorKind"`
	Excerpt        string `json:"excerpt"`
	HasAttachment  bool   `json:"hasAttachment"`
}

type ProjectAction struct {
	Kind            string `json:"kind"`
	SourceMessageID string `json:"sourceMessageId,omitempty"`
	OptionID        string `json:"optionId,omitempty"`
}

type MessageEdit struct {
	At             time.Time `json:"at"`
	ConsumedBefore bool      `json:"consumedBefore"`
}

type Reaction struct {
	Emoji string `json:"emoji"`
	Count int    `json:"count"`
	Mine  bool   `json:"mine"`
}

type MessageRouting struct {
	State       string `json:"state"`
	RecipientID string `json:"recipientId,omitempty"`
	Note        string `json:"note,omitempty"`
}

type MessageSteering struct {
	Into   string `json:"into"`
	During string `json:"during"`
}

type Message struct {
	Skill            string           `json:"skill,omitempty"`
	SkillID          string           `json:"-"`
	SkillVersion     string           `json:"-"`
	Detail           string           `json:"detail,omitempty"`
	ID               string           `json:"id"`
	ClientID         string           `json:"clientId,omitempty"`
	ChannelID        string           `json:"channelId"`
	Author           Author           `json:"author"`
	RequesterID      string           `json:"requesterId,omitempty"`
	At               time.Time        `json:"at"`
	Kind             string           `json:"kind"`
	Text             string           `json:"text"`
	ReplyTo          *ReplyRef        `json:"replyTo,omitempty"`
	Ping             bool             `json:"ping"`
	MentionsMe       bool             `json:"mentionsMe"`
	Attachments      []any            `json:"attachments"`
	Reactions        []any            `json:"reactions"`
	Card             *MessageCard     `json:"card,omitempty"`
	ProjectChannelID string           `json:"projectChannelId,omitempty"`
	ThreadOf         string           `json:"threadOf,omitempty"`
	TargetMemberID   string           `json:"targetMemberId,omitempty"`
	Action           *ProjectAction   `json:"action,omitempty"`
	Routing          *MessageRouting  `json:"routing,omitempty"`
	Steered          *MessageSteering `json:"steered,omitempty"`
	Pinned           bool             `json:"pinned,omitempty"`
	Deleted          bool             `json:"deleted,omitempty"`
	Edited           *MessageEdit     `json:"edited,omitempty"`
	Seq              int64            `json:"seq"`
}

type SendInput struct {
	invocationSource string
	Skill            string         `json:"skill,omitempty"`
	ClientID         string         `json:"clientId"`
	ChannelID        string         `json:"channelId"`
	Text             string         `json:"text"`
	ReplyTo          string         `json:"replyTo,omitempty"`
	Ping             bool           `json:"ping"`
	AttachmentIDs    []string       `json:"attachmentIds"`
	ThreadOf         string         `json:"threadOf,omitempty"`
	TargetMemberID   string         `json:"targetMemberId,omitempty"`
	Action           *ProjectAction `json:"-"`
}

type ProjectInput struct {
	Name   string
	Folder string
}

type ProjectProgress struct {
	Detail             string
	Status, StatusText string
	Milestone          *MilestoneSummary
	Rev                int
}

type DeliveryInput struct {
	PartialKey                        string
	Folders                           []DeliveryFolder
	Launch                            *LaunchSpec
	Detail                            string
	ProjectID, ChannelID, RequesterID string
	Folder, Commit, Title, Text       string
	Milestone, Total                  int
	HowToRun, TryIt                   []string
	ChangedFiles                      []string
	Done, MergedCheckSkipped          bool
	Check                             *CheckSummary
}

type MessageCard struct {
	Type string `json:"type"`
	*DeliveryCard
	*PartCheckCard
	*PlanCard
	*ReplanCard
	*QuestionCard
	*AttentionCard
	// Consult is serialized flat beside "type" by MarshalJSON; its field
	// names overlap QuestionCard and AttentionCard, so it is not embedded.
	Consult *ConsultCard `json:"-"`
}

// ConsultCard records one agent-to-agent exchange: a worker consulting
// another part, or a lead-requested cross-model review.
type ConsultCard struct {
	Kind     string           `json:"kind"`
	Asker    ConsultParty     `json:"asker"`
	About    *ConsultPart     `json:"about,omitempty"`
	Answerer *ConsultModel    `json:"answerer,omitempty"`
	Question string           `json:"question"`
	Answer   string           `json:"answer,omitempty"`
	Status   string           `json:"status"`
	Reason   string           `json:"reason,omitempty"`
	Finding  string           `json:"finding,omitempty"`
	Snapshot *ConsultSnapshot `json:"snapshot,omitempty"`
}

type ConsultParty struct {
	Name      string `json:"name"`
	PartID    string `json:"partId,omitempty"`
	PartTitle string `json:"partTitle,omitempty"`
	Provider  string `json:"provider,omitempty"`
	Model     string `json:"model,omitempty"`
}

type ConsultPart struct {
	PartID    string `json:"partId"`
	PartTitle string `json:"partTitle"`
}

type ConsultModel struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type ConsultSnapshot struct {
	Revision     string `json:"revision"`
	PendingEdits bool   `json:"pendingEdits"`
}

func (c MessageCard) MarshalJSON() ([]byte, error) {
	if c.Type == "consult" && c.Consult != nil {
		return json.Marshal(struct {
			Type string `json:"type"`
			*ConsultCard
		}{c.Type, c.Consult})
	}
	type plain MessageCard
	return json.Marshal(plain(c))
}

func (c *MessageCard) UnmarshalJSON(data []byte) error {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return err
	}
	if head.Type == "consult" {
		var consult ConsultCard
		if err := json.Unmarshal(data, &consult); err != nil {
			return err
		}
		*c = MessageCard{Type: head.Type, Consult: &consult}
		return nil
	}
	type plain MessageCard
	return json.Unmarshal(data, (*plain)(c))
}

type QuestionOption struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Detail string `json:"detail"`
}

type QuestionCard struct {
	HomePermissionTicket string           `json:"homePermissionTicket,omitempty"`
	Question             string           `json:"question"`
	Assumption           string           `json:"assumption"`
	Continuing           string           `json:"continuing"`
	Blocking             bool             `json:"blocking"`
	Options              []QuestionOption `json:"options,omitempty"`
	Answered             string           `json:"answered,omitempty"`
	AnswerMessageID      string           `json:"answerMessageId,omitempty"`
}

type AttentionCard struct {
	Kind       string `json:"kind"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	NeedsReply bool   `json:"needsReply"`
}

type DeliveryFolder struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	Commit  string `json:"commit,omitempty"`
	Pending bool   `json:"pending,omitempty"`
}

type DeliveryCard struct {
	Folders            []DeliveryFolder `json:"folders,omitempty"`
	Pending            bool             `json:"pending,omitempty"`
	Milestone          int              `json:"milestone"`
	Title              string           `json:"title"`
	Commit             string           `json:"commit"`
	Folder             string           `json:"folder"`
	HowToRun           []string         `json:"howToRun"`
	TryIt              []string         `json:"tryIt"`
	ChangedFiles       []string         `json:"changedFiles,omitempty"`
	Check              *CheckSummary    `json:"check,omitempty"`
	MergedCheckSkipped bool             `json:"mergedCheckSkipped,omitempty"`
}

type CheckSummary struct {
	Command     string `json:"cmd"`
	TreeID      string `json:"treeId,omitempty"`
	OutputTail  string `json:"outputTail,omitempty"`
	MergeCommit string `json:"mergeCommit,omitempty"`
	ExitCode    *int   `json:"exit"`
	Passed      bool   `json:"ok"`
}

type PartCheckCard struct {
	Part  string `json:"part"`
	Stage string `json:"stage"`
	CheckSummary
}

type PlanCard struct {
	Rev   int        `json:"rev"`
	Parts []PlanPart `json:"parts"`
}

type ReplanCard struct {
	Kept      []string `json:"kept"`
	Cancelled []string `json:"cancelled"`
	Added     []string `json:"added"`
}

type PlanPart struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

type ProjectPlan struct {
	Brief       string
	Assumptions []string
	Revision    int
	Milestone   int
	Milestones  []Milestone
	Parts       []Part
	Keep        []string
}

type Milestone struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Index     int    `json:"index"`
	Title     string `json:"title"`
	State     string `json:"state"`
}

type Part struct {
	Effort       string   `json:"effort,omitempty"`
	Detail       string   `json:"detail,omitempty"`
	ID           string   `json:"id"`
	ProjectID    string   `json:"projectId"`
	Title        string   `json:"title"`
	Status       string   `json:"status"`
	Worker       string   `json:"worker,omitempty"`
	Provider     string   `json:"provider,omitempty"`
	Model        string   `json:"model,omitempty"`
	CheckCommand string   `json:"checkCommand,omitempty"`
	LastCmd      string   `json:"lastCmd,omitempty"`
	Note         string   `json:"note,omitempty"`
	Milestone    int      `json:"milestone"`
	Try          int      `json:"try"`
	MaxTries     int      `json:"maxTries"`
	Requirements []string `json:"requirements,omitempty"`
	Skills       []string `json:"skills,omitempty"`
	Worktree     string   `json:"worktree,omitempty"`
}

type Member struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	State     string `json:"state"`
	Doing     string `json:"doing,omitempty"`
}

type PartCheckInput struct {
	ProjectID, PartID, ReceiptID, Stage string
	Check                               CheckSummary
}

type PartMessageInput struct {
	ProjectID, PartID, ClientID, Text string
	Author                            Author
	Images                            []WorkerImage
}

type InboxItem struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"projectId,omitempty"`
	ChannelID string    `json:"channelId"`
	MessageID string    `json:"messageId"`
	Kind      string    `json:"kind"`
	Title     string    `json:"title"`
	Preview   string    `json:"preview"`
	At        time.Time `json:"at"`
	Unread    bool      `json:"unread"`
	Resolved  bool      `json:"resolved"`
}

type AppMessageInput struct {
	ProjectChannelID string
	Detail           string
	ChannelID        string
	RequesterID      string
	ClientID         string
	Title            string
	Text             string
	MentionOperator  bool
	// Consult posts a consult card (message kind "consult") instead of a
	// plain app message.
	Consult *ConsultCard
}

type Event struct {
	Seq  int64
	Type string
	Data json.RawMessage
}

type Snapshot struct {
	Activity   map[string]string    `json:"activity"`
	Seq        int64                `json:"seq"`
	Me         User                 `json:"me"`
	Projects   []Project            `json:"projects"`
	Channels   []Channel            `json:"channels"`
	Messages   map[string][]Message `json:"messages"`
	Parts      []Part               `json:"parts"`
	Milestones []Milestone          `json:"milestones"`
	Members    []Member             `json:"members"`
	Inbox      []InboxItem          `json:"inbox"`
	Usage      []any                `json:"usage"`
	Settings   Settings             `json:"settings"`
}

type ProviderStatus struct {
	Provider     string          `json:"provider"`
	Installed    bool            `json:"installed"`
	Version      string          `json:"version"`
	SignedIn     bool            `json:"signedIn"`
	Note         string          `json:"note"`
	SignInState  string          `json:"signInState,omitempty"`
	SandboxState string          `json:"sandboxState,omitempty"`
	Models       []ProviderModel `json:"models,omitempty"`
}

type ProviderModel struct {
	Efforts       []string `json:"efforts,omitempty"`
	DefaultEffort string   `json:"defaultEffort,omitempty"`
	ID            string   `json:"id"`
	Label         string   `json:"label"`
	IsDefault     bool     `json:"isDefault,omitempty"`
}

type Storage struct {
	AppDataGB   float64  `json:"appDataGB"`
	CacheGB     float64  `json:"cacheGB"`
	FreeGB      float64  `json:"freeGB"`
	FreeFloorGB *float64 `json:"freeFloorGB,omitempty"`
	AtFreeFloor *bool    `json:"atFreeFloor,omitempty"`
}

type AppRuntimeStatus struct {
	Login string `json:"login,omitempty"`
	Awake string `json:"awake,omitempty"`
	Note  string `json:"note,omitempty"`
}

type ProviderReserves struct {
	Codex  int `json:"codex"`
	Claude int `json:"claude"`
}

func (r ProviderReserves) For(provider string) int {
	switch provider {
	case "codex":
		return r.Codex
	case "claude":
		return r.Claude
	default:
		return 0
	}
}

type CostProfile struct {
	LeadModel         string   `json:"leadModel,omitempty"`
	LeadModelAuto     bool     `json:"leadModelAuto,omitempty"`
	CheapModelAuto    bool     `json:"cheapModelAuto,omitempty"`
	Models            []string `json:"models"`
	MaxEffort         string   `json:"maxEffort"`
	LeadEffort        string   `json:"leadEffort"`
	CheapModel        string   `json:"cheapModel,omitempty"`
	DisableCheapModel bool     `json:"disableCheapModel,omitempty"`
}

const DefaultPort = 47800

type Settings struct {
	Chatter              string                 `json:"chatter"`
	StartPort            int                    `json:"startPort,omitempty"`
	Port                 int                    `json:"port"`
	ActivePort           int                    `json:"activePort,omitempty"`
	AppVersion           string                 `json:"appVersion,omitempty"`
	AppCommit            string                 `json:"appCommit,omitempty"`
	FreeFloorGB          *int                   `json:"freeFloorGB"`
	Profile              string                 `json:"profile"`
	Profiles             map[string]CostProfile `json:"profiles"`
	ProjectsDir          string                 `json:"projectsDir"`
	SwitchWorkersOnLimit bool                   `json:"switchWorkersOnLimit"`
	ReservePct           ProviderReserves       `json:"reservePct"`
	WorkerLimit          int                    `json:"workerLimit"`
	Notifications        string                 `json:"notifications"`
	StartOnLogin         bool                   `json:"startOnLogin"`
	KeepAwake            bool                   `json:"keepAwake"`
	CheckUpdates         bool                   `json:"checkUpdates"`
	CacheCapGB           int                    `json:"cacheCapGB"`
	Providers            []ProviderStatus       `json:"providers"`
	Storage              Storage                `json:"storage"`
	AppRuntime           *AppRuntimeStatus      `json:"appRuntime,omitempty"`
}

func defaultSettings() Settings {
	return Settings{
		Chatter:              "chatty",
		Port:                 DefaultPort,
		Profile:              "balanced",
		Profiles:             map[string]CostProfile{},
		ProjectsDir:          defaultProjectsDirectory(),
		SwitchWorkersOnLimit: true,
		ReservePct:           ProviderReserves{Codex: 5, Claude: 5},
		WorkerLimit:          4,
		Notifications:        "mentions_deliveries",
		StartOnLogin:         true,
		KeepAwake:            true,
		CheckUpdates:         true,
		CacheCapGB:           10,
		Providers:            []ProviderStatus{},
	}
}

type UsageWindow struct {
	Name       string  `json:"name"`
	UsedPct    float64 `json:"usedPct"`
	ResetsAt   string  `json:"resetsAt,omitempty"`
	ObservedAt string  `json:"observedAt,omitempty"`
	Fresh      *bool   `json:"fresh,omitempty"`
}

type ProviderUsage struct {
	Provider   string        `json:"provider"`
	Windows    []UsageWindow `json:"windows"`
	ReservePct int           `json:"reservePct"`
	AtReserve  bool          `json:"atReserve"`
	Fresh      bool          `json:"fresh"`
	ObservedAt string        `json:"observedAt,omitempty"`
}

type RuntimeView struct {
	Providers []ProviderStatus
	Storage   Storage
	Usage     []ProviderUsage
	App       *AppRuntimeStatus
}
