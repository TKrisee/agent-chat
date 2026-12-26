package store

import (
	"encoding/json"
	"errors"
	"strings"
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
	Push        string `json:"push"`
	PushAllowed bool   `json:"pushAllowed"`
	// CreatedFolder is set when Slop Machine created the main folder, which
	// Remove then deletes; otherwise Remove restores it.
	CreatedFolder bool `json:"createdFolder"`
	// BackupBranch is where Remove saves an added folder's state.
	BackupBranch string              `json:"backupBranch"`
	MCPServers   map[string]MCPRoles `json:"mcpServers,omitempty"`
	Profile      string              `json:"profile,omitempty"`
	Launch       *LaunchPreview      `json:"launch,omitempty"`
	// FolderBehind is how many finished changes the project's folder doesn't
	// have yet. The server adds it.
	FolderBehind int    `json:"folderBehind,omitempty"`
	Detail       string `json:"detail,omitempty"`
	// Folders lists every member, the main folder first.
	Folders []ProjectFolder `json:"folders"`
	// Rules hold for all work on the project, the oldest first.
	Rules      []Rule            `json:"rules"`
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Initials   string            `json:"initials"`
	Color      int               `json:"color"`
	Folder     string            `json:"folder"`
	Status     string            `json:"status"`
	StatusText string            `json:"statusText"`
	Milestone  *MilestoneSummary `json:"milestone"`
	Rev        int               `json:"rev"`
}

// FolderUpdate is what came of bringing the finished work into the project's
// folder. Files are the customer's own that are in the way, and Programs have
// the folder open.
type FolderUpdate struct {
	Files    []string `json:"files,omitempty"`
	Programs []string `json:"programs,omitempty"`
	Note     string   `json:"note,omitempty"`
}

// RemoveBackupBranch is the one local branch where Remove saves an imported
// folder's state.
func RemoveBackupBranch(projectID string) string {
	short := strings.ToLower(strings.TrimPrefix(projectID, "project-"))
	return "slop-machine/before-remove-" + short[:min(8, len(short))]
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

// appAuthor writes the messages that come from the app itself.
var appAuthor = Author{Kind: "app", ID: "app", Name: "App"}

type ReplyRef struct {
	MessageID     string `json:"messageId"`
	Seq           int64  `json:"-"`
	AuthorName    string `json:"authorName"`
	AuthorKind    string `json:"authorKind"`
	Excerpt       string `json:"excerpt"`
	HasAttachment bool   `json:"hasAttachment"`
}

// ChoiceAction marks a message to an agent that is a press on their question.
const ChoiceAction = "choice"

// ProjectAction marks what the operator pressed. An answer without an option
// is one they typed.
type ProjectAction struct {
	Kind            string `json:"kind"`
	SourceMessageID string `json:"sourceMessageId,omitempty"`
	OptionID        string `json:"optionId,omitempty"`
}

// Reaction is an emoji on a message, by the agent it names or by the customer.
type Reaction struct {
	Emoji string `json:"emoji"`
	By    string `json:"by,omitempty"`
}

type MessageEdit struct {
	At             time.Time `json:"at"`
	ConsumedBefore bool      `json:"consumedBefore"`
}

type Message struct {
	Skill       string       `json:"skill,omitempty"`
	Detail      string       `json:"detail,omitempty"`
	ID          string       `json:"id"`
	ClientID    string       `json:"clientId,omitempty"`
	ChannelID   string       `json:"channelId"`
	Author      Author       `json:"author"`
	At          time.Time    `json:"at"`
	Kind        string       `json:"kind"`
	Text        string       `json:"text"`
	ReplyTo     *ReplyRef    `json:"replyTo,omitempty"`
	Ping        bool         `json:"ping"`
	MentionsMe  bool         `json:"mentionsMe"`
	Attachments []Attachment `json:"attachments"`
	// Collection are files of other messages that this one gives as one download.
	Collection []Attachment `json:"collection,omitempty"`
	// Folder is one on this computer that the message has a button for.
	Folder           string         `json:"folder,omitempty"`
	Reactions        []Reaction     `json:"reactions"`
	Card             *MessageCard   `json:"card,omitempty"`
	ProjectChannelID string         `json:"projectChannelId,omitempty"`
	ThreadOf         string         `json:"threadOf,omitempty"`
	TargetMemberID   string         `json:"targetMemberId,omitempty"`
	Action           *ProjectAction `json:"action,omitempty"`
	// Waiting is an operator message or press in a project chat that isn't handled yet.
	Waiting bool         `json:"waiting,omitempty"`
	Pinned  bool         `json:"pinned,omitempty"`
	Deleted bool         `json:"deleted,omitempty"`
	Edited  *MessageEdit `json:"edited,omitempty"`
	Seq     int64        `json:"seq"`
}

type SendInput struct {
	Skill          string         `json:"skill,omitempty"`
	ClientID       string         `json:"clientId"`
	ChannelID      string         `json:"channelId"`
	Text           string         `json:"text"`
	ReplyTo        string         `json:"replyTo,omitempty"`
	Ping           bool           `json:"ping"`
	AttachmentIDs  []string       `json:"attachmentIds"`
	TargetMemberID string         `json:"targetMemberId,omitempty"`
	Action         *ProjectAction `json:"-"`
}

type ProjectInput struct {
	Name   string
	Folder string
	// Extra are the project's other folders, and CommonDir the repository of
	// its own, when a request names existing ones.
	Extra     []ProjectFolder
	CommonDir string
	// State is the engine's first state for the project, saved with it.
	State func(Project, Channel) ([]byte, error)
}

type ProjectProgress struct {
	Detail             string
	Status, StatusText string
	Milestone          *MilestoneSummary
	Rev                int
}

type DeliveryInput struct {
	Folders                   []DeliveryFolder
	Launch                    *LaunchSpec
	ProjectID                 string
	Commit, Name, Title, Text string
	Milestone, Total          int
	TryIt                     []string
	ChangedFiles              []string
	Done, MergedCheckSkipped  bool
	Check                     *CheckSummary
}

type MessageCard struct {
	Type string `json:"type"`
	*DeliveryCard
	*PartCheckCard
	*PlanCard
	*ReplanCard
	*QuestionCard
}

type QuestionOption struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Detail string `json:"detail"`
}

