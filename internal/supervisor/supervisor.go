package supervisor

import (
	"context"
	"fmt"
	"github.com/Speculative/ostraka/internal/debuglog"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Speculative/ostraka/internal/models"
	agentprompt "github.com/Speculative/ostraka/internal/prompt"
	"github.com/Speculative/ostraka/internal/store"
)

const (
	bootstrapItemContextMaxChars  = 24000
	bootstrapPartialTraceMaxChars = 12000
)

func itemContext(item models.Item) string {
	var sb strings.Builder
	sb.WriteString(item.Title + "\n")
	sb.WriteString(fmt.Sprintf("channel: %s  type: %s  status: %s  mode: %s  created: %s\n\n", item.Channel, item.Type, item.Status, models.NormalizeAgentMode(item.Mode), item.Created.Format(time.RFC3339)))
	if item.Parent != "" {
		sb.WriteString("parent: " + item.Parent + "\n\n")
	}
	if len(item.Mentions) > 0 {
		sb.WriteString("mentions: " + strings.Join(item.Mentions, ", ") + "\n\n")
	}
	sb.WriteString(item.Body)
	for _, turn := range item.Turns {
		sb.WriteString(fmt.Sprintf("\n\n--- %s · %s ---\n%s", turn.Actor, turn.Timestamp.Format(time.RFC3339), turn.Content))
	}
	return sb.String()
}

func relationshipContext(s *store.Store, item models.Item) string {
	if s == nil {
		return ""
	}
	var sb strings.Builder
	if item.Parent != "" {
		if root, err := s.GetItem(item.Parent); err == nil {
			sb.WriteString(fmt.Sprintf("\n--- subthread relationship ---\nroot: %s — %s\n", root.ID, root.Title))
		}
	}
	if item.Parent == "" {
		if all, err := s.ListItemSummaries(store.ListOpts{Parent: &item.ID}); err == nil {
			for _, child := range all {
				if child.Parent == item.ID {
					sb.WriteString(fmt.Sprintf("\nsubthread: %s — %s [%s]", child.ID, child.Title, child.Status))
				}
			}
		}
	}
	if mentions, err := s.MentionedItems(item.ID); err == nil && len(mentions) > 0 {
		sb.WriteString("\nmentions: ")
		for i, mentioned := range mentions {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(mentioned.ID + " — " + mentioned.Title)
		}
	}
	if backlinks, err := s.BacklinkItems(item.ID); err == nil && len(backlinks) > 0 {
		sb.WriteString("\nbacklinks: ")
		for i, backlink := range backlinks {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(backlink.ID + " — " + backlink.Title)
		}
	}
	return sb.String()
}

func boundedItemContext(item models.Item) string {
	full := itemContext(item)
	if len([]rune(full)) <= bootstrapItemContextMaxChars {
		return full
	}
	header := item.Title + "\n" + fmt.Sprintf("channel: %s  type: %s  status: %s  mode: %s\n\n", item.Channel, item.Type, item.Status, models.NormalizeAgentMode(item.Mode))
	body := trimRunes(item.Body, bootstrapItemContextMaxChars/2)
	parts := []string{header + body}
	used := len([]rune(parts[0]))
	omitted := 0
	for i := len(item.Turns) - 1; i >= 0; i-- {
		turn := fmt.Sprintf("\n\n--- %s · %s ---\n%s", item.Turns[i].Actor, item.Turns[i].Timestamp.Format(time.RFC3339), item.Turns[i].Content)
		if used+len([]rune(turn)) > bootstrapItemContextMaxChars {
			omitted++
			continue
		}
		parts = append(parts, turn)
		used += len([]rune(turn))
	}
	// Newest turns were collected backwards; preserve chronological order after
	// the opening body.
	for i, j := 1, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	if omitted > 0 {
		parts = append(parts, fmt.Sprintf("\n\n[Context limit reached: %d earlier reply/replies omitted. Retrieve them with `ostraka item show %s --json` if needed.]", omitted, item.ID))
	}
	return strings.Join(parts, "")
}

func trimRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "\n[opening body truncated]"
}

// partialTraceContext gives a fresh provider session the useful output from
// earlier runs. Partial traces are otherwise only a TUI concern and a new
// provider session would have no way to know that an interrupted or failed
// run had already explored the problem.
func partialTraceContext(partials []models.PartialTrace) string {
	if len(partials) == 0 {
		return ""
	}

	header := "\n\n--- captured partial traces from earlier agent dispatches ---"
	footer := "\n--- end captured partial traces ---"
	available := bootstrapPartialTraceMaxChars - len([]rune(header)) - len([]rune(footer))
	if available <= 0 {
		return ""
	}

	sections := make([]string, 0, len(partials))
	omitted := 0
	used := 0
	for i := len(partials) - 1; i >= 0; i-- {
		partial := partials[i]
		status := partial.Status
		if status == "" {
			status = "retained"
		}
		timestamp := "unknown time"
		if !partial.Timestamp.IsZero() {
			timestamp = partial.Timestamp.Format(time.RFC3339)
		}
		relationship := "standalone; no final agent turn was posted"
		if !partial.TurnTimestamp.IsZero() {
			relationship = "linked to posted turn " + partial.TurnTimestamp.Format(time.RFC3339)
		}
		section := fmt.Sprintf("\n--- partial trace · %s · %s · %s ---\n%s", timestamp, status, relationship, partial.Content)
		sectionRunes := []rune(section)
		remaining := available - used
		if len(sectionRunes) > remaining {
			if len(sections) == 0 && remaining > 0 {
				section = string(sectionRunes[:remaining]) + "\n[partial trace truncated]"
				sections = append(sections, section)
				used = available
			} else {
				omitted++
			}
			continue
		}
		sections = append(sections, section)
		used += len(sectionRunes)
	}

	// We collected newest traces first so that the bounded context always
	// retains the latest failed or interrupted run. Restore recorded order in
	// the prompt for easier comparison with the TUI timeline.
	for i, j := 0, len(sections)-1; i < j; i, j = i+1, j-1 {
		sections[i], sections[j] = sections[j], sections[i]
	}
	if omitted > 0 {
		sections = append(sections, fmt.Sprintf("\n[%d earlier partial trace(s) omitted from bootstrap context; query `ostraka item show <item-id> --include-partial --json` for the complete journal.]", omitted))
	}
	return header + strings.Join(sections, "") + footer
}

