package tui

import (
	"context"
	"fmt"
	"github.com/Speculative/ostraka/internal/debuglog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
	"unsafe"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/Speculative/ostraka/internal/reviewdiff"
	"github.com/Speculative/ostraka/internal/store"
	"github.com/Speculative/ostraka/internal/supervisor"

	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/fsnotify/fsnotify"
)

// ── messages ─────────────────────────────────────────────────────────────────

// itemsLoadedMsg carries the rows for a view plus the count it is suppressing,
// so the list can report the hidden ones instead of dropping them silently.
// generation prevents an older asynchronous snapshot from repainting over a
// newer refresh.
type itemsLoadedMsg struct {
	summaries     bool
	items         []models.Item
	allItems      []models.Item
	backlogOrder  []string
	childOrders   map[string][]string
	hiddenBacklog int
	view          listView
	showBacklog   bool
	generation    uint64
}
type statusSavedMsg struct {
	before models.Item
	item   models.Item
	queue  bool
	err    error
}
type watchEventMsg struct{ liveOnly bool }

// Periodic verified reads recover a missed filesystem notification.
const indexReconcileInterval = 30 * time.Second

type indexReconcileMsg struct{}

func indexReconcileTick() tea.Cmd {
	return tea.Tick(indexReconcileInterval, func(time.Time) tea.Msg { return indexReconcileMsg{} })
}

type errMsg error
type draftCheckpointMsg struct{ sequence int }
type draftSafetyMsg struct{}
type conversationScrollMsg struct {
	origin     int
	target     int
	startedAt  time.Time
	now        time.Time
	duration   time.Duration
	generation uint64
}

type reviewDiffLoadedMsg struct {
	diff       reviewdiff.Diff
	generation uint64
	err        error
}

// modelsLoadedMsg carries the result of fetching a provider's AvailableModels
// for the modeSessionModel popup. provider is included so a stale response
// (the user backed out and picked a different provider before this arrived)
// can be told apart from the one the popup is currently showing.
type modelsLoadedMsg struct {
	provider supervisor.Provider
	models   []supervisor.ModelOption
	err      error
}

// supervisorClient is the small part of the agent supervisor the TUI needs.
// Keeping the UI against this seam lets the program-level teatest suite drive
// real user flows without starting a provider process.
type supervisorClient interface {
	Enqueue(string)
	Session(string) (supervisor.Provider, string, string, string, time.Time)
	SessionIsStale(string) bool
	LastTurnInfo(string) (supervisor.TurnInfo, bool)
	DispatchError(string) (string, bool)
	PreferredModel(supervisor.Provider) string
	PreferredEffort(supervisor.Provider) string
	StartNewSession(string, supervisor.Provider, string, string) error
	AvailableModels(context.Context, supervisor.Provider) ([]supervisor.ModelOption, error)
	Busy() (string, bool)
	InterruptItem(string) error
}

type activityWaker interface {
	EnqueuePendingActivityRoots()
}

type dispatchPauseController interface {
	DispatchesPaused() bool
	ToggleDispatchPause() bool
}

// ── styles ───────────────────────────────────────────────────────────────────

var (
	headerBg   = lipgloss.Color("18")
	footerBg   = lipgloss.Color("235")
	selectedBg = lipgloss.Color("237")
	pendingFg  = lipgloss.Color("11")
	workingFg  = lipgloss.Color("10")
	goalFg     = lipgloss.Color("12")
	reorderFg  = lipgloss.Color("13")
	// 245, not 8. ANSI 8 ("bright black") is unreadably dark on some terminal
	// themes — it is the colour that made both the live pane and the hidden-
	// backlog marker invisible. 245 is the grey the item meta lines already
	// use, so it is known to be legible here.
	dimFg = lipgloss.Color("245")

	headerStyle = lipgloss.NewStyle().Bold(true).
			Foreground(lipgloss.Color("12")).
			Background(headerBg)
	headerTabActiveStyle = lipgloss.NewStyle().Bold(true).
				Foreground(lipgloss.Color("15")).
				Background(headerBg)
	headerTabStyle = lipgloss.NewStyle().
			Foreground(dimFg).
			Background(headerBg)
	footerStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("250")).Background(footerBg)
	selectedStyle    = lipgloss.NewStyle().Background(selectedBg).Bold(true)
	dimStyle         = lipgloss.NewStyle().Foreground(dimFg)
	scrollTrackStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("238"))
	scrollThumbStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	newBelowStyle    = lipgloss.NewStyle().Bold(true).
				Foreground(lipgloss.Color("16")).
				Background(pendingFg)
	liveHeaderStyle    = lipgloss.NewStyle().Bold(true).Foreground(workingFg)
	warningHeaderStyle = lipgloss.NewStyle().Bold(true).Foreground(pendingFg)
	popupStyle         = lipgloss.NewStyle().
				Border(lipgloss.RoundedBorder()).
				BorderForeground(lipgloss.Color("12")).
				Padding(0, 1)
	composerBorderStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("12"))
	// The confirmation is the one popup that reports a consequence rather than
	// offering a choice, so it is drawn heavier than the selectors: a thick
	// border in the pending amber, and a blank line of padding so the warning
	// is not sitting against the frame.
	confirmStyle = lipgloss.NewStyle().
			Border(lipgloss.ThickBorder()).
			BorderForeground(pendingFg).
			Padding(1, 3)
	borderStyle = lipgloss.NewStyle().BorderRight(true).BorderStyle(lipgloss.NormalBorder())
)

// ── watcher goroutine ────────────────────────────────────────────────────────

// startWatcher returns a channel that receives a signal whenever any file under
// root changes. Rapid events are coalesced: at most one pending signal at a time.
func startWatcher(root string) (<-chan watchEventMsg, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	// Drafts are created lazily by the store. Create the directory before
	// watching so the first draft and every later atomic replacement are seen.
	if err := os.MkdirAll(filepath.Join(root, "drafts"), 0700); err != nil {
		w.Close()
		return nil, err
	}
	if err := w.Add(root); err != nil {
		w.Close()
		return nil, err
	}
	// Watch the supported item locations, retained partial traces, and
	// supervisor state. Live progress is written under supervisor/, while a
	// completed trace is written under PARTIALS/; omitting either leaves the
	// reading pane stale until another action happens to trigger a reload. Legacy channel
	// directories may remain on disk, but they are no longer part of the store
	// schema or TUI.
	for _, name := range []string{"INBOX", "ARCHIVE", "ACTIVITY", "PARTIALS", "REVIEWS", "supervisor", "drafts"} {
		if _, err := os.Stat(filepath.Join(root, name)); err == nil {
			w.Add(filepath.Join(root, name))
		}
	}

	ch := make(chan watchEventMsg, 1) // buffered: coalesces rapid bursts
	go func() {
		defer w.Close()
		for {
			select {
			case event, ok := <-w.Events:
				if !ok {
					return
				}
				// Atomic-write staging files and diagnostics are not UI state.
				name := filepath.Base(event.Name)
				if event.Op == fsnotify.Chmod || strings.HasPrefix(name, ".atomic-") || strings.HasPrefix(name, ".tmp-") || strings.HasPrefix(name, "debug.jsonl") {
					continue
				}
				next := watchEventMsg{liveOnly: filepath.Dir(event.Name) == filepath.Join(root, "supervisor") && strings.HasPrefix(name, "live-")}
				// Merge with a pending signal: a durable change must never be
				// downgraded to a live-only refresh by a later progress write.
				coalesceWatchEvent(ch, next)

			case _, ok := <-w.Errors:
				if !ok {
					return
				}
			}
		}
	}()
	return ch, nil
}

// coalesceWatchEvent has one producer (the filesystem watcher). A durable
// notification dominates every live-only notification already buffered.
func coalesceWatchEvent(ch chan watchEventMsg, next watchEventMsg) {
	select {
	case pending := <-ch:
		next.liveOnly = next.liveOnly && pending.liveOnly
	default:
	}
	ch <- next
}

// waitForWatch bridges the fsnotify goroutine into bubbletea. It blocks until a
// signal arrives, returns a watchEventMsg, and is re-issued after each event so
// the watch loop continues indefinitely.
func waitForWatch(ch <-chan watchEventMsg) tea.Cmd {
	return func() tea.Msg {
		return <-ch
	}
}

// loadItemsCmd loads lightweight summaries in a Bubble Tea goroutine. Views
// filter the metadata snapshot locally; conversation text is loaded separately
// for the selected item and free-text searches run through SQL.
func loadItemsCmd(s *store.Store, v listView, showBacklog bool, generation uint64) tea.Cmd {
	return func() tea.Msg {
		items, err := listRows(s)
		if err != nil {
			return errMsg(err)
		}
		backlogOrder, err := s.BacklogOrderFor(items)
		if err != nil {
			return errMsg(err)
		}
		childOrders, err := s.ChildOrdersFor(items)
		if err != nil {
			return errMsg(err)
		}
		shown, hidden := v.prepare(items, showBacklog)
		return itemsLoadedMsg{
			summaries:     true,
			items:         shown,
			allItems:      items,
			backlogOrder:  backlogOrder,
			childOrders:   childOrders,
			hiddenBacklog: hidden,
			view:          v,
			showBacklog:   showBacklog,
			generation:    generation,
		}
	}
}

func setStatusCmd(s *store.Store, before models.Item, status models.Status) tea.Cmd {
	return func() tea.Msg {
		var item models.Item
		var err error
		if status == models.StatusPendingAgent {
			item, err = s.RequestDispatch(before.ID, false)
		} else {
			item, err = s.ChangeStatusBy(before.ID, status, models.ActorUser)
		}
		return statusSavedMsg{before: before, item: item, queue: item.Status == models.StatusPendingAgent, err: err}
	}
}

// requestItemsLoad advances the generation before launching an asynchronous
// load. The returned model carries that generation into Update, where any
// older result can be discarded without touching the visible list.
func (m model) requestItemsLoad(v listView, showBacklog bool) (model, tea.Cmd) {
	m.itemsLoadGeneration++
	return m, loadItemsCmd(m.store, v, showBacklog, m.itemsLoadGeneration)
}

// modelDiscoveryTimeout bounds one AvailableModels call. Codex's is a
// subprocess round trip (spawn app-server, initialize, model/list); Claude's
// is in-process and instant. Either way the popup must not hang forever if a
// CLI never answers.
const modelDiscoveryTimeout = 15 * time.Second

// loadModelsCmd fetches provider's model list in a bubbletea goroutine, so
// spawning Codex's app-server subprocess cannot freeze the UI.
func loadModelsCmd(sup supervisorClient, provider supervisor.Provider) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), modelDiscoveryTimeout)
		defer cancel()
		models, err := sup.AvailableModels(ctx, provider)
		return modelsLoadedMsg{provider: provider, models: models, err: err}
	}
}

// ── model ────────────────────────────────────────────────────────────────────

type model struct {
	shortcuts viewport.Model
	store     *store.Store
	watchCh   <-chan watchEventMsg
	sup       supervisorClient

	view  listView
	views []listView
	// Group editing is transient UI state. The store applies the assignment to
	// the root owning groupItemID, so selecting a child still updates its full
	// family.
	groupItemID string
	groupError  error
	groupPicker groupPickerState
	// showBacklog reveals parked items in the channel views. At startup the
	// inbox includes them when all its rows fit or when no live rows remain;
	// after that, b is an explicit user choice that reloads preserve.
	showBacklog                  bool
	backlogVisibilityInitialized bool
	// hiddenBacklog is how many items the current view is suppressing.
	hiddenBacklog             int
	items                     []models.Item
	allItems                  []models.Item
	familySummaries           map[string]familySummary
	backlogOrder              []string
	searchIndex               map[string]string
	summaryMode               bool
	conversationItem          models.Item
	conversationHash          string
	conversationRequestedID   string
	conversationRequestedHash string
	pendingReadCmds           []tea.Cmd
	searchGeneration          uint64
	searchMatches             map[string]bool
	searchAppliedQuery        string
	searchRequestedQuery      string
	filterRestoreID           string
	selected                  int
	// Right-pane dialogs and readers leave the item list unchanged. Reuse the
	// left panel while they are open instead of restyling every item on each key.
	modalListPanelCache      string
	modalListPanelCacheValid bool
	// itemsLoadGeneration identifies the newest asynchronous list load. A
	// filesystem event can start a second load before the first one returns;
	// older results must not repaint over a newer synchronous or async refresh.
	itemsLoadGeneration uint64
	// backlogMoveMode turns j/k into explicit priority changes for the
	// selected backlog family. backlogMoveOrder is a local preview that is
	// persisted once when the user commits the move.
	backlogMoveMode   bool
	backlogMoveOrder  []string
	childOrders       map[string][]string
	childMoveMode     bool
	childMoveParent   string
	childMoveBase     []string
	childMoveOrder    []string
	childMoveConflict bool
	// selectedByView remembers the item cursor independently for each list
	// view. Switching views clears items while the next asynchronous load is
	// pending, so the row index alone cannot restore the prior selection.
	selectedByView map[listView]string
	focus          paneFocus
	// copyMode gives the reading pane the whole terminal. Review mode keeps
	// its question controls; other views omit all UI chrome. Terminal mouse selection is rectangular across screen rows, so
	// merely focusing the pane still copies the list and divider on every
	// selected line. copyReturnFocus restores keyboard navigation on exit.
	copyMode        bool
	copyReturnFocus paneFocus
	// collapsed is deliberately TUI-local state: folding is a presentation
	// choice, not project protocol data. Keys are root IDs.
	collapsed map[string]bool
	// listOffset is the index of the first row shown in the list panel. It
	// persists across renders so the panel stays put as selection moves
	// within the visible window, only scrolling once selection would
	// otherwise leave it. See ensureListOffsetVisible.
	listOffset int
	// Row heights only depend on list contents and layout. Keep them across
	// navigation keys so moving the cursor does not wrap every item again.
	cachedListRowHeights []int
	listRowHeightsValid  bool

	conv                   viewport.Model
	input                  textarea.Model
	vim                    vimEditor
	title                  textinput.Model
	filterInput            textinput.Model
	filterQuery            string
	filterBefore           string
	filterBeforeSelectedID string
	mode                   uiMode
	// draftItemID is the item whose body is currently being composed. It is
	// separate from selected so switching views cannot make a checkpoint land
	// on the wrong item.
	draftItemID        string
	draftSavedContent  string // Last loaded/saved value; unchanged editors never write it back.
	draftSequence      int
	pendingDraftItemID string
	draftParent        string
	// relatedDraftFrom is set by ctrl+n while composing an existing turn. The
	// temporary title/body flow creates a new root, links it, then restores the
	// original composer.
	relatedDraftFrom   string
	returnDraftItemID  string
	returnDraftContent string
	returnDraftRow     int
	returnDraftCol     int

	// draft marks an unwritten new item occupying a synthetic row in the list.
	// It can remain visible in navigation mode after the editor is closed.
	// draftSelected distinguishes that row from the real item indexed by
	// selected, while draftBodyStarted remembers which editor step to resume.
	draft            bool
	draftSelected    bool
	draftBodyStarted bool
	draftChannel     models.Channel
	// statusIdx is the cursor into userStatuses while the selector is open.
	statusIdx int
	// sessionIdx picks a fresh harness session in the deliberately small v0
	// session menu. Full session history and switching comes later.
	sessionIdx int
	// sessionProvider is the provider chosen in the modeSession step, carried
	// forward into modeSessionModel — the second, provider-specific step of
	// the same "S" flow.
	sessionProvider supervisor.Provider
	// sessionModelIdx, sessionModels, sessionModelsLoading, and
	// sessionModelsErr back the modeSessionModel popup: the list fetched from
	// sessionProvider's AvailableModels, which options, and any fetch error.
	sessionModelIdx      int
	sessionModels        []supervisor.ModelOption
	sessionModelsLoading bool
	sessionModelsErr     error
	// The third session-picker step uses the selected model's supported
	// efforts; no additional provider round trip is needed.
	sessionEffortIdx int
	sessionEfforts   []string
	// Reparenting is a short destination picker. The source ID is fixed when
	// the picker opens so a reload or list reorder cannot move a different item.
	reparentItemID    string
	reparentTargets   []models.Item
	reparentTargetIdx int
	reparentFlatten   bool
	reparentUnparent  bool
	// mentionPicker is presentation-only state for the composer. The selected
	// item is written back as a literal @canonical-id, so no picker state is
	// persisted with the item or turn.
	mentionPicker mentionPickerState

	// convTurns is the turn count of the item currently rendered into conv,
	// so a reload can tell "new turn arrived" from "same item, redrawn".
	convTurns int
	// convActivities is the activity count rendered into conv. Activities are
	// part of the conversation timeline, so a newly-created subthread needs
	// the same bottom-follow behavior as a newly-posted turn.
	convActivities int
	// convLive is the length of the live progress block currently rendered,
	// so a reload can tell a growing in-flight run from a static redraw.
	convLive int
	// convPartials is the number of durable partial traces rendered for the
	// current item. Partial responses are collapsed by default, but their
	// disclosure state is kept locally in this model, keyed by item and turn.
	convPartials int
	// convSelection indexes selectable conversation entries (turns and
	// standalone partial traces) for the reading-pane cursor. Item selection
	// remains in selected and is only changed while the list has focus.
	convSelection        int
	convSelectable       []conversationEvent
	convSelectTop        int
	convSelectBottom     int
	traceExpanded        map[string]bool
	conversationMarkdown map[conversationMarkdownKey]string
	// convFailure is the length of the persisted dispatch warning currently
	// rendered, so a new warning follows the same bottom behavior as a turn.
	convFailure int
	// convItemID is the item the pane is currently rendering. A reload that
	// changes it is a move to a different conversation, not an update to the
	// one being read.
	convItemID string
	// newBelow marks that persisted conversation content landed off-screen
	// below the reader, who was scrolled up at the time and so was not
	// auto-followed down to it.
	newBelow bool
	// conversationScrollGeneration invalidates queued animation ticks when a
	// newer scroll starts. Keeping this state local makes animated scrolling a
	// presentation detail rather than part of the viewport or item model.
	conversationScrollGeneration uint64
	conversationScrollTarget     int
	conversationScrollActive     bool
	conversationSelectionMovedAt time.Time
	// projectPane is 0 for item views, 1 for user instructions, 2 for the
	// agent-curated brief, and 3 for the working-tree review browser.
	projectPane    int
	projectEntries []projectEntry
	editingProject bool
	projectPreview bool
	projectCursor  int
	// Review changes is a live, in-memory view of the working tree. The cursor
	// indexes reviewdiff.File.Lines; reviewAnchor and reviewSelecting describe
	// the code range currently exposed to the question/thread UI.
	reviewDiff           reviewdiff.Diff
	reviewSyntax         map[string]reviewSyntax
	reviewDiffGeneration uint64
	reviewLoading        bool
	reviewCursor         int
	reviewAnchor         int
	reviewSelecting      bool
	reviewSide           string
	reviewFullContext    bool
	reviewSplit          bool
	reviewSearching      bool
	reviewSearchQuery    string
	reviewSearchFiles    bool
	reviewLineOffsets    []int
	reviewThreadsMode    bool
	reviewReviews        []models.Review
	reviewSelectedID     string
	reviewSavedPath      string
	reviewThreadCursor   int
	reviewThreadOffsets  []int
	reviewThreadEnds     []int
	reviewCodeMarkers    map[reviewCodeLocation][]reviewThreadRef
	reviewDestinationID  string
	reviewDismissID      string
	reviewID             string
	reviewComposer       reviewComposerState

	width  int
	height int
	// listWidthOffset adjusts the default split for every view in this TUI.
	listWidthOffset int
	err             error
}

const reviewProjectPane = 3

// ReviewViewState is the browser context needed by sibling review workflows.
// It intentionally contains no persisted snapshot or agent-generated text.
type ReviewViewState struct {
	Active    bool
	Loading   bool
	Root      string
	Head      string
	FilePath  string
	FileIndex int
	LineIndex int
	Side      string
	Selecting bool
	HasRange  bool
}

type projectEntry struct {
	title       string
	meta        string
	content     string
	editable    bool
	statusColor lipgloss.Color
	threadBadge string
	threadNew   bool
}

const (
	inputMinHeight = 2
	inputMaxHeight = 8
	draftDebounce  = 2 * time.Second
	draftSafety    = 10 * time.Second
)

// uiMode is which widget owns the keyboard. Everything except modeNav is a
// transient editing state entered from, and returning to, modeNav.
type uiMode int

const (
	modeNav uiMode = iota
	modeFilter
	modeCompose
	modeTitle
	modeStatus
	modeSession
	modeSessionModel
	modeSessionEffort
	modeQuit
	modeProposal
	modeReparent
	modeGroup
	modeHelp
)

type paneFocus uint8

const (
	focusItemList paneFocus = iota
	focusReadingPane
)

// userStatuses is the selector's running order, coarsest lifecycle first.
// Supervisor-owned lifecycle states remain visible in item metadata but are
// deliberately unavailable here.
var userStatuses = models.UserSettableStatuses()

var sessionProviders = []supervisor.Provider{
	supervisor.ProviderClaude,
	supervisor.ProviderCodex,
}

// dispatchable reports whether submitting a turn on an item in this status
// should wake the agent. Backlog deliberately does not: it is where an item
// is parked precisely so the agent does not see it yet. Terminal statuses do
// not either — there is no one left to answer.
func dispatchable(s models.Status) bool {
	return models.AcceptsDispatchRequest(s)
}

// isSpaceKey accepts Bubble Tea's dedicated KeySpace event as well as the
// string forms emitted by older input paths. This is intentionally checked by
// type before the general navigation switch: terminal multiplexers can pass a
// literal space through differently even though it remains the same command.
func isSpaceKey(msg tea.KeyMsg) bool {
	return msg.Type == tea.KeySpace || msg.String() == "space" || msg.String() == " "
}

func newModel(s *store.Store, watchCh <-chan watchEventMsg, sup supervisorClient) model {
	ta := textarea.New()
	ta.Placeholder = "Add turn… (ctrl+s to submit, esc to cancel)"
	ta.ShowLineNumbers = false
	ta.Placeholder = "" // first char of placeholder text renders as cursor char when empty
	ta.Prompt = ""      // remove default "┃ " prompt
	ta.SetWidth(40)     // recalculate promptWidth=0 (will be overridden in recalcLayout)
	ta.SetHeight(inputMinHeight)
	// Match the word-navigation shortcuts terminals and editors commonly send.
	// Bubbles' textarea defaults to the Alt variants only.
	ta.KeyMap.WordBackward.SetKeys("alt+left", "ctrl+left", "alt+b")
	ta.KeyMap.WordForward.SetKeys("alt+right", "ctrl+right", "alt+f")
	ta.KeyMap.DeleteWordBackward.SetKeys("alt+backspace", "ctrl+w")
	// Ctrl+V invokes Bubbles' host-clipboard helper, which is unavailable in
	// sandboxed/container sessions. Terminal bracketed paste (for example
	// Ctrl+Shift+V) remains supported and does not need any clipboard utility.
	ta.KeyMap.Paste.SetEnabled(false)
	// Inline(true) is hardcoded in computedCursorLine(); clear the background so
	// the cursor line doesn't show a 1-char-wide highlight on an empty textarea.
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()

	ti := textinput.New()
	ti.Prompt = ""
	ti.Placeholder = "new item title…"
	// textinput's default placeholder colour (240) is almost indistinguishable
	// from selectedBg (237), making the draft hint look blank except under the
	// cursor. Use the same legible grey as item metadata instead.
	ti.PlaceholderStyle = lipgloss.NewStyle().Foreground(dimFg)
	ti.KeyMap.DeleteWordBackward.SetKeys("alt+backspace", "ctrl+w")
	ti.KeyMap.Paste.SetEnabled(false)
	fi := textinput.New()
	fi.Prompt = "/ "
	fi.Placeholder = "filter items…"
	fi.PlaceholderStyle = lipgloss.NewStyle().Foreground(dimFg)
	fi.KeyMap.DeleteWordBackward.SetKeys("alt+backspace", "ctrl+w")
	fi.KeyMap.Paste.SetEnabled(false)
	m := model{
		store:   s,
		watchCh: watchCh,
		sup:     sup,
		// Opens on inbox: it is the channel with the work in it.
		view: channelView(models.ChannelInbox),
		views: []listView{
			channelView(models.ChannelInbox),
			archiveView,
		},
		input:          ta,
		shortcuts:      viewport.New(1, 1),
		title:          ti,
		filterInput:    fi,
		collapsed:      make(map[string]bool),
		selectedByView: make(map[listView]string),
		convSelection:  -1,
		traceExpanded:  make(map[string]bool),
		reviewAnchor:   -1,
	}
	if s != nil {
		m.restoreNewItemDraft()
	}
	return m
}

func (m model) Init() tea.Cmd {
	cmds := []tea.Cmd{
		// Bubble Tea enables this by default, but requesting it explicitly is
		// important to the TUI contract: terminals then send a whole paste as
		// one KeyMsg marked Paste instead of dribbling its bytes through the
		// global key bindings.
		tea.EnableBracketedPaste,
		loadItemsCmd(m.store, m.view, m.showBacklog, m.itemsLoadGeneration),
		waitForWatch(m.watchCh),
		indexReconcileTick(),
	}
	if m.editingNewItemDraft() {
		cmds = append(cmds, draftSafetyCheckpoint())
	}
	return tea.Batch(cmds...)
}

// ── update ───────────────────────────────────────────────────────────────────

// Update dispatches msg and then reconciles listOffset against wherever
// selection and items ended up. Rows vary in height and the list panel's
// available space depends on layout, so this runs after relevant messages
// rather than being threaded through each of update's many return points.
func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	defer debuglog.Span("tui.update")()
	next, cmd := m.update(msg)
	nm := next.(model)
	stableListGeometry := listGeometryStableUpdate(msg, m, nm)
	if !stableListGeometry {
		nm.listRowHeightsValid = false
	}
	// Arrow keys in a modal move its option cursor, not the item-list cursor.
	// Reconcile only when the list cursor or its geometry may have changed.
	if _, key := msg.(tea.KeyMsg); !key || !nm.modalVisible() {
		if !stableListGeometry || nm.selectedListRow() != m.selectedListRow() {
			nm.listOffset = nm.ensureListOffsetVisible()
		}
	}
	if _, resized := msg.(tea.WindowSizeMsg); resized || nm.listWidth() != m.listWidth() {
		nm.modalListPanelCacheValid = false
	}
	if !nm.reusesListPanel() {
		nm.modalListPanelCache = ""
		nm.modalListPanelCacheValid = false
	} else if !nm.modalListPanelCacheValid {
		// Populate once on modal entry (and after a resize or item reload).
		nm.modalListPanelCache = nm.renderListPanel()
		nm.modalListPanelCacheValid = true
	}
	cmd = nm.flushReadCommands(cmd)
	return nm, cmd
}

// listGeometryStableUpdate identifies navigation keys that only change a
// selection. Other updates may change row contents, order, width, or height,
// so their cached row measurements must be rebuilt.
func listGeometryStableUpdate(msg tea.Msg, before, after model) bool {
	key, ok := msg.(tea.KeyMsg)
	if !ok || before.mode != modeNav || after.mode != modeNav ||
		before.backlogMoveMode || after.backlogMoveMode || before.childMoveMode || after.childMoveMode ||
		before.projectPane != after.projectPane {
		return false
	}
	switch key.String() {
	case "j", "k", "up", "down", "shift+up", "shift+down":
		return true
	default:
		return false
	}
}