type QuestionCard struct {
	// Start makes this the project's start card; Question then says what the
	// Lead understood.
	Start *StartCard `json:"start,omitempty"`
	// WaitingParts are the plan's parts that wait for the answer, by plan ID;
	// a blocking question without any holds all the work.
	WaitingParts      []string           `json:"waitingParts,omitempty"`
	Permission        *PermissionRequest `json:"permission,omitempty"`
	PermissionGranted bool               `json:"permissionGranted,omitempty"`
	FolderPicker      bool               `json:"folderPicker,omitempty"`
	Question          string             `json:"question"`
	// Setup is what the operator does to set up what the Lead asks for.
	Setup           []SetupStep      `json:"setup,omitempty"`
	Assumption      string           `json:"assumption"`
	Continuing      string           `json:"continuing"`
	Blocking        bool             `json:"blocking"`
	Options         []QuestionOption `json:"options,omitempty"`
	Answered        string           `json:"answered,omitempty"`
	AnswerMessageID string           `json:"answerMessageId,omitempty"`
	// Changes and CommitMessage carry the operator's uncommitted files a
	// card asks about, and the Lead's message for the Commit choice.
	Changes       []ChangedFile `json:"changes,omitempty"`
	CommitMessage string        `json:"commitMessage,omitempty"`
}

// SetupStep is one thing the operator does. It is done once the project can
// use the MCP server it is for.
type SetupStep struct {
	Text   string  `json:"text"`
	Server *string `json:"server,omitempty"`
	Done   bool    `json:"done,omitempty"`
}

// StartCard is what the customer agrees to by pressing Start.
type StartCard struct {
	Existing string `json:"existing,omitempty"`
	Adding   string `json:"adding,omitempty"`
	First    string `json:"first"`
	Assuming string `json:"assuming"`
	Installs string `json:"installs,omitempty"` // the programs Start lets the app install, in words
	Programs string `json:"programs,omitempty"` // their names, with spaces between
}

// ChangedFile is one of the operator's uncommitted files: its path in the
// project and Git's state of it (modified, added, deleted, untracked,
// unmerged or pointer).
type ChangedFile struct {
	Path  string `json:"path"`
	State string `json:"state"`
}

type DeliveryFolder struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Path   string `json:"path"`
	Commit string `json:"commit,omitempty"`
}

type DeliveryCard struct {
	Title              string           `json:"title"`
	Folders            []DeliveryFolder `json:"folders,omitempty"`
	Milestone          int              `json:"milestone"`
	Commit             string           `json:"commit"`
	Folder             string           `json:"folder"`
	TryIt              []string         `json:"tryIt"`
	ChangedFiles       []string         `json:"changedFiles,omitempty"`
	Check              *CheckSummary    `json:"check,omitempty"`
	MergedCheckSkipped bool             `json:"mergedCheckSkipped,omitempty"`
}

type CheckSummary struct {
	Command    string `json:"cmd"`
	TreeID     string `json:"treeId,omitempty"`
	OutputTail string `json:"outputTail,omitempty"`
	ExitCode   *int   `json:"exit"`
	Passed     bool   `json:"ok"`
}

type PartCheckCard struct {
	Part string `json:"part"`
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
	Revision   int
	Milestone  int
	Milestones []Milestone
	Parts      []Part
	Keep       []string
}

type Milestone struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Index     int    `json:"index"`
	Name      string `json:"name,omitempty"` // a few words
	Title     string `json:"title"`          // what it delivers
	State     string `json:"state"`
	Clock            // while any of its workers worked
}

