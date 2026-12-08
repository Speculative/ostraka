package tui

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/Speculative/ostraka/internal/store"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

func item(ch models.Channel, st models.Status, created time.Time, turns ...time.Time) models.Item {
	it := models.Item{Channel: ch, Status: st, Created: created, Title: string(st)}
	for _, ts := range turns {
		it.Turns = append(it.Turns, models.Turn{Timestamp: ts})
	}
	return it
}

var t0 = time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

func TestChannelViewExcludesTerminalItems(t *testing.T) {
	// Terminal items live in the archive and nowhere else — that is the whole
	// point of the fourth tab.
	v := channelView(models.ChannelInbox)
	for _, st := range []models.Status{models.StatusArchived} {
		if v.includes(item(models.ChannelInbox, st, t0), true) {
			t.Errorf("%q appeared in a channel view", st)
		}
	}
}

func TestRenderListShowsGroupInItemMetadata(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.width = 100
	m.height = 30
	m.view = channelView(models.ChannelInbox)
	m.showBacklog = true
	m.items = []models.Item{{
		ID: "the-id", Channel: models.ChannelInbox, Status: models.StatusBacklog,
		Created: t0, Title: "grouped item", Group: "post-v1",
	}}
	m.allItems = append([]models.Item(nil), m.items...)
	content, _ := m.renderList(20)
	if got := ansi.Strip(content); !strings.Contains(got, "the-id (post-v1) [backlog]") {
		t.Fatalf("rendered group metadata = %q", got)
	}
}

func TestGroupShortcutOpensTheComposerWithGroupPicker(t *testing.T) {
	st, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	item, err := st.CreateItemWithGroup(models.ChannelInbox, "grouped item", "body", models.TypeThread, models.StatusActive, "", "post-v1")
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(st, nil, nil)
	m.width, m.height = 100, 30
	m.items = []models.Item{item}
	m.allItems = append([]models.Item(nil), m.items...)
	m.selected = 0
	m = m.recalcLayout()

	next, _ := m.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'g'}})
	got := next.(model)
	if got.mode != modeGroup {
		t.Fatalf("group shortcut mode = %v, want group editor", got.mode)
	}
	if got.modalVisible() || !got.composerVisible() {
		t.Fatal("group editor did not use the composer slot")
	}
	if got.groupItemID != item.ID || got.input.Value() != "" {
		t.Fatalf("group editor target/value = %q/%q, want %q/empty", got.groupItemID, got.input.Value(), item.ID)
	}
	if !got.groupPicker.open || len(got.groupPicker.groups) != 1 || got.groupPicker.groups[0] != "post-v1" {
		t.Fatalf("group picker = %#v, want current group as a suggestion", got.groupPicker)
	}
	if plain := ansi.Strip(got.View()); !strings.Contains(plain, "ctrl+s apply") {
		t.Fatalf("group editor footer missing from composer flow: %q", plain)
	}
}

func TestGroupComposerUpdatesRootWhenChildIsSelected(t *testing.T) {
	st, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := st.CreateItemWithGroup(models.ChannelInbox, "root", "body", models.TypeThread, models.StatusActive, "", "v1")
	if err != nil {
		t.Fatal(err)
	}
	child, err := st.CreateItem(models.ChannelInbox, "child", "body", models.TypeThread, models.StatusActive, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(st, nil, nil)
	m.width, m.height = 100, 30
	m.items = []models.Item{root, child}
	m.allItems = append([]models.Item(nil), m.items...)
	m.selected = 1
	m = m.recalcLayout()

	next, _ := m.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'g'}})
	got := next.(model)
	got.input.SetValue("  post-v1  ")
	next, _ = got.handleGroupKey(tea.KeyMsg{Type: tea.KeyCtrlS})
	got = next.(model)
	if got.mode != modeNav {
		t.Fatalf("mode after applying group = %v, want navigation", got.mode)
	}
	updated, err := st.GetItem(root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Group != "post-v1" {
		t.Fatalf("root group after child edit = %q, want post-v1", updated.Group)
	}
}

func TestGroupComposerAcceptsNoneToClearGroup(t *testing.T) {
	st, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	item, err := st.CreateItemWithGroup(models.ChannelInbox, "grouped item", "body", models.TypeThread, models.StatusActive, "", "v1")
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(st, nil, nil)
	m.width, m.height = 100, 30
	m.items = []models.Item{item}
	m.selected = 0
	m = m.recalcLayout()
	next, _ := m.beginGroupEdit()
	got := next.(model)
	got.input.SetValue("none")
	next, _ = got.handleGroupKey(tea.KeyMsg{Type: tea.KeyCtrlS})
	got = next.(model)
	updated, err := st.GetItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Group != "" {
		t.Fatalf("group after none = %q, want empty", updated.Group)
	}
}

func TestConversationShowsPersistedDispatchFailure(t *testing.T) {
	st, err := store.NewStore(filepath.Join(t.TempDir(), ".ostraka"))
	if err != nil {
		t.Fatal(err)
	}
	item, err := st.CreateItem(models.ChannelInbox, "failed agent", "body", models.TypeThread, models.StatusPendingAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	sup := &fakeSupervisor{dispatchError: "codex: turn failed: quota exceeded"}
	m := newModel(st, nil, sup)
	m.items = []models.Item{item}
	m.selected = 0
	m.conv.Width = 80
	m.conv.Height = 20
	m.updateConv()

	view := m.conv.View()
	if !strings.Contains(view, "agent dispatch failed") || !strings.Contains(view, "quota exceeded") {
		t.Fatalf("conversation omitted dispatch failure: %q", view)
	}
	if m.convFailure == 0 {
		t.Fatal("conversation did not track the dispatch failure")
	}
}

func TestConversationTurnDividersSpanTheReadingPane(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.items = []models.Item{{
		ID:      "item-1",
		Channel: models.ChannelInbox,
		Status:  models.StatusActive,
		Title:   "visible boundaries",
		Body:    "opening prompt",
		Turns: []models.Turn{
			{Actor: models.ActorUser, Timestamp: t0, Content: "first turn"},
			{Actor: models.ActorAgent, Timestamp: t0.Add(time.Minute), Content: "second turn"},
		},
	}}
	m.selected = 0
	m.conv.Width = 72
	m.conv.Height = 30
	m.updateConv()

	divider := strings.Repeat("─", m.conv.Width)
	count := 0
	for _, line := range strings.Split(ansi.Strip(m.conv.View()), "\n") {
		if line == divider {
			count++
		}
	}
	if count != len(m.items[0].Turns) {
		t.Fatalf("full-width divider count = %d, want %d in %q", count, len(m.items[0].Turns), ansi.Strip(m.conv.View()))
	}
}

func TestViewDoesNotPanicWhenComposerIsWiderThanTerminal(t *testing.T) {
	// The list has a 24-column minimum. A narrow terminal can therefore leave
	// the conversation area negative while a saved turn is still open.
	m := newModel(nil, nil, nil)
	m.width = 20
	m.height = 20
	m.mode = modeCompose
	m.items = []models.Item{{
		ID: "item-1", Channel: models.ChannelInbox, Status: models.StatusActive,
		Title: "narrow terminal", Body: "body",
	}}
	m.selected = 0
	m = m.recalcLayout()

	_ = m.View()
}

func TestConversationColorsUserAndAgentNames(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	m := newModel(nil, nil, nil)
	m.items = []models.Item{{
		ID: "item-1", Channel: models.ChannelInbox, Status: models.StatusActive,
		Title: "colored actors", Body: "opening prompt",
		Turns: []models.Turn{
			{Actor: models.ActorUser, Timestamp: t0, Content: "first turn"},
			{Actor: models.ActorAgent, Timestamp: t0.Add(time.Minute), Content: "second turn"},
		},
	}}
	m.selected = 0
	m.conv.Width = 72
	m.conv.Height = 30
	m.updateConv()

	view := m.conv.View()
	if !strings.Contains(view, warningHeaderStyle.Render("user")) {
		t.Fatalf("user name does not use the user-action color: %q", view)
	}
	if !strings.Contains(view, liveHeaderStyle.Render("agent")) {
		t.Fatalf("agent name does not use the agent-action color: %q", view)
	}

	m.focus = focusReadingPane
	m.convSelection = 0
	m.updateConv()
	selected := m.conv.View()
	if !strings.Contains(selected, "\x1b[1;93m\x1b[48;5;237muser") || !strings.Contains(selected, "48;5;237") {
		t.Fatalf("selected user turn did not retain its actor color and selection background: %q", selected)
	}
}

func TestCtrlCStopsTheActiveDispatch(t *testing.T) {
	sup := &fakeSupervisor{busyID: "item-1"}
	m := newModel(nil, nil, sup)
	m.items = []models.Item{{ID: "item-1", Status: models.StatusAgentAcknowledged}}
	m.selected = 0

	if _, cmd := m.handleNavKey(tea.KeyMsg{Type: tea.KeyCtrlC}); cmd != nil {
		t.Fatal("interrupt key unexpectedly returned a command")
	}
	if sup.interrupts != 1 {
		t.Fatalf("interrupt calls = %d, want 1", sup.interrupts)
	}
}

func TestCtrlCDoesNotInterruptOtherItems(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pane     int
		selected int
		threads  bool
	}{
		{"other item", 0, 1, false},
		{"no selection", 0, -1, false},
		{"instructions", 1, 0, false},
		{"brief", 2, 0, false},
		{"review", reviewProjectPane, 0, false},
		{"review threads", reviewProjectPane, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sup := &fakeSupervisor{busyID: "running"}
			m := newModel(nil, nil, sup)
			m.items = []models.Item{{ID: "running"}, {ID: "idle"}}
			m.selected, m.projectPane = tc.selected, tc.pane
			m.reviewThreadsMode = tc.threads
			for range 3 {
				var next tea.Model
				var cmd tea.Cmd
				if tc.threads {
					next, cmd = m.handleReviewThreadsKey(tea.KeyMsg{Type: tea.KeyCtrlC})
				} else {
					next, cmd = m.handleNavKey(tea.KeyMsg{Type: tea.KeyCtrlC})
				}
				m = next.(model)
				if cmd != nil || m.mode != modeNav {
					t.Fatal("Ctrl+C quit or opened a modal while another item was running")
				}
			}
			if sup.interrupts != 0 {
				t.Fatalf("interrupted unrelated turn %d times", sup.interrupts)
			}
		})
	}
}