func (m model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m = m.recalcLayout()
		// Init starts its asynchronous load before Bubble Tea tells us the
		// terminal size. Reload once dimensions are known so the initial inbox
		// can make its one-time backlog choice from the real list capacity.
		if !m.backlogVisibilityInitialized && m.view == channelView(models.ChannelInbox) {
			return m.requestItemsLoad(m.view, false)
		}
		return m, nil

	case conversationLoadedMsg:
		return m.handleConversationLoaded(msg)
	case searchReadyMsg:
		return m.handleSearchReady(msg)
	case searchLoadedMsg:
		return m.handleSearchLoaded(msg)
	case itemsLoadedMsg:
		if msg.generation != m.itemsLoadGeneration {
			return m, nil
		}
		// Project documents deliberately do not load the item list into the
		// reading pane. A watcher event can have queued a list load just before
		// the user opened Project Context, so guard here as well as at the
		// watcher entry point below.
		if m.projectPane != 0 {
			return m, nil
		}
		// Loads run asynchronously. A response from before a b toggle must not
		// replace the list after the toggle has requested the opposite filter;
		// otherwise the first keypress appears to do nothing until the next
		// response happens to arrive. The same guard prevents a former tab from
		// repainting the one currently being viewed.
		if msg.view != m.view || (m.backlogVisibilityInitialized && msg.showBacklog != m.showBacklog) {
			return m, nil
		}
		m.modalListPanelCache = ""
		m.modalListPanelCacheValid = false
		wasDraftSelected := m.draftVisible() && m.draftSelected
		prevID := m.selectedID()
		if prevID == "" && !wasDraftSelected {
			prevID = m.selectedByView[m.view]
		}
		prevRendered := m.convItemID
		prevTurns := m.convTurns
		prevActivities := m.convActivities
		prevLive := m.convLive
		prevPartials := m.convPartials
		prevFailure := m.convFailure
		// Sample before SetContent: appending lines can change the answer.
		wasAtBottom := m.conv.AtBottom()

		if msg.allItems != nil {
			if m.childMoveMode {
				current := findItem(msg.allItems, prevID)
				if current.ID == "" || current.Parent != m.childMoveParent || models.TerminalStatuses[current.Status] {
					m.closeChildMove()
				} else {
					latest := msg.childOrders[m.childMoveParent]
					var conflict bool
					m.childMoveOrder, m.childMoveBase, conflict = reconcileChildMoveOrder(
						m.childMoveOrder, m.childMoveBase, latest,
					)
					m.childMoveConflict = m.childMoveConflict || conflict
				}
			}
			m.summaryMode = msg.summaries
			m.allItems = msg.allItems
			m.familySummaries = summarizeFamilies(msg.allItems)
			if m.backlogMoveMode {
				m.backlogMoveOrder = rebaseBacklogMoveOrder(m.backlogMoveOrder, msg.backlogOrder)
			}
			m.backlogOrder = msg.backlogOrder
			m.childOrders = msg.childOrders
			if m.summaryMode {
				m.searchIndex = nil
				m.queueSQLSearch(true)
			} else {
				m.searchIndex = buildItemSearchIndex(msg.allItems)
			}
		}
		if !m.backlogVisibilityInitialized && msg.allItems != nil && m.view == channelView(models.ChannelInbox) && m.listBaseAvailRows() > 0 {
			m.showBacklog = m.shouldShowBacklogInitially(msg.allItems)
			m.backlogVisibilityInitialized = true
			m.items, m.hiddenBacklog = m.prepareVisibleItems(msg.allItems)
		} else if msg.allItems != nil {
			m.items, m.hiddenBacklog = m.prepareVisibleItems(msg.allItems)
		} else {
			m.items = filterItems(msg.items, m.filterQuery)
			m.hiddenBacklog = msg.hiddenBacklog
		}
		if m.draftVisible() && len(m.items) == 0 {
			m.draftSelected = true
		}
		wasComposerVisible := m.composerVisible()
		wasModalVisible := m.modalVisible()
		if wasDraftSelected {
			m.draftSelected = true
		} else {
			m.restoreSelection(prevID)
		}
		if !wasDraftSelected && prevID != m.selectedID() {
			// A status change can remove the selected item from this view
			// (for example, when it is archived). restoreSelection keeps the
			// cursor on the replacement row, so return navigation to the list
			// instead of leaving Up/Down operating on an unrelated conversation.
			m.focus = focusItemList
			m.convSelection = -1
		}
		// An initial inbox whose first item is an agent suggestion should still
		// offer the approval flow. A reload of an existing selection must not
		// reopen it: in particular, toggling the backlog filter can land on an
		// adjacent proposed row without the user asking for a decision.
		if m.mode == modeNav && prevID == "" && m.convItemID == "" &&
			!m.draftSelected && m.selected < len(m.items) &&
			m.items[m.selected].Status == models.StatusProposed {
			m.mode = modeProposal
		}
		m.refreshPendingDraft()
		if m.mentionPicker.open {
			m.refreshMentionPicker()
		}
		if wasComposerVisible != m.composerVisible() || wasModalVisible != m.modalVisible() {
			m = m.recalcLayout()
		}
		m.updateConv()

		// A load that brings a different conversation into the pane parks it
		// at the newest content, the same as moving there by hand. This is the
		// asynchronous half of showSelected: switching channel empties the list
		// and the replacement arrives here, a frame later.
		if m.convItemID != "" && m.convItemID != prevRendered {
			m.conv.GotoBottom()
			m.newBelow = false
			return m, nil
		}

		// Only genuinely new persisted content on the item already being read
		// counts. Activities and turns share one chronological timeline in the
		// pane, so either can make the bottom move.
		// A first load, or a reload that landed on a different item, has no
		// "before" to compare against.
		sameItem := !m.draftSelected && prevID != "" && m.selectedID() == prevID
		// SetContent clamps an offset only when it is past the last content
		// line, not when it is past the new viewport bottom. A disappearing
		// live block can therefore leave blank rows below the reply unless we
		// explicitly repair an offset that is now beyond the bottom.
		if sameItem && m.conv.PastBottom() {
			m.conv.GotoBottom()
			m.newBelow = false
		} else if sameItem && (m.convTurns > prevTurns || m.convActivities > prevActivities) {
			if wasAtBottom {
				m.conv.GotoBottom()
			} else {
				m.newBelow = true
			}
		} else if sameItem && m.convLive != prevLive {
			// Live progress follows the same way, but never raises the
			// "new messages below" bar: a run emitting a line a second would
			// leave it permanently lit and stop meaning anything. This also
			// handles the live block disappearing after its reply is written.
			if wasAtBottom {
				m.conv.GotoBottom()
			}
		} else if sameItem && m.convPartials != prevPartials {
			if wasAtBottom {
				m.conv.GotoBottom()
			} else {
				m.newBelow = true
			}
		} else if sameItem && m.convFailure != prevFailure {
			if wasAtBottom {
				m.conv.GotoBottom()
			} else {
				m.newBelow = true
			}
		}
		return m, nil

	case reviewDiffLoadedMsg:
		m.acceptReviewDiff(msg)
		return m, nil

	case statusSavedMsg:
		if msg.err != nil {
			m.err = msg.err
			m.replaceItemSnapshot(msg.before)
		} else {
			m.err = nil
			m.replaceItemSnapshot(msg.item)
			if msg.queue && m.sup != nil {
				m.sup.Enqueue(msg.item.ID)
			}
		}
		// Reconcile with the store after the write. This also picks up lifecycle
		// activity written for a closed subthread and invalidates any watcher
		// snapshot that raced the status command.
		return m.requestItemsLoad(m.view, m.showBacklog)

	case indexReconcileMsg:
		next, cmd := m.requestItemsLoad(m.view, m.showBacklog)
		return next, tea.Batch(cmd, indexReconcileTick())

	case watchEventMsg:
		if msg.liveOnly {
			// Streaming output cannot change item ordering or pending activity.
			// In particular, do not synchronously scan the store via the waker.
			if m.projectPane == 0 && !m.draftSelected {
				wasAtBottom := m.conv.AtBottom()
				prevActivities, prevPartials := m.convActivities, m.convPartials
				m.updateConv()
				// Journals are read directly by updateConv, so a live event
				// can display durable content before its reload arrives.
				// Account for that content now rather than consuming its
				// notification when the later reload compares these counters.
				if wasAtBottom || m.conv.PastBottom() {
					m.conv.GotoBottom()
					m.newBelow = false
				} else if m.convActivities > prevActivities || m.convPartials > prevPartials {
					m.newBelow = true
				}
			}
			return m, waitForWatch(m.watchCh)
		}
		if waker, ok := m.sup.(activityWaker); ok {
			waker.EnqueuePendingActivityRoots()
		}
		// Re-arm the watcher and refresh project documents too: the CLI can
		// replace the brief while the TUI is open.
		if m.projectPane == reviewProjectPane {
			m.refreshReviewList()
			m.updateConv()
			return m, waitForWatch(m.watchCh)
		}
		if m.projectPane != 0 {
			if !m.editingProject {
				m.showProjectContext()
			}
			return m, waitForWatch(m.watchCh)
		}
		m, load := m.requestItemsLoad(m.view, m.showBacklog)
		return m, tea.Batch(waitForWatch(m.watchCh), load)

	case errMsg:
		m.err = msg
		return m, nil

	case modelsLoadedMsg:
		// A stale response — the user backed out and reopened with a
		// different provider before this arrived — has nothing to update.
		if m.mode != modeSessionModel || msg.provider != m.sessionProvider {
			return m, nil
		}
		oldModalHeight := m.modalPanelHeight()
		m.sessionModelsLoading = false
		m.sessionModels = msg.models
		m.sessionModelsErr = msg.err
		// Preselect the item's already-chosen model, if it's one of the
		// options this provider offers — reopening the picker must not look
		// like it forgot a prior selection. Only an item that never had one
		// (or is switching provider) falls back to the provider's own
		// default.
		m.sessionModelIdx = 0
		currentProvider, currentModel, _, _, _ := m.sup.Session(m.selectedID())
		if currentProvider != msg.provider {
			currentModel = m.sup.PreferredModel(msg.provider)
		}
		matched := false
		for i, opt := range msg.models {
			if opt.ID == currentModel {
				m.sessionModelIdx = i
				matched = true
				break
			}
		}
		if !matched {
			for i, opt := range msg.models {
				if opt.Default {
					m.sessionModelIdx = i
					break
				}
			}
		}
		if m.modalPanelHeight() != oldModalHeight {
			m = m.recalcLayout()
		}
		return m, nil

	case draftCheckpointMsg:
		if msg.sequence == m.draftSequence {
			if m.editingNewItemDraft() {
				m.checkpointNewItemDraft()
			} else if m.mode == modeCompose && !m.editingProject && !m.reviewComposer.active {
				m.checkpointTurnDraft()
			}
		}
		return m, nil

	case draftSafetyMsg:
		if m.editingNewItemDraft() {
			m.checkpointNewItemDraft()
			return m, draftSafetyCheckpoint()
		}
		if m.mode == modeCompose && !m.editingProject && !m.reviewComposer.active {
			m.checkpointTurnDraft()
			return m, draftSafetyCheckpoint()
		}
		return m, nil

	case conversationScrollMsg:
		if msg.generation != m.conversationScrollGeneration {
			return m, nil
		}
		elapsed := max(time.Duration(0), msg.now.Sub(msg.startedAt))
		delta := msg.target - msg.origin
		desired := msg.target
		if elapsed < msg.duration {
			desired = msg.origin + int(int64(delta)*int64(elapsed)/int64(msg.duration))
			// animateConversationTo already presented the first line. Do not
			// let an early interpolated frame move backwards over it.
			if delta > 0 {
				desired = max(msg.origin+1, desired)
			} else {
				desired = min(msg.origin-1, desired)
			}
		}
		m.conv.SetYOffset(desired)
		m.syncNewBelow()
		if m.conv.YOffset == msg.target || elapsed >= msg.duration {
			m.conversationScrollActive = false
			return m, nil
		}
		return m, conversationScrollTick(msg.origin, msg.target, msg.startedAt, msg.duration, msg.generation)

	case tea.KeyMsg:
		// Action failures are recoverable UI state. Clear the banner when the
		// user presses the next key, then let that key continue through the
		// normal mode handler so the current view remains usable.
		if m.err != nil {
			m.err = nil
		}
		// A bracketed paste is content, never a command. In particular, pasted
		// q, esc, or ctrl+s must not quit or submit the editor. Bubble Tea's
		// KeyMsg.String protects bindings by wrapping pasted text, but routing it
		// directly keeps that guarantee local to Ostraka as well.
		if msg.Paste {
			switch m.mode {
			case modeFilter:
				return m.handleFilterKey(msg)
			case modeCompose:
				return m.handleInputKey(msg)
			case modeGroup:
				return m.handleGroupKey(msg)
			case modeTitle:
				return m.handleTitleKey(msg)
			}
			return m, nil
		}
		if (m.mode == modeNav || m.mode == modeHelp) && !m.reviewSearching {
			switch msg.String() {
			case "<":
				return m.resizeList(-2), nil
			case ">":
				return m.resizeList(2), nil
			}
		}
		if m.copyMode && m.mode == modeNav {
			return m.handleCopyKey(msg)
		}
		if m.modalVisible() {
			switch {
			case msg.Type == tea.KeyPgUp || msg.String() == "pgup":
				return m, m.pageConversation(-1)
			case msg.Type == tea.KeyPgDown || msg.String() == "pgdown":
				return m, m.pageConversation(1)
			}
		}
		var next tea.Model
		var cmd tea.Cmd
		switch m.mode {
		case modeFilter:
			next, cmd = m.handleFilterKey(msg)
		case modeCompose:
			next, cmd = m.handleInputKey(msg)
		case modeTitle:
			next, cmd = m.handleTitleKey(msg)
		case modeStatus:
			next, cmd = m.handleStatusKey(msg)
		case modeSession:
			next, cmd = m.handleSessionKey(msg)
		case modeSessionModel:
			next, cmd = m.handleSessionModelKey(msg)
		case modeSessionEffort:
			next, cmd = m.handleSessionEffortKey(msg)
		case modeQuit:
			next, cmd = m.handleQuitKey(msg)
		case modeHelp:
			next, cmd = m.handleHelpKey(msg)
		case modeProposal:
			next, cmd = m.handleProposalKey(msg)
		case modeReparent:
			next, cmd = m.handleReparentKey(msg)
		case modeGroup:
			next, cmd = m.handleGroupKey(msg)
		default:
			next, cmd = m.handleNavKey(msg)
		}
		nm := next.(model)
		// Moving within one selector or the help reader cannot change the
		// right pane's layout. Avoid rebuilding it for every held arrow key;
		// transitions into or out of those views still recalculate normally.
		sameModal := m.modalVisible() && nm.modalVisible() && m.mode == nm.mode
		sameHelp := m.mode == modeHelp && nm.mode == modeHelp
		if !sameModal && !sameHelp && (m.modalVisible() || nm.modalVisible() ||
			m.mode == modeHelp || nm.mode == modeHelp ||
			m.composerVisible() != nm.composerVisible()) {
			nm = nm.recalcLayout()
		}
		return nm, cmd
	}

	// Pass other messages to sub-components.
	switch m.mode {
	case modeFilter:
		var cmd tea.Cmd
		m.filterInput, cmd = m.filterInput.Update(msg)
		cmds = append(cmds, cmd)
	case modeCompose:
		if m.editingProject && m.projectPreview {
			var cmd tea.Cmd
			m.conv, cmd = m.conv.Update(msg)
			cmds = append(cmds, cmd)
		} else {
			prevLines := m.currentInputHeight()
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			if m.reviewComposer.active && m.reviewComposer.selectingDestination {
				m.refreshMentionPicker()
			}
			cmds = append(cmds, cmd)
			if m.currentInputHeight() != prevLines {
				m = m.recalcLayout()
			}
		}
	case modeGroup:
		prevLines := m.currentInputHeight()
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		cmds = append(cmds, cmd)
		if m.currentInputHeight() != prevLines {
			m = m.recalcLayout()
		}
	case modeHelp:
		var cmd tea.Cmd
		m.shortcuts, cmd = m.shortcuts.Update(msg)
		cmds = append(cmds, cmd)
	case modeTitle:
		var cmd tea.Cmd
		m.title, cmd = m.title.Update(msg)
		cmds = append(cmds, cmd)
	default:
		var cmd tea.Cmd
		m.conv, cmd = m.conv.Update(msg)
		cmds = append(cmds, cmd)
	}
	return m, tea.Batch(cmds...)
}

func (m model) beginFilter() (tea.Model, tea.Cmd) {
	if m.projectPane != 0 {
		return m, nil
	}
	m.filterBefore = m.filterQuery
	m.filterBeforeSelectedID = m.selectedID()
	m.filterInput.Width = max(1, m.listWidth()-2-lipgloss.Width(m.filterInput.Prompt))
	m.filterInput.SetValue(m.filterQuery)
	m.filterInput.CursorEnd()
	m.mode = modeFilter
	return m, m.filterInput.Focus()
}

func (m model) handleFilterKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "ctrl+c":
		m.filterQuery = m.filterBefore
		m.filterRestoreID = m.filterBeforeSelectedID
		m.applyListFilter()
		if m.filterBeforeSelectedID != "" {
			m.restoreSelection(m.filterBeforeSelectedID)
			m.showSelected(false)
		}
		m.mode = modeNav
		m.filterInput.Blur()
		if m.searchRequestedQuery == "" {
			m.filterRestoreID = ""
		}
		return m, nil
	case "enter":
		m.filterQuery = strings.TrimSpace(m.filterInput.Value())
		m.applyListFilter()
		m.mode = modeNav
		m.filterInput.Blur()
		m.filterBefore = ""
		return m, nil
	}
	old := m.filterInput.Value()
	var cmd tea.Cmd
	m.filterInput, cmd = m.filterInput.Update(msg)
	if current := m.filterInput.Value(); current != old {
		m.filterQuery = current
		m.applyListFilter()
	}
	return m, cmd
}

func (m model) handleNavKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.projectPane == reviewProjectPane && m.reviewSearching {
		return m.handleReviewSearchKey(msg)
	}
	if msg.String() == "?" {
		m.mode = modeHelp
		m.shortcuts.GotoTop()
		return m, nil
	}
	if msg.String() == "P" {
		if controller, ok := m.sup.(dispatchPauseController); ok {
			controller.ToggleDispatchPause()
		}
		return m, nil
	}
	if msg.String() == "ctrl+c" {
		return m.handleInterruptKey()
	}
	if m.projectPane == reviewProjectPane {
		return m.handleReviewKey(msg)
	}
	if m.childMoveMode {
		switch {
		case msg.String() == "v" || msg.String() == "enter":
			return m.finishChildMove(true)
		case msg.String() == "esc":
			return m.finishChildMove(false)
		case msg.Type == tea.KeyUp || msg.Type == tea.KeyShiftUp || msg.String() == "k":
			return m.moveChild(-1)
		case msg.Type == tea.KeyDown || msg.Type == tea.KeyShiftDown || msg.String() == "j":
			return m.moveChild(1)
		default:
			return m, nil
		}
	}
	if m.backlogMoveMode {
		switch {
		case msg.String() == "v" || msg.String() == "enter":
			return m.finishBacklogMove(true)
		case msg.String() == "esc":
			return m.finishBacklogMove(false)
		case msg.Type == tea.KeyUp || msg.Type == tea.KeyShiftUp || msg.String() == "k":
			return m.moveBacklogRoot(-1)
		case msg.Type == tea.KeyDown || msg.Type == tea.KeyShiftDown || msg.String() == "j":
			return m.moveBacklogRoot(1)
		default:
			return m, nil
		}
	}
	if m.projectPane == 0 && msg.String() == "shift+tab" {
		return m.toggleSelectedAgentMode()
	}
	switch {
	case msg.Type == tea.KeyLeft || msg.Type == tea.KeyShiftLeft || msg.String() == "h":
		m.focus = focusItemList
		m.convSelection = -1
		m.updateConv()
		return m, nil
	case msg.Type == tea.KeyRight || msg.Type == tea.KeyShiftRight || msg.String() == "l":
		if m.projectPane == 0 && len(m.convSelectable) == 0 && (m.conversationRequestedID == "" || m.conversationRequestedID != m.selectedID()) {
			return m, nil
		}
		m.focus = focusReadingPane
		m.updateConv()
		m.convSelection = len(m.convSelectable) - 1
		m.updateConv()
		m.conversationSelectionMovedAt = time.Time{}
		return m, m.revealConversationSelection(true)
	}
	if m.projectPane == 0 && m.focus == focusReadingPane {
		switch {
		case msg.Type == tea.KeyUp || msg.Type == tea.KeyShiftUp || msg.String() == "k":
			return m, m.moveConversationSelection(-1)
		case msg.Type == tea.KeyDown || msg.Type == tea.KeyShiftDown || msg.String() == "j":
			return m, m.moveConversationSelection(1)
		}
	}
	if m.projectPane == 0 && isSpaceKey(msg) {
		if !m.draftSelected && m.selected < len(m.items) {
			if m.focus == focusReadingPane {
				m.toggleSelectedTrace()
				return m, nil
			}
			selected := m.items[m.selected]
			root := rootID(selected)
			rootItem := selected
			for _, item := range m.items {
				if item.ID == root {
					rootItem = item
					break
				}
			}
			m.collapsed[root] = !m.view.familyCollapsed(rootItem, m.collapsed)
			m.reload()
			m.restoreSelection(root)
			m.updateConv()
		}
		return m, nil
	}
	if m.projectPane != 0 {
		switch msg.String() {
		case "1":
			return m.switchView(channelView(models.ChannelInbox))
		case "2":
			return m.switchView(archiveView)
		case "j", "down", "shift+down":
			if m.selected < len(m.projectEntries)-1 {
				m.selected++
				m.showSelectedProjectEntry()
			}
			return m, nil
		case "k", "up", "shift+up":
			if m.selected > 0 {
				m.selected--
				m.showSelectedProjectEntry()
			}
			return m, nil
		case "3":
			return m, nil
		case "4":
			return m.openReviewChanges()
		case "tab":
			m.projectPane = 3 - m.projectPane
			m.showProjectContext()
			return m, nil
		case "r":
			m.showProjectContext()
			return m, nil
		case "pgdown":
			return m, m.pageConversation(1)
		case "pgup":
			return m, m.pageConversation(-1)
		case "f":
			return m.enterCopyMode(), nil
		case "e":
			if m.selected < 0 || m.selected >= len(m.projectEntries) || !m.projectEntries[m.selected].editable {
				return m, nil
			}
			m.editingProject = true
			m.projectPreview = false
			m.mode = modeCompose
			m.resetVimEditor()
			m.input.Reset()
			m.input.SetValue(m.projectEntries[m.selected].content)
			m.input.CursorEnd()
			m.projectCursor = textareaCursorOffset(m.input)
			m = m.recalcLayout()
			return m, m.input.Focus()
		case "q", "ctrl+c":
			// Let the common quit handling below process these keys.
		default:
			// Item actions have no meaning while a project document is open.
			// In particular, do not let "a" create a draft against an empty
			// project list or let "s" open a status selector for no item.
			return m, nil
		}
	}
	switch msg.String() {
	case "/":
		return m.beginFilter()
	case "q", "ctrl+c":
		// Quitting now kills the running turns rather than leaving them to die
		// whenever it next writes to a stdout nobody is reading, so the agent's
		// work is genuinely lost — worth one keystroke of confirmation.
		if _, busy := m.busyDispatch(); busy {
			m.mode = modeQuit
			return m, nil
		}
		return m, tea.Quit
	case "j", "down", "shift+down":
		m.moveItemSelection(1)
	case "k", "up", "shift+up":
		m.moveItemSelection(-1)
	case "pgdown":
		return m, m.pageConversation(1)
	case "pgup":
		return m, m.pageConversation(-1)
	case "f":
		m = m.enterCopyMode()
	case "1":
		return m.switchView(channelView(models.ChannelInbox))
	case "2":
		return m.switchView(archiveView)
	case "3":
		m.rememberItemSelection()
		m.focus = focusItemList
		m.projectPane = 1
		m.showProjectContext()
	case "4":
		return m.openReviewChanges()
	case "b":
		// Backlog is hidden by default, so this is also the only way back to an
		// item parked there — it must stay reachable, not just tidy.
		m.showBacklog = !m.showBacklog
		return m.requestItemsLoad(m.view, m.showBacklog)
	case "G":
		if m.projectPane != 0 || m.view.archive || m.draftSelected || m.selected >= len(m.items) {
			return m, nil
		}
		item := m.items[m.selected]
		if !dispatchable(item.Status) || (item.Status == models.StatusPendingAgent && !item.DispatchHeld) || item.Status == models.StatusAgentAcknowledged {
			return m, nil
		}
		optimistic := item
		optimistic.Status = models.StatusPendingAgent
		m.itemsLoadGeneration++
		m.err = nil
		m.replaceItemSnapshot(optimistic)
		return m, setStatusCmd(m.store, item, models.StatusPendingAgent)
	case "g":
		return m.beginGroupEdit()
	case "v":
		return m.toggleReorderMode()
	case "r":
		return m.requestItemsLoad(m.view, m.showBacklog)
	case "t", "enter":
		if m.draftVisible() && m.draftSelected {
			return m.activateNewItemDraft()
		}
		if m.selected < len(m.items) && m.items[m.selected].Status != models.StatusProposed {
			return m.openComposer()
		}
	case "c":
		if m.draftVisible() && m.draftSelected {
			return m.activateNewItemDraft()
		}
		if m.view.archive || m.selected >= len(m.items) || m.items[m.selected].Status == models.StatusProposed {
			return m, nil
		}
		return m.beginNewDraft(rootID(m.items[m.selected]))
	case "a":
		// The archive is a lifecycle state, not a channel, so there is nothing
		// for a new item to be created *in*. Refuse rather than write an item
		// with an empty channel, which has no directory to live in.
		if m.view.archive {
			return m, nil
		}
		// A synthetic row past the end of items; selected follows it there so
		// the conversation pane clears to the draft hint.
		return m.beginNewDraft("")
	case "s":
		if !m.draftSelected && m.selected < len(m.items) {
			if m.items[m.selected].Status == models.StatusProposed {
				m.mode = modeProposal
				return m, nil
			}
			m.mode = modeStatus
			m.statusIdx = statusIndex(m.items[m.selected].Status)
		}
	case "S":
		if itemID := m.selectedID(); itemID != "" {
			m.mode = modeSession
			provider, _, _, _, _ := m.sup.Session(itemID)
			m.sessionIdx = sessionProviderIndex(provider)
		}
	case "m":
		if itemID := m.selectedID(); itemID != "" {
			return m.beginReparent()
		}
	}
	return m, nil
}

func (m model) handleHelpKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q", "?":
		m.mode = modeNav
	case "up", "shift+up", "k":
		m.shortcuts.ScrollUp(1)
	case "down", "shift+down", "j":
		m.shortcuts.ScrollDown(1)
	case "pgup":
		m.shortcuts.ScrollUp(max(1, m.shortcuts.Height/2))
	case "pgdown":
		m.shortcuts.ScrollDown(max(1, m.shortcuts.Height/2))
	case "home", "g":
		m.shortcuts.GotoTop()
	case "end", "G":
		m.shortcuts.GotoBottom()
	}
	return m, nil
}

func (m model) toggleSelectedAgentMode() (tea.Model, tea.Cmd) {
	itemID := m.selectedID()
	if m.store == nil || itemID == "" || m.selected < 0 || m.selected >= len(m.items) {
		return m, nil
	}
	current := models.NormalizeAgentMode(m.items[m.selected].Mode)
	next := models.AgentModeCode
	if current == models.AgentModeCode {
		next = models.AgentModeGoal
		goal, found, err := m.store.GoalItem()
		if err != nil {
			m.err = fmt.Errorf("change item mode: %w", err)
			return m, nil
		}
		if found && goal.ID != itemID {
			next = models.AgentModeChat
		}
	} else if current == models.AgentModeGoal {
		next = models.AgentModeChat
	}
	changed, err := m.store.SetMode(itemID, next)
	if err != nil {
		m.err = fmt.Errorf("change item mode: %w", err)
		return m, nil
	}
	m.err = nil
	for i := range m.items {
		if m.items[i].ID == itemID {
			m.items[i].Mode = next
			m.items[i].Goal = changed.Goal
		}
	}
	for i := range m.allItems {
		if m.allItems[i].ID == itemID {
			m.allItems[i].Mode = next
			m.allItems[i].Goal = changed.Goal
		}
	}
	m.updateConv()
	return m, nil
}

func (m model) beginGroupEdit() (tea.Model, tea.Cmd) {
	if m.store == nil || m.selectedID() == "" || m.selected >= len(m.items) {
		return m, nil
	}
	item := m.items[m.selected]
	m.mode = modeGroup
	m.groupItemID = item.ID
	m.groupError = nil
	m.closeMentionPicker()
	m.input.Reset()
	m.input.Placeholder = ""
	m.openGroupPicker()
	m = m.recalcLayout()
	return m, m.input.Focus()
}