func replyCommand(root, itemID string) string {
	return agentprompt.ReplyCommand(filepath.Dir(root), itemID)
}

const queueCapacity = 64
const maxParallelWorkers = 4

type enqueueMsg struct {
	itemID        string
	pending       bool
	control       bool
	mode          models.AgentMode
	goalStartedAt time.Time
	workerID      string
	workerOwner   string
}

// Supervisor drives background agent harnesses, resuming them whenever the
// user submits a turn on an Ostraka item. One Supervisor allows chat dispatches
// to overlap with one another and with one ordinary code dispatch. Explicit
// CODE workers can share that dispatch's slot with their owning parent.
type Supervisor struct {
	root    string
	harness Harness
	store   *store.Store
	queue   chan enqueueMsg
	logger  *log.Logger
	session sessionGuard

	turnInfoMu sync.Mutex
	turnInfo   map[string]TurnInfo
	active     activeTurnGuard

	// A dispatch runs under this context, so Shutdown can end an agent turn
	// that is still in flight. Without it the agent outlives the process that
	// dispatched it, and how long it survives depends on when it next writes
	// to a stdout nobody is reading.
	ctx      context.Context
	cancel   context.CancelFunc
	stopOnce sync.Once
	started  bool
	done     chan struct{}

	busy          busyGuard
	queueMu       sync.Mutex
	pendingQueued map[string]bool

	pauseMu        sync.Mutex
	dispatchPaused bool
}

// busyGuard tracks dispatched items so the UI can ask before quitting out
// from under running turns.
type busyGuard struct {
	mu    sync.Mutex
	items map[string]bool
}

type activeTurn struct {
	itemID    string
	cancel    context.CancelFunc
	interrupt func() error
	requested bool
}

type activeTurnGuard struct {
	mu    sync.Mutex
	turns map[string]*activeTurn
}

// Busy reports an item currently being dispatched, if any.
func (s *Supervisor) Busy() (string, bool) {
	s.busy.mu.Lock()
	defer s.busy.mu.Unlock()
	for itemID := range s.busy.items {
		return itemID, true
	}
	return "", false
}

// DispatchesPaused reports whether the scheduler is holding queued dispatches.
// Goal pauses are durable and do not interrupt provider turns already in
// progress.
func (s *Supervisor) DispatchesPaused() bool {
	s.pauseMu.Lock()
	defer s.pauseMu.Unlock()
	return s.dispatchPaused || s.goalPaused()
}

// DispatchPauseSnapshot returns the process-local pause flag without reading
// the store. UI callers combine it with their loaded goal snapshot so drawing
// a frame never scans and parses every persisted conversation.
func (s *Supervisor) DispatchPauseSnapshot() bool {
	s.pauseMu.Lock()
	defer s.pauseMu.Unlock()
	return s.dispatchPaused
}

func (s *Supervisor) goalPaused() bool {
	if s.store == nil {
		return false
	}
	goal, found, err := s.store.GoalMetadata()
	return err == nil && found && goal.Goal != nil && goal.Goal.Paused
}

// ToggleDispatchPause pauses or resumes new dispatches and returns the new
// state. A pause belongs to the active goal, or to the process if no goal
// is running.
func (s *Supervisor) ToggleDispatchPause() bool {
	s.pauseMu.Lock()
	defer s.pauseMu.Unlock()
	if s.store != nil {
		goal, found, err := s.store.GoalMetadata()
		if err == nil && found && goal.Goal != nil {
			paused := !(s.dispatchPaused || goal.Goal.Paused)
			if err := s.store.SetGoalPaused(goal.ID, goal.Goal.StartedAt, paused); err != nil {
				s.logger.Printf("cannot persist goal pause: %v", err)
				return s.dispatchPaused || goal.Goal.Paused
			}
			s.dispatchPaused = false
			s.wakeScheduler()
			return paused
		}
	}
	s.dispatchPaused = !s.dispatchPaused
	s.wakeScheduler()
	return s.dispatchPaused
}

// pauseGoal holds automatic retries for the interrupted or failed goal.
// Ending that generation releases its pause with the rest of the goal state.
func (s *Supervisor) pauseGoal(goal models.Item) {
	s.pauseMu.Lock()
	defer s.pauseMu.Unlock()
	if err := s.store.SetGoalPaused(goal.ID, goal.Goal.StartedAt, true); err != nil {
		s.logger.Printf("cannot persist goal pause: %v", err)
	}
	s.wakeScheduler()
}

func (s *Supervisor) wakeScheduler() {
	select {
	case s.queue <- enqueueMsg{control: true}:
	default:
	}
}

func (s *Supervisor) setBusy(itemID string, busy bool) {
	s.busy.mu.Lock()
	defer s.busy.mu.Unlock()
	if s.busy.items == nil {
		s.busy.items = make(map[string]bool)
	}
	if busy {
		s.busy.items[itemID] = true
	} else {
		delete(s.busy.items, itemID)
	}
}

func (s *Supervisor) clearActiveTurn(turn *activeTurn) {
	s.active.mu.Lock()
	if s.active.turns[turn.itemID] == turn {
		delete(s.active.turns, turn.itemID)
	}
	s.active.mu.Unlock()
}

// Interrupt asks every active provider turn to stop. Providers with a native
// protocol use it first; each per-turn context is the fallback, which causes
// process cleanup without shutting down the supervisor itself. It is safe and
// successful when idle.
func (s *Supervisor) Interrupt() error {
	return s.interruptTurns("")
}

// InterruptItem stops only the active turn belonging to itemID. A stale or
// idle selection does nothing, including leaving goal scheduling unchanged.
func (s *Supervisor) InterruptItem(itemID string) error {
	if itemID == "" {
		return nil
	}
	return s.interruptTurns(itemID)
}