func TestCtrlCQuitsWhenIdle(t *testing.T) {
	m := newModel(nil, nil, &fakeSupervisor{})
	_, cmd := m.handleNavKey(tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd == nil {
		t.Fatal("idle Ctrl+C did not quit")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("idle Ctrl+C returned something other than quit")
	}
}

func TestEscDoesNotStopTheActiveDispatch(t *testing.T) {
	sup := &fakeSupervisor{busyID: "item-1"}
	m := newModel(nil, nil, sup)
	m.items = []models.Item{{ID: "item-1", Status: models.StatusAgentAcknowledged}}
	m.selected = 0

	if _, cmd := m.handleNavKey(tea.KeyMsg{Type: tea.KeyEsc}); cmd != nil {
		t.Fatal("Esc unexpectedly returned a command")
	}
	if sup.interrupts != 0 {
		t.Fatalf("Esc interrupt calls = %d, want 0", sup.interrupts)
	}
}

func TestChannelViewExcludesOtherChannels(t *testing.T) {
	v := channelView(models.ChannelInbox)
	if v.includes(item(models.Channel("other"), models.StatusActive, t0), true) {
		t.Error("an item from another channel appeared in the inbox view")
	}
}

func TestBacklogIsHiddenUnlessRevealed(t *testing.T) {
	v := channelView(models.ChannelInbox)
	backlog := item(models.ChannelInbox, models.StatusBacklog, t0)

	if v.includes(backlog, false) {
		t.Error("backlog item shown with the toggle off")
	}
	if !v.includes(backlog, true) {
		// Without this the only route back to a parked item is the CLI.
		t.Error("backlog item still hidden with the toggle on")
	}
}

func TestBacklogToggleDoesNotAffectLiveStatuses(t *testing.T) {
	v := channelView(models.ChannelInbox)
	for _, st := range []models.Status{
		models.StatusActive, models.StatusPendingUser,
		models.StatusPendingAgent, models.StatusAgentAcknowledged,
	} {
		if !v.includes(item(models.ChannelInbox, st, t0), false) {
			t.Errorf("%q hidden when only backlog should be", st)
		}
	}
}

func TestArchiveViewTakesTerminalItemsFromInbox(t *testing.T) {
	if !archiveView.includes(item(models.ChannelInbox, models.StatusArchived, t0), false) {
		t.Error("archived inbox item missing from the archive")
	}
	if archiveView.includes(item(models.ChannelInbox, models.StatusActive, t0), true) {
		t.Error("live inbox item leaked into the archive")
	}
}

func TestSortOrdersByWhoOwesTheNextMove(t *testing.T) {
	all := []models.Item{
		item(models.ChannelInbox, models.StatusBacklog, t0),
		item(models.ChannelInbox, models.StatusPendingUser, t0),
		item(models.ChannelInbox, models.StatusAgentAcknowledged, t0),
		item(models.ChannelInbox, models.StatusActive, t0),
		item(models.ChannelInbox, models.StatusPendingAgent, t0),
	}
	sortForDisplay(all)

	want := []models.Status{
		models.StatusAgentAcknowledged, // running now
		models.StatusPendingAgent,      // queued for the agent
		models.StatusPendingUser,       // waiting on you
		models.StatusActive,
		models.StatusBacklog,
	}
	for i, w := range want {
		if all[i].Status != w {
			t.Errorf("position %d: got %q want %q", i, all[i].Status, w)
		}
	}
}

func TestSortPutsRecentActivityFirstWithinAStatus(t *testing.T) {
	old := item(models.ChannelInbox, models.StatusPendingUser, t0)
	mid := item(models.ChannelInbox, models.StatusPendingUser, t0, t0.Add(time.Hour))
	recent := item(models.ChannelInbox, models.StatusPendingUser, t0, t0.Add(2*time.Hour))

	all := []models.Item{old, recent, mid}
	sortForDisplay(all)

	if !lastActivity(all[0]).Equal(t0.Add(2 * time.Hour)) {
		t.Errorf("most recent item is not first: %v", lastActivity(all[0]))
	}
	if !lastActivity(all[2]).Equal(t0) {
		t.Errorf("least recent item is not last: %v", lastActivity(all[2]))
	}
}

func TestLastActivityUsesTheNewestTurn(t *testing.T) {
	// The body is the opening statement, so a turnless item is as old as it is.
	if got := lastActivity(item(models.ChannelInbox, models.StatusActive, t0)); !got.Equal(t0) {
		t.Errorf("turnless item: got %v want %v", got, t0)
	}
	withTurns := item(models.ChannelInbox, models.StatusActive, t0, t0.Add(time.Hour), t0.Add(3*time.Hour))
	if got := lastActivity(withTurns); !got.Equal(t0.Add(3 * time.Hour)) {
		t.Errorf("got %v, want the last turn's timestamp", got)
	}
}

func TestUnknownStatusSortsLast(t *testing.T) {
	// An item written by a newer CLI must not silently claim the top row.
	all := []models.Item{
		item(models.ChannelInbox, models.Status("from-the-future"), t0),
		item(models.ChannelInbox, models.StatusBacklog, t0),
	}
	sortForDisplay(all)
	if all[0].Status != models.StatusBacklog {
		t.Errorf("unknown status outranked backlog: %q first", all[0].Status)
	}
}

func TestPrepareFiltersAndSortsTogether(t *testing.T) {
	all := []models.Item{
		item(models.Channel("other"), models.StatusActive, t0),                         // wrong channel
		item(models.ChannelInbox, models.StatusArchived, t0),                           // terminal
		item(models.ChannelInbox, models.StatusBacklog, t0),                            // hidden
		item(models.ChannelInbox, models.StatusPendingUser, t0),                        // keep
		item(models.ChannelInbox, models.StatusPendingAgent, t0, t0.Add(-9*time.Hour)), // keep, outranks
	}
	got, hidden := channelView(models.ChannelInbox).prepare(all, false)

	if len(got) != 2 {
		t.Fatalf("got %d items, want 2: %+v", len(got), got)
	}
	// Rank beats recency: the older pending-agent item still comes first.
	if got[0].Status != models.StatusPendingAgent || got[1].Status != models.StatusPendingUser {
		t.Errorf("got %q then %q", got[0].Status, got[1].Status)
	}
	// Only the backlog item was suppressed — the wrong-channel and terminal
	// items are not this view's to report.
	if hidden != 1 {
		t.Errorf("hidden = %d, want 1", hidden)
	}
}

func TestPrepareCountsOnlyBacklogAsHidden(t *testing.T) {
	all := []models.Item{
		item(models.Channel("other"), models.StatusBacklog, t0), // other channel
		item(models.ChannelInbox, models.StatusArchived, t0),    // terminal
		item(models.ChannelInbox, models.StatusBacklog, t0),     // the only one
	}
	if _, hidden := channelView(models.ChannelInbox).prepare(all, false); hidden != 1 {
		t.Errorf("hidden = %d, want 1", hidden)
	}
	if _, hidden := channelView(models.ChannelInbox).prepare(all, true); hidden != 0 {
		t.Errorf("hidden = %d with the toggle on, want 0", hidden)
	}
}

func TestInitialBacklogShownOnlyWhenInboxLeavesListSpace(t *testing.T) {
	m := model{width: 80, height: 10} // six list rows after chrome
	all := []models.Item{
		item(models.ChannelInbox, models.StatusActive, t0),
		item(models.ChannelInbox, models.StatusBacklog, t0),
	}
	if !m.shouldShowBacklogInitially(all) {
		t.Error("short inbox should show backlog on startup")
	}

	all = append(all, item(models.ChannelInbox, models.StatusBacklog, t0))
	if m.shouldShowBacklogInitially(all) {
		t.Error("inbox that fills the list should hide backlog on startup")
	}
}

func TestInitialBacklogVisibilityUsesRenderedRowHeights(t *testing.T) {
	m := model{width: 80, height: 9} // five list rows after chrome
	all := []models.Item{
		item(models.ChannelInbox, models.StatusActive, t0),
		item(models.ChannelInbox, models.StatusBacklog, t0),
	}
	all[1].Title = strings.Repeat("backlog ", 20)
	if m.shouldShowBacklogInitially(all) {
		t.Error("wrapped titles that fill the list should hide backlog")
	}
}

func TestFirstInboxLoadAppliesAutomaticBacklogVisibility(t *testing.T) {
	m := model{view: channelView(models.ChannelInbox), width: 80, height: 10}
	all := []models.Item{
		item(models.ChannelInbox, models.StatusActive, t0),
		item(models.ChannelInbox, models.StatusBacklog, t0),
	}
	out, _ := m.Update(itemsLoadedMsg{allItems: all, view: m.view})
	got := out.(model)
	if !got.backlogVisibilityInitialized || !got.showBacklog {
		t.Error("first short inbox load should enable backlog visibility")
	}
	if len(got.items) != len(all) {
		t.Errorf("shown items = %d, want %d", len(got.items), len(all))
	}
}

func TestFirstInboxLoadShowsBacklogWhenNoLiveItemsRemain(t *testing.T) {
	m := model{view: channelView(models.ChannelInbox), width: 80, height: 6}
	all := []models.Item{
		{ID: "backlog-a", Channel: models.ChannelInbox, Status: models.StatusBacklog, Created: t0, Title: "Backlog A"},
		{ID: "backlog-b", Channel: models.ChannelInbox, Status: models.StatusBacklog, Created: t0.Add(time.Minute), Title: "Backlog B"},
		{ID: "backlog-c", Channel: models.ChannelInbox, Status: models.StatusBacklog, Created: t0.Add(2 * time.Minute), Title: "Backlog C"},
	}

	out, _ := m.Update(itemsLoadedMsg{allItems: all, view: m.view})
	got := out.(model)
	if !got.backlogVisibilityInitialized || !got.showBacklog {
		t.Error("an inbox with no live items should reveal backlog on startup")
	}
	if len(got.items) != len(all) || got.hiddenBacklog != 0 {
		t.Errorf("shown items=%d hidden backlog=%d, want all %d rows", len(got.items), got.hiddenBacklog, len(all))
	}
}

func TestItemsLoadDoesNotUndoNewerBacklogToggle(t *testing.T) {
	backlog := item(models.ChannelInbox, models.StatusBacklog, t0)
	m := model{
		view:                         channelView(models.ChannelInbox),
		width:                        80,
		height:                       10,
		showBacklog:                  true,
		backlogVisibilityInitialized: true,
		items:                        []models.Item{backlog},
	}

	// This response was started before b enabled backlog. It must not hide the
	// row after the model has moved on to the newer visibility choice.
	out, _ := m.Update(itemsLoadedMsg{
		items:         nil,
		hiddenBacklog: 1,
		view:          m.view,
		showBacklog:   false,
	})
	got := out.(model)
	if !got.showBacklog || len(got.items) != 1 || got.items[0].Status != models.StatusBacklog {
		t.Errorf("stale load replaced current backlog view: %+v", got)
	}
}

func TestHiddenBacklogLabel(t *testing.T) {
	if got := hiddenBacklogLabel(0); got != "" {
		t.Errorf("zero should render nothing, got %q", got)
	}
	if got := hiddenBacklogLabel(1); got != "1 backlog item (b)" {
		t.Errorf("singular: got %q", got)
	}
	if got := hiddenBacklogLabel(3); got != "3 backlog items (b)" {
		t.Errorf("plural: got %q", got)
	}
}

func TestPrepareLeavesTheInputAlone(t *testing.T) {
	// prepare runs on the store's slice; sorting it in place would reorder the
	// caller's data as a side effect.
	all := []models.Item{
		item(models.ChannelInbox, models.StatusBacklog, t0),
		item(models.ChannelInbox, models.StatusPendingAgent, t0),
	}
	channelView(models.ChannelInbox).prepare(all, true) //nolint:errcheck

	if all[0].Status != models.StatusBacklog {
		t.Errorf("input was reordered: %q first", all[0].Status)
	}
}

func TestViewLabels(t *testing.T) {
	for _, tc := range []struct {
		view listView
		want string
	}{
		{channelView(models.ChannelInbox), "Inbox"},
		{archiveView, "Archive"},
	} {
		if got := tc.view.label(); got != tc.want {
			t.Errorf("got %q want %q", got, tc.want)
		}
	}
}

func TestHiddenBacklogLabelFitsTheNarrowestList(t *testing.T) {
	// The list column bottoms out at listMinContentWidth. A label wider than
	// that gets wrapped by lipgloss mid-phrase, which reads as a typo.
	for _, n := range []int{1, 2, 9, 10, 99, 100, 999} {
		if got := hiddenBacklogLabel(n); len([]rune(got)) > listMinContentWidth {
			t.Errorf("n=%d: %q is %d wide, max %d", n, got, len([]rune(got)), listMinContentWidth)
		}
	}
}

func TestHiddenBacklogRowFillsTheColumn(t *testing.T) {
	label := hiddenBacklogLabel(3)
	for _, w := range []int{25, 28, 34, 46, 60} {
		got := hiddenBacklogRow(label, w)
		if n := len([]rune(got)); n != w {
			t.Errorf("width %d: row is %d wide: %q", w, n, got)
		}
		if !strings.Contains(got, label) {
			t.Errorf("width %d: label missing from %q", w, got)
		}
	}
}

func TestHiddenBacklogRowCentresTheLabel(t *testing.T) {
	got := hiddenBacklogRow("abc", 13)
	// 13 - 3 - 2 spaces = 8 rule characters, split evenly.
	if got != "──── abc ────" {
		t.Errorf("got %q", got)
	}
}

func TestHiddenBacklogRowDropsRulesWhenTooNarrow(t *testing.T) {
	// A single dash on one side reads as damage rather than decoration, and
	// the label is the half that carries meaning.
	label := hiddenBacklogLabel(3)
	for _, w := range []int{0, 1, listMinContentWidth} {
		if got := hiddenBacklogRow(label, w); got != label {
			t.Errorf("width %d: got %q, want the bare label", w, got)
		}
	}
}

func TestHiddenBacklogRowIsEmptyWithoutALabel(t *testing.T) {
	if got := hiddenBacklogRow("", 40); got != "" {
		t.Errorf("got %q, want empty", got)
	}
}

func TestWindowListRowsFitsWithoutScrolling(t *testing.T) {
	rows := []string{"a", "b", "c"}
	got, offset, total := windowListRows(rows, 0, 1, 10)
	if len(got) != 3 {
		t.Errorf("got %d rows, want all 3: %v", len(got), got)
	}
	if offset != 0 || total != 3 {
		t.Errorf("got offset=%d total=%d, want 0, 3", offset, total)
	}
}

func TestWindowListRowsFallsForwardIfGivenStartDoesNotFitSelection(t *testing.T) {
	// The defensive fallback: start=0 does not actually fit selecting the
	// last row in a 4-line budget, so windowListRows must still push forward
	// far enough to show it rather than clip it. In normal operation the
	// caller (ensureListOffsetVisible) is what keeps start honest; this
	// covers the case where it isn't.
	rows := []string{"a\nA", "b\nB", "c\nC", "d\nD", "e\nE"}
	got, offset, total := windowListRows(rows, 0, 4, 4)
	want := []string{"d\nD", "e\nE"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if offset != 6 || total != 10 {
		t.Errorf("got offset=%d total=%d, want 6, 10", offset, total)
	}
}

func TestWindowListRowsKeepsAGivenStartThatStillFitsSelection(t *testing.T) {
	// This is the behavior the earlier from-scratch search got wrong: a
	// start that already shows the selection must not move just because a
	// tighter-fitting start also exists.
	rows := []string{"a\nA", "b\nB", "c\nC", "d\nD", "e\nE"}
	got, offset, total := windowListRows(rows, 2, 3, 4)
	want := []string{"c\nC", "d\nD"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if offset != 4 || total != 10 {
		t.Errorf("got offset=%d total=%d, want 4, 10", offset, total)
	}
}

func TestWindowListRowsClampsStartDownWhenSelectionMovesAboveIt(t *testing.T) {
	rows := []string{"a\nA", "b\nB", "c\nC", "d\nD", "e\nE"}
	got, offset, total := windowListRows(rows, 3, 1, 4)
	want := []string{"b\nB", "c\nC"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if offset != 2 || total != 10 {
		t.Errorf("got offset=%d total=%d, want 2, 10", offset, total)
	}
}

func TestWindowListRowsIsANoopWithoutABudget(t *testing.T) {
	rows := []string{"a", "b"}
	got, offset, total := windowListRows(rows, 0, 0, 0)
	if !reflect.DeepEqual(got, rows) {
		t.Errorf("got %v, want the unfiltered rows", got)
	}
	if offset != 0 || total != 2 {
		t.Errorf("got offset=%d total=%d, want 0, 2", offset, total)
	}
}

func TestEnsureListOffsetVisibleHoldsStillWhileSelectionStaysInWindow(t *testing.T) {
	var items []models.Item
	for i := 0; i < 20; i++ {
		items = append(items, mkItem(fmt.Sprintf("I%02d", i), models.StatusPendingUser))
	}
	// height=10 → mainH=8 → availH=6, and each short-titled row is 2 lines,
	// so 3 rows are visible per page.
	m := model{items: items, width: 100, height: 10}

	m.selected = 10
	m.listOffset = m.ensureListOffsetVisible()
	scrolledOffset := m.listOffset
	if scrolledOffset == 0 {
		t.Fatalf("selecting row 10 should have scrolled the window, offset=%d", scrolledOffset)
	}

	// Moving up by one row, while the selection is still inside the visible
	// window, must leave the window exactly where it was.
	m.selected = 9
	m.listOffset = m.ensureListOffsetVisible()
	if m.listOffset != scrolledOffset {
		t.Errorf("offset moved from %d to %d on an in-window up-arrow", scrolledOffset, m.listOffset)
	}
}

func TestEnsureListOffsetVisibleScrollsUpByOneAtTheTopEdge(t *testing.T) {
	var items []models.Item
	for i := 0; i < 20; i++ {
		items = append(items, mkItem(fmt.Sprintf("I%02d", i), models.StatusPendingUser))
	}
	m := model{items: items, width: 100, height: 10}
	m.selected = 10
	m.listOffset = m.ensureListOffsetVisible() // scroll down first

	before := m.listOffset
	m.selected = before - 1 // one row above the current window
	m.listOffset = m.ensureListOffsetVisible()
	if m.listOffset != before-1 {
		t.Errorf("got offset=%d, want %d (window scrolls up by exactly the one row needed)", m.listOffset, before-1)
	}
}

func TestTitleInputFitsTheDraftRow(t *testing.T) {
	// textinput renders Width+1 columns (a cell for the cursor past the end of
	// the text) and the draft row prefixes two more. Budgeting for only the
	// prefix overflowed the row by one column, which made lipgloss wrap every
	// draft row and the trailing cell flicker as the cursor blinked.
	const prefix = "› "
	for _, termW := range []int{80, 100, 120, 160} {
		m := model{width: termW}
		colW := m.listWidth() - 2

		ti := textinput.New()
		ti.Prompt = ""
		ti.Width = m.titleWidth()
		ti.Focus()

		for _, valueLen := range []int{0, 1, colW, colW * 3} {
			ti.SetValue(strings.Repeat("x", valueLen))
			ti.CursorEnd()
			if got := lipgloss.Width(prefix + ti.View()); got > colW {
				t.Errorf("term=%d len=%d: draft row is %d wide, column is %d",
					termW, valueLen, got, colW)
			}
		}
	}
}

func TestRenderDraftTitlePaintsTrailingCells(t *testing.T) {
	style := lipgloss.NewStyle().Background(selectedBg).Bold(true)
	// Simulate textinput's visible cursor, including the reset it emits after
	// the cursor cell. The fill must appear after that reset, not inside a
	// parent style that the reset can cancel.
	title := "draft\x1b[0m"
	got := renderDraftTitle(style, 20, title)
	if width := lipgloss.Width(got); width != 20 {
		t.Fatalf("draft title width = %d, want 20", width)
	}
	if want := title + strings.Repeat(" ", 13); got != "› "+want {
		t.Errorf("trailing fill did not follow the cursor reset: got %q, want %q", got, "› "+want)
	}
}

func TestRenderStyledANSIPreservesStyleAfterReset(t *testing.T) {
	style := lipgloss.NewStyle().Background(selectedBg).Bold(true)
	got := renderStyledANSI(style, "before\x1b[0mafter")
	if want := "before\x1b[0mafter"; got != want {
		t.Errorf("renderStyledANSI() = %q, want %q", got, want)
	}
}

// blankFrame stands in for a composed application frame: uniform rows, so any
// row the box did not touch is recognisable by its filler.
func blankFrame(width, height int, filler string) string {
	rows := make([]string, height)
	for i := range rows {
		rows[i] = strings.Repeat(filler, width)
	}
	return strings.Join(rows, "\n")
}

func TestQuitConfirmationIsCenteredOnTheWholeFrame(t *testing.T) {
	// Centred on the screen, not on the reading pane: the pane is offset by the
	// item list, so centring inside it lands visibly left of centre.
	const width, height = 100, 30
	box := lipgloss.NewStyle().Border(lipgloss.ThickBorder()).Render("stop?")
	boxW, boxH := lipgloss.Width(box), lipgloss.Height(box)

	out := overlayCentered(blankFrame(width, height, "·"), box, width)

	rows := strings.Split(out, "\n")
	if len(rows) != height {
		t.Fatalf("overlay changed the frame height: %d, want %d", len(rows), height)
	}
	var first, last = -1, -1
	for i, row := range rows {
		if strings.Contains(row, "┏") || strings.Contains(row, "┃") || strings.Contains(row, "┗") {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 {
		t.Fatal("box was not drawn")
	}
	if above, below := first, height-1-last; above-below > 1 || below-above > 1 {
		t.Errorf("not vertically centred: %d rows above, %d below", above, below)
	}
	// The filler either side of the box says where it sits horizontally. Count
	// columns rather than bytes: the filler and the border are both multi-byte.
	left := 0
	for _, r := range ansi.Strip(rows[first]) {
		if r == '┏' {
			break
		}
		left++
	}
	right := width - left - boxW
	if left-right > 1 || right-left > 1 {
		t.Errorf("not horizontally centred: %d columns left, %d right", left, right)
	}
	if boxH != last-first+1 {
		t.Errorf("box occupies %d rows, want %d", last-first+1, boxH)
	}
}

func TestQuitConfirmationLeavesTheFrameAroundItIntact(t *testing.T) {
	// A modal that blanked full-width bands through the list and the borders
	// would read as a rendering fault rather than as a box on top.
	const width, height = 100, 30
	box := lipgloss.NewStyle().Border(lipgloss.ThickBorder()).Render("stop?")

	out := overlayCentered(blankFrame(width, height, "·"), box, width)

	for i, row := range strings.Split(out, "\n") {
		if w := lipgloss.Width(row); w != width {
			t.Fatalf("row %d is %d columns wide, want %d", i, w, width)
		}
		if !strings.HasPrefix(row, "·") || !strings.HasSuffix(row, "·") {
			t.Errorf("row %d lost the frame beside the box: %q", i, row)
		}
	}
}

func TestQuitConfirmationShrinksRatherThanWrapping(t *testing.T) {
	// A frame wider than the screen wraps, and a wrapped border reads as broken.
	m := newModel(nil, nil, nil)
	m.width = 30

	if w := lipgloss.Width(m.quitConfirmBox()); w > m.width {
		t.Errorf("box is %d columns wide on a %d-column screen", w, m.width)
	}
}

func TestQuitConfirmationTakesOnlyY(t *testing.T) {
	// The key that lands here was pressed to leave, not to answer a question,
	// so anything but an explicit yes has to mean "stay".
	m := newModel(nil, nil, nil)
	m.mode = modeQuit

	if _, cmd := m.handleQuitKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}}); cmd == nil {
		t.Error("y did not quit")
	}
	next, cmd := m.handleQuitKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	if cmd != nil {
		t.Error("an unrelated key quit")
	}
	if next.(model).mode != modeNav {
		t.Error("an unrelated key left the confirmation up")
	}
}

func TestQuitWithoutASupervisorDoesNotAskFirst(t *testing.T) {
	// No supervisor means no turn to lose; q must still just quit.
	m := newModel(nil, nil, nil)
	next, cmd := m.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if cmd == nil {
		t.Error("q did not quit")
	}
	if next.(model).mode != modeNav {
		t.Error("q opened a confirmation with no dispatch running")
	}
}

func TestNewModelUsesALegibleDraftPlaceholder(t *testing.T) {
	m := newModel(nil, nil, nil)
	if got := m.title.Placeholder; got != "new item title…" {
		t.Errorf("draft placeholder = %q", got)
	}
	// The textinput default is ANSI colour 240, which is too close to the
	// selected-row background (237). The configured style uses the legible
	// metadata grey instead.
	if got := m.title.PlaceholderStyle.GetForeground(); got != dimFg {
		t.Errorf("placeholder foreground = %v, want %v", got, dimFg)
	}
	if m.input.KeyMap.Paste.Enabled() || m.title.KeyMap.Paste.Enabled() {
		t.Error("host clipboard shortcut must be disabled; terminal bracketed paste is supported instead")
	}
}

func TestFooterUsesFourViewKeyRange(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.width = 200
	got := m.renderFooter()
	if !strings.Contains(got, "1-4 view") {
		t.Errorf("footer does not advertise the four-view key range: %q", got)
	}
	if strings.Contains(got, "1-3 view") {
		t.Errorf("footer still advertises only three views: %q", got)
	}
	if !strings.Contains(got, "? help") {
		t.Errorf("full navigation footer does not advertise shortcut help: %q", got)
	}
	m.width = 32
	got = m.renderFooter()
	if plain := ansi.Strip(got); !strings.Contains(plain, "? help") {
		t.Errorf("narrow footer dropped the help hint: %q", plain)
	}
	if lipgloss.Width(got) != m.width {
		t.Errorf("narrow footer width = %d, want %d", lipgloss.Width(got), m.width)
	}
}

func TestProjectContextUsesTheThirdViewKey(t *testing.T) {
	st, err := store.NewStore(filepath.Join(t.TempDir(), ".ostraka"))
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(st, nil, nil)
	m.conv.Width = 80

	next, _ := m.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'3'}})
	got := next.(model)
	if got.projectPane != 1 {
		t.Fatalf("key 3 opened project pane %d, want 1", got.projectPane)
	}

	next, _ = got.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'3'}})
	if next.(model).projectPane != 1 {
		t.Error("key 3 left the project context while it was selected")
	}

	next, _ = got.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'5'}})
	if next.(model).projectPane != 1 {
		t.Error("removed key 5 still changed the project context")
	}

	next, cmd := got.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'4'}})
	if next.(model).projectPane != reviewProjectPane || cmd == nil {
		t.Error("key 4 did not open Review changes from Project Context")
	}
}