func (m model) handleGroupKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.groupPicker.open {
		switch msg.String() {
		case "esc":
			m.closeGroupPicker()
			return m, nil
		case "down":
			if m.groupPicker.selected < len(m.groupPicker.groups)-1 {
				m.groupPicker.selected++
			}
			return m, nil
		case "up":
			if m.groupPicker.selected > 0 {
				m.groupPicker.selected--
			}
			return m, nil
		case "tab":
			if len(m.groupPicker.groups) > 0 {
				return m.chooseGroup()
			}
			m.closeGroupPicker()
			return m, nil
		}
	}
	switch msg.String() {
	case "ctrl+s", "enter":
		return m.applyGroup()
	case "esc", "ctrl+c":
		return m.cancelGroup(), nil
	case "pgup":
		return m, m.pageConversation(-1)
	case "pgdown":
		return m, m.pageConversation(1)
	}
	prevH := m.currentInputHeight()
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	if m.groupError != nil {
		m.groupError = nil
	}
	if isSpaceKey(msg) {
		m.closeGroupPicker()
	} else if !m.groupPicker.open && (msg.Type == tea.KeyBackspace || msg.String() == "backspace" || msg.String() == "alt+backspace") {
		m.openGroupPicker()
	}
	m.refreshGroupPicker()
	if nextH := m.currentInputHeight(); nextH != prevH {
		m = m.recalcLayout()
	}
	return m, cmd
}

func (m model) applyGroup() (tea.Model, tea.Cmd) {
	group := strings.TrimSpace(m.input.Value())
	if group == "none" {
		group = ""
	}
	if err := store.ValidateGroup(group); err != nil {
		m.groupError = err
		return m, nil
	}
	if m.store == nil || m.groupItemID == "" {
		return m.cancelGroup(), nil
	}
	if _, err := m.store.SetGroup(m.groupItemID, group); err != nil {
		m.groupError = err
		return m, nil
	}
	next := m.closeGroup()
	return next.requestItemsLoad(next.view, next.showBacklog)
}

func (m model) cancelGroup() model {
	return m.closeGroup()
}

func (m model) closeGroup() model {
	m.mode = modeNav
	m.groupItemID = ""
	m.groupError = nil
	m.closeGroupPicker()
	m.input.Reset()
	m.input.Placeholder = ""
	m.input.Blur()
	m.refreshPendingDraft()
	return m.recalcLayout()
}

func (m model) toggleReorderMode() (tea.Model, tea.Cmd) {
	if m.store == nil || m.view.archive || m.draftSelected || m.selected < 0 || m.selected >= len(m.items) {
		return m, nil
	}
	selected := findItem(m.allItems, m.selectedID())
	if selected.Parent != "" {
		parent := findItem(m.allItems, selected.Parent)
		if parent.ID == "" || parent.Parent != "" {
			m.err = fmt.Errorf("cannot reorder subthreads without their parent")
			return m, nil
		}
		if models.TerminalStatuses[parent.Status] {
			m.err = m.backlogPriorityError()
			return m, nil
		}
		if strings.TrimSpace(m.filterQuery) != "" {
			m.err = fmt.Errorf("clear the filter before reordering subthreads")
			return m, nil
		}
		return m.beginChildMove(selected)
	}
	_, ok := m.selectedBacklogRoot()
	if !ok {
		m.err = m.backlogPriorityError()
		return m, nil
	}
	m.backlogMoveMode = true
	m.backlogMoveOrder = append([]string(nil), m.backlogOrder...)
	m.focus = focusItemList
	m.convSelection = -1
	m.err = nil
	return m, nil
}

func (m model) beginChildMove(selected models.Item) (tea.Model, tea.Cmd) {
	if selected.Parent == "" || m.store == nil {
		return m, nil
	}
	ids := append([]string(nil), m.childOrders[selected.Parent]...)
	if len(visibleChildIDs(m.items, selected.Parent, ids)) < 2 {
		m.err = fmt.Errorf("parent %q needs at least two visible subthreads to reorder", selected.Parent)
		return m, nil
	}
	m.childMoveMode = true
	m.childMoveParent = selected.Parent
	m.childMoveBase = append([]string(nil), ids...)
	m.childMoveOrder = append([]string(nil), ids...)
	m.childMoveConflict = false
	m.backlogMoveMode = false
	m.backlogMoveOrder = nil
	m.focus = focusItemList
	m.convSelection = -1
	m.err = nil
	return m, nil
}

func visibleChildIDs(items []models.Item, parentID string, order []string) []string {
	visible := make(map[string]struct{})
	for _, item := range items {
		if item.Parent == parentID && !models.TerminalStatuses[item.Status] {
			visible[item.ID] = struct{}{}
		}
	}
	ids := make([]string, 0, len(visible))
	for _, id := range order {
		if _, ok := visible[id]; ok {
			ids = append(ids, id)
		}
	}
	return ids
}

func findItem(items []models.Item, id string) models.Item {
	for _, item := range items {
		if item.ID == id {
			return item
		}
	}
	return models.Item{}
}

func reconcileChildMoveOrder(preview, base, latest []string) (nextPreview, nextBase []string, conflict bool) {
	baseSeen := make(map[string]struct{}, len(base))
	latestSeen := make(map[string]struct{}, len(latest))
	for _, id := range base {
		baseSeen[id] = struct{}{}
	}
	for _, id := range latest {
		latestSeen[id] = struct{}{}
	}
	sharedBase := make([]string, 0)
	sharedLatest := make([]string, 0)
	newLatest := make([]string, 0)
	for _, id := range base {
		if _, ok := latestSeen[id]; ok {
			sharedBase = append(sharedBase, id)
		}
	}
	for _, id := range latest {
		if _, ok := baseSeen[id]; ok {
			sharedLatest = append(sharedLatest, id)
		} else {
			newLatest = append(newLatest, id)
		}
	}
	appendOnly := append(append([]string(nil), sharedLatest...), newLatest...)
	conflict = !equalIDs(sharedBase, sharedLatest) || !equalIDs(latest, appendOnly)
	nextPreview = rebaseBacklogMoveOrder(preview, latest)
	if conflict {
		nextBase = append([]string(nil), base...)
	} else {
		nextBase = append([]string(nil), latest...)
	}
	return nextPreview, nextBase, conflict
}

func (m model) moveChild(delta int) (tea.Model, tea.Cmd) {
	selectedID := m.selectedID()
	active := visibleChildIDs(m.items, m.childMoveParent, m.childMoveOrder)
	index := -1
	for i, id := range active {
		if id == selectedID {
			index = i
			break
		}
	}
	target := index + delta
	if index < 0 || target < 0 || target >= len(active) || delta == 0 {
		return m, nil
	}
	first, second := active[index], active[target]
	firstPos, secondPos := -1, -1
	for i, id := range m.childMoveOrder {
		if id == first {
			firstPos = i
		}
		if id == second {
			secondPos = i
		}
	}
	if firstPos < 0 || secondPos < 0 {
		return m, nil
	}
	m.childMoveOrder[firstPos], m.childMoveOrder[secondPos] = m.childMoveOrder[secondPos], m.childMoveOrder[firstPos]
	m.err = nil
	m.items, m.hiddenBacklog = m.prepareVisibleItems(m.allItems)
	m.restoreSelection(selectedID)
	return m, nil
}

func (m model) finishChildMove(commit bool) (tea.Model, tea.Cmd) {
	selectedID := m.selectedID()
	var saveErr error
	if commit && !equalIDs(m.childMoveOrder, m.childMoveBase) {
		if m.childMoveConflict {
			saveErr = fmt.Errorf("subthread order changed elsewhere; refresh and start the move again")
		} else if m.store == nil {
			saveErr = fmt.Errorf("cannot save subthread order without a store")
		} else {
			saveErr = m.store.SetChildOrder(m.childMoveParent, m.childMoveBase, m.childMoveOrder)
		}
	}
	parentID := m.childMoveParent
	if commit && saveErr == nil && !equalIDs(m.childMoveOrder, m.childMoveBase) {
		if m.childOrders == nil {
			m.childOrders = make(map[string][]string)
		}
		m.childOrders[parentID] = append([]string(nil), m.childMoveOrder...)
	}
	m.closeChildMove()
	m.err = saveErr
	m.items, m.hiddenBacklog = m.prepareVisibleItems(m.allItems)
	m.restoreSelection(selectedID)
	if m.selectedID() != m.convItemID {
		m.updateConv()
	}
	if saveErr != nil {
		return m.requestItemsLoad(m.view, m.showBacklog)
	}
	return m, nil
}

func (m *model) closeChildMove() {
	m.childMoveMode = false
	m.childMoveParent = ""
	m.childMoveBase = nil
	m.childMoveOrder = nil
	m.childMoveConflict = false
}

func (m model) selectedBacklogRoot() (string, bool) {
	if m.draftSelected || m.selected < 0 || m.selected >= len(m.items) {
		return "", false
	}
	selected := m.items[m.selected]
	rootIDValue := rootID(selected)
	if rootIDValue == "" {
		return "", false
	}
	all := m.allItems
	if len(all) == 0 {
		all = m.items
	}
	var rootItem models.Item
	found := false
	for _, item := range all {
		if item.ID == rootIDValue {
			rootItem = item
			found = true
			break
		}
	}
	if !found || rootItem.Parent != "" || rootItem.Status != models.StatusBacklog {
		return "", false
	}
	return rootIDValue, m.view.familyRank(rootIDValue, rootItem, nil, all) == rankOf(models.StatusBacklog)
}

func (m model) backlogPriorityError() error {
	if m.selected >= 0 && m.selected < len(m.items) && !m.draftSelected {
		selected := m.items[m.selected]
		all := m.allItems
		if len(all) == 0 {
			all = m.items
		}
		// The grouped view clears Parent on a detached child so it renders as a
		// standalone row. Recover the persisted relationship before explaining
		// why that row cannot be prioritized.
		for _, item := range all {
			if item.ID == selected.ID {
				selected = item
				break
			}
		}
		if selected.Parent != "" {
			for _, item := range all {
				if item.ID == selected.Parent && item.Parent == "" && models.TerminalStatuses[item.Status] {
					return fmt.Errorf("cannot prioritize child %q: parent %q is archived; unarchive the parent or reparent the child first", selected.ID, item.ID)
				}
			}
		}
	}
	return fmt.Errorf("only parked backlog families can be prioritized")
}

func (m model) moveBacklogRoot(delta int) (tea.Model, tea.Cmd) {
	root, ok := m.selectedBacklogRoot()
	if !ok {
		selectedID := m.selectedID()
		m.backlogMoveMode = false
		m.backlogMoveOrder = nil
		m.items, m.hiddenBacklog = m.prepareVisibleItems(m.allItems)
		m.restoreSelection(selectedID)
		m.updateConv()
		m.err = m.backlogPriorityError()
		return m, nil
	}
	selectedID := m.selectedID()
	index := -1
	for i, id := range m.backlogMoveOrder {
		if id == root {
			index = i
			break
		}
	}
	if index < 0 {
		m.backlogMoveOrder = append(m.backlogMoveOrder, root)
		index = len(m.backlogMoveOrder) - 1
	}
	target := index + delta
	if delta == 0 || target < 0 || target >= len(m.backlogMoveOrder) {
		return m, nil
	}
	m.backlogMoveOrder[index], m.backlogMoveOrder[target] = m.backlogMoveOrder[target], m.backlogMoveOrder[index]
	m.err = nil
	m.items, m.hiddenBacklog = m.prepareVisibleItems(m.allItems)
	m.restoreSelection(selectedID)
	return m, nil
}

func (m model) finishBacklogMove(commit bool) (tea.Model, tea.Cmd) {
	selectedID := m.selectedID()
	if commit && !equalIDs(m.backlogMoveOrder, m.backlogOrder) {
		if m.store == nil {
			m.err = fmt.Errorf("cannot save backlog order without a store")
			return m, nil
		}
		if err := m.store.SetBacklogOrder(m.backlogMoveOrder); err != nil {
			m.err = err
			return m, nil
		}
		m.backlogOrder = append([]string(nil), m.backlogMoveOrder...)
	}
	m.backlogMoveMode = false
	m.backlogMoveOrder = nil
	m.err = nil
	if !commit {
		m.items, m.hiddenBacklog = m.prepareVisibleItems(m.allItems)
		m.restoreSelection(selectedID)
		if m.selectedID() != m.convItemID {
			m.updateConv()
		}
	}
	return m, nil
}

func equalIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// rebaseBacklogMoveOrder carries the user's preview over a fresh store load.
// Roots that left backlog disappear; newly parked roots follow the latest
// persisted order until the user moves them.
func rebaseBacklogMoveOrder(preview, latest []string) []string {
	eligible := make(map[string]struct{}, len(latest))
	for _, id := range latest {
		eligible[id] = struct{}{}
	}
	out := make([]string, 0, len(latest))
	seen := make(map[string]struct{}, len(latest))
	for _, id := range preview {
		if _, ok := eligible[id]; !ok {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for _, id := range latest {
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (m model) beginReparent() (tea.Model, tea.Cmd) {
	if m.store == nil {
		m.err = fmt.Errorf("cannot reparent without a store")
		return m, nil
	}
	sourceID := m.selectedID()
	if sourceID == "" {
		return m, nil
	}
	current, err := m.store.GetItem(sourceID)
	if err != nil {
		m.err = err
		return m, nil
	}
	allItems := m.allItems
	if len(allItems) == 0 {
		allItems, err = listRows(m.store)
		if err != nil {
			m.err = err
			return m, nil
		}
	}
	targetByID := make(map[string]models.Item, len(allItems))
	for _, item := range allItems {
		if item.ID == sourceID || item.Parent != "" || models.TerminalStatuses[item.Status] || item.ID == current.Parent {
			continue
		}
		if item.Channel == current.Channel {
			targetByID[item.ID] = item
		}
	}
	// Put visible targets in the same order as the item list. Keep eligible
	// roots hidden by the current view available after those, in store order.
	targets := make([]models.Item, 0, len(targetByID))
	seenTargets := make(map[string]struct{}, len(targetByID))
	for _, item := range m.items {
		if target, ok := targetByID[item.ID]; ok {
			targets = append(targets, target)
			seenTargets[item.ID] = struct{}{}
		}
	}
	for _, item := range allItems {
		target, ok := targetByID[item.ID]
		if !ok {
			continue
		}
		if _, seen := seenTargets[item.ID]; seen {
			continue
		}
		targets = append(targets, target)
		seenTargets[item.ID] = struct{}{}
	}
	unparentAvailable := current.Parent != ""
	if len(targets) == 0 && !unparentAvailable {
		m.err = fmt.Errorf("no compatible root is available for item %q", sourceID)
		return m, nil
	}
	m.reparentItemID = sourceID
	m.reparentTargets = targets
	m.reparentUnparent = unparentAvailable
	m.reparentTargetIdx = 0
	if unparentAvailable && len(targets) > 0 {
		// Keep the existing default action: pressing enter still chooses the
		// first destination root. Unparent is an additional choice above it.
		m.reparentTargetIdx = 1
	}
	m.reparentFlatten = false
	m.mode = modeReparent
	m.updateConv()
	return m, nil
}

func (m model) handleReparentKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q":
		m.mode = modeNav
		m.clearReparent()
		m.updateConv()
	case "j", "down":
		if m.reparentTargetIdx < m.reparentOptionCount()-1 {
			m.reparentTargetIdx++
		}
	case "k", "up":
		if m.reparentTargetIdx > 0 {
			m.reparentTargetIdx--
		}
	case "f":
		if m.selectedReparentUnparent() {
			m.err = fmt.Errorf("flatten children is only available when moving under another root")
		} else if m.hasChildren(m.reparentItemID) {
			m.reparentFlatten = !m.reparentFlatten
		} else {
			m.err = fmt.Errorf("--flatten-children is only valid for item %q when it has subthreads", m.reparentItemID)
		}
	case "enter":
		if m.store == nil || m.reparentTargetIdx < 0 || m.reparentTargetIdx >= m.reparentOptionCount() {
			m.mode = modeNav
			m.clearReparent()
			return m, nil
		}
		var err error
		if m.selectedReparentUnparent() {
			_, err = m.store.UnparentItem(m.reparentItemID)
		} else {
			targetIdx := m.reparentTargetIdx - m.reparentUnparentOffset()
			if targetIdx < 0 || targetIdx >= len(m.reparentTargets) {
				m.mode = modeNav
				m.clearReparent()
				return m, nil
			}
			targetID := m.reparentTargets[targetIdx].ID
			_, err = m.store.ReparentItem(m.reparentItemID, targetID, m.reparentFlatten)
		}
		if err != nil {
			m.err = err
			return m, nil
		}
		sourceID := m.reparentItemID
		m.err = nil
		m.mode = modeNav
		m.clearReparent()
		m.reload()
		m.restoreSelection(sourceID)
		m.updateConv()
		return m.requestItemsLoad(m.view, m.showBacklog)
	}
	return m, nil
}

func (m model) reparentUnparentOffset() int {
	if m.reparentUnparent {
		return 1
	}
	return 0
}

func (m model) reparentOptionCount() int {
	return len(m.reparentTargets) + m.reparentUnparentOffset()
}

func (m model) selectedReparentUnparent() bool {
	return m.reparentUnparent && m.reparentTargetIdx == 0
}

func (m *model) clearReparent() {
	m.reparentItemID = ""
	m.reparentTargets = nil
	m.reparentTargetIdx = 0
	m.reparentFlatten = false
	m.reparentUnparent = false
}

func (m model) enterCopyMode() model {
	// In copy mode the conversation is the only thing rendered. Hide the
	// reading cursor too: its background is useful for keyboard navigation,
	// but distracting while selecting text with the terminal.
	m.copyMode = true
	m.copyReturnFocus = m.focus
	m.focus = focusItemList
	if m.projectPane == reviewProjectPane {
		m.focus = focusReadingPane
	}
	return m.recalcLayout()
}

// handleCopyKey keeps full-screen reading deliberately small and predictable:
// keys either scroll the document or leave the mode. Item and lifecycle
// actions are unavailable while their surrounding UI is hidden.
func (m model) handleCopyKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.projectPane == reviewProjectPane {
		if m.reviewDismissID != "" {
			return m.confirmReviewDismiss(msg)
		}
		if m.reviewSearching {
			return m.handleReviewSearchKey(msg)
		}
		if msg.String() == "1" || msg.String() == "2" || msg.String() == "3" {
			m.copyMode = false
			m.focus = m.copyReturnFocus
			m = m.recalcLayout()
			return m.handleReviewKey(msg)
		}
		if m.reviewThreadsMode && (msg.String() == "h" || msg.String() == "left") {
			return m.handleReviewThreadsKey(msg)
		}
		if msg.String() == "f" || msg.String() == "q" || msg.String() == "h" || msg.String() == "left" || (msg.String() == "esc" && m.reviewAnchor < 0 && !m.reviewSearching) {
			m.copyMode = false
			m.focus = m.copyReturnFocus
			return m.recalcLayout(), nil
		}
		// The full-screen review keeps its cursor and selection controls.
		if msg.String() == "?" {
			return m, nil
		}
		return m.handleReviewKey(msg)
	}
	switch msg.String() {
	case "f", "esc", "q", "left", "shift+left", "h":
		m.copyMode = false
		m.focus = m.copyReturnFocus
		m = m.recalcLayout()
	case "up", "shift+up", "k":
		m.stopConversationScroll()
		m.conv.ScrollUp(1)
		m.syncNewBelow()
	case "down", "shift+down", "j":
		m.stopConversationScroll()
		m.conv.ScrollDown(1)
		m.syncNewBelow()
	case "pgup":
		return m, m.pageConversation(-1)
	case "pgdown":
		return m, m.pageConversation(1)
	case "home", "g":
		m.stopConversationScroll()
		m.conv.GotoTop()
		m.syncNewBelow()
	case "end", "G":
		m.stopConversationScroll()
		m.conv.GotoBottom()
		m.syncNewBelow()
	}
	return m, nil
}

func (m model) beginNewDraft(parent string) (tea.Model, tea.Cmd) {
	if m.restoreNewItemDraft() {
		return m.activateNewItemDraft()
	}
	m.draft = true
	m.draftSelected = true
	m.draftBodyStarted = false
	m.draftChannel = m.view.channel
	m.draftParent = parent
	m.relatedDraftFrom = ""
	m.draftItemID = ""
	m.closeMentionPicker()
	m.mode = modeTitle
	m.resetVimEditor()
	m.title.Reset()
	m.title.Width = m.titleWidth()
	m.input.Reset()
	m.updateConv()
	return m, tea.Batch(m.title.Focus(), draftSafetyCheckpoint())
}

// restoreNewItemDraft resumes the sole unwritten item flow. Keeping its
// creation context in the draft prevents a child or related item from being
// silently restored as an unrelated root after a restart.
func (m *model) restoreNewItemDraft() bool {
	if m.store == nil {
		return false
	}
	wasSelected := m.draftSelected
	draft, err := m.store.LoadNewItemDraft()
	if err != nil {
		m.err = err
		return false
	}
	if draft.Title == "" && draft.Body == "" && !draft.BodyStarted {
		return false
	}
	if store.ValidateChannel(draft.Channel) != nil {
		m.err = fmt.Errorf("restore new item draft: unsupported channel %q", draft.Channel)
		return false
	}
	m.draft = true
	m.draftChannel = draft.Channel
	m.draftParent = draft.Parent
	m.relatedDraftFrom = draft.RelatedFrom
	m.returnDraftItemID = draft.RelatedFrom
	m.draftItemID = ""
	m.draftSelected = wasSelected
	m.title.Reset()
	m.title.SetValue(draft.Title)
	m.title.CursorEnd()
	m.input.Reset()
	m.input.SetValue(draft.Body)
	m.input.CursorEnd()
	m.draftBodyStarted = draft.BodyStarted
	if draft.RelatedFrom != "" {
		m.returnDraftContent, err = m.store.LoadDraft(draft.RelatedFrom)
		if err != nil {
			m.err = err
		}
		m.returnDraftRow = strings.Count(m.returnDraftContent, "\n")
		if lastNewline := strings.LastIndex(m.returnDraftContent, "\n"); lastNewline >= 0 {
			m.returnDraftCol = len([]rune(m.returnDraftContent[lastNewline+1:]))
		} else {
			m.returnDraftCol = len([]rune(m.returnDraftContent))
		}
	}
	m.mode = modeNav
	m.title.Blur()
	m.input.Blur()
	return true
}

func (m model) activateNewItemDraft() (tea.Model, tea.Cmd) {
	m.view = channelView(m.draftChannel)
	m.draftSelected = true
	m.resetVimEditor()
	if m.draftBodyStarted {
		m.mode = modeCompose
		m.title.Blur()
		m = m.recalcLayout()
		m.updateConv()
		m.refreshMentionPicker()
		return m, tea.Batch(m.input.Focus(), draftSafetyCheckpoint())
	}
	m.mode = modeTitle
	m.input.Blur()
	m = m.recalcLayout()
	m.updateConv()
	return m, tea.Batch(m.title.Focus(), draftSafetyCheckpoint())
}

func (m model) editingNewItemDraft() bool {
	return m.draftVisible() && m.draftSelected && (m.mode == modeTitle || m.mode == modeCompose)
}

func (m model) newItemDraftBlank() bool {
	return strings.TrimSpace(m.title.Value()) == "" && strings.TrimSpace(m.input.Value()) == ""
}

func (m model) draftVisible() bool {
	return m.draft && !m.view.archive && (m.draftChannel == "" || m.view.channel == m.draftChannel)
}

func sessionProviderIndex(provider supervisor.Provider) int {
	for i, p := range sessionProviders {
		if p == provider {
			return i
		}
	}
	return 0
}

// openComposer focuses the turn textarea for the selected item.
func (m model) openComposer() (tea.Model, tea.Cmd) {
	m.mode = modeCompose
	m.resetVimEditor()
	m.closeMentionPicker()
	m.draftItemID = m.selectedID()
	m.draftSavedContent = ""
	m.input.Reset()
	if content, err := m.store.LoadDraft(m.draftItemID); err != nil {
		m.err = err
	} else {
		m.input.SetValue(content)
		m.draftSavedContent = content
		m.input.CursorEnd()
		if content != "" {
			m.pendingDraftItemID = m.draftItemID
		} else {
			m.pendingDraftItemID = ""
		}
	}
	m = m.recalcLayout()
	m.refreshMentionPicker()
	return m, tea.Batch(m.input.Focus(), draftSafetyCheckpoint())
}

func textareaCursor(ta textarea.Model) (row, col int) {
	v := reflect.ValueOf(&ta).Elem()
	rowField, colField := v.FieldByName("row"), v.FieldByName("col")
	if rowField.IsValid() && colField.IsValid() {
		return int(rowField.Int()), int(colField.Int())
	}
	return 0, len([]rune(ta.Value()))
}

// textareaCursorOffset converts textarea's logical line/cursor pair into a
// rune offset in Value. textarea keeps soft-wrapped rows separate from logical
// lines, so using LineInfo.RowOffset here would make a mention split across a
// soft wrap look like two tokens.
func textareaCursorOffset(ta textarea.Model) int {
	row, col := textareaCursor(ta)
	lines := strings.Split(ta.Value(), "\n")
	if len(lines) == 0 {
		return 0
	}
	row = max(0, min(row, len(lines)-1))
	offset := 0
	for i := 0; i < row; i++ {
		offset += len([]rune(lines[i])) + 1
	}
	return offset + max(0, min(col, len([]rune(lines[row]))))
}

// setTextareaCursorOffset restores a logical cursor after replacing a token.
// Bubbles exposes SetCursor for a column but not the logical line; the
// textarea's row/col are already read by textareaCursor above, so use the same
// narrowly-scoped reflection seam to set the row before calling its public
// column setter. This preserves Unicode rune offsets and avoids navigating
// through soft-wrapped visual rows.
func setTextareaCursorOffset(ta *textarea.Model, offset int) {
	runes := []rune(ta.Value())
	offset = clampMentionOffset(offset, len(runes))
	row, lineStart := 0, 0
	for i := 0; i < offset; i++ {
		if runes[i] == '\n' {
			row++
			lineStart = i + 1
		}
	}
	col := offset - lineStart

	if setTextareaCursorOffsetRaw(ta, row, col) {
		// A value replacement leaves the textarea viewport at the position
		// where SetValue finished. A no-op update asks Bubbles to reposition
		// that viewport around the restored cursor, including after soft wraps.
		updated, _ := ta.Update(nil)
		*ta = updated
		return
	}
	// The fallback is only for a future textarea implementation that removes
	// the private row field. It still leaves a valid cursor, if not the exact
	// multiline location.
	ta.CursorEnd()
}

// setTextareaCursorOffsetRaw changes only the private logical cursor fields.
// It is used with textarea copies while measuring layout: those copies share
// the viewport pointer, so running Update on one would scroll the live editor.
func setTextareaCursorOffsetRaw(ta *textarea.Model, row, col int) bool {
	v := reflect.ValueOf(ta).Elem()
	rowField := v.FieldByName("row")
	if rowField.IsValid() && rowField.CanAddr() {
		reflect.NewAt(rowField.Type(), unsafe.Pointer(rowField.UnsafeAddr())).Elem().SetInt(int64(row))
		ta.SetCursor(col)
		return true
	}
	return false
}

func (m model) beginRelatedDraft() (tea.Model, tea.Cmd) {
	m.checkpointTurnDraft()
	if m.restoreNewItemDraft() {
		return m.activateNewItemDraft()
	}
	m.relatedDraftFrom = m.selectedID()
	m.returnDraftItemID = m.relatedDraftFrom
	m.returnDraftContent = m.input.Value()
	m.returnDraftRow, m.returnDraftCol = textareaCursor(m.input)
	m.draft = true
	m.draftSelected = true
	m.draftBodyStarted = false
	m.draftChannel = m.view.channel
	m.draftParent = ""
	m.draftItemID = ""
	m.closeMentionPicker()
	m.mode = modeTitle
	m.resetVimEditor()
	m.title.Reset()
	m.title.Width = m.titleWidth()
	m.input.Reset()
	m.updateConv()
	return m, tea.Batch(m.title.Focus(), draftSafetyCheckpoint())
}

func draftSafetyCheckpoint() tea.Cmd {
	return tea.Tick(draftSafety, func(time.Time) tea.Msg { return draftSafetyMsg{} })
}

func statusIndex(s models.Status) int {
	for i, c := range userStatuses {
		if c == s {
			return i
		}
	}
	return 0
}

// handleTitleKey drives the inline title editor for a draft item. Enter
// commits the title — titles are single-line, so there is nothing else Enter
// could mean here — and moves on to the body, which is the other half of a
// mandatory pair. The item is not written until the body is submitted.
func (m model) handleTitleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		if !m.vim.normal || m.vim.visual {
			next, cmd, _ := m.handleVimTitleKey(msg)
			return next, cmd
		}
		if m.newItemDraftBlank() {
			m.clearNewItemDraft()
			m = m.cancelDraft()
		} else {
			m.checkpointNewItemDraft()
			m = m.closeNewItemDraft()
		}
		return m, nil
	case "ctrl+c":
		m.clearNewItemDraft()
		m = m.cancelDraft()
		return m, nil
	case "enter":
		if store.ValidateTitle(m.title.Value()) != nil {
			return m, nil // refuse to advance rather than create a bad item
		}
		m.title.Blur()
		m.draftBodyStarted = true
		next, cmd := m.openComposer()
		got := next.(model)
		got.checkpointNewItemDraft()
		return got, cmd
	}
	next, cmd, handled := m.handleVimTitleKey(msg)
	if handled {
		return next, cmd
	}
	next.title, cmd = next.title.Update(msg)
	return next.scheduleDraftCheckpoint(cmd)
}

