package models

import "time"

type Channel string
type ItemType string
type Status string
type Actor string
type AgentMode string

const (
	AgentModeCode AgentMode = "code"
	AgentModeChat AgentMode = "chat"
	AgentModeGoal AgentMode = "goal"
)

// NormalizeAgentMode maps missing or unknown legacy values to code mode,
// preserving the supervisor's original serialized execution behavior.
func NormalizeAgentMode(mode AgentMode) AgentMode {
	if mode == AgentModeChat || mode == AgentModeGoal {
		return mode
	}
	return AgentModeCode
}

// ValidAgentMode reports whether mode is supported by the item schema.
func ValidAgentMode(mode AgentMode) bool {
	return mode == AgentModeCode || mode == AgentModeChat || mode == AgentModeGoal
}

const (
	ChannelInbox Channel = "inbox"
)

const (
	TypeThread ItemType = "thread"
	TypeDoc    ItemType = "doc"
)

const (
	StatusBacklog      Status = "backlog"
	StatusActive       Status = "active"
	StatusPendingUser  Status = "pending-user"
	StatusPendingAgent Status = "pending-agent"
	StatusProposed     Status = "proposed"
	// StatusAgentAcknowledged sits between pending-agent and the agent's
	// reply: the supervisor sets it when a dispatch starts, so a turn that is
	// being worked on is distinguishable from one still sitting in the queue.
	StatusAgentAcknowledged Status = "agent-acknowledged"
	StatusArchived          Status = "archived"
)

const (
	ActorUser  Actor = "user"
	ActorAgent Actor = "agent"
)

var Channels = []Channel{ChannelInbox}

// ValidChannel reports whether channel is part of the supported item schema.
func ValidChannel(channel Channel) bool {
	return channel == ChannelInbox
}

var TerminalStatuses = map[Status]bool{
	StatusArchived: true,
}

// AcceptsDispatchRequest identifies live work that a user turn can queue.
func AcceptsDispatchRequest(status Status) bool {
	switch status {
	case StatusActive, StatusPendingUser, StatusPendingAgent, StatusAgentAcknowledged:
		return true
	}
	return false
}

// UserSettableStatuses returns the statuses a user may choose directly. Other
// statuses describe supervisor-owned transitions or dedicated workflows and
// must only be reached through those paths.
func UserSettableStatuses() []Status {
	return []Status{
		StatusBacklog,
		StatusActive,
		StatusPendingUser,
		StatusArchived,
	}
}

// UserSettableStatus reports whether status may be supplied through a public
// create or status-change interface.
func UserSettableStatus(status Status) bool {
	for _, allowed := range UserSettableStatuses() {
		if status == allowed {
			return true
		}
	}
	return false
}

// NormalizeStatus maps statuses written by older Ostraka versions onto the
// current lifecycle. "done" and "archived" were behaviorally identical, so
// archived is now the single terminal status.
func NormalizeStatus(status Status) Status {
	if status == "done" {
		return StatusArchived
	}
	return status
}

type Turn struct {
	AcknowledgedAt time.Time
	Actor          Actor
	Timestamp      time.Time
	Content        string
}

// ConversationTime places a reply at the point its dispatch saw the conversation.
// Timestamp remains the posting/completion time and the stable turn identity.
func (t Turn) ConversationTime() time.Time {
	if t.Actor == ActorAgent && !t.AcknowledgedAt.IsZero() {
		return t.AcknowledgedAt
	}
	return t.Timestamp
}

// ReviewAnchor identifies the selected code context for a review thread. The
// excerpt is copied into durable item turns when the discussion is submitted.
// Review anchors describe the current attachment; individual messages may
// retain their own earlier anchor as discussion context.
type ReviewAnchor struct {
	File      string `json:"file"`
	Side      string `json:"side"` // old or new
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Excerpt   string `json:"excerpt"`
}