func TestProjectContextHasOneActiveTab(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.width = 120
	m.view = archiveView
	m.projectPane = 2

	header := ansi.Strip(m.renderHeader())
	if got := strings.Count(header, "["); got != 1 {
		t.Fatalf("project context header has %d active tabs, want 1: %q", got, header)
	}
	if !strings.Contains(header, "[Project Context]") {
		t.Fatalf("project context was not the active tab: %q", header)
	}
}

func TestProjectBriefContextListsCurrentAndPreviousVersions(t *testing.T) {
	st, err := store.NewStore(filepath.Join(t.TempDir(), ".ostraka"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceProjectBrief("first brief"); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceProjectBrief("current brief"); err != nil {
		t.Fatal(err)
	}

	m := newModel(st, nil, nil)
	m.projectPane = 2
	m.conv.Width = 80
	m.conv.Height = 20
	m.showProjectContext()
	if len(m.projectEntries) != 2 {
		t.Fatalf("project entries = %d, want current plus one previous version", len(m.projectEntries))
	}
	if m.projectEntries[0].content != "current brief" || !m.projectEntries[0].editable {
		t.Fatalf("current entry = %+v", m.projectEntries[0])
	}
	if m.projectEntries[1].content != "first brief" || m.projectEntries[1].editable {
		t.Fatalf("history entry = %+v", m.projectEntries[1])
	}

	next, _ := m.handleNavKey(tea.KeyMsg{Type: tea.KeyDown})
	got := next.(model)
	if got.selected != 1 || !strings.Contains(got.conv.View(), "first brief") {
		t.Fatalf("selecting history did not show it: selected=%d view=%q", got.selected, got.conv.View())
	}
}

func TestProjectBriefHistoryIsReadOnly(t *testing.T) {
	st, err := store.NewStore(filepath.Join(t.TempDir(), ".ostraka"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceProjectBrief("first brief"); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceProjectBrief("current brief"); err != nil {
		t.Fatal(err)
	}

	m := newModel(st, nil, nil)
	m.projectPane = 2
	m.showProjectContext()
	m.selected = 1
	next, cmd := m.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'e'}})
	got := next.(model)
	if got.mode != modeNav || cmd != nil {
		t.Fatalf("history entry opened editor: mode=%v cmd=%v", got.mode, cmd)
	}
}

func TestProjectDocumentEditorFillsPaneAndTogglesMarkdownPreview(t *testing.T) {
	st, err := store.NewStore(filepath.Join(t.TempDir(), ".ostraka"))
	if err != nil {
		t.Fatal(err)
	}
	const document = "# Notes\n\n**bold phrase** and more content."
	if err := st.ReplaceProjectInstructions(document); err != nil {
		t.Fatal(err)
	}

	m := newModel(st, nil, nil)
	m.width, m.height = 100, 24
	m.projectPane = 1
	m.showProjectContext()
	m = m.recalcLayout()

	next, _ := m.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'e'}})
	m = next.(model)
	if !m.editingProject || m.projectPreview {
		t.Fatalf("editor state = editing %v, preview %v", m.editingProject, m.projectPreview)
	}
	if m.input.Height() != m.height-4 {
		t.Fatalf("full-pane editor height = %d, want %d", m.input.Height(), m.height-4)
	}
	editorView := m.View()
	if got := lipgloss.Height(editorView); got != m.height {
		t.Fatalf("editor frame height = %d, want %d", got, m.height)
	}
	if plain := ansi.Strip(editorView); !strings.Contains(plain, "**bold phrase**") || strings.Contains(plain, "User-owned project instructions") {
		t.Fatalf("editor did not replace the reading pane: %q", plain)
	}

	const cursor = 12
	setTextareaCursorOffset(&m.input, cursor)
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlO})
	m = next.(model)
	if !m.projectPreview || m.composerSlotVisible() {
		t.Fatalf("preview state = preview %v, composer visible %v", m.projectPreview, m.composerSlotVisible())
	}
	if got := textareaCursorOffset(m.input); got != cursor {
		t.Fatalf("cursor offset after preview toggle = %d, want %d", got, cursor)
	}
	preview := ansi.Strip(m.conv.View())
	if !strings.Contains(preview, "bold phrase") || strings.Contains(preview, "**bold phrase**") {
		t.Fatalf("preview did not render the current Markdown: %q", preview)
	}
	if got := lipgloss.Height(m.View()); got != m.height {
		t.Fatalf("preview frame height = %d, want %d", got, m.height)
	}

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlO})
	m = next.(model)
	if m.projectPreview || !m.input.Focused() {
		t.Fatalf("editor was not restored: preview=%v focused=%v", m.projectPreview, m.input.Focused())
	}
	if got := textareaCursorOffset(m.input); got != cursor {
		t.Fatalf("cursor offset after restoring editor = %d, want %d", got, cursor)
	}
}