// commitDraft writes the pending item from the title and the body just typed.
func (m model) commitDraft(body string) model {
	// New items start in backlog: created, but not yet the agent's problem.
	// Which the default filter hides — so creating one reveals backlog, or the
	// item you just wrote would disappear the moment you finished it.
	m.showBacklog = true
	var item models.Item
	var err error
	if m.draftParent != "" {
		item, err = m.store.CreateSubthread(m.draftParent, m.title.Value(), body, models.TypeThread, models.StatusBacklog)
	} else {
		item, err = m.store.CreateItem(m.draftChannel, m.title.Value(), body, models.TypeThread, models.StatusBacklog, "")
	}
	if err != nil {
		m.err = err
		return m.closeNewItemDraft()
	}
	m.clearNewItemDraft()
	if m.relatedDraftFrom != "" {
		if _, err := m.store.AddMention(item.ID, m.relatedDraftFrom); err != nil {
			m.err = err
			return m.cancelDraft()
		}
		return m.restoreRelatedComposer(item.ID)
	}
	m.draft = false
	m.draftSelected = false
	m.draftBodyStarted = false
	m.draftChannel = ""
	m.draftParent = ""
	// Reload synchronously so the new item is selectable in this same frame
	// rather than after a round trip through loadItemsCmd.
	m.reload()
	m.restoreSelection(item.ID)
	m.updateConv()
	return m
}

func (m model) cancelDraft() model {
	if m.relatedDraftFrom != "" {
		return m.restoreRelatedComposer("")
	}
	parent := m.draftParent
	m.draft = false
	m.draftSelected = false
	m.draftBodyStarted = false
	m.draftChannel = ""
	m.draftParent = ""
	m.mode = modeNav
	m.title.Blur()
	if parent != "" {
		m.restoreSelection(parent)
	} else if m.selected >= len(m.items) {
		m.selected = max(0, len(m.items)-1)
	}
	m.updateConv()
	return m
}

func (m model) closeNewItemDraft() model {
	m.mode = modeNav
	m.draftSelected = true
	m.title.Blur()
	m.input.Blur()
	m.focus = focusItemList
	m.pendingDraftItemID = ""
	m = m.recalcLayout()
	m.updateConv()
	return m
}

func (m model) restoreRelatedComposer(createdID string) model {
	m.resetVimEditor()
	m.draft = false
	m.draftSelected = false
	m.draftBodyStarted = false
	m.draftChannel = ""
	m.draftParent = ""
	m.relatedDraftFrom = ""
	m.mode = modeCompose
	m.selected = 0
	for i, item := range m.items {
		if item.ID == m.returnDraftItemID {
			m.selected = i
			break
		}
	}
	m.input.Reset()
	m.input.SetValue(m.returnDraftContent)
	for i := 0; i < m.returnDraftRow; i++ {
		m.input.CursorDown()
	}
	m.input.SetCursor(m.returnDraftCol)
	m.draftItemID = m.returnDraftItemID
	m.draftSavedContent = m.returnDraftContent
	if m.returnDraftContent != "" {
		m.pendingDraftItemID = m.returnDraftItemID
	} else {
		m.pendingDraftItemID = ""
	}
	m.title.Reset()
	m.title.Blur()
	m.input.Focus()
	m.refreshMentionPicker()
	m.updateConv()
	if createdID != "" {
		m.err = nil
		m.reload()
		m.restoreSelection(m.returnDraftItemID)
		m.updateConv()
	}
	return m
}

// handleStatusKey drives the status selector popup.
func (m model) handleStatusKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q":
		m.mode = modeNav
	case "j", "down":
		if m.statusIdx < len(userStatuses)-1 {
			m.statusIdx++
		}
	case "k", "up":
		if m.statusIdx > 0 {
			m.statusIdx--
		}
	case "enter":
		if m.selected < len(m.items) {
			item := m.items[m.selected]
			status := userStatuses[m.statusIdx]
			optimistic := item
			optimistic.Status = status
			if status == models.StatusActive {
				optimistic.Status = item.StatusOnActivation()
			}
			m.itemsLoadGeneration++ // invalidate a snapshot that predates this action
			m.err = nil
			m.replaceItemSnapshot(optimistic)
			m.mode = modeNav
			return m, setStatusCmd(m.store, item, status)
		}
		m.mode = modeNav
		return m, nil
	}
	return m, nil
}

// handleSessionKey is step one of "S": pick a provider for a fresh context.
// Enter advances to modeSessionModel to pick that provider's model rather
// than starting the session immediately — the persisted provider and model
// travel together with the empty cursor, so the next dispatch cannot resume
// a session from the other CLI or launch with the wrong model.
func (m model) handleSessionKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q":
		m.mode = modeNav
	case "j", "down":
		if m.sessionIdx < len(sessionProviders)-1 {
			m.sessionIdx++
		}
	case "k", "up":
		if m.sessionIdx > 0 {
			m.sessionIdx--
		}
	case "enter":
		m.sessionProvider = sessionProviders[m.sessionIdx]
		m.mode = modeSessionModel
		m.sessionModelIdx = 0
		m.sessionModels = nil
		m.sessionModelsErr = nil
		m.sessionModelsLoading = true
		return m, loadModelsCmd(m.sup, m.sessionProvider)
	}
	return m, nil
}

// handleSessionModelKey is step two of "S": pick a model from
// sessionProvider's AvailableModels, then advance to effort selection.
// Esc returns to the provider list rather than all the way to modeNav — the
// user backed out of one step, not the whole flow.
func (m model) handleSessionModelKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q":
		m.mode = modeSession
	case "j", "down":
		if m.sessionModelIdx < len(m.sessionModels)-1 {
			m.sessionModelIdx++
		}
	case "k", "up":
		if m.sessionModelIdx > 0 {
			m.sessionModelIdx--
		}
	case "enter":
		if m.sessionModelIdx < len(m.sessionModels) {
			opt := m.sessionModels[m.sessionModelIdx]
			m.sessionEfforts = append([]string(nil), opt.SupportedReasoningEfforts...)
			m.sessionEffortIdx = effortIndex(m.selectedEffortPreference(), m.sessionEfforts)
			if m.sessionEffortIdx < 0 {
				m.sessionEffortIdx = effortIndex(opt.DefaultReasoningEffort, m.sessionEfforts)
			}
			if m.sessionEffortIdx < 0 {
				m.sessionEffortIdx = 0
			}
			m.mode = modeSessionEffort
		}
	}
	return m, nil
}

func effortIndex(effort string, efforts []string) int {
	for i, candidate := range efforts {
		if candidate == effort {
			return i
		}
	}
	return -1
}

func (m model) selectedEffortPreference() string {
	provider, _, effort, _, _ := m.sup.Session(m.selectedID())
	if provider == m.sessionProvider {
		return effort
	}
	return m.sup.PreferredEffort(m.sessionProvider)
}

func (m model) handleSessionEffortKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q":
		m.mode = modeSessionModel
	case "j", "down":
		if m.sessionEffortIdx < len(m.sessionEfforts)-1 {
			m.sessionEffortIdx++
		}
	case "k", "up":
		if m.sessionEffortIdx > 0 {
			m.sessionEffortIdx--
		}
	case "enter":
		if m.sessionModelIdx < len(m.sessionModels) && m.sessionEffortIdx < len(m.sessionEfforts) {
			err := m.sup.StartNewSession(m.selectedID(), m.sessionProvider, m.sessionModels[m.sessionModelIdx].ID, m.sessionEfforts[m.sessionEffortIdx])
			if err != nil {
				m.err = err
			}
			m.mode = modeNav
		}
	}
	return m, nil
}

// handleQuitKey answers the confirmation shown when quitting would kill a
// running turn. Confirmation is deliberately an explicit y rather than any key
// or a second q, since the keystroke that reaches it is one the user pressed
// expecting to leave, not to decide anything.
func (m model) handleQuitKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "y", "Y":
		return m, tea.Quit
	default:
		m.mode = modeNav
		return m, nil
	}
}

// handleProposalKey keeps an unaccepted suggestion from becoming a hidden
// half-conversation. The decision changes its lifecycle explicitly: keep
// parks it, start queues it, and reject removes it.
func (m model) handleProposalKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if m.selected >= len(m.items) {
		m.mode = modeNav
		return m, nil
	}
	item := m.items[m.selected]
	switch msg.String() {
	case "up", "shift+up":
		m.mode = modeNav
		m.moveItemSelectionWithPrompt(-1, false)
		return m, nil
	case "j", "down", "shift+down":
		m.mode = modeNav
		m.moveItemSelectionWithPrompt(1, false)
		return m, nil
	case "esc", "q":
		m.mode = modeNav
	case "k":
		if _, err := m.store.SetStatus(item.ID, models.StatusBacklog); err != nil {
			m.err = err
		}
		m.mode = modeNav
		return m.requestItemsLoad(m.view, true)
	case "s":
		if updated, err := m.store.RequestDispatch(item.ID, true); err != nil {
			m.err = err
		} else if updated.Status == models.StatusPendingAgent && m.sup != nil {
			m.sup.Enqueue(item.ID)
		}
		m.mode = modeNav
		return m.requestItemsLoad(m.view, m.showBacklog)
	case "x":
		if err := m.store.DeleteItem(item.ID); err != nil {
			m.err = err
		}
		m.mode = modeNav
		return m.requestItemsLoad(m.view, m.showBacklog)
	}
	return m, nil
}

// itemStatusIndicator gives goal mode its blue marker while preserving the
// filled working dot and outlined idle dot.
func itemStatusIndicator(item models.Item) (string, lipgloss.Color, bool) {
	if item.Mode == models.AgentModeGoal {
		if item.Status == models.StatusAgentAcknowledged {
			return "●", goalFg, true
		}
		return "○", goalFg, true
	}
	return statusIndicator(item.Status)
}

// statusIndicator gives the glyph and colour of an item's list marker. Active
// hand-offs use filled dots; queued and parked items use outlined dots so they
// keep their place in the icon column without looking active.
func statusIndicator(s models.Status) (string, lipgloss.Color, bool) {
	switch s {
	case models.StatusPendingUser:
		return "●", pendingFg, true // your turn
	case models.StatusAgentAcknowledged:
		return "●", workingFg, true // agent is on it
	case models.StatusPendingAgent:
		return "○", workingFg, true // queued for the agent
	case models.StatusBacklog:
		return "○", dimFg, true // parked
	}
	return "", "", false
}

// reload refreshes items in place. The async loadItemsCmd is still the normal
// path; this exists for the few spots that must see the new list immediately.
func (m *model) reload() {
	// A synchronous refresh supersedes every asynchronous load already in
	// flight. Increment before reading so even an early error invalidates the
	// older result.
	m.itemsLoadGeneration++
	loaded := loadItemsCmd(m.store, m.view, m.showBacklog, m.itemsLoadGeneration)()
	msg, ok := loaded.(itemsLoadedMsg)
	if !ok {
		m.err = loaded.(error)
		return
	}
	items := msg.allItems
	m.summaryMode = true

	backlogOrder, childOrders := msg.backlogOrder, msg.childOrders

	if m.childMoveMode {
		current := findItem(items, m.selectedID())
		if current.ID == "" || current.Parent != m.childMoveParent || models.TerminalStatuses[current.Status] {
			m.closeChildMove()
		} else {
			var conflict bool
			m.childMoveOrder, m.childMoveBase, conflict = reconcileChildMoveOrder(
				m.childMoveOrder, m.childMoveBase, childOrders[m.childMoveParent],
			)
			m.childMoveConflict = m.childMoveConflict || conflict
		}
	}
	m.allItems = items
	m.familySummaries = summarizeFamilies(items)
	if m.backlogMoveMode {
		m.backlogMoveOrder = rebaseBacklogMoveOrder(m.backlogMoveOrder, backlogOrder)
	}
	m.backlogOrder = backlogOrder
	m.childOrders = childOrders
	m.searchIndex = nil
	m.queueSQLSearch(true)
	m.items, m.hiddenBacklog = m.prepareVisibleItems(items)
}

// replaceItemSnapshot applies a status result to the loaded list immediately,
// preserving the current selection while the authoritative refresh runs.
func (m *model) replaceItemSnapshot(item models.Item) {
	selectedID := m.selectedID()
	previousConvItemID := m.convItemID
	wasAtBottom := m.conv.AtBottom()
	if m.allItems == nil {
		m.allItems = append([]models.Item(nil), m.items...)
	}
	found := false
	for i := range m.allItems {
		if m.allItems[i].ID == item.ID {
			m.allItems[i] = item
			found = true
			break
		}
	}
	if !found {
		m.allItems = append(m.allItems, item)
	}
	m.familySummaries = summarizeFamilies(m.allItems)
	m.items, m.hiddenBacklog = m.prepareVisibleItems(m.allItems)
	m.restoreSelection(selectedID)
	if selectedID != "" && selectedID != m.selectedID() {
		m.focus = focusItemList
		m.convSelection = -1
	}
	m.modalListPanelCache = ""
	m.modalListPanelCacheValid = false
	m.updateConv()
	if m.convItemID != previousConvItemID || wasAtBottom {
		m.conv.GotoBottom()
		m.newBelow = false
	}
}

// chooseMention replaces the complete token around the cursor with a
// canonical literal mention. The picker closes because the inserted trailing
// space is deliberately outside the mention token.
func (m model) chooseMention() (tea.Model, tea.Cmd) {
	if !m.mentionPicker.open || len(m.mentionPicker.items) == 0 {
		return m, nil
	}
	selected := clampMentionOffset(m.mentionPicker.selected, len(m.mentionPicker.items)-1)
	item := m.mentionPicker.items[selected]
	if m.reviewComposer.active && m.reviewComposer.selectingDestination {
		return m.chooseReviewDestination(item)
	}
	oldHeight := m.currentInputHeight()
	content, cursor := replaceMention(m.input.Value(), m.mentionPicker.start, m.mentionPicker.end, item.ID)
	m.input.SetValue(content)
	setTextareaCursorOffset(&m.input, cursor)
	m.closeMentionPicker()
	if height := m.currentInputHeight(); height != oldHeight {
		m = m.adjustInputHeight(height)
	}
	return m.scheduleDraftCheckpoint(nil)
}

func (m model) handleInputKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	vimBefore := m.vimSnapshot()
	if m.vimTextareaEditor() && !m.vim.normal && m.vim.insertBefore == nil {
		m.vim.insertBefore = &vimBefore
	}
	if m.vimTextareaEditor() && !m.vim.normal && m.vim.insertBase == nil {
		m.vim.insertBase = &vimBefore
	}
	if m.reviewComposer.active {
		return m.handleReviewComposerKey(msg)
	}
	if m.editingProject && m.projectPreview {
		switch msg.String() {
		case "ctrl+o":
			m.projectPreview = false
			m = m.recalcLayout()
			setTextareaCursorOffset(&m.input, m.projectCursor)
			return m, m.input.Focus()
		case "pgup":
			return m, m.pageConversation(-1)
		case "pgdown":
			return m, m.pageConversation(1)
		case "up", "k":
			m.conv.ScrollUp(1)
			m.syncNewBelow()
			return m, nil
		case "down", "j":
			m.conv.ScrollDown(1)
			m.syncNewBelow()
			return m, nil
		case "ctrl+s", "esc":
			// Saving and canceling use the same paths as the editor view.
		default:
			return m, nil
		}
	}
	if msg.String() == "shift+tab" && !m.editingProject && !m.editingNewItemDraft() {
		return m.toggleSelectedAgentMode()
	}
	if m.mentionPicker.open {
		switch {
		case msg.String() == "esc":
			m.closeMentionPicker()
			return m, nil
		case msg.Type == tea.KeyUp || msg.String() == "up":
			if m.mentionPicker.selected > 0 {
				m.mentionPicker.selected--
			}
			return m, nil
		case msg.Type == tea.KeyDown || msg.String() == "down":
			if m.mentionPicker.selected < len(m.mentionPicker.items)-1 {
				m.mentionPicker.selected++
			}
			return m, nil
		case (msg.String() == "enter" || msg.String() == "tab") && len(m.mentionPicker.items) > 0:
			return m.chooseMention()
		case msg.String() == "tab":
			// Tab is a picker command rather than textarea content even when
			// there are no matches. Dismiss it without changing the draft.
			m.closeMentionPicker()
			return m, nil
		}
	}
	if m.editingProject && msg.String() == "ctrl+o" {
		m.projectCursor = textareaCursorOffset(m.input)
		m.projectPreview = true
		m.input.Blur()
		m = m.recalcLayout()
		return m, nil
	}
	if m.vimTextareaEditor() {
		next, cmd, handled := m.handleVimKey(msg)
		if handled {
			return next, cmd
		}
		m = next
	}
	switch msg.String() {
	case "ctrl+n":
		if !m.editingNewItemDraft() && !m.editingProject && m.selected < len(m.items) && m.items[m.selected].Status != models.StatusProposed {
			return m.beginRelatedDraft()
		}
		return m, nil
	case "ctrl+s":
		content := strings.TrimSpace(m.input.Value())
		if m.editingProject {
			m.closeMentionPicker()
			var err error
			if m.projectPane == 1 {
				err = m.store.ReplaceProjectInstructions(content)
			} else {
				err = m.store.ReplaceProjectBrief(content)
			}
			if err != nil {
				m.err = err
				return m, nil
			}
			m.editingProject = false
			m.projectPreview = false
			m.mode = modeNav
			m.input.Blur()
			m = m.recalcLayout()
			m.showProjectContext()
			return m, nil
		}
		if m.editingNewItemDraft() {
			// The body is mandatory, so an empty one leaves the draft open
			// rather than writing a half-item.
			if content == "" {
				return m, nil
			}
			m.closeMentionPicker()
			m.checkpointNewItemDraft()
			branching := m.relatedDraftFrom != ""
			m = m.commitDraft(content)
			if branching {
				return m.requestItemsLoad(m.view, m.showBacklog)
			}
			m.mode = modeNav
			m.input.Blur()
			m = m.recalcLayout()
			return m.requestItemsLoad(m.view, m.showBacklog)
		}
		if content != "" && m.selected < len(m.items) {
			m.closeMentionPicker()
			item := m.items[m.selected]
			updated, err := m.store.AddTurn(item.ID, models.ActorUser, content)
			if err != nil {
				m.err = err
				// Keep the composer and its contents in place. The rejected turn
				// may be retryable after the user changes the item's lifecycle or
				// unparents it, and losing the draft makes the error unnecessarily
				// destructive.
				m.checkpointTurnDraft()
				return m, nil
			}
			if err := m.store.ClearDraft(m.draftItemID); err != nil {
				m.err = err
			}
			m.pendingDraftItemID = ""
			if updated.Status == models.StatusPendingAgent && m.sup != nil {
				m.sup.Enqueue(item.ID)
			}
		}
		m.mode = modeNav
		m.draftItemID = ""
		m.input.Blur()
		m = m.recalcLayout()
		// Your own turn is never "new messages below" — go to the bottom now so
		// the reload that follows sees AtBottom and auto-follows onto it.
		m.conv.GotoBottom()
		return m.requestItemsLoad(m.view, m.showBacklog)
	case "esc":
		m.closeMentionPicker()
		if m.editingProject {
			m.editingProject = false
			m.projectPreview = false
			m.mode = modeNav
			m.input.Blur()
			m = m.recalcLayout()
			m.showProjectContext()
			return m, nil
		}
		if m.editingNewItemDraft() {
			m.checkpointNewItemDraft()
		} else {
			m.checkpointTurnDraft()
		}
		m.input.Blur()
		if m.editingNewItemDraft() {
			// Escape closes the flow but preserves it for the next add action or
			// TUI start. Ctrl+C is the explicit discard action.
			if m.newItemDraftBlank() {
				m.clearNewItemDraft()
				m = m.cancelDraft()
			} else {
				m = m.closeNewItemDraft()
			}
		}
		m.mode = modeNav
		m.draftItemID = ""
		m = m.recalcLayout()
		return m, nil
	case "ctrl+c":
		m.closeMentionPicker()
		if m.editingNewItemDraft() && m.relatedDraftFrom != "" {
			m.clearNewItemDraft()
			return m.restoreRelatedComposer(""), nil
		}
		if m.editingNewItemDraft() {
			m.clearNewItemDraft()
			m.input.Reset()
			m.input.Blur()
			m = m.cancelDraft()
			m.draftItemID = ""
			m = m.recalcLayout()
			return m, nil
		}
		if err := m.store.ClearDraft(m.draftItemID); err != nil {
			m.err = err
		}
		m.pendingDraftItemID = ""
		m.input.Reset()
		m.input.Blur()
		m.mode = modeNav
		m.draftItemID = ""
		m = m.recalcLayout()
		return m, nil
	case "pgdown":
		// The textarea binds neither page key, so they stay available for
		// scrolling the conversation while composing a reply to it.
		return m, m.pageConversation(1)
	case "pgup":
		return m, m.pageConversation(-1)
	}
	prevH := m.currentInputHeight()
	visualLines := m.inputVisualLineCount()
	li := m.input.LineInfo()
	cursorLine := m.input.Line()
	atLineStart := li.RowOffset == 0 && li.ColumnOffset == 0

	// Pre-adjust height BEFORE the textarea processes the keystroke so its
	// internal scroll logic sees the new viewport size and the cursor stays at
	// the same screen row.
	//   Enter     → pre-expand  (below max height; at max height textarea scrolls naturally)
	//   Backspace → pre-shrink  (below max height only; at max height handled post-update)
	switch msg.String() {
	case "enter":
		if !m.editingProject && visualLines >= prevH && prevH < inputMaxHeight {
			m = m.adjustInputHeight(prevH + 1)
		}
	case "backspace":
		if !m.editingProject && atLineStart && cursorLine > 0 && visualLines > inputMinHeight && visualLines == prevH && prevH < inputMaxHeight {
			m = m.adjustInputHeight(prevH - 1)
		}
	}

	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.refreshMentionPicker()
	if m.vimTextareaEditor() && m.vim.normal {
		if msg.Paste {
			m.vimRemember(vimBefore)
			if !m.vim.replaying && m.input.Value() != vimBefore.text {
				m.vim.lastKeys, m.vim.lastPatch = vimCopyKeys([]tea.KeyMsg{msg}), nil
			}
		}
		m.closeMentionPicker()
		setTextareaCursorOffset(&m.input, vimNormalCursor([]rune(m.input.Value()), textareaCursorOffset(m.input)))
	}
	if m.editingProject {
		return m, cmd
	}
	m.draftSequence++
	sequence := m.draftSequence
	cmd = tea.Batch(cmd, tea.Tick(draftDebounce, func(time.Time) tea.Msg {
		return draftCheckpointMsg{sequence: sequence}
	}))
	newVisualLines := m.inputVisualLineCount()

	newH := m.currentInputHeight()
	if newH != prevH {
		m = m.recalcLayout()
		if newH > prevH {
			// A soft wrap is processed while the textarea still has its old
			// height, so it scrolls down to keep the cursor visible. Growing the
			// viewport afterwards must reclaim those newly visible rows or the
			// first wrapped line remains needlessly hidden.
			textareaScrollUp(&m.input, newH-prevH)
		}
	} else if newVisualLines < visualLines && prevH == inputMaxHeight {
		// A line was deleted while at max height: the textarea's repositionView
		// won't scroll up (cursor remains within the visible range), leaving an
		// empty row at the bottom. Decrement the internal viewport YOffset directly.
		textareaScrollUp(&m.input, 1)
	}
	return m, cmd
}

func (m model) scheduleDraftCheckpoint(cmd tea.Cmd) (tea.Model, tea.Cmd) {
	if m.editingProject {
		return m, cmd
	}
	m.draftSequence++
	sequence := m.draftSequence
	return m, tea.Batch(cmd, tea.Tick(draftDebounce, func(time.Time) tea.Msg {
		return draftCheckpointMsg{sequence: sequence}
	}))
}

func (m *model) checkpointTurnDraft() {
	if m.draftItemID == "" {
		return
	}
	content := m.input.Value()
	if content == m.draftSavedContent {
		m.refreshComposingDraft()
		return
	}
	if err := m.store.SaveDraft(m.draftItemID, content); err != nil {
		m.err = err
		return
	}
	m.draftSavedContent = content
	if content == "" {
		m.pendingDraftItemID = ""
	} else {
		m.pendingDraftItemID = m.draftItemID
	}
}

// Clean composers follow shared drafts, including clears after another client
// sends a turn. Uncheckpointed local edits stay in the editor.
func (m *model) refreshComposingDraft() {
	if m.store == nil || m.draftItemID == "" || m.editingProject || m.reviewComposer.active || m.editingNewItemDraft() || m.input.Value() != m.draftSavedContent {
		return
	}
	content, err := m.store.LoadDraft(m.draftItemID)
	if err != nil {
		m.err = err
		return
	}
	if content == m.draftSavedContent {
		return
	}
	m.input.SetValue(content)
	m.input.CursorEnd()
	m.draftSavedContent = content
	m.pendingDraftItemID = ""
	if content != "" {
		m.pendingDraftItemID = m.draftItemID
	}
	m.refreshMentionPicker()
	*m = m.recalcLayout()
}

func (m *model) checkpointNewItemDraft() {
	if !m.editingNewItemDraft() || m.store == nil {
		return
	}
	draft := store.NewItemDraft{
		Channel:     m.draftChannel,
		Parent:      m.draftParent,
		RelatedFrom: m.relatedDraftFrom,
		Title:       m.title.Value(),
		Body:        m.input.Value(),
		BodyStarted: m.mode == modeCompose,
	}
	if err := m.store.SaveNewItemDraft(draft); err != nil {
		m.err = err
	}
}

func (m *model) clearNewItemDraft() {
	if m.store == nil {
		return
	}
	if err := m.store.ClearNewItemDraft(); err != nil {
		m.err = err
	}
}

// rememberItemSelection saves the list cursor before a tab clears the items.
// Project and review cursors do not refer to items in the underlying view.
func (m *model) rememberItemSelection() {
	if m.projectPane != 0 {
		return
	}
	if id := m.selectedID(); id != "" {
		if m.selectedByView == nil {
			m.selectedByView = make(map[listView]string)
		}
		m.selectedByView[m.view] = id
	}
}

func (m model) switchView(v listView) (model, tea.Cmd) {
	m.rememberItemSelection()
	m.projectPane = 0
	m.projectEntries = nil
	m.view = v
	m.draftSelected = false
	m.focus = focusItemList
	m.convSelection = -1
	m.selected = 0
	m.items = nil
	m.showSelected(false)
	return m.requestItemsLoad(v, m.showBacklog)
}