func (s *Supervisor) interruptTurns(itemID string) error {
	s.active.mu.Lock()
	turns := make([]*activeTurn, 0, len(s.active.turns))
	for _, turn := range s.active.turns {
		if itemID != "" && turn.itemID != itemID {
			continue
		}
		turn.requested = true
		turns = append(turns, turn)
	}
	s.active.mu.Unlock()
	if len(turns) == 0 {
		return nil
	}
	if s.store != nil {
		if goal, found, _ := s.store.GoalMetadata(); found && goal.Goal != nil {
			s.pauseGoal(goal)
		}
	}
	for _, turn := range turns {
		if turn.interrupt != nil {
			if err := turn.interrupt(); err != nil {
				s.logger.Printf("item %s: provider interrupt failed, using process cancellation: %v", turn.itemID, err)
				turn.cancel()
			}
		} else {
			turn.cancel()
		}
	}
	return nil
}

func (s *Supervisor) interruptRequested(turn *activeTurn) bool {
	s.active.mu.Lock()
	defer s.active.mu.Unlock()
	return s.active.turns[turn.itemID] == turn && turn.requested
}

// Shutdown ends any in-flight dispatch and waits for the worker to stop. It is
// what makes "no ostraka process means no dispatch" true rather than likely,
// which is the assumption recoverStaleDispatches makes on the way back up.
// Safe to call more than once, and on a Supervisor that was never started.
func (s *Supervisor) Shutdown() {
	s.stopOnce.Do(func() {
		if s.cancel != nil {
			s.cancel()
		}
		if s.started {
			<-s.done
		}
	})
}

// runContext is the context a dispatch runs under. Tests construct a
// Supervisor directly and never set one; a dispatch with no cancellation is
// the old behaviour, which is the right fallback.
func (s *Supervisor) runContext() context.Context {
	if s.ctx == nil {
		return context.Background()
	}
	return s.ctx
}

// Session returns the provider, model, ID, and last activity time for
// itemID. model is the one the next fresh session would launch with (or the
// one the current session is already running, once a turn has confirmed it);
// it may be "" for the harness's own default.
func (s *Supervisor) Session(itemID string) (provider Provider, model, effort, sessionID string, updatedAt time.Time) {
	s.session.mu.Lock()
	defer s.session.mu.Unlock()
	sf, err := loadItemSession(s.root, itemID)
	if err != nil {
		return ProviderClaude, "", "", "", time.Time{}
	}
	return sf.Provider, sf.Model, sf.Effort, sf.SessionID, sf.UpdatedAt
}

// TurnInfo is the model and context-window usage from an item's most recent
// dispatch. It lives in process memory only, never on disk: it is only ever
// a byproduct of a live turn, so a stale session cannot rederive it anyway.
type TurnInfo struct {
	Model   string
	Context ContextUsage
}

// LastTurnInfo returns itemID's most recent TurnInfo, if a turn has run for
// it since this process started.
func (s *Supervisor) LastTurnInfo(itemID string) (TurnInfo, bool) {
	s.turnInfoMu.Lock()
	defer s.turnInfoMu.Unlock()
	info, ok := s.turnInfo[itemID]
	return info, ok
}

// DispatchError returns the most recent provider failure for itemID. It is
// persisted so the TUI can still show the warning after the transient live
// trace has been removed or the supervisor has been restarted.
func (s *Supervisor) DispatchError(itemID string) (string, bool) {
	message := ReadDispatchError(s.root, itemID)
	return message, message != ""
}

func (s *Supervisor) setTurnInfo(itemID string, info TurnInfo) {
	s.turnInfoMu.Lock()
	defer s.turnInfoMu.Unlock()
	if s.turnInfo == nil {
		s.turnInfo = make(map[string]TurnInfo)
	}
	s.turnInfo[itemID] = info
}

// SessionIsStale reports whether a provider's documented cache-reuse window
// has elapsed for itemID. The TUI uses it to recommend a fresh context, but
// leaves the decision to the user: providers may retain cache entries longer.
func (s *Supervisor) SessionIsStale(itemID string) bool {
	provider, _, _, id, updated := s.Session(itemID)
	return sessionIsStale(sessionFile{Provider: provider, SessionID: id, UpdatedAt: updated}, time.Now())
}

// StartNewSession switches itemID to a fresh harness context, to be launched
// with model on its next dispatch. model may be "" for the harness's own
// default. It is safe to call during a running turn: dispatch will not let
// that old turn overwrite the freshly selected session state when it
// finishes.
func (s *Supervisor) StartNewSession(itemID string, provider Provider, model, effort string) error {
	s.session.mu.Lock()
	defer s.session.mu.Unlock()
	return SelectNextSession(s.root, itemID, provider, model, effort)
}

func (s *Supervisor) PreferredEffort(provider Provider) string {
	effort, _ := loadEffortDefault(s.root, provider)
	return effort
}

// PreferredModel returns the last model explicitly selected for provider.
// New items and the model picker use it until the user chooses another one.
func (s *Supervisor) PreferredModel(provider Provider) string {
	s.session.mu.Lock()
	defer s.session.mu.Unlock()
	model, _ := loadModelDefault(s.root, provider)
	return model
}

// AvailableModels lists the models selectable for a fresh provider session.
func (s *Supervisor) AvailableModels(ctx context.Context, provider Provider) ([]ModelOption, error) {
	return s.harnessFor(provider).AvailableModels(ctx)
}

func (s *Supervisor) harnessFor(provider Provider) Harness {
	if provider == ProviderCodex {
		return newCodexHarness()
	}
	if s.harness != nil {
		return s.harness
	}
	return newClaudeHarness()
}