func TestProjectDocumentVimEditing(t *testing.T) {
	for _, document := range []struct {
		name  string
		pane  int
		write func(*store.Store, string) error
		read  func(*store.Store) (string, error)
	}{
		{"instructions", 1, (*store.Store).ReplaceProjectInstructions, (*store.Store).ProjectInstructions},
		{"brief", 2, (*store.Store).ReplaceProjectBrief, (*store.Store).ProjectBrief},
	} {
		t.Run(document.name, func(t *testing.T) {
			st, err := store.NewStore(filepath.Join(t.TempDir(), ".ostraka"))
			if err != nil {
				t.Fatal(err)
			}
			const original = "first\nsecond"
			if err := document.write(st, original); err != nil {
				t.Fatal(err)
			}
			m := newModel(st, nil, nil)
			m.width, m.height = 80, 24
			m.projectPane = document.pane
			m.showProjectContext()
			press := func(msg tea.KeyMsg) {
				next, _ := m.Update(msg)
				m = next.(model)
			}
			edit := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'e'}}
			esc := tea.KeyMsg{Type: tea.KeyEsc}
			preview := tea.KeyMsg{Type: tea.KeyCtrlO}
			press(edit)
			press(tea.KeyMsg{Type: tea.KeyEnter})
			if m.input.Height() != m.height-4 {
				t.Fatalf("typing changed the full-pane height to %d", m.input.Height())
			}
			press(esc)
			if !m.editingProject || !m.vim.normal || !strings.Contains(m.renderFooter(), "NORMAL") {
				t.Fatal("Escape did not switch the active project editor to Normal mode")
			}
			m = vimTestKeys(m, "g", "g", "V")
			press(esc)
			if !m.editingProject || !m.vim.normal || m.vim.visual {
				t.Fatal("Escape did not clear the visual selection in place")
			}
			m = vimTestKeys(m, "d", "d")
			if got := strings.TrimSpace(m.input.Value()); got != "second" {
				t.Fatalf("dd left %q, want second", got)
			}
			press(preview)
			press(preview)
			if m.projectPreview || !m.vim.normal {
				t.Fatal("closing preview did not restore Normal mode")
			}
			press(esc)
			if m.editingProject || m.mode != modeNav {
				t.Fatal("Escape in Normal mode did not close the editor")
			}
			press(edit)
			if !m.editingProject || m.vim.normal || strings.TrimSpace(m.input.Value()) != original {
				t.Fatal("reopening did not start in Insert mode with the saved document")
			}
			press(esc)
			m = vimTestKeys(m, "g", "g", "d", "d")
			press(tea.KeyMsg{Type: tea.KeyCtrlS})
			if got, err := document.read(st); err != nil || strings.TrimSpace(got) != "second" {
				t.Fatalf("saved document = %q, err = %v", got, err)
			}
		})
	}
}