func (m *model) showProjectContext() {
	m.items = nil
	m.selected = 0
	m.convSelection = -1
	m.listOffset = 0
	m.projectEntries = nil
	m.err = nil
	if m.store == nil {
		m.updateConv()
		return
	}
	var content string
	if m.projectPane == 1 {
		content, m.err = m.store.ProjectInstructions()
		m.projectEntries = []projectEntry{{
			title:    "Current instructions",
			meta:     "user-owned behavior rules",
			content:  content,
			editable: true,
		}}
	} else {
		content, m.err = m.store.ProjectBrief()
		m.projectEntries = []projectEntry{{
			title:    "Current brief",
			meta:     "agent-curated project facts",
			content:  content,
			editable: true,
		}}
		if m.err == nil {
			var history []store.ProjectBriefVersion
			history, m.err = m.store.ProjectBriefHistory()
			for _, version := range history {
				m.projectEntries = append(m.projectEntries, projectEntry{
					title:   "Version " + version.Created.Format("2006-01-02"),
					meta:    "previous · " + version.Created.Format("15:04"),
					content: version.Content,
				})
			}
		}
	}
	m.updateConv()
}

func (m *model) showSelectedProjectEntry() {
	m.updateConv()
	m.conv.GotoBottom()
	m.newBelow = false
}

func (m model) filterVisible() bool {
	return m.projectPane == 0 && (m.mode == modeFilter || strings.TrimSpace(m.filterQuery) != "")
}

func (m model) prepareVisibleItems(all []models.Item) ([]models.Item, int) {
	order := m.backlogOrder
	if m.backlogMoveMode {
		order = m.backlogMoveOrder
	}
	childOrders := m.childOrders
	if m.childMoveMode {
		childOrders = make(map[string][]string, len(m.childOrders)+1)
		for parentID, ids := range m.childOrders {
			childOrders[parentID] = ids
		}
		childOrders[m.childMoveParent] = m.childMoveOrder
	}
	var filtered []models.Item
	if m.summaryMode {
		filter := parseListFilter(m.filterQuery)
		hasTerms := len(filter.terms) > 0
		filter.terms = nil
		for _, item := range all {
			if !filter.matchesText(item, "") {
				continue
			}
			if hasTerms && m.searchMatches != nil && !m.searchMatches[item.ID] {
				continue
			}
			filtered = append(filtered, item)
		}
	} else {
		filtered = filterItemsIndexed(all, m.filterQuery, m.searchIndex)
	}
	return m.view.prepareGroupedWithOrdersAndContext(filtered, all, m.showBacklog, m.collapsed, order, childOrders)
}

// applyListFilter applies metadata clauses locally and schedules debounced
// SQL work for text terms. Existing results remain visible while a newer query
// runs; generation guards reject stale responses.
func (m *model) applyListFilter() {
	if m.allItems == nil && m.items != nil {
		// Unit-level and pre-load models may only have a visible slice. Keep a
		// copy as the source so clearing a query can restore it.
		m.allItems = append([]models.Item(nil), m.items...)
		m.familySummaries = summarizeFamilies(m.allItems)
	}
	if m.summaryMode {
		if m.queueSQLSearch(false) {
			return
		}
	} else if m.searchIndex == nil {
		m.searchIndex = buildItemSearchIndex(m.allItems)
	}
	previousID := m.selectedID()
	m.items, m.hiddenBacklog = m.prepareVisibleItems(m.allItems)
	m.listOffset = 0
	selectionChanged := false
	if m.draftVisible() && len(m.items) == 0 {
		m.draftSelected = true
	} else {
		m.restoreSelection(previousID)
		selectionChanged = previousID != m.selectedID()
	}
	if selectionChanged {
		m.showSelected(false)
	}
}

// ── view ─────────────────────────────────────────────────────────────────────

func (m model) View() string {
	defer debuglog.Span("tui.view")()
	if m.width == 0 {
		return "loading…"
	}
	if m.copyMode && m.projectPane == reviewProjectPane {
		return m.renderFullScreenReview()
	}
	if m.copyMode {
		// Bypass renderConv as well as the outer frame: its transient
		// "new messages below" overlay is useful UI, but not copyable content.
		return m.conv.View()
	}

	header := m.renderHeader()
	footer := m.renderFooter()

	listW := m.listWidth()
	threadReader := m.projectPane == reviewProjectPane && m.reviewThreadsMode
	listPanel := ""
	convAreaW := m.width
	if !threadReader {
		listPanel = m.listPanelView()
		convAreaW -= listW + 1
	}
	convScrollbar := renderScrollbar(m.conv.Height, m.conv.TotalLineCount(), m.conv.YOffset)
	convWithScrollbar := lipgloss.JoinHorizontal(lipgloss.Top, m.renderConv(), convScrollbar)
	var convPanel string
	if m.editingProject && !m.projectPreview {
		// Project documents use the reading pane as their editor. Match the
		// reader's padding and scrollbar so the cursor appears in place without
		// leaving a second, narrow composer below it.
		taView := m.turnTextareaView()
		tvp := textareaViewport(&m.input)
		scrollbar := renderScrollbar(m.input.Height(), tvp.TotalLineCount(), tvp.YOffset)
		convPanel = lipgloss.NewStyle().Padding(1, 0, 1, 1).Render(
			lipgloss.JoinHorizontal(lipgloss.Top, taView, scrollbar),
		)
	} else if m.mode == modeHelp {
		helpScrollbar := renderScrollbar(m.shortcuts.Height, m.shortcuts.TotalLineCount(), m.shortcuts.YOffset)
		helpWithScrollbar := lipgloss.JoinHorizontal(lipgloss.Top, m.shortcuts.View(), helpScrollbar)
		convPanel = lipgloss.NewStyle().Padding(1, 0, 1, 1).Render(helpWithScrollbar)
	} else if m.composerSlotVisible() {
		// Per-element padding so the separator spans the full column width,
		// giving │──────── instead of │ ──────── at the corner. Scrollbar
		// occupies the 1-char right padding slot, mirroring the input below.
		viewportBlock := lipgloss.NewStyle().Padding(1, 0, 0, 1).Render(convWithScrollbar)
		// The list keeps its minimum width, so a terminal narrower than the
		// list can leave no room for the conversation pane. Keep the divider
		// renderable while the terminal is being resized instead of passing a
		// negative count to strings.Repeat.
		sep := composerBorderStyle.Render(strings.Repeat("─", max(0, convAreaW)))

		var slotBlock string
		if m.modalVisible() {
			// A modal takes the place of the turn composer. It follows the exact
			// same bottom-slot flow as the textarea: the viewport, separator, and
			// variable-height slot all belong to the reading pane.
			slotBlock = lipgloss.NewStyle().Padding(0, 0, m.modalBottomPadding(), 1).Render(m.modalBox())
		} else {
			// Render textarea first (its View() updates the shared viewport via the
			// internal *viewport.Model pointer), then read the live TotalLineCount.
			taView := m.turnTextareaView()
			tvp := textareaViewport(&m.input)
			// Use the textarea's actual viewport height. In navigation mode a saved
			// draft is deliberately collapsed to inputMinHeight even when its body
			// would normally measure several visual rows; using currentInputHeight
			// here would expand the rendered scrollbar and shift the whole frame.
			scrollbar := renderScrollbar(m.input.Height(), tvp.TotalLineCount(), tvp.YOffset)
			// Scrollbar occupies the 1-char right padding slot; overall width = convAreaW.
			slotBlock = lipgloss.NewStyle().Padding(0, 0, 1, 1).Render(
				lipgloss.JoinHorizontal(lipgloss.Top, taView, scrollbar),
			)
		}
		convPanel = lipgloss.JoinVertical(lipgloss.Left, viewportBlock, sep, slotBlock)
		if m.mode == modeCompose && m.mentionPicker.open {
			// The picker is anchored in the complete composer slot, just as
			// before modal drawers were introduced.
			convPanel = m.overlayMentionPickerAtCursor(convPanel)
		} else if m.mode == modeGroup && m.groupPicker.open {
			convPanel = m.overlayGroupPickerAtCursor(convPanel)
		}
	} else {
		convPanel = lipgloss.NewStyle().Padding(1, 0, 1, 1).Render(convWithScrollbar)
	}
	mainRow := convPanel
	if !threadReader {
		mainRow = lipgloss.JoinHorizontal(lipgloss.Top, listPanel, convPanel)
	}

	frame := lipgloss.JoinVertical(lipgloss.Left, header, mainRow, footer)
	if m.mode == modeQuit {
		// Quit confirmation belongs to the whole session rather than the
		// selected conversation, so it remains a full-frame overlay.
		frame = overlayCentered(frame, m.quitConfirmBox(), m.width)
	}
	return frame
}

// listPanelView reuses the unchanged left pane while a modal selector is
// active. Selector keys only redraw the popup and its selection marker.
func (m model) listPanelView() string {
	if m.reusesListPanel() && m.modalListPanelCacheValid {
		return m.modalListPanelCache
	}
	return m.renderListPanel()
}

func (m model) reusesListPanel() bool {
	return m.modalVisible() || m.mode == modeHelp
}

func (m model) renderListPanel() string {
	listW := m.listWidth()
	mainH := m.height - 2 // subtract header and footer
	listAvailH := mainH - 2
	if m.filterVisible() {
		listAvailH--
	}
	listContent, listScrollbarStr := m.renderList(listAvailH)
	if m.filterVisible() {
		filterRow := m.renderFilterRow(listW - 2)
		listContent = lipgloss.JoinVertical(lipgloss.Left, filterRow, listContent)
		listScrollbarStr = lipgloss.JoinVertical(lipgloss.Top, " ", listScrollbarStr)
	}
	listWithScrollbar := lipgloss.JoinHorizontal(lipgloss.Top, listContent, listScrollbarStr)
	listPanelStyle := lipgloss.NewStyle().
		// No right padding: the scrollbar occupies that column instead,
		// mirroring the conv pane and composer below.
		Padding(1, 0, 1, 1).
		BorderRight(true).
		BorderStyle(lipgloss.NormalBorder()).
		Height(mainH)
	return listPanelStyle.Width(listW).Render(listWithScrollbar)
}

// renderConv renders the conversation viewport, overlaying a "new messages
// below" bar on its final row when a turn has landed out of sight. The bar
// replaces the last line rather than being appended, so the pane keeps its
// exact height and nothing else in the layout shifts.
func (m model) renderConv() string {
	view := m.conv.View()
	lines := strings.Split(view, "\n")
	if len(lines) == 0 {
		return view
	}
	if m.newBelow {
		lines[len(lines)-1] = newBelowStyle.Width(m.conv.Width).Align(lipgloss.Center).
			Render("↓ new messages below ↓")
	}
	return strings.Join(lines, "\n")
}

type shortcutHelpRow struct {
	keys   string
	action string
}

type shortcutHelpSection struct {
	title string
	rows  []shortcutHelpRow
}

