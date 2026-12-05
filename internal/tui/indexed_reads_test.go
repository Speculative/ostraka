package tui

import (
	"github.com/Speculative/ostraka/internal/models"
	"github.com/Speculative/ostraka/internal/store"
	tea "github.com/charmbracelet/bubbletea"
	"strings"
	"testing"
)

func finishSelectedRead(t testing.TB, m model) model {
	t.Helper()
	if m.selected >= len(m.items) || m.draftSelected || m.items[m.selected].Projection == nil {
		return m
	}
	row := m.items[m.selected]
	if m.conversationItem.ID == row.ID && m.conversationHash == row.Projection.SourceHash {
		return m
	}
	item, hash, err := m.store.IndexedItemVersion(row.ID)
	if err != nil {
		t.Fatal(err)
	}
	next, _ := m.Update(conversationLoadedMsg{id: row.ID, expectedHash: row.Projection.SourceHash, hash: hash, item: item})
	return next.(model)
}

// runReadCmd exercises the actual asynchronous read command graph without
// starting a watcher/provider. It must only receive read commands, not a
// waitForWatch command, which deliberately blocks until a filesystem event.
func runReadCmd(t testing.TB, m model, cmd tea.Cmd) model {
	t.Helper()
	if cmd == nil {
		return m
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, child := range batch {
			m = runReadCmd(t, m, child)
		}
		return m
	}
	next, more := m.Update(msg)
	return runReadCmd(t, next.(model), more)
}