func TestProjectContextIgnoresQueuedItemReloads(t *testing.T) {
	m := model{
		view:        channelView(models.ChannelInbox),
		projectPane: 1,
		convItemID:  "project-instructions",
	}

	out, _ := m.Update(itemsLoadedMsg{
		items:       []models.Item{mkItem("item-1", models.StatusAgentAcknowledged)},
		view:        m.view,
		showBacklog: false,
	})
	got := out.(model)
	if got.projectPane != 1 {
		t.Fatalf("project pane = %d, want 1", got.projectPane)
	}
	if len(got.items) != 0 {
		t.Fatalf("queued item reload populated %d items while project context was open", len(got.items))
	}
	if got.convItemID != "project-instructions" {
		t.Fatalf("queued item reload replaced project content with %q", got.convItemID)
	}
}

func TestProjectContextWatcherOnlyRearms(t *testing.T) {
	watchCh := make(chan watchEventMsg, 1)
	watchCh <- watchEventMsg{}
	m := model{
		view:        channelView(models.ChannelInbox),
		projectPane: 2,
		watchCh:     watchCh,
	}

	_, cmd := m.Update(watchEventMsg{})
	if cmd == nil {
		t.Fatal("project context watcher was not re-armed")
	}
	if msg := cmd(); msg != (watchEventMsg{}) {
		t.Fatalf("watcher command returned %T, want watchEventMsg", msg)
	}
}

func TestPageKeysScrollConversationByHalfAPane(t *testing.T) {
	keyDown := tea.KeyMsg{Type: tea.KeyPgDown}
	keyUp := tea.KeyMsg{Type: tea.KeyPgUp}

	tests := []struct {
		name string
		page func(model, tea.KeyMsg) (model, tea.Cmd)
	}{
		{
			name: "item navigation",
			page: func(m model, key tea.KeyMsg) (model, tea.Cmd) {
				next, cmd := m.handleNavKey(key)
				return next.(model), cmd
			},
		},
		{
			name: "project navigation",
			page: func(m model, key tea.KeyMsg) (model, tea.Cmd) {
				m.projectPane = 1
				next, cmd := m.handleNavKey(key)
				return next.(model), cmd
			},
		},
		{
			name: "turn composer",
			page: func(m model, key tea.KeyMsg) (model, tea.Cmd) {
				m.mode = modeCompose
				next, cmd := m.handleInputKey(key)
				return next.(model), cmd
			},
		},
		{
			name: "normal turn composer",
			page: func(m model, key tea.KeyMsg) (model, tea.Cmd) {
				m.mode = modeCompose
				m.vim.normal = true
				next, cmd := m.handleInputKey(key)
				nm := next.(model)
				if !nm.vim.normal {
					t.Fatal("page key changed editing mode")
				}
				return nm, cmd
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newModel(nil, nil, nil)
			m.conv.Height = 20
			m.conv.SetContent(strings.Repeat("line\n", 100))
			m.conv.SetYOffset(30)

			var cmd tea.Cmd
			m, cmd = tt.page(m, keyDown)
			if got := m.conv.YOffset; got != 31 {
				t.Fatalf("first PgDn frame offset = %d, want 31", got)
			}
			m = finishConversationScroll(m, cmd)
			if got := m.conv.YOffset; got != 40 {
				t.Fatalf("PgDn offset = %d, want 40", got)
			}
			m, cmd = tt.page(m, keyUp)
			m = finishConversationScroll(m, cmd)
			if got := m.conv.YOffset; got != 30 {
				t.Errorf("PgUp offset = %d, want 30", got)
			}
		})
	}
}