func shortcutHelpContent(width int) string {
	width = max(1, width)
	sections := []shortcutHelpSection{
		{title: "Navigation", rows: []shortcutHelpRow{
			{"?", "Open or close this shortcut guide."},
			{"← / h, → / l", "Move focus between the item list and reading pane."},
			{"< / >", "Narrow or widen the left pane by two columns across all views."},
			{"↑ / k, ↓ / j", "Move through items, or select conversation entries when the reading pane has focus."},
			{"Space", "Fold an item family in the list; expand or collapse a selected partial trace in the reader."},
			{"PgUp / PgDn", "Scroll the reading pane by half a screen."},
			{"f", "Show only the reading pane for terminal copy and selection."},
			{"/", "Filter items by text."},
		}},
		{title: "Items", rows: []shortcutHelpRow{
			{"a", "Create a root item."},
			{"c", "Create a subthread under the selected item."},
			{"t / Enter", "Write a turn on the selected item, or reopen its draft."},
			{"s", "Change status; on a proposed item, start it."},
			{"G", "Go: dispatch the selected live item without adding a turn."},
			{"P", "Pause queued dispatches while batching item changes; active turns continue."},
			{"Shift+Tab", "Cycle the selected item through CHAT → CODE → GOAL while navigating or writing a turn. Send a user turn to start a goal; cycling away ends it."},
			{"S", "Choose a fresh agent session, model, and effort."},
			{"m", "Move the item under another item; f in the picker also moves its children."},
			{"g", "Edit the selected item's group."},
			{"b", "Show or hide backlog items."},
			{"v", "Reorder a selected child among its siblings, or a backlog family; j/k previews, Enter commits, Esc cancels."},
			{"r", "Refresh the current view."},
			{"q", "Quit; confirm if a turn is running."},
			{"Ctrl+C", "Interrupt the selected item; quit when no turns are running."},
		}},
		{title: "Views", rows: []shortcutHelpRow{
			{"1 / 2 / 3 / 4", "Open Inbox, Archive, Project Context, or Review changes."},
			{"Tab", "In Project Context, switch between instructions and brief."},
			{"Review changes", "Browse current changes; / searches files/code, n/N repeats; c toggles full context; d toggles side-by-side; [ and ] move between hunks; v selects; s chooses old/new attachment side; r refreshes."},
			{"Review questions", "a asks about selected code or the whole item; @ chooses a destination; b submits all drafts in one turn."},
			{"Review threads", "Tab switches code/threads; l focuses the first thread or opens the thread at a code marker; j/k select whole threads; t replies; h returns to code; x discards an unsent message; F requests a commit; X dismisses a review and retains its discussion on disk."},
			{"e", "Edit the selected project document."},
			{"Ctrl+O", "Toggle between the project document editor and Markdown preview."},
			{"Esc", "In the project editor, enter normal mode from insert mode. In normal mode or preview, discard unsaved edits."},
		}},
		{title: "Writing and selection", rows: []shortcutHelpRow{
			{"Ctrl+S", "Submit a turn in either editor mode, create an item, or save the current edit."},
			{"Ctrl+N", "Start a related item from the turn editor."},
			{"@", "Search for and insert an item mention in an editor."},
			{"Tab", "Complete the highlighted group suggestion."},
			{"Enter", "Apply the group text as entered, or insert a highlighted mention match."},
			{"Enter", "Move from a new item's title to its body."},
			{"Esc", "In insert mode, enter normal mode; dismiss an open mention picker first. In normal mode, retain the draft and leave the editor. In visual mode, cancel the selection."},
			{"Ctrl+C", "Discard the current turn draft or unfinished new item."},
			{"Ctrl+←/→, Alt+←/→", "Move by word in text editors."},
			{"Ctrl+W, Alt+Backspace", "Delete the previous word in text editors."},
			{"↑/↓, j/k", "Move through choices in dialogs; Enter selects and Esc goes back."},
			{"k / s / x", "On a proposed item, keep for later, start now, or reject."},
			{"g / G, Home / End", "In copy view, jump to the top or bottom; f, Esc, or q returns."},
		}},
		{title: "Vim editing", rows: []shortcutHelpRow{
			{"i/a/I/A/o/O", "Enter insert mode at/beyond the cursor, at line start/end, or on a new line below/above."},
			{"h/j/k/l, arrows", "Move by character or logical line; gj/gk move through wrapped rows."},
			{"w/b/e, W/B/E", "Move by word or whitespace-delimited word; 0/^/$ select line start/first nonblank/end."},
			{"gg/G, %", "Go to the first/last or counted line; % matches parentheses, brackets, or braces."},
			{"f/F/t/T, ;/,", "Find or approach a character on the current line; repeat forward/backward."},
			{"d/c/y + motion", "Delete, change, or yank; repeat the operator for whole lines, or use iw/aw for a word."},
			{"x/X/r/s/S/D/C", "Delete a character, replace, substitute a character/line, or delete/change through line end."},
			{"p/P, v/V", "Put the unnamed register after/before the cursor; select characters/lines for d/c/y."},
			{"u, Ctrl+R, .", "Undo, redo, or repeat the last change. Insert sessions undo as one unit."},
			{"Counts", "Prefix movements, operators, insert commands, or repeat with a number; counts are bounded at 10,000."},
		}},
	}

	keyWidth := 0
	for _, section := range sections {
		for _, row := range section.rows {
			keyWidth = max(keyWidth, lipgloss.Width(row.keys))
		}
	}
	keyColumn := min(22, keyWidth)
	lines := []string{
		warningHeaderStyle.Render(ansi.Truncate("Keyboard shortcuts", width, "…")),
		dimStyle.Render(ansi.Truncate("Keys depend on the active pane or dialog.", width, "…")),
		"",
	}
	for _, section := range sections {
		lines = append(lines, warningHeaderStyle.Render(ansi.Truncate(section.title, width, "…")))
		for _, row := range section.rows {
			if width >= 48 {
				key := ansi.Truncate(row.keys, keyColumn, "…")
				keyCell := lipgloss.NewStyle().Bold(true).Foreground(pendingFg).Width(keyColumn).Render(key)
				descWidth := max(1, width-keyColumn-2)
				descLines := strings.Split(wrapText(row.action, descWidth), "\n")
				lines = append(lines, keyCell+"  "+descLines[0])
				for _, continuation := range descLines[1:] {
					lines = append(lines, strings.Repeat(" ", keyColumn+2)+continuation)
				}
				continue
			}

			lines = append(lines, lipgloss.NewStyle().Bold(true).Foreground(pendingFg).
				Render(ansi.Truncate(row.keys, width, "…")))
			indent := min(2, max(0, width-1))
			for _, descLine := range strings.Split(wrapText(row.action, max(1, width-indent)), "\n") {
				lines = append(lines, strings.Repeat(" ", indent)+descLine)
			}
		}
		lines = append(lines, "")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}

func (m model) modalBox() string {
	switch m.mode {
	case modeStatus:
		return m.statusPopup()
	case modeSession:
		return m.sessionPopup()
	case modeSessionModel:
		return m.sessionModelPopup()
	case modeSessionEffort:
		return m.sessionEffortPopup()
	case modeProposal:
		return m.proposalPopup()
	case modeReparent:
		return m.reparentPopup()
	case modeQuit:
		return m.quitConfirmBox()
	default:
		return ""
	}
}

func (m model) sessionPopup() string {
	itemID := m.selectedID()
	current, currentModel, currentEffort, id, updated := m.sup.Session(itemID)
	rows := make([]string, len(sessionProviders))
	for i, provider := range sessionProviders {
		marker, sty := "  ", lipgloss.NewStyle()
		if i == m.sessionIdx {
			marker, sty = "› ", lipgloss.NewStyle().Bold(true).Foreground(pendingFg)
		}
		rows[i] = sty.Render(marker + "new " + string(provider) + " session")
	}
	active := string(current)
	if currentModel != "" {
		active += " " + currentModel
	}
	if currentEffort != "" {
		active += " " + currentEffort
	}
	if id == "" {
		active += " (none)"
	} else if m.sup.SessionIsStale(itemID) {
		if current == supervisor.ProviderClaude {
			active += " (over 1h old; fresh recommended)"
		} else {
			active += " (over 30m old; fresh recommended)"
		}
	} else if current == supervisor.ProviderCodex {
		active += " (resumes this item; 30m cache window)"
	} else if !updated.IsZero() {
		active += " (resumes this item; 1h cache window)"
	}
	header := ansi.Truncate("agent session · this item "+active, m.modalContentWidth(), "…")
	return warningHeaderStyle.Render(header) + "\n" + strings.Join(rows, "\n")
}

func (m model) sessionEffortPopup() string {
	rows := make([]string, len(m.sessionEfforts))
	for i, effort := range m.sessionEfforts {
		marker, sty := "  ", lipgloss.NewStyle()
		if i == m.sessionEffortIdx {
			marker, sty = "› ", lipgloss.NewStyle().Bold(true).Foreground(pendingFg)
		}
		rows[i] = sty.Render(marker + effort)
	}
	header := "effort · new " + string(m.sessionProvider) + " session"
	return warningHeaderStyle.Render(header) + "\n" + strings.Join(rows, "\n")
}

// sessionModelPopup is step two of "S": choose a model for the
// provider picked in overlaySessionPopup. Its content is asynchronous —
// AvailableModels can be a subprocess round trip for Codex — so it renders a
// loading line until modelsLoadedMsg lands, or the fetch error in its place.
func (m model) sessionModelPopup() string {
	header := ansi.Truncate("model · new "+string(m.sessionProvider)+" session", m.modalContentWidth(), "…")
	var body string
	switch {
	case m.sessionModelsLoading:
		body = dimStyle.Render("  loading models…")
	case m.sessionModelsErr != nil:
		body = dimStyle.Render("  could not list models: " + m.sessionModelsErr.Error())
	default:
		start, end := modalListWindow(m.sessionModelIdx, len(m.sessionModels), m.modalOptionRows())
		rows := make([]string, 0, end-start+2)
		if start > 0 {
			rows = append(rows, dimStyle.Render("  ↑ more models"))
		}
		for i := start; i < end; i++ {
			opt := m.sessionModels[i]
			marker, sty := "  ", lipgloss.NewStyle()
			if i == m.sessionModelIdx {
				marker, sty = "› ", lipgloss.NewStyle().Bold(true).Foreground(pendingFg)
			}
			label := opt.DisplayName
			if opt.Default {
				label += " (default)"
			}
			rows = append(rows, sty.Render(marker+ansi.Truncate(label, max(1, m.modalContentWidth()-lipgloss.Width(marker)), "…")))
		}
		if end < len(m.sessionModels) {
			rows = append(rows, dimStyle.Render("  ↓ more models"))
		}
		body = strings.Join(rows, "\n")
	}
	return warningHeaderStyle.Render(header) + "\n" + body
}

// overlayBox draws a rendered popup over the top rows of the conversation.
// Each popup row replaces a whole line rather than being spliced into one —
// the underlying content is styled, and cutting a line mid-way would mean
// slicing ANSI sequences. Whole-row replacement is the cheap version, and it
// still reads as a floating box.
func overlayBox(lines []string, box string, width int) []string {
	const topRow = 1 // one row of breathing space above the popup
	pad := lipgloss.NewStyle().Width(width)
	for i, boxLine := range strings.Split(box, "\n") {
		row := topRow + i
		if row >= len(lines) {
			break
		}
		lines[row] = pad.Render(boxLine)
	}
	return lines
}

// overlayBoxAt places a rendered popup at a particular row and column while
// preserving ANSI styling in the content underneath. Popup rows replace whole
// screen rows only where they overlap; the horizontal splice is ANSI-aware so
// a cursor-line style cannot bleed through the popup or into the resumed row.
func overlayBoxAt(lines []string, box string, top, left int) []string {
	if len(lines) == 0 || box == "" {
		return lines
	}
	boxRows := strings.Split(box, "\n")
	boxWidth := lipgloss.Width(box)
	panelWidth := 0
	for _, line := range lines {
		panelWidth = max(panelWidth, lipgloss.Width(line))
	}
	if boxWidth > panelWidth {
		boxWidth = panelWidth
	}
	if boxWidth <= 0 {
		return lines
	}
	left = max(0, min(left, panelWidth-boxWidth))
	top = max(0, min(top, len(lines)-len(boxRows)))
	for i, boxRow := range boxRows {
		row := top + i
		if row >= len(lines) {
			break
		}
		under := lines[row]
		before := ansi.Truncate(under, left, "")
		if w := lipgloss.Width(before); w < left {
			before += strings.Repeat(" ", left-w)
		}
		after := ansi.TruncateLeft(under, left+boxWidth, "")
		lines[row] = before + ansiReset + boxRow + ansiReset + after
	}
	return lines
}

// overlayMentionPicker is retained as a small rendering seam for tests and
// callers that only have conversation rows. The live composer uses
// overlayMentionPickerAtCursor below, which anchors the same box above the @
// token.
func (m model) overlayMentionPicker(lines []string) []string {
	return overlayBox(lines, m.mentionPickerBox(), m.conv.Width)
}

func (m model) mentionPickerBox() string {
	const maxRows = 6
	contentWidth := max(1, m.conv.Width-4) // popup border and horizontal padding
	header := ansi.Truncate("mention item · @"+m.mentionPicker.query, contentWidth, "…")
	rows := []string{header}
	if len(m.mentionPicker.items) == 0 {
		rows = append(rows, dimStyle.Render("(no matching items)"))
	} else {
		start := 0
		if m.mentionPicker.selected >= maxRows {
			start = m.mentionPicker.selected - maxRows + 1
		}
		end := min(len(m.mentionPicker.items), start+maxRows)
		for i := start; i < end; i++ {
			item := m.mentionPicker.items[i]
			marker := "  "
			style := lipgloss.NewStyle()
			if i == m.mentionPicker.selected {
				marker = "› "
				style = style.Bold(true).Foreground(pendingFg)
			}
			meta := "@" + item.ID + " [" + string(item.Status) + "]"
			metaWidth := lipgloss.Width(meta)
			titleWidth := max(1, contentWidth-lipgloss.Width(marker)-metaWidth-2)
			title := item.Title
			if title == "" {
				title = "(untitled)"
			}
			title = ansi.Truncate(title, titleWidth, "…")
			row := marker + title + "  " + meta
			rows = append(rows, style.Render(ansi.Truncate(row, contentWidth, "…")))
		}
	}
	return popupStyle.Render(strings.Join(rows, "\n"))
}

// overlayMentionPickerAtCursor anchors the picker immediately above the
// mention token in the composer. The textarea exposes the cursor's wrapped
// line and display-column information, while its viewport supplies the
// vertical scroll offset; together they are enough to place the popup without
// depending on private rendering details beyond the existing viewport seam.
func (m model) overlayMentionPickerAtCursor(panel string) string {
	if !m.mentionPicker.open {
		return panel
	}
	lines := strings.Split(panel, "\n")
	if len(lines) == 0 {
		return panel
	}
	// The composer layout is: one top padding row, the conversation viewport,
	// one separator row, then the textarea block.
	inputTop := m.conv.Height + 2
	if m.copyMode && m.projectPane == reviewProjectPane {
		inputTop--
	}
	visualRow, column := textareaVisualPosition(m.input, m.mentionPicker.start)
	textareaViewportOffset := textareaViewport(&m.input).YOffset
	row := inputTop + visualRow - textareaViewportOffset
	left := 1 + textareaGutterWidth(m.input) + column // input block's left padding
	box := m.mentionPickerBox()
	boxHeight := lipgloss.Height(box)
	return strings.Join(overlayBoxAt(lines, box, row-boxHeight, left), "\n")
}

func textareaGutterWidth(ta textarea.Model) int {
	if !ta.ShowLineNumbers {
		return 0
	}
	// Bubbles reserves four columns for line numbers (two digits at the
	// current MaxHeight, plus surrounding spaces). Ostraka uses the default
	// line-number setting and an empty prompt for this composer.
	return 4
}

// textareaVisualPosition returns the textarea-wide visual row and display
// column for a logical rune offset. Probing a copy at each preceding logical
// line lets us use Bubbles' own wrapping calculation, including Unicode
// display widths, instead of maintaining a second word-wrap implementation.
func textareaVisualPosition(ta textarea.Model, offset int) (row, column int) {
	offset = clampMentionOffset(offset, len([]rune(ta.Value())))
	probe := ta
	// The probe shares ta's viewport pointer; only change its cursor fields so
	// measuring a token cannot scroll the live textarea.
	setTextareaLogicalCursor(&probe, offset)
	logicalRow, _ := textareaCursor(probe)
	lineInfo := probe.LineInfo()
	row = lineInfo.RowOffset
	lines := strings.Split(ta.Value(), "\n")
	lineStart := 0
	for i := 0; i < logicalRow && i < len(lines); i++ {
		lineProbe := ta
		setTextareaLogicalCursor(&lineProbe, lineStart)
		row += lineProbe.LineInfo().Height
		lineStart += len([]rune(lines[i])) + 1
	}
	return row, lineInfo.CharOffset
}

func setTextareaLogicalCursor(ta *textarea.Model, offset int) {
	runes := []rune(ta.Value())
	offset = clampMentionOffset(offset, len(runes))
	row, lineStart := 0, 0
	for i := 0; i < offset; i++ {
		if runes[i] == '\n' {
			row++
			lineStart = i + 1
		}
	}
	if !setTextareaCursorOffsetRaw(ta, row, offset-lineStart) {
		ta.CursorEnd()
	}
}

// handleInterruptKey consumes Ctrl+C while any work is running. Only an item
// selected in an item view can be interrupted; project and review selections
// do not identify a provider turn.
func (m model) handleInterruptKey() (tea.Model, tea.Cmd) {
	if _, busy := m.busyDispatch(); !busy {
		return m, tea.Quit
	}
	if m.projectPane == 0 && m.selected >= 0 && m.selected < len(m.items) {
		_ = m.sup.InterruptItem(m.items[m.selected].ID)
	}
	return m, nil
}

// busyDispatch reports the item being worked on right now. Tests build models
// without a supervisor, and "nobody is working" is the honest answer for one.
func (m model) busyDispatch() (string, bool) {
	if m.sup == nil {
		return "", false
	}
	return m.sup.Busy()
}

// quitConfirmBox renders the confirmation, naming the item by id. The id
// rather than the title: the busy item is not necessarily the selected one,
// and naming it is what makes the warning checkable.
func (m model) quitConfirmBox() string {
	itemID, _ := m.busyDispatch()
	box := confirmStyle.Render(
		lipgloss.NewStyle().Bold(true).Render("a turn is running on "+itemID) + "\n" +
			"quitting stops it and loses its work\n\n" +
			dimStyle.Render("y quit anyway   any other key stay"))
	if lipgloss.Width(box) > m.width {
		// A frame wider than the screen wraps, and a wrapped border reads as a
		// broken box rather than a narrow one. Drop to the short wording and
		// the selectors' padding, which is the widest thing that still fits.
		box = confirmStyle.Padding(0, 1).Render(
			lipgloss.NewStyle().Bold(true).Render("stop the running turns?") + "\n" +
				dimStyle.Render("y quit   other stay"))
	}
	return box
}

// overlayCentered draws a rendered box in the middle of a composed frame,
// leaving the rest of the frame visible around it. Unlike the pane popups,
// which replace whole rows, this splices each box row into the row underneath
// it — a modal that blanked full-width bands through the list and the borders
// would read as a rendering fault rather than as a box on top.
//
// Both cuts are ANSI-aware: the frame's rows carry styling, and slicing them
// by byte or rune would cut a colour sequence in half and bleed it across the
// rest of the line.
func overlayCentered(frame, box string, width int) string {
	rows := strings.Split(frame, "\n")
	boxRows := strings.Split(box, "\n")
	boxW := lipgloss.Width(box)

	top := (len(rows) - len(boxRows)) / 2
	left := (width - boxW) / 2
	if top < 0 {
		top = 0
	}
	if left < 0 {
		left = 0
	}

	for i, boxRow := range boxRows {
		row := top + i
		if row >= len(rows) {
			break
		}
		under := rows[row]
		before := ansi.Truncate(under, left, "")
		// Pad a short row out to the box, so a frame row that ends early does
		// not pull the box left of centre.
		if w := lipgloss.Width(before); w < left {
			before += strings.Repeat(" ", left-w)
		}
		after := ansi.TruncateLeft(under, left+boxW, "")
		rows[row] = before + ansiReset + boxRow + ansiReset + after
	}
	return strings.Join(rows, "\n")
}

// ansiReset closes any style the frame had open where the box interrupts it,
// and again where the frame resumes, so neither bleeds into the other.
const ansiReset = "\x1b[0m"

func (m model) statusPopup() string {
	rows := make([]string, len(userStatuses))
	for i, s := range userStatuses {
		marker, sty := "  ", lipgloss.NewStyle()
		if i == m.statusIdx {
			marker, sty = "› ", lipgloss.NewStyle().Bold(true).Foreground(pendingFg)
		}
		rows[i] = sty.Render(marker + string(s))
	}
	return warningHeaderStyle.Render("set status") + "\n" + strings.Join(rows, "\n")
}

func (m model) proposalPopup() string {
	item := models.Item{}
	if m.selected >= 0 && m.selected < len(m.items) {
		item = m.items[m.selected]
	}
	title := item.Title
	if title == "" {
		title = "(untitled)"
	}
	contentWidth := m.modalContentWidth()
	header := ansi.Truncate("agent suggestion [proposed] · "+title, contentWidth, "…")
	return warningHeaderStyle.Render(header) + "\n" +
		"k keep for later   s start now   x reject   esc cancel"
}

func (m model) reparentPopup() string {
	source := m.reparentItemID
	start, end := modalListWindow(m.reparentTargetIdx, m.reparentOptionCount(), m.modalOptionRows())
	rows := make([]string, 0, end-start+2)
	if start > 0 {
		rows = append(rows, dimStyle.Render("  ↑ more options"))
	}
	for i := start; i < end; i++ {
		marker, style := "  ", lipgloss.NewStyle()
		if i == m.reparentTargetIdx {
			marker, style = "› ", lipgloss.NewStyle().Bold(true).Foreground(pendingFg)
		}
		row := ""
		if m.reparentUnparent && i == 0 {
			row = marker + "unparent (make root)"
		} else {
			target := m.reparentTargets[i-m.reparentUnparentOffset()]
			row = marker + target.Title + "  [" + target.ID + "]"
		}
		rows = append(rows, style.Render(ansi.Truncate(row, m.modalContentWidth(), "…")))
	}
	if end < m.reparentOptionCount() {
		rows = append(rows, dimStyle.Render("  ↓ more options"))
	}
	if len(rows) == 0 {
		rows = []string{"(no move options)"}
	}
	help := "enter choose   esc cancel"
	if m.selectedReparentUnparent() {
		help = "enter unparent   esc cancel"
	} else if m.hasChildren(source) {
		state := "off"
		if m.reparentFlatten {
			state = "on"
		}
		help = "f flatten children: " + state + "   " + help
	}
	header := ansi.Truncate("move "+source+" to", m.modalContentWidth(), "…")
	help = ansi.Truncate(help, m.modalContentWidth(), "…")
	return warningHeaderStyle.Render(header) + "\n" + strings.Join(rows, "\n") + "\n\n" + dimStyle.Render(help)
}

func (m model) modalOptionRows() int {
	return max(1, (m.height-8)/3)
}

func (m model) modalContentWidth() int {
	convAreaW := m.width - (m.listWidth() + 1)
	convW := convAreaW - 2
	return max(1, convW-4)
}

func modalListWindow(selected, total, maxRows int) (start, end int) {
	maxRows = max(1, maxRows)
	if selected < 0 {
		selected = 0
	}
	if selected >= total {
		selected = max(0, total-1)
	}
	start = selected - maxRows + 1
	if start < 0 {
		start = 0
	}
	end = min(total, start+maxRows)
	return start, end
}

func (m model) renderHeader() string {
	// Give the scheduler stop state priority over navigation and goal badges.
	// Keeping it on the existing header row also preserves viewport geometry.
	if m.dispatchesPaused() {
		label := "PAUSED · P resume · No new work starts · Running turns can finish"
		if m.width > 0 {
			label = ansi.Truncate(label, m.width, "")
		}
		return lipgloss.NewStyle().Bold(true).
			Foreground(lipgloss.Color("0")).Background(pendingFg).
			Width(max(0, m.width)).Render(label)
	}
	tabs := make([]string, len(m.views))
	for i, v := range m.views {
		label := v.label()
		n := m.pendingCount(v)
		if n > 0 {
			label = fmt.Sprintf("%s (%d)", label, n)
		}
		if m.projectPane == 0 && v == m.view {
			tabs[i] = headerTabActiveStyle.Render(" [" + label + "] ")
		} else {
			tabs[i] = headerTabStyle.Render("  " + label + "  ")
		}
	}
	project := "  Project Context  "
	if m.projectPane == 1 || m.projectPane == 2 {
		project = " [Project Context] "
	}
	if m.projectPane == 1 || m.projectPane == 2 {
		tabs = append(tabs, headerTabActiveStyle.Render(project))
	} else {
		tabs = append(tabs, headerTabStyle.Render(project))
	}
	review := "  Review changes  "
	if m.projectPane == reviewProjectPane {
		review = " [Review changes] "
		tabs = append(tabs, headerTabActiveStyle.Render(review))
	} else {
		tabs = append(tabs, headerTabStyle.Render(review))
	}
	row := lipgloss.JoinHorizontal(lipgloss.Top, tabs...)
	if goal, found := m.goalItem(); found && goal.Goal != nil {
		label := "goal active: " + goal.ID
		badge := lipgloss.NewStyle().Bold(true).Foreground(goalFg).Background(headerBg).Render("  " + label + "  ")
		if m.width > 0 {
			badge = ansi.Truncate(badge, m.width, "")
			row = ansi.Truncate(row, max(0, m.width-lipgloss.Width(badge)), "")
		}
		row = lipgloss.JoinHorizontal(lipgloss.Top, row, badge)
	}
	pad := m.width - lipgloss.Width(row)
	if pad > 0 {
		row += lipgloss.NewStyle().Background(headerBg).Render(strings.Repeat(" ", pad))
	}
	return row
}

func (m model) goalItem() (models.Item, bool) {
	for _, item := range m.allItems {
		if item.Mode == models.AgentModeGoal {
			return item, true
		}
	}
	for _, item := range m.items {
		if item.Mode == models.AgentModeGoal {
			return item, true
		}
	}
	return models.Item{}, false
}

func (m model) dispatchesPaused() bool {
	if snapshot, ok := m.sup.(interface{ DispatchPauseSnapshot() bool }); ok {
		goal, found := m.goalItem()
		return snapshot.DispatchPauseSnapshot() || (found && goal.Goal != nil && goal.Goal.Paused)
	}
	controller, ok := m.sup.(dispatchPauseController)
	return ok && controller.DispatchesPaused()
}

func (m model) renderFilterRow(width int) string {
	width = max(1, width)
	m.filterInput.Width = max(1, width-lipgloss.Width(m.filterInput.Prompt))
	return lipgloss.NewStyle().Width(width).Render(m.filterInput.View())
}

func (m model) renderFooter() string {
	if m.err != nil {
		message := "⚠ " + m.err.Error() + "  · press any key to dismiss"
		message = ansi.Truncate(message, max(1, m.width), "…")
		return footerStyle.Foreground(pendingFg).Bold(true).Width(m.width).Render(message)
	}
	var text string
	switch m.mode {
	case modeFilter:
		text = "enter apply  esc cancel"
	case modeCompose:
		if m.editingProject {
			bindings := "ctrl+o preview  ctrl+s save"
			switch {
			case m.projectPreview:
				text = "ctrl+o edit  ctrl+s save  esc cancel  pgup/pgdn scroll"
			case m.vim.visualLine && m.vim.visual:
				text = "VISUAL LINE  d/c/y selection  esc normal  " + bindings
			case m.vim.visual:
				text = "VISUAL  d/c/y selection  esc normal  " + bindings
			case m.vim.normal:
				text = "NORMAL  i/a insert  h/j/k/l move  esc cancel  " + bindings
			default:
				text = "INSERT  esc normal  " + bindings
			}
			break
		}
		if m.reviewComposer.active && m.reviewComposer.selectingDestination {
			if m.reviewComposer.commitOnSelection {
				text = "choose session for LGTM · ↑/↓ select  enter/tab send and dispatch  esc cancel"
			} else if m.mentionPicker.open {
				text = "↑/↓ choose destination  enter select  esc close picker"
			} else {
				text = "type @item-id or title  enter/tab choose destination  esc cancel"
			}
		} else if m.reviewComposer.active {
			anchor := "item-wide"
			if m.reviewComposer.anchor != nil {
				anchor = fmt.Sprintf("%s:%d-%d %s", m.reviewComposer.anchor.File, m.reviewComposer.anchor.StartLine, m.reviewComposer.anchor.EndLine, m.reviewComposer.anchor.Side)
			}
			text = fmt.Sprintf("question for @%s · %s  ctrl+s save draft  esc cancel  pgup/pgdn scroll", m.reviewComposer.itemID, anchor)
		} else if m.mentionPicker.open {
			text = "↑/↓ select  enter/tab insert  shift+tab mode  esc close"
		} else {
			text = "ctrl+s submit  shift+tab mode  ctrl+n related item  esc cancel  pgup/pgdn scroll"
		}
		if m.vimTextareaEditor() {
			if m.vim.normal {
				text = "NORMAL  i/a insert  h/j/k/l move  ctrl+s submit  shift+tab mode  esc keep draft  pgup/pgdn scroll"
				if m.vim.visual {
					label := "VISUAL"
					if m.vim.visualLine {
						label = "VISUAL LINE"
					}
					text = label + "  d/c/y selection  esc normal  ctrl+s submit  shift+tab mode  pgup/pgdn scroll"
				}
			} else {
				text = "INSERT  " + text
				if !m.mentionPicker.open {
					text = strings.Replace(text, "esc cancel", "esc normal", 1)
				}
			}
		}
		if m.editingNewItemDraft() {
			action := "ctrl+s create item  ctrl+c discard"
			if m.mentionPicker.open {
				action = "↑/↓ select  enter/tab insert  esc close picker"
			}
			text = m.newItemEditorFooter(action)
		} else if m.selected < len(m.items) && !dispatchable(m.items[m.selected].Status) {
			// Silent submit is the surprising case, so name it rather than
			// leaving the reader to discover the agent never woke up.
			text = "ctrl+s save (no dispatch — backlog)  shift+tab mode  ctrl+n related item  esc cancel  pgup/pgdn scroll"
		}
	case modeTitle:
		text = m.newItemEditorFooter("enter next (body)  ctrl+c discard")
	case modeStatus:
		text = "j/k select  enter apply  esc cancel"
	case modeSession:
		text = "j/k select  enter choose model  esc cancel"
	case modeSessionModel:
		text = "j/k select  enter choose effort  esc back"
	case modeSessionEffort:
		text = "j/k select  enter start fresh session  esc back"
	case modeQuit:
		text = "y quit and stop the running turns  any other key stay"
	case modeHelp:
		text = "↑/↓ j/k scroll  pgup/pgdn page  g/G top/bottom  esc/q/? close"
	case modeProposal:
		text = "↑/↓ navigate  k keep for later  s start  x reject  esc cancel"
	case modeReparent:
		text = "j/k select option  enter choose  esc cancel"
		if m.selectedReparentUnparent() {
			text = "j/k select option  enter unparent  esc cancel"
		} else if m.hasChildren(m.reparentItemID) {
			text = "j/k select option  enter move  f flatten children  esc cancel"
		}
	case modeGroup:
		if m.groupPicker.open {
			text = "↑/↓ select  tab complete  space hide  enter/ctrl+s apply  esc close"
		} else {
			text = "backspace show suggestions  enter/ctrl+s apply  esc cancel"
		}
		if m.groupError != nil {
			text = "invalid group: " + m.groupError.Error() + "  ctrl+s retry  esc cancel"
		}
	default:
		if m.projectPane != 0 {
			if m.projectPane == reviewProjectPane {
				if m.reviewThreadsMode {
					text = "tab diff  l first thread  j/k threads  h code  a comment  t reply  x discard draft  b submit batch  F request commit  X dismiss review  @ destination  r refresh  f copy  pgup/pgdn scroll  q quit"
				} else {
					text = "←/→ focus  j/k files or lines  / search  n/N match  c full context  d side-by-side  [/] hunks  v select range  s old/new side  enter finish  a ask  @ destination  tab threads  l open marked thread  b submit batch  F commit  X dismiss review  esc clear  r refresh  f copy  1-4 view  q quit  ? help"
				}
				if !m.reviewThreadsMode && m.reviewAnchor >= 0 {
					if selection, _, err := m.ReviewSelection(); err != nil {
						text = "selection: " + err.Error() + "  · " + text
					} else {
						text = fmt.Sprintf("%s:%d-%d (%s)  ·  %s", selection.Path, selection.StartLine, selection.EndLine, selection.Side, text)
					}
				} else if !m.reviewThreadsMode && m.reviewLoading {
					text = "reading working-tree diff…  ·  " + text
				}
			} else {
				text = "←/→/h/l pane  j/k versions  f copy view  tab switch document  e edit  ctrl+c interrupt/quit  1-4 view  q quit  ? help"
			}
			break
		}
		if m.childMoveMode {
			text = "j/k preview sibling order  enter/v commit  esc cancel  ? help"
			break
		}
		if m.backlogMoveMode {
			text = "j/k preview move  enter/v commit  esc cancel  ? help"
			break
		}
		text = "←/→/h/l focus  ↑/↓/j/k select  f copy view  q quit  ctrl+c interrupt  a add  c subthread  m move  s status  G go  S session  t turn  1-4 view  g group  b backlog  v reorder/prioritize  space fold  pgup/pgdn scroll  r refresh  ? help"
		if itemID := m.selectedID(); itemID != "" && m.sup.SessionIsStale(itemID) {
			text = "←/→/h/l focus  ↑/↓/j/k select  f copy view  q quit  ctrl+c interrupt  a add  c subthread  m move  s status  G go  S fresh context recommended  t turn  1-4 view  g group  b backlog  v reorder/prioritize  space fold  pgup/pgdn scroll  r refresh  ? help"
		}
		if m.showBacklog {
			text = "←/→/h/l focus  ↑/↓/j/k select  f copy view  q quit  ctrl+c interrupt  a add  c subthread  m move  s status  G go  S session  t turn  1-4 view  g group  b hide backlog  v reorder/prioritize  space fold  pgup/pgdn scroll  r refresh  ? help"
			if itemID := m.selectedID(); itemID != "" && m.sup.SessionIsStale(itemID) {
				text = "←/→/h/l focus  ↑/↓/j/k select  f copy view  q quit  ctrl+c interrupt  a add  c subthread  m move  s status  G go  S fresh context recommended  t turn  1-4 view  g group  b hide backlog  v reorder/prioritize  space fold  pgup/pgdn scroll  r refresh  ? help"
			}
		}
	}

	if _, ok := m.sup.(dispatchPauseController); ok && m.mode == modeNav {
		if m.dispatchesPaused() {
			text = "P resume · " + text
		} else {
			text = "P pause · " + text
		}
	}

	// Right-align mode and provider details only while an item is selected.
	var right string
	if m.projectPane == 0 {
		right = m.renderAgentInfo(m.selectedID())
	}
	if m.mode == modeHelp {
		right = ""
	}

	// Prefer a short help hint over the full navigation legend when the footer
	// is narrow, while keeping the selected item's mode visible at the right.
	if lipgloss.Width(text)+lipgloss.Width(right) > m.width {
		if m.mode == modeHelp {
			text = "esc/q/? close"
		} else if m.projectPane == reviewProjectPane && m.reviewThreadsMode {
			text = "tab diff · l first thread · j/k threads · h code · a ask · t reply · x discard · b batch · F commit · X dismiss · @ target · r refresh"
		} else if m.projectPane == reviewProjectPane {
			text = "h/l focus · j/k move · / search · c context · d split · v range · s side · a ask · @ target · tab threads · b batch · F commit · X dismiss · r refresh"
		} else if !m.editingProject {
			text = "? help  ←/→ focus  f copy  1-4 views"
		}
	}
	if m.reviewDismissID != "" {
		text = "Dismiss review? y confirm · n/esc cancel · " + m.reviewDismissID
	}
	if m.reviewSearching {
		m.filterInput.Width = max(1, m.width-20)
		text = "Search: " + m.filterInput.View()
		right = "enter find · esc cancel"
	}

	if lipgloss.Width(right) > m.width {
		right = ansi.Truncate(right, max(1, m.width), "…")
		text = ""
	} else {
		textWidth := m.width - lipgloss.Width(right)
		if lipgloss.Width(text) > textWidth {
			if textWidth == 0 {
				text = ""
			} else {
				text = ansi.Truncate(text, textWidth, "…")
			}
		}
	}
	if pad := m.width - lipgloss.Width(text) - lipgloss.Width(right); pad > 0 {
		text += strings.Repeat(" ", pad)
	}
	return footerStyle.Render(text + right)
}

// renderAgentInfo puts the selected item's execution mode beside its model
// and effort, followed by remaining context % when a turn has reported it.
// Model and context usage are process-memory details, so they may be absent
// after a restart; the item's persisted mode remains visible.
func (m model) renderAgentInfo(itemID string) string {
	if itemID == "" {
		return ""
	}
	mode := strings.ToUpper(string(m.agentMode(itemID)))
	var agent, usage string
	if m.sup != nil {
		_, sessionModel, effort, _, _ := m.sup.Session(itemID)
		if info, ok := m.sup.LastTurnInfo(itemID); ok {
			model := info.Model
			if model == "" {
				model = sessionModel
			}
			agent = strings.TrimSpace(model + " " + effort)
			if info.Context.WindowTokens > 0 {
				remaining := 100 - info.Context.UsedTokens*100/info.Context.WindowTokens
				if remaining < 0 {
					remaining = 0
				}
				usage = fmt.Sprintf("%d%% left", remaining)
			}
		} else if sessionModel != "" {
			agent = strings.TrimSpace(sessionModel + " " + effort)
		}
	}
	if agent == "" {
		agent = mode
	} else {
		agent = mode + " · " + agent
	}
	if usage != "" {
		return agent + " " + usage + " "
	}
	return agent + " "
}

func (m model) agentMode(itemID string) models.AgentMode {
	for _, item := range m.items {
		if item.ID == itemID {
			return item.DispatchMode()
		}
	}
	for _, item := range m.allItems {
		if item.ID == itemID {
			return item.DispatchMode()
		}
	}
	return models.AgentModeCode
}

func (m model) renderList(availH int) (content, scrollbar string) {
	if m.projectPane != 0 {
		return m.renderProjectList(availH)
	}
	marker := hiddenBacklogLabel(m.hiddenBacklog)
	if len(m.items) == 0 && !m.draftVisible() {
		// A view holding nothing but suppressed rows is not empty, and saying
		// so would be a lie the toggle can't be discovered from.
		if marker != "" {
			return dimStyle.Render(hiddenBacklogRow(marker, m.listWidth()-2)), listScrollbar(availH, 1, 0)
		}
		return dimStyle.Render("(empty)"), listScrollbar(availH, 1, 0)
	}
	// panel uses Width(listW) with 1 col left padding + 1 col scrollbar, so
	// content = listW-2, same budget as the old uniform Padding(1).
	colW := m.listWidth() - 2
	textW := colW - badgeW

	draftRow := m.draftRowIndex()
	// Measure the visible window before styling rows. Most frames then format
	// only the rows on screen, instead of rebuilding every offscreen row just
	// to discard it below.
	rowBudget := availH
	if marker != "" {
		rowBudget--
	}
	heights := m.cachedListRowHeights
	rowCount := len(m.items)
	if m.draftVisible() {
		rowCount++
	}
	if !m.listRowHeightsValid || len(heights) != rowCount {
		heights = m.listRowHeights()
	}
	first, end, offset, total := listRowWindow(heights, m.listOffset, m.selectedListRow(), rowBudget)
	lines := make([]string, 0, end-first)
	for row := first; row < end; row++ {
		if m.draftVisible() && draftRow == row {
			rowSty := lipgloss.NewStyle()
			metaSty := lipgloss.NewStyle().Width(colW).Foreground(lipgloss.Color("245"))
			if m.draftSelected {
				rowSty = rowSty.Background(selectedBg).Bold(true)
				metaSty = metaSty.Background(selectedBg)
			}
			m.title.Width = m.titleWidth()
			lines = append(lines,
				renderDraftTitlePrefix(rowSty, colW, m.draftTitlePrefix(), m.title.View())+"\n"+
					metaSty.Render(m.draftIndent()+"  new item [backlog]"))
			continue
		}
		i := row
		if m.draftVisible() && row > draftRow {
			i--
		}
		if i < 0 || i >= len(m.items) {
			continue
		}
		item := m.items[i]
		isSelected := !m.draftSelected && i == m.selected
		indicator, indicatorFg, hasIndicator := itemStatusIndicator(item)

		preview := item.Title
		indent := ""
		if item.Parent != "" {
			indent = "  ├─ "
		} else if m.hasChildren(item.ID) {
			open, done := m.familyCounts(item)
			chevron := "▾"
			if m.view.familyCollapsed(item, m.collapsed) {
				chevron = "▸"
			}
			preview = fmt.Sprintf("%s %s (%d open, %d done)", chevron, preview, open, done)
		}
		meta := item.ID
		if item.Group != "" {
			meta += " (" + item.Group + ")"
		}
		meta += fmt.Sprintf(" [%s]", item.Status)

		// Word-wrap the preview manually so we control each line's prefix and
		// background independently — JoinHorizontal pads shorter columns with
		// unstyled spaces, losing the background on wrapped continuation lines.
		rowTextW := max(1, textW-lipgloss.Width(indent))
		previewLines := truncateLines(wordWrap(preview, rowTextW), previewMaxLines, rowTextW)

		var rowLineSty, metaSty lipgloss.Style
		if isSelected {
			rowLineSty = lipgloss.NewStyle().Width(colW).Background(selectedBg).Bold(true)
			if m.backlogMoveMode || m.childMoveMode {
				rowLineSty = rowLineSty.Foreground(reorderFg)
			}
			metaSty = lipgloss.NewStyle().Width(colW).Background(selectedBg).Foreground(lipgloss.Color("245"))
		} else {
			rowLineSty = lipgloss.NewStyle().Width(colW)
			metaSty = lipgloss.NewStyle().Width(colW).Foreground(lipgloss.Color("245"))
		}

		var parts []string
		for j, pl := range previewLines {
			prefix := indent + "  "
			if j == 0 && hasIndicator {
				prefix = indent + indicator + " "
				if isSelected {
					if m.backlogMoveMode || m.childMoveMode {
						// Keep the item's status dot in its status colour while the
						// selected title uses the reorder-mode accent.
						prefixWidth := lipgloss.Width(prefix)
						prefixStyle := lipgloss.NewStyle().Width(prefixWidth).Background(selectedBg).
							Bold(true).Foreground(indicatorFg)
						titleStyle := lipgloss.NewStyle().Width(max(1, colW-prefixWidth)).
							Background(selectedBg).Bold(true).Foreground(reorderFg)
						parts = append(parts, prefixStyle.Render(prefix)+titleStyle.Render(pl))
						continue
					}
					// Apply the icon colour directly in the style rather than via
					// an embedded ANSI string that would clobber the background.
					parts = append(parts, lipgloss.NewStyle().Width(colW).Background(selectedBg).Bold(true).
						Foreground(indicatorFg).Render(prefix+pl))
				} else {
					parts = append(parts, rowLineSty.Render(
						lipgloss.NewStyle().Foreground(indicatorFg).Render(prefix)+pl))
				}
				continue
			}
			parts = append(parts, rowLineSty.Render(prefix+pl))
		}
		parts = append(parts, metaSty.Render(indent+"  "+meta))
		lines = append(lines, strings.Join(parts, "\n"))
	}
	if marker != "" {
		total++ // the marker row itself, appended below outside the window
	}

	// Sits below the rows and is not selectable: selection indexes m.items,
	// which this is deliberately not part of.
	if marker != "" {
		lines = append(lines, dimStyle.Render(hiddenBacklogRow(marker, colW)))
	}
	return strings.Join(lines, "\n"), listScrollbar(availH, total, offset)
}

func (m model) renderProjectList(availH int) (content, scrollbar string) {
	if len(m.projectEntries) == 0 {
		return dimStyle.Render("(empty)"), listScrollbar(availH, 1, 0)
	}
	colW := m.listWidth() - 2
	textW := colW - badgeW
	rows := make([]string, len(m.projectEntries))
	for i, entry := range m.projectEntries {
		selected := i == m.selected
		rowStyle := lipgloss.NewStyle().Width(colW)
		metaStyle := lipgloss.NewStyle().Width(colW).Foreground(lipgloss.Color("245"))
		if selected {
			rowStyle = rowStyle.Background(selectedBg).Bold(true)
			metaStyle = metaStyle.Background(selectedBg)
		}
		preview := truncateLines(wordWrap(entry.title, textW), previewMaxLines, textW)
		parts := make([]string, 0, len(preview)+1)
		for j, line := range preview {
			prefix := "  "
			if j == 0 {
				prefix = "● "
			}
			if j == 0 && entry.statusColor != "" {
				dotStyle := lipgloss.NewStyle().Foreground(entry.statusColor)
				if selected {
					dotStyle = dotStyle.Background(selectedBg).Bold(true)
				}
				parts = append(parts, dotStyle.Render(prefix)+rowStyle.Width(max(1, colW-2)).Render(line))
			} else {
				parts = append(parts, rowStyle.Render(prefix+line))
			}
		}
		badgeStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
		if entry.threadNew {
			badgeStyle = badgeStyle.Foreground(lipgloss.Color("81"))
		}
		if selected {
			badgeStyle = badgeStyle.Background(selectedBg).Bold(true)
		}
		metaText := "  " + entry.meta
		badge := strings.TrimSpace(entry.threadBadge)
		if badge != "" {
			metaText += " "
		}
		// Render sibling spans independently: nesting a badge's ANSI reset
		// inside the status style can reset the selected row's background.
		padding := max(0, colW-lipgloss.Width(metaText)-lipgloss.Width(badge))
		parts = append(parts, metaStyle.UnsetWidth().Render(metaText)+badgeStyle.Render(badge)+metaStyle.UnsetWidth().Render(strings.Repeat(" ", padding)))
		rows[i] = strings.Join(parts, "\n")
	}
	window, offset, total := windowListRows(rows, m.listOffset, m.selected, availH)
	return strings.Join(window, "\n"), listScrollbar(availH, total, offset)
}

// listScrollbar guards renderScrollbar against a non-positive height, which
// would otherwise ask strings.Repeat for a negative count.
func listScrollbar(availH, total, offset int) string {
	if availH <= 0 {
		return ""
	}
	return renderScrollbar(availH, total, offset)
}

// windowListRows returns the slice of rows that fits within availH lines,
// starting from start and scrolling forward only as far as needed to keep
// the selected row fully visible. Rows vary in height (word-wrapped
// previews), so the window is computed by summing per-row heights rather
// than counting rows. offset and total are line counts (not row counts),
// matching what renderScrollbar expects.
//
// start is not searched for here — it comes in already anchored by
// ensureListOffsetVisible, which is what keeps the window still while
// selection moves within it. Recomputing the tightest-fitting start from
// scratch on every call, as an earlier version of this function did, always
// picks the start closest to the selection, which scrolls by one row on
// every step once the selection is below the first page.
func windowListRows(rows []string, start, selected, availH int) (window []string, offset, total int) {
	heights := make([]int, len(rows))
	for i, r := range rows {
		heights[i] = strings.Count(r, "\n") + 1
	}
	first, end, offset, total := listRowWindow(heights, start, selected, availH)
	return rows[first:end], offset, total
}

// listRowWindow returns the row slice and line metrics for a measured list.
// Keeping this separate lets the item list choose its visible rows before it
// pays to style them.
func listRowWindow(heights []int, start, selected, availH int) (first, end, offset, total int) {
	for _, height := range heights {
		total += height
	}
	if availH <= 0 || len(heights) == 0 {
		return 0, len(heights), 0, total
	}
	if selected < 0 {
		selected = 0
	}
	if selected >= len(heights) {
		selected = len(heights) - 1
	}
	if start < 0 {
		start = 0
	}
	if start > selected {
		start = selected
	}
	// Defensive only: ensureListOffsetVisible should already guarantee this
	// fits, but if heights and start ever disagree, still show the selection
	// rather than clip it.
	for start < selected {
		sum := 0
		for i := start; i <= selected; i++ {
			sum += heights[i]
		}
		if sum <= availH {
			break
		}
		start++
	}
	for i := 0; i < start; i++ {
		offset += heights[i]
	}

	used := 0
	for i := start; i <= selected; i++ {
		used += heights[i]
	}
	end = selected + 1
	for end < len(heights) && used+heights[end] <= availH {
		used += heights[end]
		end++
	}
	return start, end, offset, total
}

// listRowHeights mirrors the row heights renderList actually draws — each
// item's wrapped preview lines plus one metadata line, and a fixed two-line
// row for an open draft — without rendering the full styled rows. Used to
// keep listOffset in sync on every keystroke without paying for lipgloss
// styling each time.
func (m model) listRowHeights() []int {
	if m.projectPane != 0 {
		heights := make([]int, len(m.projectEntries))
		for i, entry := range m.projectEntries {
			heights[i] = m.projectRowHeight(entry)
		}
		return heights
	}
	heights := make([]int, 0, len(m.items)+1)
	draftRow := m.draftRowIndex()
	for i, it := range m.items {
		if m.draftVisible() && draftRow == i {
			heights = append(heights, 2)
		}
		heights = append(heights, m.listRowHeight(it))
	}
	if m.draftVisible() && draftRow == len(m.items) {
		heights = append(heights, 2)
	}
	return heights
}

func (m model) projectRowHeight(entry projectEntry) int {
	colW := m.listWidth() - 2
	textW := colW - badgeW
	return len(truncateLines(wordWrap(entry.title, textW), previewMaxLines, textW)) + 1
}

// listRowHeight is the number of screen rows a list item occupies. Keeping it
// separate from listRowHeights lets startup decide whether the whole inbox,
// including backlog, fits before choosing which slice to display.
func (m model) listRowHeight(item models.Item) int {
	colW := m.listWidth() - 2
	textW := colW - badgeW
	indent := ""
	preview := item.Title
	if item.Parent != "" {
		indent = "  ├─ "
	} else if m.hasChildren(item.ID) {
		open, done := m.familyCounts(item)
		chevron := "▾"
		if m.view.familyCollapsed(item, m.collapsed) {
			chevron = "▸"
		}
		preview = fmt.Sprintf("%s %s (%d open, %d done)", chevron, preview, open, done)
	}
	textW = max(1, textW-lipgloss.Width(indent))
	return len(truncateLines(wordWrap(preview, textW), previewMaxLines, textW)) + 1
}

// listBaseAvailRows is the list's row budget without the hidden-backlog
// marker. That is the relevant capacity when deciding whether to show every
// inbox row at startup.
func (m model) listBaseAvailRows() int {
	rows := m.height - 2 - 2 // header+footer, then the panel's top+bottom padding
	if m.filterVisible() {
		rows--
	}
	return rows
}

// shouldShowBacklogInitially reveals backlog when there are no live inbox rows
// or when showing the complete inbox still leaves room in the list. A list
// exactly full is not considered short: hiding backlog reserves the extra
// line for the marker and makes the overflow discoverable.
func (m model) shouldShowBacklogInitially(all []models.Item) bool {
	inbox := channelView(models.ChannelInbox)
	if liveItems, _ := inbox.prepare(all, false); len(liveItems) == 0 {
		return true
	}
	items, _ := inbox.prepare(all, true)
	used := 0
	for _, item := range items {
		used += m.listRowHeight(item)
	}
	return used < m.listBaseAvailRows()
}

// listAvailRows is the line budget renderList windows rows into: the list
// panel's height minus the header, footer, and panel padding, minus one more
// if the hidden-backlog marker is going to claim a line below the rows.
func (m model) listAvailRows() int {
	avail := m.listBaseAvailRows()
	if hiddenBacklogLabel(m.hiddenBacklog) != "" {
		avail--
	}
	return avail
}

// ensureListOffsetVisible adjusts listOffset by the minimum amount needed to
// keep the selected row visible, leaving it untouched otherwise: it scrolls
// up to selected's row if selected is above the current window, or down just
// far enough to fit selected if it is below. This is what keeps the list
// panel still while the selection moves within the visible page, instead of
// re-centring on every keypress.
func (m *model) ensureListOffsetVisible() int {
	if !m.listRowHeightsValid {
		m.cachedListRowHeights = m.listRowHeights()
		m.listRowHeightsValid = true
	}
	heights := m.cachedListRowHeights
	n := len(heights)
	if n == 0 {
		return 0
	}
	selected := m.selectedListRow()
	if selected < 0 {
		selected = 0
	}
	if selected >= n {
		selected = n - 1
	}
	start := m.listOffset
	if start < 0 {
		start = 0
	}
	if start > selected {
		start = selected
	}
	if availH := m.listAvailRows(); availH > 0 {
		for start < selected {
			sum := 0
			for i := start; i <= selected; i++ {
				sum += heights[i]
			}
			if sum <= availH {
				break
			}
			start++
		}
	}
	return start
}

// draftRowIndex returns the synthetic draft row's position among the visible
// rows. A child draft follows the complete parent family, so it stays with
// its siblings even when the parent has more than one child.
func (m model) draftRowIndex() int {
	if !m.draftVisible() || m.draftParent == "" {
		return len(m.items)
	}
	last := -1
	for i, item := range m.items {
		if item.ID == m.draftParent || rootID(item) == m.draftParent {
			last = i
		}
	}
	if last < 0 {
		return len(m.items)
	}
	return last + 1
}

func (m model) draftIndent() string {
	if m.draftParent != "" {
		return "  ├─ "
	}
	return ""
}

func (m model) draftTitlePrefix() string {
	return m.draftIndent() + "› "
}

// renderDraftTitle paints the part of the draft row after textinput explicitly.
// textinput's cursor renderer closes its ANSI style when the cursor is visible;
// relying on a parent style with Width then left the trailing cells unpainted
// until the cursor blinked off.
func renderDraftTitle(style lipgloss.Style, width int, title string) string {
	return renderDraftTitlePrefix(style, width, "› ", title)
}

func renderDraftTitlePrefix(style lipgloss.Style, width int, prefix, title string) string {
	pad := max(0, width-lipgloss.Width(prefix+title))
	// textinput emits a reset after its cursor. Render each text segment in its
	// own selected style so that reset cannot erase the row background for the
	// rest of the input or its trailing fill.
	return renderStyledANSI(style, prefix+title) + style.Render(strings.Repeat(" ", pad))
}

func renderStyledANSI(style lipgloss.Style, text string) string {
	const reset = "\x1b[0m"
	parts := strings.Split(text, reset)
	for i, part := range parts {
		parts[i] = style.Render(part)
	}
	return strings.Join(parts, reset)
}

// previewMaxLines caps how much of an item's body the list will show. Bodies
// are only single-line by convention — the TUI's add flow enforces it, the
// CLI does not — so one long-bodied item could otherwise crowd out every
// other row in the list.
const previewMaxLines = 2

// badgeW is the width of the status-icon prefix (for example, "● " or "○ ") that precedes
// each row's text, shared between renderList and the offset-tracking helpers
// below so both agree on how much width wraps the preview.
const badgeW = 2

// truncateLines caps lines at n, marking the cut with an ellipsis so a
// shortened preview is visibly shortened rather than silently wrong. The
// ellipsis has to fit inside width, or the row it lands in overflows the
// column by exactly the character meant to signal the truncation. Callers
// pass lines that already fit width — wordWrap output, in practice — so only
// the line the ellipsis lands on needs re-trimming.
func truncateLines(lines []string, n, width int) []string {
	if len(lines) <= n || n <= 0 {
		return lines
	}
	out := append([]string(nil), lines[:n]...)
	r := []rune(out[n-1])
	if width > 0 && len(r) > width-1 {
		r = r[:max(0, width-1)]
	}
	out[n-1] = strings.TrimRight(string(r), " ") + "…"
	return out
}

// wordWrap splits s into lines of at most width runes, breaking at word boundaries.
func wordWrap(s string, width int) []string {
	if width <= 0 {
		return []string{s}
	}
	words := strings.Fields(s)
	if len(words) == 0 {
		return []string{""}
	}
	var lines []string
	current := ""
	for _, w := range words {
		switch {
		case current == "":
			current = w
		case len(current)+1+len(w) <= width:
			current += " " + w
		default:
			lines = append(lines, current)
			current = w
		}
	}
	return append(lines, current)
}

// wrapText wraps s to width columns. The viewport splits content on "\n" and
// truncates anything wider, so wrapping has to happen before SetContent —
// there is no wrapping mode to switch on.
//
// Unlike wordWrap above, this preserves blank lines and each line's leading
// indentation, because turn bodies carry markdown: indented code blocks,
// quotes and list continuations all lose their shape if whitespace is
// collapsed.
func wrapText(s string, width int) string {
	if width <= 0 {
		return s
	}
	var out []string
	for _, line := range strings.Split(s, "\n") {
		out = append(out, wrapLine(line, width)...)
	}
	return strings.Join(out, "\n")
}

func wrapLine(line string, width int) []string {
	if lipgloss.Width(line) <= width {
		return []string{line}
	}
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	// A deep indent would otherwise squeeze the text column to nothing; past
	// half the pane it is worth more to keep the words readable.
	if lipgloss.Width(indent) > width/2 {
		indent = ""
	}
	avail := max(1, width-lipgloss.Width(indent))

	var lines []string
	cur := ""
	flush := func() {
		lines = append(lines, indent+cur)
		cur = ""
	}
	for _, w := range strings.Fields(line) {
		// An unbreakable token (URL, long path) has to be cut, or it runs off
		// the edge exactly as before.
		for lipgloss.Width(w) > avail {
			if cur != "" {
				flush()
			}
			prefix, rest := splitDisplayWidth(w, avail)
			lines = append(lines, indent+prefix)
			w = rest
		}
		switch {
		case cur == "":
			cur = w
		case lipgloss.Width(cur)+1+lipgloss.Width(w) <= avail:
			cur += " " + w
		default:
			flush()
			cur = w
		}
	}
	if cur != "" {
		flush()
	}
	if len(lines) == 0 {
		return []string{line}
	}
	return lines
}

// splitDisplayWidth splits a word at a terminal-cell boundary. A rune is not
// necessarily one cell wide, so slicing []rune by width can run past the end
// of a short word made from wide glyphs.
func splitDisplayWidth(s string, width int) (prefix, rest string) {
	if s == "" || width <= 0 {
		return "", s
	}
	runes := []rune(s)
	used, cut := 0, 0
	for cut < len(runes) {
		runeWidth := lipgloss.Width(string(runes[cut]))
		if cut > 0 && used+runeWidth > width {
			break
		}
		used += runeWidth
		cut++
		if used >= width {
			break
		}
	}
	if cut == 0 {
		// A single glyph wider than the pane is still the smallest progress
		// possible; leaving it for the next iteration would loop forever.
		cut = 1
	}
	return string(runes[:cut]), string(runes[cut:])
}

// showSelected renders the current selection and parks the pane at its newest
// content. Opening an item at the top means scrolling past the entire history
// to reach the part that changed, which is almost never what the reader wants.
func (m *model) showSelected(promptProposal bool) {
	m.conversationSelectionMovedAt = time.Time{}
	m.convSelection = -1
	if m.draftVisible() && m.draftSelected {
		m.restoreNewItemDraft()
		m.draftSelected = true
	}
	wasModalVisible := m.modalVisible()
	if promptProposal && m.mode == modeNav && !m.draftSelected && m.selected < len(m.items) && m.items[m.selected].Status == models.StatusProposed {
		m.mode = modeProposal
	}
	wasComposerVisible := m.composerVisible()
	m.refreshPendingDraft()
	if wasComposerVisible != m.composerVisible() || wasModalVisible != m.modalVisible() {
		*m = m.recalcLayout()
	}
	m.updateConv()
	m.conv.GotoBottom()
	m.newBelow = false
}

// refreshPendingDraft keeps a saved turn visible after the editor is closed
// and when a reload or a restart selects the item containing it. The textarea
// is also the collapsed preview, but it is never focused in this state, so
// navigation remains active until the user presses t to edit it.
func (m *model) refreshPendingDraft() {
	if m.mode == modeCompose {
		m.refreshComposingDraft()
		return
	}
	if m.store == nil {
		return
	}
	if m.draftVisible() && m.draftSelected {
		m.pendingDraftItemID = ""
		return
	}
	id := m.selectedID()
	m.pendingDraftItemID = ""
	if id == "" {
		return
	}
	content, err := m.store.LoadDraft(id)
	if err != nil {
		m.err = err
		return
	}
	if content == "" {
		return
	}
	m.pendingDraftItemID = id
	m.input.Reset()
	m.input.SetValue(content)
	m.input.CursorEnd()
}

func (m model) composerVisible() bool {
	return (m.mode == modeCompose && !(m.editingProject && m.projectPreview)) || m.mode == modeGroup ||
		(m.draftVisible() && m.draftSelected && m.draftBodyStarted) ||
		(m.pendingDraftItemID != "" && m.pendingDraftItemID == m.selectedID())
}

// modalVisible reports the picker modes that occupy the turn-composer slot at
// the bottom of the reading pane. The quit confirmation is deliberately not a
// drawer: it concerns the whole session and remains a full-frame prompt.
func (m model) modalVisible() bool {
	switch m.mode {
	case modeStatus, modeSession, modeSessionModel, modeSessionEffort,
		modeProposal, modeReparent:
		return true
	default:
		return false
	}
}

func (m model) composerSlotVisible() bool {
	return m.modalVisible() || m.composerVisible()
}

// syncNewBelow retires the "new messages below" marker once the reader has
// actually reached the bottom, which is the only thing that makes it stale.
func (m *model) syncNewBelow() {
	if m.conv.AtBottom() {
		m.newBelow = false
	}
}

// toggleSelectedTrace expands or collapses the retained partial response for
// the selected conversation entry. It is available only while the reading
// pane has focus; space in the item list continues to fold item families.
func (m *model) toggleSelectedTrace() {
	if m.focus != focusReadingPane || m.convSelection < 0 || m.convSelection >= len(m.convSelectable) {
		return
	}
	itemID := m.selectedID()
	if itemID == "" {
		return
	}
	wasAtBottom := m.conv.AtBottom()
	if m.traceExpanded == nil {
		m.traceExpanded = make(map[string]bool)
	}
	key := traceSelectionKey(itemID, m.convSelectable[m.convSelection])
	m.traceExpanded[key] = !m.traceExpanded[key]
	m.updateConv()
	if wasAtBottom || m.conv.PastBottom() {
		m.conv.GotoBottom()
	}
}

// moveConversationSelection changes the reading-pane cursor without touching
// the item-list cursor. The latest entry is selected when focus enters the
// pane, so Up moves naturally toward older turns and Down toward newer ones.
func (m *model) moveConversationSelection(delta int) tea.Cmd {
	if len(m.convSelectable) == 0 {
		return nil
	}
	next := m.convSelection
	if next < 0 {
		if delta < 0 {
			next = len(m.convSelectable) - 1
		} else {
			next = 0
		}
	} else {
		next += delta
	}
	if next < 0 {
		next = 0
	}
	if next >= len(m.convSelectable) {
		next = len(m.convSelectable) - 1
	}
	if next == m.convSelection {
		return nil
	}
	now := time.Now()
	rapid := !m.conversationSelectionMovedAt.IsZero() &&
		now.Sub(m.conversationSelectionMovedAt) <= conversationSelectionBurstInterval
	m.conversationSelectionMovedAt = now
	// A repeated key at the boundary returns above and lets catch-up finish.
	// For a real change, updateConv below invalidates the prior destination even
	// when the new selection is already visible and needs no replacement.
	m.convSelection = next
	m.updateConv()
	return m.revealConversationSelection(!rapid)
}

// revealConversationSelection keeps the highlighted turn on screen when the
// reading cursor moves. The bounds are recorded while updateConv renders the
// selected block, so this works even when the conversation contains wrapped
// markdown and retained traces.
func (m *model) revealConversationSelection(animated bool) tea.Cmd {
	if m.convSelectBottom <= m.convSelectTop || m.conv.Height <= 0 {
		return nil
	}
	target := m.conv.YOffset
	if m.convSelectTop < m.conv.YOffset {
		target = m.convSelectTop
	} else if m.convSelectBottom > m.conv.YOffset+m.conv.Height {
		target = m.convSelectBottom - m.conv.Height
	} else {
		return nil
	}
	if animated {
		return m.animateConversationTo(target)
	}
	m.conv.SetYOffset(target)
	m.syncNewBelow()
	return nil
}

// pageConversation keeps half of the current pane visible across page-key
// presses, so a reader retains context instead of jumping by a whole screen.
// A one-line pane is the only case where half its height would not move at all.
func (m *model) pageConversation(direction int) tea.Cmd {
	distance := max(1, m.conv.Height/2)
	base := m.conv.YOffset
	if m.conversationScrollActive {
		base = m.conversationScrollTarget
	}
	return m.animateConversationTo(base + direction*distance)
}

const (
	conversationScrollFrameInterval    = time.Second / 60
	conversationScrollMinDuration      = 50 * time.Millisecond
	conversationScrollMaxDuration      = 150 * time.Millisecond
	conversationScrollDurationPerLine  = 3 * time.Millisecond
	conversationSelectionBurstInterval = 100 * time.Millisecond
)

// animateConversationTo begins immediately with one line, then lets Bubble
// Tea repaint between elapsed-time-derived positions. If rendering delays a
// frame, the next tick catches up instead of making the whole animation late.
func (m *model) animateConversationTo(target int) tea.Cmd {
	maxOffset := max(0, m.conv.TotalLineCount()-m.conv.Height)
	target = max(0, min(target, maxOffset))
	// Repeated page keys can run beyond the document boundary while the
	// viewport is still catching up. Once clamped, they all name the same
	// destination; keep the existing deadline instead of asymptotically
	// restarting the final few lines on every key-repeat event.
	if m.conversationScrollActive && target == m.conversationScrollTarget {
		return nil
	}
	m.conversationScrollGeneration++
	m.conversationScrollTarget = target
	m.conversationScrollActive = false

	origin := m.conv.YOffset
	switch {
	case origin < target:
		m.conv.ScrollDown(1)
	case origin > target:
		m.conv.ScrollUp(1)
	default:
		return nil
	}
	m.syncNewBelow()
	if m.conv.YOffset == target || m.conv.YOffset == origin {
		return nil
	}
	m.conversationScrollActive = true
	duration := conversationScrollDurationFor(target - origin)
	return conversationScrollTick(origin, target, time.Now(), duration, m.conversationScrollGeneration)
}

func conversationScrollDurationFor(distance int) time.Duration {
	distance = max(distance, -distance)
	duration := conversationScrollMinDuration + time.Duration(max(0, distance-1))*conversationScrollDurationPerLine
	return min(duration, conversationScrollMaxDuration)
}

func (m *model) stopConversationScroll() {
	m.conversationScrollGeneration++
	m.conversationScrollTarget = m.conv.YOffset
	m.conversationScrollActive = false
}

func conversationScrollTick(origin, target int, startedAt time.Time, duration time.Duration, generation uint64) tea.Cmd {
	return tea.Tick(conversationScrollFrameInterval, func(now time.Time) tea.Msg {
		return conversationScrollMsg{
			origin: origin, target: target, startedAt: startedAt, now: now,
			duration: duration, generation: generation,
		}
	})
}

type conversationMarkdownKey struct {
	content string
	width   int
}

func (m *model) updateConv() {
	// Rendered row coordinates are the animation's coordinate system. Any
	// redraw can change them because content, width, or selected styling changed,
	// so queued ticks must never survive across SetContent.
	m.stopConversationScroll()
	if m.projectPane != 0 {
		if m.projectPane == reviewProjectPane {
			m.updateReviewConv()
			return
		}
		m.updateProjectConv()
		return
	}
	if m.draftVisible() && m.draftSelected {
		m.conv.SetContent("")
		m.convTurns = 0
		m.convActivities = 0
		m.convLive = 0
		m.convPartials = 0
		m.convSelection = -1
		m.convSelectable = nil
		m.convSelectTop = 0
		m.convSelectBottom = 0
		m.convFailure = 0
		m.convItemID = ""
		return
	}
	if len(m.items) == 0 || m.selected >= len(m.items) {
		m.conv.SetContent("")
		m.convTurns = 0
		m.convActivities = 0
		m.convLive = 0
		m.convPartials = 0
		m.convSelection = -1
		m.convSelectable = nil
		m.convSelectTop = 0
		m.convSelectBottom = 0
		m.convFailure = 0
		m.convItemID = ""
		return
	}
	item, ready := m.selectedConversation(m.items[m.selected])
	if !ready {
		return
	}
	m.convItemID = item.ID
	m.convTurns = len(item.Turns)
	var activities []models.Activity
	if m.store != nil {
		if loaded, err := m.store.ListActivities(item.ID); err == nil {
			activities = loaded
		}
	}
	m.convActivities = len(activities)
	var partials []models.PartialTrace
	if m.store != nil {
		if loaded, err := m.store.ListPartialTraces(item.ID); err == nil {
			partials = loaded
		}
	}
	m.convPartials = len(partials)
	events := conversationEventsWithPartials(item, activities, partials)
	m.convSelectable = selectableConversationEvents(events)
	if len(m.convSelectable) == 0 {
		m.convSelection = -1
	} else if m.convSelection >= len(m.convSelectable) {
		m.convSelection = len(m.convSelectable) - 1
	} else if m.focus == focusReadingPane && m.convSelection < 0 {
		m.convSelection = len(m.convSelectable) - 1
	}
	m.convSelectTop = 0
	m.convSelectBottom = 0
	w := m.conv.Width

	// The item heading stays compact, while timeline rules span the pane so a
	// turn boundary remains visible even when the conversation is long. Both
	// still contract in a narrow pane rather than overflowing it.
	headRule := strings.Repeat("─", clampRule(w, 60))
	turnRule := strings.Repeat("─", max(0, w))

	var sb strings.Builder
	meta := fmt.Sprintf("[%s]  %s  %s", item.Channel, item.Status, item.ID)
	if item.Parent != "" {
		parentTitle := item.Parent
		for _, candidate := range m.allItems {
			if candidate.ID == item.Parent {
				parentTitle = candidate.Title
				break
			}
		}
		meta += "  Inbox / " + parentTitle + " / " + item.Title
	}
	sb.WriteString(wrapText(item.Title, w) + "\n")
	sb.WriteString(wrapText(meta, w) + "\n" + headRule + "\n\n")
	mentionItems := make(map[string]models.Item)
	for _, candidate := range m.mentionSourceItems() {
		mentionItems[candidate.ID] = candidate
	}
	mentionItems[item.ID] = item
	// Keep only blocks used by this redraw. Old live snapshots and previously
	// visited conversations must not accumulate throughout a long goal session.
	previousMarkdown := m.conversationMarkdown
	m.conversationMarkdown = make(map[conversationMarkdownKey]string)
	cachedBytes := 0
	renderContent := func(content string, width int) string {
		prepared, decorations := resolveMentionMarkdown(content, mentionItems)
		key := conversationMarkdownKey{content: prepared, width: width}
		rendered, ok := previousMarkdown[key]
		if !ok {
			rendered = renderMarkdown(prepared, width)
		}
		// Bound retained memory even for unusually large expanded traces.
		if _, exists := m.conversationMarkdown[key]; !exists && cachedBytes+len(prepared)+len(rendered) <= 8<<20 {
			m.conversationMarkdown[key] = rendered
			cachedBytes += len(prepared) + len(rendered)
		}
		return decorateMentions(rendered, decorations)
	}
	sb.WriteString(renderContent(item.Body, w))
	if worker := item.Delegation; worker != nil {
		state := worker.Outcome
		if state == "" {
			switch {
			case worker.StopRequested:
				state = "stopping"
			case !item.DispatchAcknowledgedAt.IsZero():
				state = "working"
			default:
				state = "queued"
			}
		}
		sb.WriteString("\n\nWorker assignment · " + state + "\n\n")
		sb.WriteString(renderContent(worker.Assignment, w))
	}
	mentioned := itemsForIDs(m.allItems, item.Mentions)
	backlinks := itemsForIDs(m.allItems, item.Backlinks)
	if len(m.allItems) == 0 && m.store != nil {
		// Models populated by the normal list load already carry both directions
		// of the relationship graph. Keep the store fallback for isolated models
		// and tests that only set the selected item.
		mentioned, _ = m.store.MentionedItems(item.ID)
		backlinks, _ = m.store.BacklinkItems(item.ID)
	}
	if len(mentioned) > 0 {
		sb.WriteString("\n\nmentions\n")
		for _, related := range mentioned {
			sb.WriteString(wrapText(related.Title+"  ["+related.ID+"]", w) + "\n")
		}
	}
	if len(backlinks) > 0 {
		sb.WriteString("\n\nbacklinks\n")
		for _, related := range backlinks {
			sb.WriteString(wrapText(related.Title+"  ["+related.ID+"]", w) + "\n")
		}
	}
	selectedKey := ""
	if m.focus == focusReadingPane && m.convSelection >= 0 && m.convSelection < len(m.convSelectable) {
		selectedKey = conversationSelectionKey(m.convSelectable[m.convSelection])
	}
	live, liveActive, liveStartedAt := liveTraceSnapshot(m.store, item)
	livePending := liveActive
	appendLive := func() {
		if !livePending {
			return
		}
		livePending = false
		// Body deliberately unstyled — the default foreground is the one
		// colour guaranteed readable, since it is what every other line of
		// the conversation already uses. Dimming it made the live feed
		// invisible on darker terminals, and the green header already marks
		// the block as transient without tinting the text under it.
		sb.WriteString("\n\n" + turnRule + "\n" +
			liveHeaderStyle.Render("agent  ·  working"))
		if live != "" {
			sb.WriteString("\n\n" + renderContent(live, w))
		}
	}
	for _, event := range events {
		if !liveStartedAt.IsZero() && event.time.After(liveStartedAt) {
			appendLive()
		}
		switch event.kind {
		case conversationTurn:
			ts := event.turn.Timestamp.Format("2006-01-02 15:04")
			turnHeader := fmt.Sprintf("%s  ·  %s", event.turn.Actor, ts)
			if !event.turn.AcknowledgedAt.IsZero() {
				turnHeader = fmt.Sprintf("%s  ·  acknowledged %s  ·  finished %s", event.turn.Actor, event.turn.AcknowledgedAt.Local().Format("2006-01-02 15:04:05"), event.turn.Timestamp.Local().Format("2006-01-02 15:04:05"))
			}
			if status := partialStatusForTurn(partials, event.turn.Timestamp); status != "" {
				turnHeader += "  ·  " + status
			}
			parts := []conversationPart{{content: turnHeader, actor: event.turn.Actor}}
			for _, partial := range partials {
				if !partial.TurnTimestamp.IsZero() && partial.TurnTimestamp.Equal(event.turn.Timestamp) {
					if m.traceExpanded[traceSelectionKey(item.ID, event)] {
						parts = append(parts, conversationPart{
							content: renderContent(partial.Content, w),
							muted:   true,
						})
					}
				}
			}
			parts = append(parts, conversationPart{content: renderContent(event.turn.Content, w)})
			selected := conversationSelectionKey(event) == selectedKey
			turnContent := renderConversationParts(parts, selected, w)
			turn := turnRule + "\n" + turnContent
			if selected {
				m.convSelectTop = strings.Count(sb.String(), "\n") + 3
				m.convSelectBottom = m.convSelectTop + strings.Count(turnContent, "\n") + 1
			}
			sb.WriteString("\n\n" + turn)
		case conversationActivity:
			if event.activity.Type == store.ActivityAgentEndedWithoutFinalResponse {
				sb.WriteString("\n\n" + turnRule + "\n" +
					renderAgentEndedWithoutResponse(event.activity.Timestamp, event.activity.Result, w))
				break
			}
			if event.activity.Type == store.ActivityAgentInterrupted {
				// A retained standalone trace is the expandable record for this
				// interruption. Keep the activity as a fallback marker only when
				// there is no trace to select (for example, the provider emitted
				// no output at all).
				if hasStandaloneInterruptedTrace(partials) {
					break
				}
				sb.WriteString("\n\n" + turnRule + "\n" +
					renderAgentEndedWithoutResponse(event.activity.Timestamp, "interrupted", w))
				break
			}
			if event.activity.Type == store.ActivityAgentSessionStarted {
				sb.WriteString(fmt.Sprintf("\n\n%s\nactivity  ·  new %s session started",
					turnRule, store.AgentSessionLabel(event.activity)))
				break
			}
			status := "pending"
			if event.activity.Handled {
				status = "handled"
			}
			title := event.activity.ItemTitle
			if title == "" {
				title = event.activity.ChildTitle
			}
			if title == "" {
				title = event.activity.ItemID
			}
			if title == "" {
				title = event.activity.ChildID
			}
			if title == "" && strings.HasPrefix(event.activity.Type, "project.") {
				title = "this item"
			}
			activityType := event.activity.Type
			if event.activity.Type == store.ActivitySubthreadMoved && event.activity.FromRootID != "" && event.activity.ToRootID != "" {
				activityType += "  " + event.activity.FromRootID + " → " + event.activity.ToRootID
			}
			if event.activity.Type == store.ActivityItemRenamed && event.activity.PreviousTitle != "" && event.activity.ItemTitle != "" {
				activityType += "  " + event.activity.PreviousTitle + " → " + event.activity.ItemTitle
			}
			if (event.activity.Type == store.ActivityItemGroupChanged || event.activity.Type == store.ActivityWorkerFinished) && event.activity.Result != "" {
				activityType += "  " + event.activity.Result
			}
			sb.WriteString(fmt.Sprintf("\n\n%s\nactivity  ·  %s  ·  %s [%s]",
				turnRule, activityType, title, status))
		case conversationPartial:
			parts := []conversationPart{{content: renderStandalonePartialHeader(event.partial), actor: models.ActorAgent}}
			if m.traceExpanded[traceSelectionKey(item.ID, event)] {
				parts = append(parts, conversationPart{
					content: renderContent(event.partial.Content, w),
					muted:   true,
				})
			}
			parts = append(parts, conversationPart{content: agentEndedWithoutResponse})
			selected := conversationSelectionKey(event) == selectedKey
			partialContent := renderConversationParts(parts, selected, w)
			partial := turnRule + "\n" + partialContent
			if selected {
				m.convSelectTop = strings.Count(sb.String(), "\n") + 3
				m.convSelectBottom = m.convSelectTop + strings.Count(partialContent, "\n") + 1
			}
			sb.WriteString("\n\n" + partial)
		}
	}

	appendLive()
	// Include the presence marker so an empty live block appearing or
	// disappearing participates in the viewport's bottom-follow behavior.
	m.convLive = len(live)
	if liveActive {
		m.convLive++
	}

	failure := ""
	if m.sup != nil {
		failure, _ = m.sup.DispatchError(item.ID)
	}
	if failure != "" {
		sb.WriteString("\n\n" + turnRule + "\n" +
			warningHeaderStyle.Render("⚠ agent dispatch failed") + "\n\n" +
			wrapText(failure, w))
	}
	m.convFailure = len(failure)

	m.conv.SetContent(sb.String())
}

func itemsForIDs(items []models.Item, ids []string) []models.Item {
	if len(items) == 0 || len(ids) == 0 {
		return nil
	}
	wanted := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		wanted[id] = struct{}{}
	}
	matched := make([]models.Item, 0, len(wanted))
	for _, item := range items {
		if _, ok := wanted[item.ID]; ok {
			matched = append(matched, item)
		}
	}
	return matched
}