// New constructs a Supervisor rooted at the given .ostraka directory using
// the default (Claude Code) harness. It recovers unfinished work and pauses
// if there is work waiting at startup. Call Start to launch the scheduler.
func New(root string) *Supervisor {
	os.MkdirAll(supervisorDir(root), 0755) //nolint:errcheck
	ctx, cancel := context.WithCancel(context.Background())
	s := &Supervisor{
		root:   root,
		queue:  make(chan enqueueMsg, queueCapacity),
		logger: newLogger(root),
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	// The store is only used to mark items as being worked on. A failure here
	// is not fatal: dispatching without the marker is better than not
	// dispatching at all, so nil is handled at the call sites.
	if st, err := store.NewStore(root); err == nil {
		s.store = st
	} else {
		s.logger.Printf("no store, status will not be marked during dispatch: %v", err)
	}
	s.recoverStaleDispatches()
	s.dispatchPaused = s.hasStartupWork()
	return s
}

func (s *Supervisor) hasStartupWork() bool {
	if s.store == nil {
		return false
	}
	// Recover child wakes before checking the queue so work saved while the
	// app was closed also waits for Resume.
	s.queueChildActivity()
	goal, found, err := s.store.GoalMetadata()
	if err != nil {
		s.logger.Printf("cannot check startup goal: %v", err)
		return true
	}
	if found && goal.Goal != nil {
		// An already paused goal owns its pause and releases it when ended.
		return !goal.Goal.Paused
	}
	status := models.StatusPendingAgent
	items, err := s.store.ListItemSummaries(store.ListOpts{Status: &status})
	if err != nil {
		s.logger.Printf("cannot check startup queue: %v", err)
		return true
	}
	for _, item := range items {
		if item.Status == status && !item.DispatchHeld && item.Mode != models.AgentModeGoal {
			return true
		}
	}
	return false
}

// recoverStaleDispatches clears state left behind by a run that never finished
// — a kill, a crash, a closed terminal. Both halves of that state agree with
// each other, so the reading pane replays a dead run's trace under a live
// working header until something overwrites it.
//
// This runs in New, before Start launches the worker: nothing can be in flight
// yet, so every live log on disk is by definition an orphan and every
// agent-acknowledged item is one no agent is working on. That reasoning
// assumes one supervisor per root, which is also what the concurrent dispatch
// schedule and per-item session files already assume.
func (s *Supervisor) recoverStaleDispatches() {
	for _, log := range sweepLiveLogs(s.root) {
		if strings.TrimSpace(log.content) != "" && s.store != nil {
			if err := s.store.AppendPartialTrace(log.id, models.PartialTrace{
				Timestamp: time.Now().UTC(),
				Status:    "interrupted",
				Content:   log.content,
			}); err != nil {
				s.logger.Printf("item %s: cannot retain stale partial trace: %v", log.id, err)
			}
		}
		if s.store != nil {
			if _, err := s.store.GetItem(log.id); err == nil {
				if err := s.store.AddActivity(log.id, models.Activity{
					Type:      store.ActivityAgentInterrupted,
					Actor:     models.ActorAgent,
					Result:    "interrupted",
					Timestamp: time.Now().UTC(),
				}); err != nil {
					s.logger.Printf("item %s: cannot record recovered interruption: %v", log.id, err)
				}
			}
		}
		s.logger.Printf("item %s: retained partial trace from an unfinished dispatch", log.id)
	}
	if s.store == nil {
		return
	}
	items, err := s.store.ListItemSummaries(store.ListOpts{})
	if err != nil {
		s.logger.Printf("cannot scan for interrupted dispatches: %v", err)
		return
	}
	for _, item := range items {
		if item.Status != models.StatusAgentAcknowledged && item.DispatchAcknowledgedAt.IsZero() &&
			!(item.DelegationPending() && item.Delegation.StopRequested) {
			continue
		}
		if item.DelegationPending() {
			if err := s.store.FinishWorker(item.ID, item.Delegation.ID, "interrupted"); err != nil {
				s.logger.Printf("item %s: cannot settle interrupted worker: %v", item.ID, err)
			}
			continue
		}
		// Back to pending-agent rather than pending-user: the turn that
		// triggered the dispatch was never answered, so the item is still
		// owed a reply and should be redispatchable.
		if err := s.store.FinishDispatch(item.ID, models.StatusPendingAgent, false); err != nil {
			s.logger.Printf("item %s: cannot clear interrupted dispatch marker: %v", item.ID, err)
			continue
		}
		if item.Status == models.StatusAgentAcknowledged {
			s.logger.Printf("item %s: returned to pending-agent after an unfinished dispatch", item.ID)
		}
	}
}

// Start launches the dispatch scheduler. Safe to call once per Supervisor.
// Non-blocking.
func (s *Supervisor) Start() {
	s.started = true
	go s.run()
}

// Enqueue wakes the scheduler for an already-saved request. With a store,
// polling also recovers pending requests if this notification is dropped.
func (s *Supervisor) Enqueue(itemID string) {
	if s.store != nil {
		s.enqueuePending(itemID)
		return
	}
	select {
	case s.queue <- enqueueMsg{itemID: itemID}:
	default:
		s.logger.Printf("queue full, dropping dispatch for item %s", itemID)
	}
}

// enqueuePending coalesces requests for one item. The latest item contents are
// read when the queued dispatch starts, so multiple writes while a run is
// active need only one follow-up turn.
func (s *Supervisor) enqueuePending(itemID string) {
	s.queueMu.Lock()
	if s.pendingQueued == nil {
		s.pendingQueued = make(map[string]bool)
	}
	if s.pendingQueued[itemID] {
		s.queueMu.Unlock()
		return
	}
	s.pendingQueued[itemID] = true
	s.queueMu.Unlock()
	select {
	case s.queue <- enqueueMsg{itemID: itemID, pending: true}:
	default:
		s.queueMu.Lock()
		delete(s.pendingQueued, itemID)
		s.queueMu.Unlock()
		s.logger.Printf("queue full, dropping pending dispatch for item %s", itemID)
	}
}

// EnqueuePendingActivityRoots wakes the scheduler after a filesystem event.
func (s *Supervisor) EnqueuePendingActivityRoots() {
	s.wakeScheduler()
}

func (s *Supervisor) queueChildActivity() bool {
	defer debuglog.Span("supervisor.scan")()
	parent := ""
	items, err := s.store.ListItemSummaries(store.ListOpts{Parent: &parent})
	if err != nil {
		s.logger.Printf("cannot scan activity roots: %v", err)
		return false
	}
	queued := false
	for _, root := range items {
		wake, err := s.store.QueueChildActivity(root.Item)
		if err != nil {
			s.logger.Printf("cannot queue root %s for child activity: %v", root.ID, err)
		}
		queued = queued || wake
	}
	return queued
}

func (s *Supervisor) run() {
	defer close(s.done)
	ctx := s.runContext()
	finished := make(chan string)
	activeItems := make(map[string]bool)
	activeWorkers := make(map[string]enqueueMsg)
	ordinaryWriter := ""
	var pending []enqueueMsg
	rescanPending := true
	rescanActivity := true
	// Poll the store for durable requests even without a watcher notification.
	// A goal can also continue from pending-user.
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	activityTicker := time.NewTicker(2 * time.Second)
	defer activityTicker.Stop()

	finish := func(itemID string) {
		delete(activeItems, itemID)
		delete(activeWorkers, itemID)
		if ordinaryWriter == itemID {
			ordinaryWriter = ""
		}
	}
	launch := func(msg enqueueMsg) {
		activeItems[msg.itemID] = true
		if msg.workerID != "" {
			activeWorkers[msg.itemID] = msg
		} else if msg.mode != models.AgentModeChat {
			ordinaryWriter = msg.itemID
		}
		go func() {
			s.dispatch(msg)
			finished <- msg.itemID
		}()
	}
	canWrite := func(msg enqueueMsg) bool {
		owner := msg.workerOwner
		if msg.workerID == "" {
			if ordinaryWriter != "" {
				return false
			}
			owner = msg.itemID
		} else if ordinaryWriter != "" && ordinaryWriter != owner {
			return false
		}
		for _, worker := range activeWorkers {
			if worker.mode == models.AgentModeCode && worker.workerOwner != owner {
				return false
			}
		}
		return true
	}

	for {
		// Shutdown prevents new dispatches, then waits for every active provider
		// turn to unwind so Shutdown retains its old join semantics.
		if ctx.Err() != nil {
			pending = nil
			if len(activeItems) == 0 {
				return
			}
			finish(<-finished)
			continue
		}

		if rescanActivity && s.store != nil {
			rescanActivity = false
			queued := s.queueChildActivity()
			rescanPending = rescanPending || queued
		}
		started := false
		s.pauseMu.Lock()
		var goal models.Item
		var goalActive bool
		var goalErr error
		if s.store != nil {
			var found bool
			goal, found, goalErr = s.store.GoalMetadata()
			goalActive = found && goal.Goal != nil
		}
		if goalActive && !goal.Goal.Paused && !s.dispatchPaused {
			// Children are single-turn delegates. Queue them before the parent's
			// next continuation so serialized code work can actually make progress.
			if goal.Parent == "" {
				status := models.StatusPendingAgent
				items, _ := s.store.ListItemSummaries(store.ListOpts{Parent: &goal.ID, Status: &status})
				for _, child := range items {
					if child.Parent != goal.ID || child.Status != models.StatusPendingAgent || child.DispatchHeld || activeItems[child.ID] {
						continue
					}
					queued := false
					for _, msg := range pending {
						if msg.itemID == child.ID {
							queued = true
							break
						}
					}
					if !queued {
						pending = append(pending, enqueueMsg{itemID: child.ID, mode: child.Mode})
					}
				}
			}
		}
		if rescanPending && s.store != nil {
			rescanPending = false
			status := models.StatusPendingAgent
			items, err := s.store.ListItemSummaries(store.ListOpts{Status: &status})
			if err != nil {
				s.logger.Printf("cannot recover pending dispatches: %v", err)
			}
			queued := make(map[string]bool, len(pending))
			for _, msg := range pending {
				queued[msg.itemID] = true
			}
			for _, item := range items {
				if item.Status != status || item.DispatchHeld || activeItems[item.ID] || queued[item.ID] || (goalActive && item.ID == goal.ID) {
					continue
				}
				pending = append(pending, enqueueMsg{itemID: item.ID})
			}
		}
		if goalActive && !activeItems[goal.ID] && store.GoalDispatchReady(goal) && !s.dispatchPaused {
			queued := false
			for _, msg := range pending {
				if msg.itemID == goal.ID {
					queued = true
					break
				}
			}
			if !queued {
				pending = append(pending, enqueueMsg{itemID: goal.ID, mode: models.AgentModeGoal, goalStartedAt: goal.Goal.StartedAt})
			}
		}
		if !s.dispatchPaused && !(goalActive && goal.Goal.Paused) && goalErr == nil {
			for i, msg := range pending {
				if !msg.goalStartedAt.IsZero() && (!goalActive || goal.ID != msg.itemID || !goal.Goal.StartedAt.Equal(msg.goalStartedAt)) {
					pending = append(pending[:i], pending[i+1:]...)
					started = true // discard the stale continuation, then re-evaluate
					break
				}
				// An active turn can still publish a pending status on unwind.
				if activeItems[msg.itemID] {
					continue
				}
				// Re-read lifecycle and mode because they can change while queued.
				if s.store != nil {
					item, err := s.store.GetItem(msg.itemID)
					if err != nil ||
						(msg.goalStartedAt.IsZero() && (item.Status != models.StatusPendingAgent || item.DispatchHeld)) ||
						(!msg.goalStartedAt.IsZero() && !store.GoalDispatchReady(item)) {
						pending = append(pending[:i], pending[i+1:]...)
						started = true
						break
					}
					if item.Mode == models.AgentModeGoal && item.Goal == nil {
						continue
					}
					if goalActive && !store.GoalAllows(goal, item) {
						continue
					}
					msg.mode = item.DispatchMode()
					if item.DelegationPending() {
						if item.Delegation.StopRequested {
							if err := s.store.FinishWorker(item.ID, item.Delegation.ID, "stopped"); err != nil {
								s.logger.Printf("item %s: cannot settle stopped worker: %v", item.ID, err)
								continue
							}
							pending = append(pending[:i], pending[i+1:]...)
							rescanActivity = true
							rescanPending = true
							started = true
							break
						}
						if len(activeWorkers) >= maxParallelWorkers {
							continue
						}
						msg.workerID = item.Delegation.ID
						msg.workerOwner = item.Parent
					}
				}

				// Only explicit CODE workers can share the write slot with
				// their parent or with one another.
				if msg.mode != models.AgentModeChat && !canWrite(msg) {
					continue
				}
				pending = append(pending[:i], pending[i+1:]...)
				launch(msg)
				started = true
				break
			}
		}
		s.pauseMu.Unlock()
		if started {
			continue
		}

		select {
		case <-ctx.Done():
			continue
		case <-ticker.C:
			rescanPending = true
			for id, request := range activeWorkers {
				item, err := s.store.GetItem(id)
				if err == nil && item.DelegationPending() && item.Delegation.ID == request.workerID && item.Delegation.StopRequested {
					s.active.mu.Lock()
					turn := s.active.turns[id]
					s.active.mu.Unlock()
					if turn != nil {
						turn.cancel()
					}
				}
			}
		case <-activityTicker.C:
			rescanActivity = true
		case result := <-finished:
			finish(result)
			rescanActivity = true
		case msg, ok := <-s.queue:
			if !ok {
				return
			}
			if msg.control {
				rescanActivity = true
				continue
			}
			if msg.pending {
				s.queueMu.Lock()
				delete(s.pendingQueued, msg.itemID)
				s.queueMu.Unlock()
			}
			duplicate := false
			for i, queued := range pending {
				if s.store != nil && queued.itemID == msg.itemID {
					// An explicit request must survive cancellation of a queued
					// automatic goal continuation. It reads current state at admission.
					if msg.goalStartedAt.IsZero() && !queued.goalStartedAt.IsZero() {
						pending[i] = msg
					}
					duplicate = true
					break
				}
			}
			if !duplicate {
				pending = append(pending, msg)
			}
		}
	}
}

func (s *Supervisor) finishDispatch(itemID string, status models.Status, held bool) {
	if s.store != nil {
		if err := s.store.FinishDispatch(itemID, status, held); err != nil {
			s.logger.Printf("item %s: cannot clear acknowledged marker: %v", itemID, err)
		}
	}
}

func (s *Supervisor) dispatch(msg enqueueMsg) {
	defer debuglog.Span("supervisor.dispatch", "item", msg.itemID)()
	var beforeTurns int
	var dispatchItem models.Item
	haveDispatchItem := false
	if s.store == nil {
		s.logger.Printf("item %s: no store available", msg.itemID)
	}
	// Clear before marking, not after: the pane renders the live log only for
	// an acknowledged item, so an item that is acknowledged while a previous
	// log still exists shows that log as though it were this run's. The
	// startup sweep cannot cover this — a log can be orphaned after startup by
	// a clear that failed, or by another process writing under the same root.
	live := newLiveLog(s.root, msg.itemID)
	live.clear()
	startedAt := time.Now().UTC()
	runStarted := false
	partialStatus := "interrupted"
	workerOutcome := "interrupted"
	defer func() {
		if runStarted {
			s.retainPartialTrace(msg.itemID, beforeTurns, startedAt, partialStatus, ReadLive(s.root, msg.itemID))
		}
		live.clear()
		defer s.setBusy(msg.itemID, false)
		if runStarted && msg.workerID != "" {
			if err := s.store.FinishWorker(msg.itemID, msg.workerID, workerOutcome); err != nil {
				s.logger.Printf("item %s: cannot settle worker: %v", msg.itemID, err)
			}
		}
	}()

	var activities []models.Activity
	if s.store != nil {
		item, err := s.store.AdmitScheduledDispatch(msg.itemID, msg.mode, msg.goalStartedAt, msg.workerID)
		if err != nil {
			s.logger.Printf("item %s: cannot mark acknowledged: %v", msg.itemID, err)
			return
		}
		if item.ID == "" {
			s.logger.Printf("item %s: skipping dispatch; status, mode or goal changed", msg.itemID)
			return
		}
		dispatchItem = item
		haveDispatchItem = true
		beforeTurns = len(item.Turns)
		activities, _ = s.store.PendingActivities(msg.itemID)
	}
	runStarted = true
	s.session.mu.Lock()
	sf, err := prepareItemSession(s.root, msg.itemID)
	s.session.mu.Unlock()
	if err != nil {
		s.logger.Printf("item %s: failed to load session, starting fresh with Claude: %v", msg.itemID, err)
		sf = sessionFile{Provider: ProviderClaude}
	}

	if e := writeCurrentModel(s.root, msg.itemID, ModelSelection{Provider: sf.Provider, Model: sf.Model, Effort: sf.Effort}); e != nil {
		s.logger.Printf("item %s: cannot record current model: %v", msg.itemID, e)
	}
	if sf.SessionID == "" {
		s.logger.Printf("item %s: dispatching (fresh %s session)", msg.itemID, sf.Provider)
		if s.store != nil {
			if activityErr := s.store.AddActivity(msg.itemID, models.Activity{
				Type:      store.ActivityAgentSessionStarted,
				Result:    string(sf.Provider),
				Model:     sf.Model,
				Effort:    sf.Effort,
				Actor:     models.ActorAgent,
				Timestamp: time.Now().UTC(),
				Handled:   true,
			}); activityErr != nil {
				s.logger.Printf("item %s: cannot record session start: %v", msg.itemID, activityErr)
			}
		}
	} else {
		s.logger.Printf("item %s: dispatching (%s session %s)", msg.itemID, sf.Provider, sf.SessionID)
	}

	harness := s.harnessFor(sf.Provider)
	turnCtx, turnCancel := context.WithCancel(s.runContext())
	turnCtx = withAgentItemID(turnCtx, msg.itemID)
	active := &activeTurn{itemID: msg.itemID, cancel: turnCancel}
	if interruptible, ok := harness.(interruptibleHarness); ok {
		active.interrupt = interruptible.Interrupt
	}
	s.active.mu.Lock()
	if s.active.turns == nil {
		s.active.turns = make(map[string]*activeTurn)
	}
	s.active.turns[msg.itemID] = active
	s.active.mu.Unlock()
	defer turnCancel()
	defer s.clearActiveTurn(active)

	// The marker makes the working header visible before the provider emits
	// its first display-worthy event (often after an initial reasoning phase).
	live.start()
	if err := clearDispatchError(s.root, msg.itemID); err != nil {
		s.logger.Printf("item %s: cannot clear previous dispatch error: %v", msg.itemID, err)
	}
	s.setBusy(msg.itemID, true)

	var userTurns []string
	if haveDispatchItem && sf.SessionID != "" {
		userTurns = unseenUserTurns(dispatchItem, sf.PromptedTurns)
	}
	executionMode := models.NormalizeAgentMode(msg.mode)
	if msg.mode == "" && haveDispatchItem {
		executionMode = models.NormalizeAgentMode(dispatchItem.Mode)
	}
	prompt := agentprompt.NudgeForMode(msg.itemID, executionMode, userTurns, activities)
	if sf.SessionID == "" {
		instructions, brief := "", ""
		context := fmt.Sprintf("Ostraka item %s could not be read.", msg.itemID)
		if s.store != nil {
			instructions, _ = s.store.ProjectInstructions()
			brief, _ = s.store.ProjectBrief()
			if haveDispatchItem {
				item := dispatchItem
				item.Mode = executionMode
				context = boundedItemContext(item)
				if partials, partialErr := s.store.ListPartialTraces(item.ID); partialErr == nil {
					context += partialTraceContext(partials)
				} else {
					s.logger.Printf("item %s: cannot load partial traces for bootstrap context: %v", item.ID, partialErr)
				}
				context += relationshipContext(s.store, item)
			}
		}
		prompt = agentprompt.BootstrapForMode(msg.itemID, instructions, brief, context, replyCommand(s.root, msg.itemID), executionMode, activities)
	}
	if haveDispatchItem && s.previousDispatchMissedReply(dispatchItem) {
		prompt += agentprompt.MissingReplyGuidance(replyCommand(s.root, msg.itemID))
	}
	if haveDispatchItem && executionMode == models.AgentModeGoal && dispatchItem.Goal != nil {
		prompt += agentprompt.GoalGuidance(dispatchItem, agentprompt.EndGoalCommand(filepath.Dir(s.root), dispatchItem.ID))
	}
	if haveDispatchItem && dispatchItem.DelegationPending() {
		prompt += agentprompt.WorkerGuidance(dispatchItem)
	} else if haveDispatchItem && dispatchItem.Parent == "" {
		prompt += agentprompt.DelegationGuidance(filepath.Dir(s.root), dispatchItem.ID, executionMode)
	}
	result, err := harness.RunTurn(turnCtx, prompt, sf.SessionID, sf.Model, sf.Effort, live.append)
	if err == nil && result.IsError {
		err = fmt.Errorf("%s: turn failed: %s", sf.Provider, turnErrorText(result))
	}
	if result.Model != "" {
		if e := writeCurrentModel(s.root, msg.itemID, ModelSelection{Provider: sf.Provider, Model: result.Model, Effort: sf.Effort}); e != nil {
			s.logger.Printf("item %s: cannot record resolved model: %v", msg.itemID, e)
		}
	}
	userInterrupted := s.interruptRequested(active)
	shuttingDown := s.runContext().Err() != nil
	interrupted := userInterrupted || turnCtx.Err() != nil
	if interrupted && err == nil {
		// A provider may acknowledge an interrupt with a normal-looking
		// completion envelope. The user's stop request still means this run did
		// not produce a reply that should hand the item back to them.
		err = context.Canceled
	}
	if result.Model != "" || result.Context.UsedTokens > 0 || result.Context.WindowTokens > 0 {
		model := result.Model
		// Codex's usage notification does not include the resolved model. The
		// selected session model is still the best label available for the
		// footer, and usage should not disappear just because that label is
		// absent from the provider result.
		if model == "" {
			model = sf.Model
		}
		s.setTurnInfo(msg.itemID, TurnInfo{Model: model, Context: result.Context})
	}
	if err != nil {
		if !interrupted && executionMode == models.AgentModeGoal && s.store != nil && dispatchItem.Goal != nil {
			s.pauseGoal(dispatchItem)
		}
		if interrupted {
			partialStatus = "interrupted"
		} else {
			partialStatus = "failed"
		}
		authenticationFailure := !interrupted && isAuthenticationFailure(err, result.IsAuthenticationError)
		if authenticationFailure {
			err = authenticationFailureError(err)
		}
		if interrupted {
			s.logger.Printf("item %s: turn interrupted; retaining session recovery", msg.itemID)
			if clearErr := clearDispatchError(s.root, msg.itemID); clearErr != nil {
				s.logger.Printf("item %s: cannot clear dispatch error after interrupt: %v", msg.itemID, clearErr)
			}
		} else {
			s.logger.Printf("item %s: dispatch failed: %v", msg.itemID, err)
			if writeErr := writeDispatchError(s.root, msg.itemID, err); writeErr != nil {
				s.logger.Printf("item %s: cannot persist dispatch error: %v", msg.itemID, writeErr)
			}
		}
		// Put it back in a stable state so it doesn't sit forever showing as
		// in-progress for a run that is already over. An intentional interrupt
		// and an authentication failure need user action; other operational
		// failures remain work owed by the agent and can be retried.
		nextStatus := models.StatusPendingAgent
		if userInterrupted || (!shuttingDown && interrupted) || authenticationFailure {
			nextStatus = models.StatusPendingUser
		}
		if msg.workerID == "" {
			s.finishDispatch(msg.itemID, nextStatus, !interrupted)
		} else {
			workerOutcome = partialStatus
		}
		// A turn cut short still happened: the provider has a session holding
		// whatever the agent did before it was stopped. Persisting the id is
		// what stops the resume cursor rewinding past that work — the id is
		// known from the stream's opening event, long before the result.
		s.persistSession(msg.itemID, sf, result.SessionID, beforeTurns)
		return
	}
	partialStatus = "completed"
	if clearErr := clearDispatchError(s.root, msg.itemID); clearErr != nil {
		s.logger.Printf("item %s: cannot clear dispatch error after success: %v", msg.itemID, clearErr)
	}
	postedAgentTurn := false
	if s.store != nil {
		if content := strings.TrimSpace(result.TrailingText); content != "" {
			if recoverErr := s.store.RecoverAgentTurn(msg.itemID, content, beforeTurns); recoverErr != nil {
				s.logger.Printf("item %s: cannot recover reply from provider output: %v", msg.itemID, recoverErr)
			}
		}
		if item, readErr := s.store.GetItem(msg.itemID); readErr == nil {
			for i := beforeTurns; i < len(item.Turns); i++ {
				if item.Turns[i].Actor == models.ActorAgent {
					postedAgentTurn = true
					break
				}
			}
		}
	}
	if postedAgentTurn && len(activities) > 0 {
		ids := make([]string, len(activities))
		for i, activity := range activities {
			ids[i] = activity.ID
		}
		if err := s.store.MarkActivitiesHandled(msg.itemID, ids); err != nil {
			s.logger.Printf("item %s: cannot mark child activities handled: %v", msg.itemID, err)
		}
	}
	if msg.workerID != "" {
		workerOutcome = "replied"
		if !postedAgentTurn {
			workerOutcome = "no-reply"
		}
	} else if len(activities) > 0 && !postedAgentTurn {
		s.finishDispatch(msg.itemID, models.StatusPendingAgent, true)
	} else {
		s.finishDispatch(msg.itemID, models.StatusPendingUser, false)
	}
	s.persistSession(msg.itemID, sf, result.SessionID, beforeTurns)
	s.logger.Printf("item %s: dispatch complete (session=%s is_error=%v duration_ms=%d cost_usd=%.4f num_turns=%d model=%s context_used=%d context_window=%d)",
		msg.itemID, result.SessionID, result.IsError, result.DurationMs, result.TotalCostUSD, result.NumTurns,
		result.Model, result.Context.UsedTokens, result.Context.WindowTokens)
}

// retainPartialTrace moves the completed live buffer into durable item state.
// A trace is attached to the latest newly-posted agent turn when one exists;
// interrupted and failed runs without a reply remain standalone timeline
// entries. The activity event is separate so an interruption stays visible
// even when its provider emitted no output; the same marker is used for any
// other no-turn run that emitted no trace to retain.
func (s *Supervisor) retainPartialTrace(itemID string, beforeTurns int, startedAt time.Time, status, content string) {
	if s.store == nil {
		return
	}
	content = strings.TrimSpace(content)
	var turnTimestamp time.Time
	if item, err := s.store.GetItem(itemID); err == nil {
		for i := beforeTurns; i < len(item.Turns); i++ {
			if item.Turns[i].Actor == models.ActorAgent {
				turnTimestamp = item.Turns[i].Timestamp
			}
		}
	}
	if content != "" {
		if err := s.store.AppendPartialTrace(itemID, models.PartialTrace{
			Timestamp:     startedAt,
			TurnTimestamp: turnTimestamp,
			Status:        status,
			Content:       content,
		}); err != nil {
			s.logger.Printf("item %s: cannot retain partial trace: %v", itemID, err)
		}
	}
	if turnTimestamp.IsZero() && content == "" && status != "interrupted" {
		if err := s.store.AddActivity(itemID, models.Activity{
			Type:      store.ActivityAgentEndedWithoutFinalResponse,
			Actor:     models.ActorAgent,
			Result:    status,
			Timestamp: time.Now().UTC(),
		}); err != nil {
			s.logger.Printf("item %s: cannot record no-final-response marker: %v", itemID, err)
		}
	}
	if status == "interrupted" {
		if err := s.store.AddActivity(itemID, models.Activity{
			Type:      store.ActivityAgentInterrupted,
			Actor:     models.ActorAgent,
			Result:    status,
			Timestamp: time.Now().UTC(),
		}); err != nil {
			s.logger.Printf("item %s: cannot record interruption activity: %v", itemID, err)
		}
	}
}

// persistSession advances the provider resume ID and the item-turn boundary
// included in its prompt, but only if the dispatched session is still
// selected: the user may have started a fresh session mid-turn, and the
// finishing turn must not resurrect the old.
func (s *Supervisor) persistSession(itemID string, dispatched sessionFile, sessionID string, promptedTurns int) {
	if sessionID == "" {
		return
	}
	s.session.mu.Lock()
	saveErr := mutateSessions(s.root, func(sessions *sessionsFile) error {
		current := itemSession(*sessions, itemID)
		if sameSessionState(current, dispatched) {
			sessions.Sessions[itemID] = sessionFile{
				Provider: dispatched.Provider, Model: dispatched.Model, Effort: dispatched.Effort,
				SessionID: sessionID, PromptedTurns: intPointer(promptedTurns), UpdatedAt: time.Now().UTC(),
			}
		}
		return nil
	})
	s.session.mu.Unlock()
	if saveErr != nil {
		s.logger.Printf("item %s: failed to persist session id %s: %v", itemID, sessionID, saveErr)
	}
}

func unseenUserTurns(item models.Item, promptedTurns *int) []string {
	start := 0
	if promptedTurns != nil && *promptedTurns >= 0 && *promptedTurns <= len(item.Turns) {
		start = *promptedTurns
	} else {
		// A saved session from before turn cursors existed has already seen all
		// history through its last agent reply. Preserve any user turns after
		// that boundary without replaying the whole conversation.
		for i := len(item.Turns) - 1; i >= 0; i-- {
			if item.Turns[i].Actor == models.ActorAgent {
				start = i + 1
				break
			}
		}
	}
	var unseen []string
	for _, turn := range item.Turns[start:] {
		if turn.Actor == models.ActorUser {
			unseen = append(unseen, turn.Content)
		}
	}
	return unseen
}

func sameSessionState(a, b sessionFile) bool {
	return a.Provider == b.Provider &&
		a.Model == b.Model &&
		a.Effort == b.Effort &&
		a.SessionID == b.SessionID &&
		a.UpdatedAt.Equal(b.UpdatedAt) &&
		equalIntPointers(a.PromptedTurns, b.PromptedTurns)
}

func equalIntPointers(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func intPointer(value int) *int {
	return &value
}