func finishConversationScroll(m model, cmd tea.Cmd) model {
	for cmd != nil {
		next, nextCmd := m.Update(cmd())
		m = next.(model)
		cmd = nextCmd
	}
	return m
}

func TestOpposingPageKeySupersedesConversationScrollAnimation(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.conv.Height = 20
	m.conv.SetContent(strings.Repeat("line\n", 100))
	m.conv.SetYOffset(30)

	next, staleCmd := m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	m = next.(model)
	if got := m.conv.YOffset; got != 31 {
		t.Fatalf("first PgDn frame offset = %d, want 31", got)
	}
	next, currentCmd := m.Update(tea.KeyMsg{Type: tea.KeyPgUp})
	m = next.(model)
	if got := m.conv.YOffset; got != 30 {
		t.Fatalf("first reversing PgUp frame offset = %d, want 30", got)
	}

	next, _ = m.Update(staleCmd())
	m = next.(model)
	if got := m.conv.YOffset; got != 30 {
		t.Fatalf("stale PgDn tick changed offset to %d, want 30", got)
	}
	m = finishConversationScroll(m, currentCmd)
	if got := m.conv.YOffset; got != 30 {
		t.Fatalf("reversing PgUp finished at %d, want original offset 30", got)
	}
}

func TestConversationScrollInterpolatesFromElapsedTime(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.conv.Height = 20
	m.conv.SetContent(strings.Repeat("line\n", 100))
	m.conv.SetYOffset(31) // the immediate first frame already moved from 30
	m.conversationScrollGeneration = 1
	startedAt := time.Unix(100, 0)

	next, _ := m.Update(conversationScrollMsg{
		origin: 30, target: 50, startedAt: startedAt,
		now: startedAt.Add(20 * time.Millisecond), duration: 50 * time.Millisecond, generation: 1,
	})
	if got := next.(model).conv.YOffset; got != 38 {
		t.Fatalf("offset after 20ms = %d, want elapsed-time position 38", got)
	}
}

func TestConversationScrollDurationScalesAndCapsWithDistance(t *testing.T) {
	tests := []struct {
		distance int
		want     time.Duration
	}{
		{distance: 1, want: 50 * time.Millisecond},
		{distance: -10, want: 77 * time.Millisecond},
		{distance: 20, want: 107 * time.Millisecond},
		{distance: 100, want: 150 * time.Millisecond},
	}
	for _, tt := range tests {
		if got := conversationScrollDurationFor(tt.distance); got != tt.want {
			t.Errorf("duration for %d lines = %s, want %s", tt.distance, got, tt.want)
		}
	}
}

func TestRepeatedPageKeyAccumulatesFromPendingTarget(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.conv.Height = 20
	m.conv.SetContent(strings.Repeat("line\n", 100))
	m.conv.SetYOffset(30)

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	m = next.(model)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	m = finishConversationScroll(next.(model), cmd)
	if got := m.conv.YOffset; got != 50 {
		t.Fatalf("two PgDn animations finished at %d, want accumulated target 50", got)
	}
}

func TestRepeatedPageKeyAtBoundaryKeepsExistingAnimation(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.conv.Height = 20
	m.conv.SetContent(strings.Repeat("line\n", 100))
	maxOffset := m.conv.TotalLineCount() - m.conv.Height
	m.conv.SetYOffset(maxOffset - 15)

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	m = next.(model)
	next, activeCmd := m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	m = next.(model)
	if m.conversationScrollTarget != maxOffset {
		t.Fatalf("pending target = %d, want bottom %d", m.conversationScrollTarget, maxOffset)
	}
	generation := m.conversationScrollGeneration

	next, replacementCmd := m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	m = next.(model)
	if replacementCmd != nil {
		t.Fatal("repeated PgDn at the pending bottom replaced the animation")
	}
	if m.conversationScrollGeneration != generation {
		t.Fatal("repeated PgDn at the pending bottom restarted the deadline")
	}
	m = finishConversationScroll(m, activeCmd)
	if got := m.conv.YOffset; got != maxOffset {
		t.Fatalf("boundary animation finished at %d, want %d", got, maxOffset)
	}
}

func TestRepeatedBoundaryKeyDoesNotCancelConversationCatchUp(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.conv.Height = 20
	m.conv.SetContent(strings.Repeat("line\n", 100))
	m.conv.SetYOffset(30)
	m.focus = focusReadingPane
	m.convSelectable = []conversationEvent{{kind: conversationTurn}}
	m.convSelection = 0

	cmd := m.animateConversationTo(60)
	next, replacementCmd := m.Update(tea.KeyMsg{Type: tea.KeyDown})
	m = next.(model)
	if replacementCmd != nil {
		t.Fatal("Down at the final selection unexpectedly started another command")
	}
	m = finishConversationScroll(m, cmd)
	if got := m.conv.YOffset; got != 60 {
		t.Fatalf("catch-up stopped at %d after repeated boundary key, want 60", got)
	}
}

func TestSelectionChangeCancelsPriorConversationTarget(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.conv.Height = 20
	m.conv.SetContent(strings.Repeat("line\n", 100))
	m.conv.SetYOffset(30)
	m.focus = focusReadingPane
	m.convSelectable = []conversationEvent{
		{kind: conversationTurn},
		{kind: conversationTurn},
	}
	m.convSelection = 0

	staleCmd := m.animateConversationTo(60)
	staleGeneration := m.conversationScrollGeneration
	m.moveConversationSelection(1)
	if m.conversationScrollGeneration == staleGeneration {
		t.Fatal("selection change did not invalidate the prior scroll")
	}
	if m.conversationScrollActive {
		t.Fatal("selection change with no replacement target left scrolling active")
	}
	next, _ := m.Update(staleCmd())
	if got := next.(model).conv.YOffset; got != m.conv.YOffset {
		t.Fatalf("stale selection tick changed offset from %d to %d", m.conv.YOffset, got)
	}
}

func TestRapidConversationSelectionKeepsSelectionInViewport(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.items = []models.Item{{
		ID: "one", Channel: models.ChannelInbox, Status: models.StatusActive,
		Title: "one",
		Turns: []models.Turn{
			{Actor: models.ActorUser, Timestamp: t0, Content: strings.Repeat("long first turn\n", 20)},
			{Actor: models.ActorAgent, Timestamp: t0.Add(time.Minute), Content: "second turn"},
		},
	}}
	m.selected = 0
	m.conv.Width = 70
	m.conv.Height = 8
	m.convSelection = 0
	m.updateConv()
	m.conv.GotoTop()
	m.conversationSelectionMovedAt = time.Now()

	cmd := m.moveConversationSelection(1)
	if cmd != nil {
		t.Fatal("rapid selection change started an animation")
	}
	if m.convSelectTop < m.conv.YOffset || m.convSelectBottom > m.conv.YOffset+m.conv.Height {
		t.Fatalf(
			"selected entry [%d,%d) is outside viewport [%d,%d)",
			m.convSelectTop, m.convSelectBottom, m.conv.YOffset, m.conv.YOffset+m.conv.Height,
		)
	}
}

func TestPageKeyStillScrollsAOneLineConversationPane(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.conv.Height = 1
	m.conv.SetContent("one\ntwo\nthree")

	next, _ := m.handleNavKey(tea.KeyMsg{Type: tea.KeyPgDown})
	if got := next.(model).conv.YOffset; got != 1 {
		t.Errorf("PgDn offset = %d, want 1", got)
	}
}

// mkItem builds a minimal inbox item for the selection tests below.
func mkItem(id string, st models.Status) models.Item {
	return models.Item{ID: id, Channel: models.ChannelInbox, Status: st, Created: t0, Title: id}
}

// loadInto runs the real itemsLoadedMsg path, which is where selection is
// re-established after any reload.
func loadInto(t *testing.T, m model, items []models.Item) model {
	t.Helper()
	out, _ := m.Update(itemsLoadedMsg{
		items:       items,
		view:        m.view,
		showBacklog: m.showBacklog,
		generation:  m.itemsLoadGeneration,
	})
	return out.(model)
}

func newSelectionModel(t *testing.T, items []models.Item, selected int) model {
	t.Helper()
	st, err := store.NewStore(filepath.Join(t.TempDir(), ".ostraka"))
	if err != nil {
		t.Fatal(err)
	}
	m := model{
		store: st, view: channelView(models.ChannelInbox),
		items: items, selected: selected, width: 120, height: 40,
	}
	m.convItemID = m.selectedID()
	return m
}