// liveTrace is keyed by the ephemeral live file rather than by the item status.
// A load started just before the supervisor marks an item acknowledged can
// arrive after the live file exists and still carry the old pending-agent (or
// pending-user) status. A newly persisted agent turn is different: the turn
// command runs before the provider process finishes, so it is the authoritative
// end of the transient trace even while the live file still exists.
func liveTrace(s *store.Store, item models.Item) (string, bool) {
	live, active, _ := liveTraceSnapshot(s, item)
	return live, active
}

func liveTraceSnapshot(s *store.Store, item models.Item) (string, bool, time.Time) {
	if s == nil {
		return "", false, time.Time{}
	}
	live, active, startedAt := supervisor.ReadLiveSnapshot(s.Root, item.ID)
	if active && item.HasAgentReplySince(startedAt) {
		return "", false, time.Time{}
	}
	return strings.TrimSpace(live), active, startedAt
}

type conversationEventKind uint8

const (
	conversationTurn conversationEventKind = iota
	conversationActivity
	conversationPartial
)

type conversationEvent struct {
	kind     conversationEventKind
	time     time.Time
	turn     models.Turn
	activity models.Activity
	partial  models.PartialTrace
}

// conversationEvents merges turns and lifecycle activities into one stable
// timeline. Replies sort by acknowledgment when known so messages received
// during a dispatch appear after its reply. Session starts share that position
// and come first when the timestamps match.
func conversationEvents(item models.Item, activities []models.Activity) []conversationEvent {
	return conversationEventsWithPartials(item, activities, nil)
}