// ReviewMessage is a comment, reply, or agent-authored attachment note.
// Submitted user messages have already been copied into an item user turn;
// Recorded agent messages have been copied into an item agent turn.
type ReviewMessage struct {
	ID          string        `json:"id"`
	Actor       Actor         `json:"actor"`
	Kind        string        `json:"kind,omitempty"` // comment or attachment
	Content     string        `json:"content"`
	Anchor      *ReviewAnchor `json:"anchor,omitempty"`
	CreatedAt   time.Time     `json:"created_at"`
	Submitted   bool          `json:"submitted,omitempty"`
	SubmittedAt time.Time     `json:"submitted_at,omitempty"`
	Recorded    bool          `json:"recorded,omitempty"`
}

// ReviewThread has a review-scoped, stable number. Numbers are allocated
// monotonically and are never reused, including after a thread is detached.
type ReviewThread struct {
	Number   int             `json:"number"`
	Anchor   *ReviewAnchor   `json:"anchor,omitempty"`
	Messages []ReviewMessage `json:"messages"`
}

// ReviewBatch is a recoverable user submission. Its receipt marker makes a
// retry safe if the item turn was written immediately before a process crash.
type ReviewBatch struct {
	ID          string    `json:"id"`
	MessageIDs  []string  `json:"message_ids"`
	Content     string    `json:"content"`
	CreatedAt   time.Time `json:"created_at"`
	Submitted   bool      `json:"submitted,omitempty"`
	SubmittedAt time.Time `json:"submitted_at,omitempty"`
}

// Review is an active discussion attached to exactly one Ostraka item.
// Finishing removes the review object after all drafts and replies are durable
// in that item's turns.
type Review struct {
	CommitRequested  bool           `json:"commit_requested,omitempty"`
	CommitBaseHead   string         `json:"commit_base_head,omitempty"`
	CompletionCommit string         `json:"completion_commit,omitempty"`
	ID               string         `json:"id"`
	ItemID           string         `json:"item_id"`
	CreatedAt        time.Time      `json:"created_at"`
	UpdatedAt        time.Time      `json:"updated_at"`
	NextThreadNumber int            `json:"next_thread_number"`
	Threads          []ReviewThread `json:"threads"`
	Batches          []ReviewBatch  `json:"batches,omitempty"`
}

// PartialTrace is the provider output captured while an agent turn was in
// flight. It is deliberately separate from Turn: a provider can emit useful
// work and then be interrupted (or fail) before it posts a substantive turn.
// TurnTimestamp links a completed trace to the agent turn it preceded; a zero
// value leaves it as a standalone partial response in the timeline.
type PartialTrace struct {
	ID            string    `json:"id"`
	Timestamp     time.Time `json:"timestamp"`
	TurnTimestamp time.Time `json:"turn_timestamp,omitempty"`
	Status        string    `json:"status"`
	Content       string    `json:"content"`
}

// Activity is structured metadata about a related conversation. Activities
// are persisted separately from turns so lifecycle notifications do not
// masquerade as something a user or agent said.
type Activity struct {
	ID            string    `json:"id"`
	Type          string    `json:"type"`
	ChildID       string    `json:"child_id,omitempty"`
	ChildTitle    string    `json:"child_title,omitempty"`
	ItemID        string    `json:"item_id,omitempty"`
	ItemTitle     string    `json:"item_title,omitempty"`
	PreviousTitle string    `json:"previous_title,omitempty"`
	Group         string    `json:"group,omitempty"`
	PreviousGroup string    `json:"previous_group,omitempty"`
	FromRootID    string    `json:"from_root_id,omitempty"`
	ToRootID      string    `json:"to_root_id,omitempty"`
	Result        string    `json:"result,omitempty"`
	Model         string    `json:"model,omitempty"`
	Effort        string    `json:"effort,omitempty"`
	Actor         Actor     `json:"actor"`
	Timestamp     time.Time `json:"timestamp"`
	Handled       bool      `json:"handled"`
	TurnContent   string    `json:"turn_content,omitempty"`
	TurnTimestamp time.Time `json:"turn_timestamp,omitzero"`
	GoalStartedAt time.Time `json:"goal_started_at,omitempty"`
}