func TestSelectionFollowsAnItemThatResorts(t *testing.T) {
	// A status change re-orders the list, so the row index is not stable
	// across a reload — the id is.
	before := []models.Item{
		mkItem("A", models.StatusPendingUser),
		mkItem("B", models.StatusPendingUser),
		mkItem("C", models.StatusPendingUser),
	}
	m := newSelectionModel(t, before, 2)

	// C is picked up by the agent and sorts to the top.
	after := []models.Item{
		mkItem("C", models.StatusAgentAcknowledged),
		mkItem("A", models.StatusPendingUser),
		mkItem("B", models.StatusPendingUser),
	}
	got := loadInto(t, m, after)

	if got.selectedID() != "C" {
		t.Errorf("selection landed on %q, want C", got.selectedID())
	}
	if got.selected != 0 {
		t.Errorf("selected index is %d, want 0", got.selected)
	}
}

func TestProposalPopupShowsTheSuggestedItemBodyAndStatus(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.width = 100
	m.height = 30
	m.items = []models.Item{{
		ID:      "suggested-item",
		Channel: models.ChannelInbox,
		Status:  models.StatusProposed,
		Title:   "Suggested follow-up",
		Body:    "Please investigate the deployment notes before changing the release checklist.",
	}}
	m.allItems = append([]models.Item(nil), m.items...)
	m.selected = 0
	m.mode = modeProposal
	m = m.recalcLayout()

	plain := ansi.Strip(m.View())
	for _, want := range []string{
		"Suggested follow-up",
		"Please investigate the deployment notes",
		"agent suggestion [proposed]",
		"k keep for later",
	} {
		if !strings.Contains(plain, want) {
			t.Fatalf("proposal view missing %q: %q", want, plain)
		}
	}
}

func TestModalReplacesTheComposerAtTheBottomOfTheFrame(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.width = 100
	m.height = 30
	m.items = []models.Item{{
		ID:      "visible-item",
		Channel: models.ChannelInbox,
		Status:  models.StatusActive,
		Title:   "sidebar item remains visible",
		Body:    "conversation remains behind the modal",
	}}
	m.allItems = append([]models.Item(nil), m.items...)
	m.selected = 0
	m.mode = modeStatus
	m = m.recalcLayout()

	view := m.View()
	plain := ansi.Strip(view)
	if !strings.Contains(plain, "sidebar item remains visible") {
		t.Fatalf("modal hid the list item: %q", plain)
	}
	if !strings.Contains(plain, "set status") {
		t.Fatalf("status modal did not render: %q", plain)
	}
	statusRow := -1
	for i, row := range strings.Split(plain, "\n") {
		if strings.Contains(row, "set status") {
			statusRow = i
			break
		}
	}
	if statusRow <= m.height/2 {
		t.Fatalf("status modal row = %d, want bottom half of frame", statusRow)
	}
	rows := strings.Split(view, "\n")
	if len(rows) != m.height {
		t.Fatalf("modal changed frame height to %d, want %d", len(rows), m.height)
	}
	for i, row := range rows {
		if got := lipgloss.Width(row); got != m.width {
			t.Fatalf("modal row %d is %d columns wide, want %d", i, got, m.width)
		}
	}
}

func TestOpeningModalRecalculatesTheComposerSlot(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.width = 100
	m.height = 30
	m.items = []models.Item{{
		ID:      "visible-item",
		Channel: models.ChannelInbox,
		Status:  models.StatusActive,
		Title:   "item selected before opening modal",
		Body:    "conversation remains behind the modal",
	}}
	m.allItems = append([]models.Item(nil), m.items...)
	m.selected = 0
	m.mode = modeNav
	m = m.recalcLayout()
	navigationHeight := m.conv.Height

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	m = next.(model)
	if m.mode != modeStatus {
		t.Fatalf("status shortcut opened mode %v, want status modal", m.mode)
	}
	if m.conv.Height >= navigationHeight {
		t.Fatalf("conversation height after opening modal = %d, want less than navigation height %d", m.conv.Height, navigationHeight)
	}
	if got := lipgloss.Height(m.View()); got != m.height {
		t.Fatalf("rendered height after opening modal = %d, want %d", got, m.height)
	}
}

func TestShortcutHelpUsesAndScrollsTheFullReadingPane(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.width = 100
	m.height = 22
	m.items = []models.Item{{
		ID:      "help-item",
		Channel: models.ChannelInbox,
		Status:  models.StatusActive,
		Title:   "shortcut help keeps the item list visible",
		Body:    "conversation content stays behind the help reader",
	}}
	m.allItems = append([]models.Item(nil), m.items...)
	m.selected = 0
	m = m.recalcLayout()
	conversationOffset := m.conv.YOffset

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	m = next.(model)
	if m.mode != modeHelp {
		t.Fatalf("? opened mode %v, want shortcut help", m.mode)
	}
	if !m.modalListPanelCacheValid {
		t.Fatal("help reader did not cache the unchanged item list")
	}
	if m.shortcuts.Height != m.height-4 {
		t.Fatalf("help viewport height = %d, want full reading pane height %d", m.shortcuts.Height, m.height-4)
	}
	if m.shortcuts.TotalLineCount() <= m.shortcuts.Height {
		t.Fatalf("help content has %d rows for a %d-row viewport; expected scrollable content", m.shortcuts.TotalLineCount(), m.shortcuts.Height)
	}
	plain := ansi.Strip(m.View())
	if !strings.Contains(plain, "Keyboard shortcuts") || !strings.Contains(plain, "help-item") {
		t.Fatalf("help view or item list is missing: %q", plain)
	}
	rows := strings.Split(m.View(), "\n")
	if len(rows) != m.height {
		t.Fatalf("help frame has %d rows, want %d", len(rows), m.height)
	}
	for i, row := range rows {
		if got := lipgloss.Width(row); got != m.width {
			t.Fatalf("help frame row %d is %d columns wide, want %d", i, got, m.width)
		}
	}

	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	m = next.(model)
	if m.shortcuts.YOffset == 0 {
		t.Fatal("PgDn did not scroll the shortcut list")
	}
	if !m.modalListPanelCacheValid {
		t.Fatal("scrolling help invalidated the unchanged item list")
	}
	if m.conv.YOffset != conversationOffset {
		t.Fatalf("help scrolling moved conversation from %d to %d", conversationOffset, m.conv.YOffset)
	}
	next, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = next.(model)
	if m.mode != modeNav {
		t.Fatalf("Esc closed help into mode %v, want navigation", m.mode)
	}
}

func TestShortcutHelpContentFitsAvailablePaneWidth(t *testing.T) {
	for _, width := range []int{12, 24, 47, 48, 72} {
		t.Run(fmt.Sprintf("width-%d", width), func(t *testing.T) {
			for i, line := range strings.Split(shortcutHelpContent(width), "\n") {
				if got := lipgloss.Width(line); got > width {
					t.Errorf("help line %d is %d columns wide, want at most %d: %q", i, got, width, ansi.Strip(line))
				}
			}
		})
	}
}

func TestComposerSlotUsesBlueTopBorder(t *testing.T) {
	previousProfile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.ANSI256)
	t.Cleanup(func() { lipgloss.SetColorProfile(previousProfile) })

	for _, test := range []struct {
		name string
		mode uiMode
	}{
		{name: "turn composer", mode: modeCompose},
		{name: "status modal", mode: modeStatus},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newModel(nil, nil, nil)
			m.width = 100
			m.height = 30
			m.items = []models.Item{{
				ID: "composer-border", Channel: models.ChannelInbox,
				Status: models.StatusActive, Title: "composer border", Body: "body",
			}}
			m.allItems = append([]models.Item(nil), m.items...)
			m.selected = 0
			m.mode = test.mode
			m = m.recalcLayout()

			convAreaW := m.width - (m.listWidth() + 1)
			want := composerBorderStyle.Render(strings.Repeat("─", convAreaW))
			if !strings.Contains(m.View(), want) {
				t.Fatalf("%s slot is missing blue top border %q", test.name, want)
			}
		})
	}
}

func TestModalKeepsConversationPageScrollingAvailable(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.width = 100
	m.height = 24
	m.items = []models.Item{{
		ID:      "scrollable-item",
		Channel: models.ChannelInbox,
		Status:  models.StatusActive,
		Title:   "scrollable item",
		Body:    strings.Repeat("conversation line\n", 40),
	}}
	m.allItems = append([]models.Item(nil), m.items...)
	m.selected = 0
	m.mode = modeStatus
	m = m.recalcLayout()
	m.conv.GotoTop()
	before := m.conv.YOffset

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyPgDown})
	m = next.(model)
	if m.conv.YOffset <= before {
		t.Fatalf("PgDn in modal moved conversation from %d to %d", before, m.conv.YOffset)
	}
}

func TestModalFitsCompactTerminalWithoutPushingFooter(t *testing.T) {
	for _, height := range []int{12, 16, 20} {
		t.Run(fmt.Sprintf("height-%d", height), func(t *testing.T) {
			m := newModel(nil, nil, nil)
			m.width = 100
			m.height = height
			m.items = []models.Item{{
				ID: "compact-modal", Channel: models.ChannelInbox,
				Status: models.StatusActive, Title: "compact modal", Body: "body",
			}}
			m.allItems = append([]models.Item(nil), m.items...)
			m.selected = 0
			m.mode = modeStatus
			m = m.recalcLayout()

			if got := lipgloss.Height(m.View()); got != height {
				t.Fatalf("rendered height = %d, want %d", got, height)
			}
		})
	}
}