func conversationEventsWithPartials(item models.Item, activities []models.Activity, partials []models.PartialTrace) []conversationEvent {
	events := make([]conversationEvent, 0, len(item.Turns)+len(activities)+len(partials))
	for _, turn := range item.Turns {
		events = append(events, conversationEvent{
			kind: conversationTurn,
			time: turn.ConversationTime(),
			turn: turn,
		})
	}
	for _, activity := range activities {
		events = append(events, conversationEvent{
			kind:     conversationActivity,
			time:     store.ActivityConversationTime(activity, item.Turns),
			activity: activity,
		})
	}
	for _, partial := range partials {
		if !partial.TurnTimestamp.IsZero() {
			continue
		}
		events = append(events, conversationEvent{
			kind:    conversationPartial,
			time:    partial.Timestamp,
			partial: partial,
		})
	}
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].time.Equal(events[j].time) {
			return events[i].activity.Type == store.ActivityAgentSessionStarted &&
				events[j].activity.Type != store.ActivityAgentSessionStarted
		}
		return events[i].time.Before(events[j].time)
	})
	return events
}

func selectableConversationEvents(events []conversationEvent) []conversationEvent {
	selectable := make([]conversationEvent, 0, len(events))
	for _, event := range events {
		if event.kind == conversationTurn || event.kind == conversationPartial {
			selectable = append(selectable, event)
		}
	}
	return selectable
}

func conversationSelectionKey(event conversationEvent) string {
	switch event.kind {
	case conversationTurn:
		return "turn:" + event.turn.Timestamp.UTC().Format(time.RFC3339Nano)
	case conversationPartial:
		if event.partial.ID != "" {
			return "partial:" + event.partial.ID
		}
		return "partial:" + event.partial.Timestamp.UTC().Format(time.RFC3339Nano)
	default:
		return ""
	}
}

func traceSelectionKey(itemID string, event conversationEvent) string {
	return itemID + "\x00" + conversationSelectionKey(event)
}

func partialStatus(partial models.PartialTrace) string {
	status := partial.Status
	if status == "" {
		status = "retained"
	}
	return status
}

func partialStatusForTurn(partials []models.PartialTrace, timestamp time.Time) string {
	statuses := make([]string, 0, 1)
	seen := make(map[string]bool)
	for _, partial := range partials {
		if partial.TurnTimestamp.IsZero() || !partial.TurnTimestamp.Equal(timestamp) {
			continue
		}
		status := partialStatus(partial)
		if !seen[status] {
			statuses = append(statuses, status)
			seen[status] = true
		}
	}
	return strings.Join(statuses, ", ")
}

type conversationPart struct {
	content string
	muted   bool
	actor   models.Actor
}

func renderStandalonePartialHeader(partial models.PartialTrace) string {
	header := string(models.ActorAgent)
	if !partial.Timestamp.IsZero() {
		header += "  ·  " + partial.Timestamp.Format("2006-01-02 15:04")
	}
	header += "  ·  " + partialStatus(partial)
	return header
}

func renderAgentEndedWithoutResponse(timestamp time.Time, status string, width int) string {
	header := string(models.ActorAgent)
	if !timestamp.IsZero() {
		header += "  ·  " + timestamp.Format("2006-01-02 15:04")
	}
	if status != "" {
		header += "  ·  " + status
	}
	return renderActorHeader(header, models.ActorAgent) + "\n\n" + renderMarkdown(agentEndedWithoutResponse, width)
}

const agentEndedWithoutResponse = "(agent ended without a response)"

func hasStandaloneInterruptedTrace(partials []models.PartialTrace) bool {
	for _, partial := range partials {
		if partial.TurnTimestamp.IsZero() && partialStatus(partial) == "interrupted" {
			return true
		}
	}
	return false
}

func renderConversationParts(parts []conversationPart, selected bool, width int) string {
	defer debuglog.Span("tui.conversation")()
	if !selected {
		rendered := make([]string, len(parts))
		for i, part := range parts {
			rendered[i] = renderActorHeader(part.content, part.actor)
			if part.muted {
				rendered[i] = dimStyle.Render(ansi.Strip(part.content))
			}
		}
		return strings.Join(rendered, "\n\n")
	}

	return selectedBackground(renderConversationParts(parts, false, width), max(1, width))
}

func actorHeaderStyle(actor models.Actor) (lipgloss.Style, bool) {
	switch actor {
	case models.ActorUser:
		return warningHeaderStyle, true
	case models.ActorAgent:
		return liveHeaderStyle, true
	default:
		return lipgloss.NewStyle(), false
	}
}

func renderActorHeader(header string, actor models.Actor) string {
	name := string(actor)
	style, ok := actorHeaderStyle(actor)
	if !ok || (header != name && !strings.HasPrefix(header, name+"  ")) {
		return header
	}
	return style.Render(name) + header[len(name):]
}

func (m *model) updateProjectConv() {
	if len(m.projectEntries) == 0 || m.selected >= len(m.projectEntries) {
		m.conv.SetContent("")
		m.convTurns = 0
		m.convActivities = 0
		m.convLive = 0
		m.convPartials = 0
		m.convSelection = -1
		m.convSelectable = nil
		m.convSelectTop = 0
		m.convSelectBottom = 0
		m.convFailure = 0
		m.convItemID = ""
		return
	}
	entry := m.projectEntries[m.selected]
	title := "User-owned project instructions"
	if m.projectPane == 2 {
		title = "Agent-curated project brief"
	}
	content := entry.content
	if m.editingProject && m.projectPreview {
		content = m.input.Value()
	}
	if content == "" {
		content = "(empty)"
	}
	prefix := wrapText(title+"\n\n"+entry.title+"\n"+entry.meta+"\n"+
		strings.Repeat("─", clampRule(m.conv.Width, 40))+"\n\n", m.conv.Width)
	m.conv.SetContent(prefix + renderMarkdown(content, m.conv.Width))
	m.convTurns = 0
	m.convActivities = 0
	m.convLive = 0
	m.convPartials = 0
	m.convSelection = -1
	m.convSelectable = nil
	m.convSelectTop = 0
	m.convSelectBottom = 0
	m.convFailure = 0
	m.convItemID = "project-" + strings.ToLower(strings.ReplaceAll(entry.title, " ", "-"))
}

// clampRule returns the rule width: the preferred length, or the pane width
// when that is narrower. Width 0 (before the first WindowSizeMsg) keeps the
// preferred length rather than collapsing to nothing.
func clampRule(paneW, prefer int) int {
	if paneW > 0 && paneW < prefer {
		return paneW
	}
	return prefer
}

// ── layout helpers ────────────────────────────────────────────────────────────

// titleWidth is how wide the draft title editor may be.
//
// textinput renders Width+1 columns — it reserves a cell for the cursor past
// the end of the text — and the draft row prefixes two more for the badge
// column. Budgeting only for the prefix overflowed the row by exactly one
// column, so lipgloss wrapped every draft row onto two lines and the trailing
// cell flickered between them as the cursor blinked.
//
// The model's Width and the render-time Width must agree: textinput computes
// its horizontal scroll offset from Width during Update, so a mismatch would
// scroll against a different column count than the one being drawn.
func (m model) titleWidth() int {
	// textinput renders Width+1 columns (the extra cell is where its cursor
	// sits), so reserve that cell along with the draft's visual prefix.
	return max(1, m.listWidth()-2-lipgloss.Width(m.draftTitlePrefix())-1)
}

func (m model) listWidth() int {
	return max(24, min(max(24, m.width-4), max(24, m.width*30/100)+m.listWidthOffset))
}

func (m model) resizeList(delta int) model {
	w := max(24, min(max(24, m.width-4), m.listWidth()+delta))
	if w == m.listWidth() {
		return m
	}
	m.listWidthOffset = w - max(24, m.width*30/100)
	return m.recalcLayout()
}

func (m model) currentInputHeight() int {
	lines := m.inputVisualLineCount()
	if lines < inputMinHeight {
		lines = inputMinHeight
	}
	if lines > inputMaxHeight {
		lines = inputMaxHeight
	}
	return lines
}

// inputVisualLineCount lets textarea populate its internal viewport, whose
// content is already soft-wrapped at the input's current width. Counting raw
// newlines here makes a long logical line look one row high until it contains
// an explicit Enter, which leaves the composer scrolling instead of growing.
func (m model) inputVisualLineCount() int {
	_ = m.input.View()
	// textarea.View appends Height() end-of-buffer rows so an empty input still
	// fills its viewport. Those are render padding, not content. Including them
	// here creates a feedback loop: increasing the composer makes the measured
	// content taller, which increases the composer again.
	// The rendered string terminates each row with a newline, and viewport splits
	// that final delimiter into one additional empty line.
	return max(1, textareaViewport(&m.input).TotalLineCount()-m.input.Height()-1)
}

// textareaViewport extracts the shared *viewport.Model from the textarea via
// reflect+unsafe. The field is a pointer, so modifications affect the live model
// even though textarea methods use value receivers.
func textareaViewport(ta *textarea.Model) *viewport.Model {
	v := reflect.ValueOf(ta).Elem()
	f := v.FieldByName("viewport")
	return *(**viewport.Model)(unsafe.Pointer(f.UnsafeAddr()))
}

func textareaScrollUp(ta *textarea.Model, n int) {
	vp := textareaViewport(ta)
	if off := vp.YOffset - n; off >= 0 {
		vp.YOffset = off
	} else {
		vp.YOffset = 0
	}
}

// renderScrollbar returns a visibleH-line string (one char wide) showing a
// proportional thumb. Returns spaces when all content is visible.
func renderScrollbar(visibleH, totalH, yOffset int) string {
	if visibleH <= 0 {
		return ""
	}
	if totalH <= visibleH {
		return strings.Repeat(" \n", visibleH-1) + " "
	}
	thumbH := max(1, visibleH*visibleH/totalH)
	maxOff := totalH - visibleH
	thumbY := 0
	if maxOff > 0 {
		thumbY = yOffset * (visibleH - thumbH) / maxOff
	}
	var sb strings.Builder
	for i := 0; i < visibleH; i++ {
		if i >= thumbY && i < thumbY+thumbH {
			sb.WriteString(scrollThumbStyle.Render("▐"))
		} else {
			sb.WriteString(scrollTrackStyle.Render("│"))
		}
		if i < visibleH-1 {
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

// adjustInputHeight sets the textarea height to h and adjusts the conv viewport
// height accordingly, without recomputing h from content. Used for pre-expand
// (Enter) and pre-shrink (backspace) so layout shifts before the keystroke lands.
func (m model) adjustInputHeight(h int) model {
	mainH := m.height - 2
	convH := mainH - h - 3
	if convH < 1 {
		convH = 1
	}
	m.input.SetHeight(h)
	m.updateConv()
	m.setConvHeight(convH)
	return m
}

// setConvHeight resizes the conversation viewport while keeping its *bottom*
// line pinned. The turn input grows upward from the bottom of the pane, so
// top-anchoring would slide the newest turns — the ones being replied to —
// out of view behind the input. Since keystrokes go to the textarea while
// composing, there is no way to scroll them back, so the shrink must not
// discard them. SetYOffset clamps, so this is safe at either extreme.
func (m *model) setConvHeight(h int) {
	delta := m.conv.Height - h
	m.conv.Height = h
	if delta != 0 {
		m.conv.SetYOffset(m.conv.YOffset + delta)
	}
}

func (m model) recalcLayout() model {
	// updateConv can observe content that arrived while a modal or composer
	// transition was in flight. Preserve the semantic bottom anchor across that
	// redraw instead of relying on setConvHeight's numeric offset adjustment,
	// which cannot account for newly appended lines.
	// An empty viewport is vacuously at the bottom. It must not cause the first
	// content render (including entering copy mode) to skip to the end. A
	// non-empty convItemID is the model's durable indication that this pane has
	// already rendered a conversation rather than just the viewport's empty
	// placeholder line.
	wasAtBottom := m.convItemID != "" && m.conv.AtBottom()

	// Width(n) includes padding, so Padding(1) on the list panel leaves listW-2 for
	// content and makes the total rendered width listW+1 (content+padding+border).
	listPanelTotal := m.listWidth() + 1 // +1 for border-right
	m.filterInput.Width = max(1, m.listWidth()-2-lipgloss.Width(m.filterInput.Prompt))
	convAreaW := m.width - listPanelTotal
	if m.projectPane == reviewProjectPane && m.reviewThreadsMode {
		convAreaW = m.width
	}
	convW := convAreaW - 2 // 1-unit padding each side
	if m.copyMode {
		// No padding or scrollbar is rendered in copy mode, so all columns are
		// available to the viewport's wrapped content.
		convW = m.width
	}
	if convW < 1 {
		convW = 1
	}
	// Set the input width first: its visual row count is width-dependent.
	// currentInputHeight then reads the textarea's wrapped viewport rather than
	// the number of physical newline-delimited lines.
	inputWidth := convW
	if m.copyMode && m.projectPane == reviewProjectPane {
		inputWidth = max(1, convW-1)
	}
	m.input.SetWidth(inputWidth)
	inputH := m.currentInputHeight()
	if m.composerVisible() && m.mode != modeCompose {
		// A saved draft is a collapsed preview in navigation mode. Its full
		// body is restored when t reopens the editor.
		inputH = inputMinHeight
	}

	mainH := m.height - 2 // subtract header and footer
	if m.copyMode {
		mainH = m.height
		if m.projectPane == reviewProjectPane {
			mainH--
		}
	}
	if m.editingProject && !m.projectPreview {
		// The full-pane editor sits inside the reader's one-row top and bottom
		// padding, exactly like the markdown viewport it replaces.
		inputH = max(1, mainH-2)
	}
	m.shortcuts.Width = convW
	m.shortcuts.Height = max(1, mainH-2)
	m.shortcuts.SetContent(shortcutHelpContent(convW))
	slotH := 0
	if m.modalVisible() {
		slotH = m.modalPanelHeight()
	} else if m.composerVisible() {
		// The rendered input block includes its one-row bottom padding.
		slotH = inputH + 1
	}
	var convH int
	if m.copyMode {
		convH = mainH
		if m.projectPane == reviewProjectPane && m.reviewComposer.active {
			convH -= slotH + 1
		}
	} else if m.composerSlotVisible() {
		// Both the textarea and modal use the same right-pane flow:
		// viewport top padding + conversation + separator + slot block.
		convH = mainH - slotH - 2
	} else {
		// Padding(1) all sides: 1 + convH + 1 = mainH
		convH = mainH - 2
	}
	if convH < 1 {
		convH = 1
	}
	m.title.Width = m.titleWidth()
	m.input.SetHeight(inputH)
	m.conv.Width = convW
	m.updateConv()
	m.setConvHeight(convH)
	if wasAtBottom {
		m.conv.GotoBottom()
		m.newBelow = false
	}
	return m
}

// modalPanelHeight is the number of rows the drawer consumes after the
// conversation viewport, including the same bottom padding as the textarea
// composer slot.
func (m model) modalPanelHeight() int {
	if !m.modalVisible() {
		return 0
	}
	return lipgloss.Height(m.modalBox()) + m.modalBottomPadding()
}

func (m model) modalBottomPadding() int {
	if !m.modalVisible() {
		return 0
	}
	// Preserve the composer's bottom breathing room whenever the terminal can
	// afford it. On a very short terminal, drop only that optional row so the
	// conversation still retains its one-row minimum and the outer frame does
	// not grow past the terminal height.
	mainH := max(0, m.height-2)
	boxH := lipgloss.Height(m.modalBox())
	if boxH+1 <= mainH-3 {
		return 1
	}
	return 0
}

// ── selection helpers ─────────────────────────────────────────────────────────

func (m model) selectedID() string {
	if m.draftVisible() && m.draftSelected {
		return ""
	}
	if m.selected < len(m.items) {
		return m.items[m.selected].ID
	}
	return ""
}

func (m model) selectedListRow() int {
	if m.draftVisible() && (m.draftSelected || len(m.items) == 0) {
		return m.draftRowIndex()
	}
	row := m.selected
	if m.draftVisible() && row >= m.draftRowIndex() {
		row++
	}
	return row
}

func (m *model) selectListRow(row int) {
	if m.draftVisible() && row == m.draftRowIndex() {
		m.draftSelected = true
		return
	}
	m.draftSelected = false
	if m.draftVisible() && row > m.draftRowIndex() {
		row--
	}
	if row >= 0 && row < len(m.items) {
		m.selected = row
	}
}

func (m *model) moveItemSelection(delta int) {
	m.moveItemSelectionWithPrompt(delta, true)
}

func (m *model) moveItemSelectionWithPrompt(delta int, promptProposal bool) {
	if m.advanceItemSelection(delta) {
		m.showSelected(promptProposal)
	}
}

func (m *model) advanceItemSelection(delta int) bool {
	count := len(m.items)
	if m.draftVisible() {
		count++
	}
	if count == 0 {
		return false
	}
	row := max(0, min(count-1, m.selectedListRow()+delta))
	if row == m.selectedListRow() {
		return false
	}
	m.selectListRow(row)
	return true
}

func (m model) hasChildren(root string) bool {
	if root == "" {
		return false
	}
	if m.familySummaries != nil {
		return m.familySummaries[root].hasChildren
	}
	for _, item := range m.allItems {
		if item.Parent == root {
			return true
		}
	}
	for _, item := range m.items {
		if item.Parent == root {
			return true
		}
	}
	return false
}

func (m model) familyCounts(root models.Item) (open, done int) {
	if m.familySummaries != nil {
		summary := m.familySummaries[root.ID]
		return summary.open, summary.done
	}
	return familyCounts(root, m.allItems)
}

// restoreSelection puts the cursor back on the item it was on, wherever that
// item has moved to — a status change re-sorts the list, so the row index is
// not stable across a reload but the id is.
//
// When the item is no longer in the view at all — archived, or parked in
// backlog with the filter on — the cursor holds its row instead, landing on
// whatever moved up into it, and clamps to the last row if the list shrank
// past it. Without the clamp, selected could point beyond the end and the
// reading pane would go blank with no way to tell why.
func (m *model) restoreSelection(id string) {
	for i, item := range m.items {
		if item.ID == id {
			m.selected = i
			m.draftSelected = false
			return
		}
	}
	if !m.draftSelected && m.selected >= len(m.items) {
		m.selected = max(0, len(m.items)-1)
	}
}

func (m model) pendingCount(v listView) int {
	if v != m.view {
		return 0 // only count for the currently loaded channel
	}
	n := 0
	for _, item := range m.items {
		if item.Status == models.StatusPendingUser {
			n++
		}
	}
	return n
}

// ── entry point ───────────────────────────────────────────────────────────────

func Run(s *store.Store) error {
	instance, err := acquireInstanceLock(s.Root)
	if err != nil {
		return err
	}
	defer instance.Close()

	// Construct the supervisor first: it creates .ostraka/supervisor/, and the
	// watcher only picks up subdirectories that exist when it starts. Without
	// this ordering, a freshly initialised project would never see live
	// progress, because the directory it is written to went unwatched.
	sup := supervisor.New(s.Root)
	// Shutdown, not a bare return: an agent turn started here must not outlive
	// the process that started it, or the next run comes up unable to tell a
	// dead dispatch's leftovers from a live one's.
	defer sup.Shutdown()

	watchCh, err := startWatcher(s.Root)
	if err != nil {
		return fmt.Errorf("watcher: %w", err)
	}
	sup.Start()
	sup.EnqueuePendingActivityRoots()
	reporter := &panicReporter{root: s.Root}
	initialModel := newModel(s, watchCh, sup)
	p := tea.NewProgram(
		panicLoggingModel{inner: initialModel, reporter: reporter},
		tea.WithAltScreen(),
	)
	_, err = p.Run()
	if path, writeErr := reporter.result(); path != "" {
		fmt.Fprintf(os.Stderr, "Ostraka: TUI panic details saved to %s\n", path)
	} else if writeErr != nil {
		fmt.Fprintf(os.Stderr, "Ostraka: could not save TUI panic details: %v\n", writeErr)
	}
	return err
}