func summaryFixture(t testing.TB) (model, *store.Store, models.Item, models.Item) {
	t.Helper()
	s, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.CreateItem(models.ChannelInbox, "Alpha", "alpha body", models.TypeThread, models.StatusActive, "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateItem(models.ChannelInbox, "Beta", "beta body", models.TypeThread, models.StatusActive, "")
	if err != nil {
		t.Fatal(err)
	}
	m := newModel(s, nil, nil)
	m.width, m.height = 100, 24
	m.showBacklog, m.backlogVisibilityInitialized = true, true
	m = m.recalcLayout()
	next, cmd := m.Update(loadItemsCmd(s, m.view, m.showBacklog, m.itemsLoadGeneration)())
	m = runReadCmd(t, next.(model), cmd)
	return m, s, a, b
}

func TestSummaryListLoadsOnlySelectedConversation(t *testing.T) {
	m, s, _, _ := summaryFixture(t)
	if !m.summaryMode || m.searchIndex != nil {
		t.Fatal("summary lists eagerly built a full-text index")
	}
	for _, row := range m.allItems {
		if row.Projection == nil || row.Projection.SourceHash == "" || row.Body != "" || len(row.Turns) != 0 {
			t.Fatalf("list retained conversation data: %+v", row)
		}
	}
	if m.conversationItem.ID != m.selectedID() || m.conversationItem.Body == "" {
		t.Fatal("selected conversation not loaded")
	}
	// Steady live refreshes must reuse the selected payload rather than
	// scheduling another source/index read on every progress event.
	next, _ := m.Update(watchEventMsg{liveOnly: true})
	m = next.(model)
	if m.conversationRequestedID != "" || len(m.pendingReadCmds) != 0 {
		t.Fatal("live refresh requested another conversation read")
	}
	if m.convItemID != m.selectedID() {
		t.Fatal("live refresh changed selection")
	}
	// A metadata change gets fresh summary state without mutating the list's
	// body/turn storage or losing the selected reply.
	if _, err := s.SetGroup(m.selectedID(), "new-group"); err != nil {
		t.Fatal(err)
	}
	next, cmd := m.Update(loadItemsCmd(s, m.view, m.showBacklog, m.itemsLoadGeneration)())
	m = runReadCmd(t, next.(model), cmd)
	if !strings.Contains(watcherConversation(m), "new-group") && m.items[m.selected].Group != "new-group" {
		t.Fatal("metadata did not update")
	}
}

func TestConversationResponsesRejectOldSelectionAndRevision(t *testing.T) {
	m, s, a, b := summaryFixture(t)
	for i, row := range m.items {
		if row.ID == a.ID {
			m.selected = i
		}
	}
	m.conversationItem = models.Item{}
	m.conversationHash = ""
	m.updateConv()
	oldCmd := m.pendingReadCmds[0]
	m.pendingReadCmds = nil
	oldMsg := oldCmd()
	for i, row := range m.items {
		if row.ID == b.ID {
			m.selected = i
		}
	}
	m.showSelected(false)
	next, _ := m.Update(oldMsg)
	m = next.(model)
	if m.conversationItem.ID == a.ID {
		t.Fatal("old selection response replaced current conversation")
	}
	m = finishSelectedRead(t, m)
	if m.convItemID != b.ID {
		t.Fatal("current selection was lost")
	}
	// Now overtake an outstanding summary with a source rewrite.
	m.conversationItem = models.Item{}
	m.conversationHash = ""
	m.conversationRequestedID = ""
	m.pendingReadCmds = nil
	m.updateConv()
	cmd := m.pendingReadCmds[0]
	m.pendingReadCmds = nil
	generation := m.itemsLoadGeneration
	if _, err := s.AddTurn(b.ID, models.ActorUser, "new source revision"); err != nil {
		t.Fatal(err)
	}
	msg := cmd().(conversationLoadedMsg)
	if msg.hash == msg.expectedHash {
		t.Fatal("fixture did not change revision")
	}
	next, reload := m.Update(msg)
	m = next.(model)
	if m.itemsLoadGeneration <= generation || reload == nil || m.conversationItem.ID != "" {
		t.Fatal("new content was attached to an old summary")
	}
	m = runReadCmd(t, m, reload)
	if !strings.Contains(watcherConversation(m), "new source revision") {
		t.Fatal("new revision was not eventually displayed")
	}
}

func TestIgnoredConversationResponseCanBeRequestedAgain(t *testing.T) {
	m, _, _, _ := summaryFixture(t)
	row := m.items[m.selected]
	m.conversationItem = models.Item{}
	m.conversationHash = ""
	m.conversationRequestedID = row.ID
	m.conversationRequestedHash = row.Projection.SourceHash
	m.projectPane = 1
	next, _ := m.Update(conversationLoadedMsg{id: row.ID, expectedHash: row.Projection.SourceHash})
	m = next.(model)
	m.projectPane = 0
	m.pendingReadCmds = nil
	m.updateConv()
	if len(m.pendingReadCmds) != 1 {
		t.Fatal("discarded response stranded the loading state")
	}
}

func TestSQLFilterIsAsyncAndRejectsOutOfOrderResults(t *testing.T) {
	m, _, a, b := summaryFixture(t)
	m.filterQuery = "alpha"
	m.applyListFilter()
	if len(m.pendingReadCmds) != 1 {
		t.Fatal("typing did not schedule SQL search")
	}
	m, older := queuedSearchResult(t, m)
	m.filterQuery = "beta"
	m.applyListFilter()
	if len(m.pendingReadCmds) != 1 {
		t.Fatal("new query did not schedule SQL search")
	}
	m, newer := queuedSearchResult(t, m)
	next, cmd := m.Update(newer)
	m = runReadCmd(t, next.(model), cmd)
	if len(m.items) != 1 || m.selectedID() != b.ID {
		t.Fatal("new query did not select beta")
	}
	next, _ = m.Update(older)
	m = next.(model)
	if len(m.items) != 1 || m.selectedID() != b.ID {
		t.Fatal("old query repainted the list")
	}
	// Field-only filters remain local and cancel an outstanding text query.
	m.filterQuery = "alpha"
	m.applyListFilter()
	pending := m.pendingReadCmds[0]()
	m.pendingReadCmds = nil
	m.filterQuery = "status:active"
	m.applyListFilter()
	if len(m.pendingReadCmds) != 0 || len(m.items) != 2 {
		t.Fatal("field-only query performed SQL work")
	}
	next, _ = m.Update(pending)
	m = next.(model)
	if len(m.items) != 2 {
		t.Fatal("canceled text result replaced field-only query")
	}
	// A restored query must restore its prior selection after asynchronous SQL.
	m.filterQuery = "alpha"
	m.applyListFilter()
	cmd = m.flushReadCommands(nil)
	m = runReadCmd(t, m, cmd)
	if m.selectedID() != a.ID {
		t.Fatal("alpha selection missing")
	}
	m.filterBefore = "alpha"
	m.filterBeforeSelectedID = a.ID
	m.filterQuery = "beta"
	m.applyListFilter()
	cmd = m.flushReadCommands(nil)
	m = runReadCmd(t, m, cmd)
	m.mode = modeFilter
	next, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	m = runReadCmd(t, next.(model), cmd)
	if m.filterQuery != "alpha" || m.selectedID() != a.ID {
		t.Fatal("cancel did not restore the prior query and selection")
	}
}

func queuedSearchResult(t testing.TB, m model) (model, tea.Msg) {
	t.Helper()
	if len(m.pendingReadCmds) != 1 {
		t.Fatalf("expected one debounce command, got %d", len(m.pendingReadCmds))
	}
	ready := m.pendingReadCmds[0]()
	m.pendingReadCmds = nil
	next, sqlCmd := m.Update(ready)
	if sqlCmd == nil {
		t.Fatal("current debounce did not schedule SQL")
	}
	return next.(model), sqlCmd()
}

func TestDurableReloadInvalidatesPendingSQLResults(t *testing.T) {
	m, s, _, b := summaryFixture(t)
	m.filterQuery = "fresh-needle"
	m.applyListFilter()
	m, oldResult := queuedSearchResult(t, m)
	if _, err := s.AddTurn(b.ID, models.ActorUser, "fresh-needle"); err != nil {
		t.Fatal(err)
	}
	next, readCmd := m.Update(loadItemsCmd(s, m.view, m.showBacklog, m.itemsLoadGeneration)())
	m = next.(model)
	next, _ = m.Update(oldResult)
	m = next.(model)
	if m.searchAppliedQuery == "fresh-needle" {
		t.Fatal("old search result was accepted after a durable snapshot")
	}
	m = runReadCmd(t, m, readCmd)
	if len(m.items) != 1 || m.selectedID() != b.ID {
		t.Fatal("fresh search result did not use the updated source")
	}
}

func TestSummaryOrderingAndAwaitingAgentMatchFullItems(t *testing.T) {
	_, s, a, _ := summaryFixture(t)
	if _, err := s.AddTurn(a.ID, models.ActorAgent, "agent reply"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTurn(a.ID, models.ActorUser, "new steering"); err != nil {
		t.Fatal(err)
	}
	full, err := s.ListItems(store.ListOpts{})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := listRows(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		for _, item := range full {
			if row.ID == item.ID {
				if !lastActivity(row).Equal(lastActivity(item)) || !lastAgentActivity(row).Equal(lastAgentActivity(item)) || row.StatusOnActivation() != item.StatusOnActivation() {
					t.Fatal("summary changed activity ordering or agent wake eligibility")
				}
			}
		}
	}
	sortForDisplay(full)
	sortForDisplay(rows)
	for i := range rows {
		if rows[i].ID != full[i].ID {
			t.Fatal("summary changed list ordering")
		}
	}
}

func TestPeriodicReconciliationRecoversMissedItemEvent(t *testing.T) {
	m, s, a, _ := summaryFixture(t)
	before := m.itemsLoadGeneration
	// No watcher is started by summaryFixture. Mutate through a separate writer.
	writer, err := store.NewStore(s.Root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = writer.AddTurn(a.ID, models.ActorUser, "missed-event-reply"); err != nil {
		t.Fatal(err)
	}
	next, cmd := m.Update(indexReconcileMsg{})
	m = next.(model)
	if m.itemsLoadGeneration != before+1 {
		t.Fatal("periodic read did not advance generation")
	}
	batch, ok := cmd().(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		t.Fatal("periodic read must load asynchronously and rearm timer")
	}
	// Execute the load command only; no wall-clock delay or fsnotify dependency.
	m = runReadCmd(t, m, batch[0])
	for _, row := range m.allItems {
		if row.ID == a.ID {
			if row.Projection == nil || row.Projection.TurnCount != 1 {
				t.Fatalf("stale periodic row: %+v", row)
			}
			return
		}
	}
	t.Fatal("updated item disappeared")
}