func TestBacklogToggleDoesNotForceProposalDecision(t *testing.T) {
	active := mkItem("active", models.StatusActive)
	proposed := mkItem("proposed", models.StatusProposed)
	backlog := mkItem("backlog", models.StatusBacklog)
	m := newSelectionModel(t, []models.Item{active, proposed, backlog}, 2)
	m.allItems = []models.Item{active, proposed, backlog}
	m.items = append([]models.Item(nil), m.allItems...)
	m.showBacklog = true
	m.backlogVisibilityInitialized = true

	next, _ := m.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'b'}})
	m = next.(model)
	next, _ = m.Update(itemsLoadedMsg{
		allItems:    m.allItems,
		view:        m.view,
		showBacklog: m.showBacklog,
		generation:  m.itemsLoadGeneration,
	})
	m = next.(model)

	if m.mode != modeNav {
		t.Fatalf("backlog toggle opened mode %v, want navigation", m.mode)
	}
	if got := m.selectedID(); got != proposed.ID {
		t.Fatalf("selection after hiding backlog = %q, want adjacent proposed item %q", got, proposed.ID)
	}
}

func TestProposalNavigationCanMoveWithoutMakingADecision(t *testing.T) {
	items := []models.Item{
		mkItem("before", models.StatusActive),
		mkItem("suggestion", models.StatusProposed),
		mkItem("after", models.StatusActive),
	}
	m := newSelectionModel(t, items, 1)
	m.allItems = append([]models.Item(nil), items...)
	m.mode = modeProposal

	next, _ := m.handleProposalKey(tea.KeyMsg{Type: tea.KeyDown})
	m = next.(model)
	if m.mode != modeNav {
		t.Fatalf("down from proposal mode = %v, want navigation", m.mode)
	}
	if got := m.selectedID(); got != "after" {
		t.Fatalf("selection after proposal navigation = %q, want after", got)
	}
}

func TestSelectionIsRetainedIndependentlyAcrossViews(t *testing.T) {
	inbox := []models.Item{
		mkItem("inbox-a", models.StatusPendingUser),
		mkItem("inbox-b", models.StatusPendingUser),
	}
	archived := []models.Item{
		mkItem("archive-a", models.StatusArchived),
		mkItem("archive-b", models.StatusArchived),
	}
	m := newSelectionModel(t, inbox, 1)

	m, _ = m.switchView(archiveView)
	m = loadInto(t, m, archived)
	m.selected = 1

	m, _ = m.switchView(channelView(models.ChannelInbox))
	m = loadInto(t, m, inbox)
	if got := m.selectedID(); got != "inbox-b" {
		t.Fatalf("inbox selection after returning = %q, want inbox-b", got)
	}

	m, _ = m.switchView(archiveView)
	m = loadInto(t, m, archived)
	if got := m.selectedID(); got != "archive-b" {
		t.Fatalf("archive selection after returning = %q, want archive-b", got)
	}
}

func TestChildSelectionIsRetainedAcrossTabs(t *testing.T) {
	for _, source := range []struct {
		name   string
		view   listView
		status models.Status
		key    rune
	}{
		{"inbox", channelView(models.ChannelInbox), models.StatusPendingUser, '1'},
		{"archive", archiveView, models.StatusArchived, '2'},
	} {
		for _, destination := range []rune{'1', '2', '3', '4'} {
			if destination == source.key {
				continue
			}
			t.Run(source.name+"/to-"+string(destination), func(t *testing.T) {
				root := mkItem("root", source.status)
				child := mkItem("child", source.status)
				child.Parent = root.ID
				items := []models.Item{root, child}
				st := newSelectionModel(t, items, 1).store
				m := newModel(st, nil, nil)
				m.width, m.height = 120, 40
				m.items, m.selected = items, 1
				m.view = source.view
				m.collapsed = map[string]bool{root.ID: false}
				m.backlogVisibilityInitialized = true

				next, _ := m.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{destination}})
				m = next.(model)
				if destination == '1' || destination == '2' {
					other := mkItem("other", models.StatusPendingUser)
					if destination == '2' {
						other.Status = models.StatusArchived
					}
					m = loadInto(t, m, []models.Item{other})
				}
				next, _ = m.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{source.key}})
				m = next.(model)
				next, _ = m.Update(itemsLoadedMsg{
					allItems: items, view: m.view, showBacklog: m.showBacklog,
					generation: m.itemsLoadGeneration,
				})
				m = next.(model)
				if got := m.selectedID(); got != child.ID {
					t.Fatalf("selection after returning = %q, want child %q", got, child.ID)
				}
			})
		}
	}
}

func TestSelectionHoldsItsRowWhenTheItemLeavesTheView(t *testing.T) {
	// Archiving the selected item, or parking it in backlog with the filter
	// on, removes it from this view. Leaving selected untouched pointed it
	// past the end of the list and blanked the reading pane.
	before := []models.Item{
		mkItem("A", models.StatusPendingUser),
		mkItem("B", models.StatusPendingUser),
		mkItem("C", models.StatusPendingUser),
	}
	m := newSelectionModel(t, before, 2)

	got := loadInto(t, m, before[:2]) // C archived

	if got.selected >= len(got.items) {
		t.Fatalf("selected %d is past the end of %d items", got.selected, len(got.items))
	}
	if got.selectedID() != "B" {
		t.Errorf("selection landed on %q, want the last remaining row B", got.selectedID())
	}
}

func TestSelectionLeavingViewReturnsFocusToItemList(t *testing.T) {
	// Archiving the selected item replaces it with another row. The reading
	// pane must not retain focus on that unrelated item's conversation.
	before := []models.Item{
		mkItem("A", models.StatusPendingUser),
		mkItem("B", models.StatusPendingUser),
		mkItem("C", models.StatusPendingUser),
		mkItem("D", models.StatusPendingUser),
	}
	m := newSelectionModel(t, before, 1)
	m.focus = focusReadingPane
	m.convSelection = 0

	got := loadInto(t, m, []models.Item{before[0], before[2], before[3]}) // B archived

	if got.focus != focusItemList {
		t.Fatalf("focus after selected item leaves view = %v, want item list", got.focus)
	}
	if got.convSelection != -1 {
		t.Fatalf("conversation selection after selected item leaves view = %d, want -1", got.convSelection)
	}

	next, _ := got.handleNavKey(tea.KeyMsg{Type: tea.KeyDown})
	got = next.(model)
	if got.selectedID() != "D" {
		t.Errorf("Down after selected item leaves view moved to %q, want D", got.selectedID())
	}
}

func TestSelectionSurvivesAnEmptiedView(t *testing.T) {
	m := newSelectionModel(t, []models.Item{mkItem("A", models.StatusPendingUser)}, 0)

	got := loadInto(t, m, nil)

	if got.selected != 0 {
		t.Errorf("selected = %d on an empty list, want 0", got.selected)
	}
	if got.selectedID() != "" {
		t.Errorf("selectedID = %q on an empty list, want empty", got.selectedID())
	}
}

func TestSelectedDraftKeepsSelectionAcrossReload(t *testing.T) {
	items := []models.Item{mkItem("A", models.StatusPendingUser)}
	m := newSelectionModel(t, items, 0)
	m.draft = true
	m.draftSelected = true

	got := loadInto(t, m, items)

	if !got.draftSelected {
		t.Error("reload moved selection away from the draft")
	}
}

func TestChildDraftStaysWithItsParentFamily(t *testing.T) {
	root := mkItem("root", models.StatusPendingAgent)
	root.Title = "root title"
	child := mkItem("child", models.StatusBacklog)
	child.Parent = root.ID
	child.Title = "existing child"
	other := mkItem("other", models.StatusBacklog)
	other.Title = "other root"

	m := model{
		items:         []models.Item{root, child, other},
		allItems:      []models.Item{root, child, other},
		selected:      3,
		draft:         true,
		draftSelected: true,
		draftParent:   root.ID,
		width:         100,
		height:        40,
		view:          channelView(models.ChannelInbox),
		collapsed:     make(map[string]bool),
	}
	m.title.SetValue("new child")

	if got := m.draftRowIndex(); got != 2 {
		t.Fatalf("draft row = %d, want 2 after the parent family", got)
	}
	content, _ := m.renderList(20)
	plain := ansi.Strip(content)
	rootAt := strings.Index(plain, "root title")
	childAt := strings.Index(plain, "existing child")
	draftAt := strings.Index(plain, "new child")
	otherAt := strings.Index(plain, "other root")
	if rootAt < 0 || childAt < 0 || draftAt < 0 || otherAt < 0 {
		t.Fatalf("list is missing a row: %q", plain)
	}
	if !(rootAt < childAt && childAt < draftAt && draftAt < otherAt) {
		t.Fatalf("draft was not rendered after its parent family: %q", plain)
	}
	if !strings.Contains(plain, "├─ › new child") {
		t.Fatalf("child draft is not indented as a subthread: %q", plain)
	}
	if !strings.Contains(plain, "○ ▾ root title") {
		t.Fatalf("pending-agent root is missing its outlined indicator: %q", plain)
	}
	if !strings.Contains(plain, "├─ ○ existing child") {
		t.Fatalf("backlog child is missing its neutral indicator: %q", plain)
	}
	if !strings.Contains(plain, "○ other root") {
		t.Fatalf("backlog root is missing its neutral indicator: %q", plain)
	}
}

func TestCancelChildDraftRestoresParentSelection(t *testing.T) {
	root := mkItem("root", models.StatusActive)
	child := mkItem("child", models.StatusBacklog)
	child.Parent = root.ID
	other := mkItem("other", models.StatusActive)

	m := newSelectionModel(t, []models.Item{root, child, other}, 3)
	m.mode = modeTitle
	m.draft = true
	m.draftSelected = true
	m.draftParent = root.ID

	got := m.cancelDraft()

	if got.selectedID() != root.ID {
		t.Errorf("selection landed on %q, want parent %q", got.selectedID(), root.ID)
	}
	if got.selected != 0 {
		t.Errorf("selected index = %d, want 0", got.selected)
	}
}