// Goal records the initiating user turn independently of bounded prompt history.
// A goal-mode item with no Goal is armed, awaiting its first user turn.
type Goal struct {
	Paused    bool      `json:"paused,omitempty" yaml:"paused,omitempty"`
	Prompt    string    `json:"prompt" yaml:"prompt"`
	StartedAt time.Time `json:"started_at" yaml:"started_at"`
}

// ItemProjection describes a list snapshot without conversation text. It is
// derived state, never written to Markdown or exposed in item JSON.
type ItemProjection struct {
	SourceHash        string
	TurnCount         int
	LastActor         Actor
	LastActivity      time.Time
	LastAgentActivity time.Time
}

// HasAgentReplySince reports whether the current trace has a posted reply.
func (item Item) HasAgentReplySince(startedAt time.Time) bool {
	if startedAt.IsZero() {
		return false
	}
	for i := len(item.Turns) - 1; i >= 0; i-- {
		if item.Turns[i].Actor == ActorAgent {
			return !item.Turns[i].Timestamp.Before(startedAt)
		}
	}
	return false
}

// StatusOnActivation preserves running work and queues an unanswered item.
func (item Item) StatusOnActivation() Status {
	switch item.Status {
	case StatusAgentAcknowledged, StatusPendingAgent:
		return item.Status
	}
	if item.DispatchHeld {
		return StatusPendingAgent
	}
	if item.Projection != nil {
		if item.Projection.TurnCount == 0 || item.Projection.LastActor == ActorUser {
			return StatusPendingAgent
		}
	} else if len(item.Turns) == 0 || item.Turns[len(item.Turns)-1].Actor == ActorUser {
		return StatusPendingAgent
	}
	return StatusActive
}

// Delegation is the latest parent-managed request on a direct child.
type Delegation struct {
	QueuedAt      time.Time `json:"queued_at" yaml:"queued_at"`
	ID            string    `json:"id" yaml:"id"`
	Assignment    string    `json:"assignment" yaml:"assignment"`
	Mode          AgentMode `json:"mode,omitempty" yaml:"mode,omitempty"`
	StopRequested bool      `json:"stop_requested,omitempty" yaml:"stop_requested,omitempty"`
	Outcome       string    `json:"outcome,omitempty" yaml:"outcome,omitempty"`
}

func (item Item) DelegationPending() bool {
	return item.Delegation != nil && item.Delegation.Outcome == ""
}

func (item Item) DispatchMode() AgentMode {
	if item.DelegationPending() {
		if item.Delegation.Mode == AgentModeCode {
			return AgentModeCode
		}
		return AgentModeChat
	}
	return NormalizeAgentMode(item.Mode)
}

type Item struct {
	Delegation *Delegation
	Projection *ItemProjection `json:"-"`

	DispatchAcknowledgedAt time.Time
	// ActivityWakeAfter limits automatic child wakes. Older notifications
	// remain available when the item is explicitly dispatched.
	ActivityWakeAfter time.Time
	// DispatchHeld keeps an unsuccessful request pending until it is retried.
	DispatchHeld bool
	ID           string
	Channel      Channel
	Type         ItemType
	Status       Status
	Goal         *Goal
	Mode         AgentMode
	Created      time.Time
	Parent       string // empty if none
	// Group is an optional planning classification. Roots persist it in
	// frontmatter; stores populate it on children from their root.
	Group string
	// Mentions contains item IDs found in the item's body and turns. It is
	// derived from text and is never persisted as a second edge index.
	Mentions []string
	// Backlinks contains IDs of items whose text mentions this item. Stores
	// populate it when listing items; GetItem leaves it empty because finding
	// backlinks requires scanning the collection.
	Backlinks []string
	// Title is a single line: it is the item's label in list views, where a
	// multi-line one would crowd out every other row. Body carries the
	// opening description at whatever length it needs.
	Title string
	Body  string
	Turns []Turn
}