type Part struct {
	ID           string   `json:"id"`
	ProjectID    string   `json:"projectId"`
	Title        string   `json:"title"`
	Status       string   `json:"status"`
	Worker       string   `json:"worker,omitempty"`
	Provider     string   `json:"provider,omitempty"`
	Model        string   `json:"model,omitempty"`
	Effort       string   `json:"effort,omitempty"`
	CheckCommand string   `json:"checkCommand,omitempty"`
	Note         string   `json:"note,omitempty"`
	Milestone    int      `json:"milestone"`
	Requirements []string `json:"requirements,omitempty"`
	Skills       []string `json:"skills,omitempty"`
	Worktree     string   `json:"worktree,omitempty"`
	// WaitsFor is what a stopped part rests for until its status changes:
	// another part of the plan or an open question, by ID.
	WaitsFor string `json:"waitsFor,omitempty"`
	// Folder names the member a part changes in a multi-folder project.
	Folder string `json:"folder,omitempty"`
}

type Member struct {
	ID        string `json:"id"`
	ProjectID string `json:"projectId"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Effort    string `json:"effort,omitempty"`
	State     string `json:"state"`
	Doing     string `json:"doing,omitempty"`
	Clock            // a worker's time on its part
}

type PartCheckInput struct {
	ProjectID, PartID string
	Check             CheckSummary
}

type PartMessageInput struct {
	ProjectID, PartID, ClientID, Text string
	Author                            Author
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
	Detail          string
	ChannelID       string
	ClientID        string
	Title           string
	Text            string
	ReplyTo         string // the message it is about
	TargetMemberID  string // the member who acts on it
	Skill           string // the command it gives that member
	Folder          string // one its button opens
	MentionOperator bool
}

type Event struct {
	Seq  int64
	Type string
	Data json.RawMessage
}

type Snapshot struct {
	Activity   map[string]Activity  `json:"activity"`
	Seq        int64                `json:"seq"`
	Me         User                 `json:"me"`
	Projects   []Project            `json:"projects"`
	Channels   []Channel            `json:"channels"`
	Messages   map[string][]Message `json:"messages"`
	Parts      []Part               `json:"parts"`
	Milestones []Milestone          `json:"milestones"`
	Members    []Member             `json:"members"`
	Inbox      []InboxItem          `json:"inbox"`
	Usage      []ProviderUsage      `json:"usage"`
	Settings   Settings             `json:"settings"`
	Reactions  []string             `json:"reactions"` // the operator's emojis, most used first
}

type ProviderStatus struct {
	Provider    string          `json:"provider"`
	Installed   bool            `json:"installed"`
	Version     string          `json:"version"`
	Note        string          `json:"note"`
	SignInState string          `json:"signInState,omitempty"`
	Models      []ProviderModel `json:"models,omitempty"`
}

type ProviderModel struct {
	Efforts   []string `json:"efforts,omitempty"`
	ID        string   `json:"id"`
	Label     string   `json:"label"`
	IsDefault bool     `json:"isDefault,omitempty"`
}

type Storage struct {
	AppDataGB   float64  `json:"appDataGB"`
	FreeGB      float64  `json:"freeGB"`
	FreeFloorGB *float64 `json:"freeFloorGB,omitempty"`
	AtFreeFloor *bool    `json:"atFreeFloor,omitempty"`
}

type CostProfile struct {
	LeadModel      string   `json:"leadModel,omitempty"`
	LeadModelAuto  bool     `json:"leadModelAuto,omitempty"`
	CheapModelAuto bool     `json:"cheapModelAuto,omitempty"`
	Models         []string `json:"models"`
	MaxEffort      string   `json:"maxEffort"`
	LeadEffort     string   `json:"leadEffort"`
	CheapModel     string   `json:"cheapModel,omitempty"`
}

const DefaultPort = 47800

type Settings struct {
	AllowPush            bool                   `json:"allowPush"`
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
	ReservePct           map[string]int         `json:"reservePct"` // by provider
	WorkerLimit          int                    `json:"workerLimit"`
	Notifications        string                 `json:"notifications"`
	StartOnLogin         bool                   `json:"startOnLogin"`
	KeepAwake            bool                   `json:"keepAwake"`
	CheckUpdates         bool                   `json:"checkUpdates"`
	Providers            []ProviderStatus       `json:"providers"`
	Storage              Storage                `json:"storage"`
}

func defaultSettings() Settings {
	return Settings{
		Chatter:              "chatty",
		Port:                 DefaultPort,
		Profile:              "balanced",
		Profiles:             map[string]CostProfile{},
		ProjectsDir:          defaultProjectsDirectory(),
		SwitchWorkersOnLimit: true,
		ReservePct:           map[string]int{"codex": 5, "claude": 5},
		WorkerLimit:          4,
		Notifications:        "mentions_deliveries",
		StartOnLogin:         true,
		KeepAwake:            true,
		CheckUpdates:         true,
		Providers:            []ProviderStatus{},
	}
}

type UsageWindow struct {
	Name     string  `json:"name"`
	UsedPct  float64 `json:"usedPct"`
	ResetsAt string  `json:"resetsAt,omitempty"`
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
}
