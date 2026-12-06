package tui

import (
	"time"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/Speculative/ostraka/internal/store"
	tea "github.com/charmbracelet/bubbletea"
)

type conversationLoadedMsg struct {
	id, expectedHash, hash string
	item                   models.Item
	err                    error
}
type searchReadyMsg struct {
	query      string
	generation uint64
}

type searchLoadedMsg struct {
	query      string
	generation uint64
	matches    map[string]bool
	err        error
}

func (m *model) flushReadCommands(cmd tea.Cmd) tea.Cmd {
	cmds := m.pendingReadCmds
	m.pendingReadCmds = nil
	if cmd != nil {
		cmds = append(cmds, cmd)
	}
	return tea.Batch(cmds...)
}

// selectedConversation keeps only the selected history. List snapshots never
// acquire bodies/turns, and repeated live updates reuse the loaded revision.
func (m *model) selectedConversation(row models.Item) (models.Item, bool) {
	if row.Projection == nil {
		return row, true
	}
	hash := row.Projection.SourceHash
	if m.conversationItem.ID == row.ID && m.conversationHash == hash {
		row.Body = m.conversationItem.Body
		row.Turns = m.conversationItem.Turns
		row.Projection = nil
		return row, true
	}
	if m.conversationRequestedID != row.ID || m.conversationRequestedHash != hash {
		m.conversationRequestedID, m.conversationRequestedHash = row.ID, hash
		s := m.store
		id := row.ID
		m.pendingReadCmds = append(m.pendingReadCmds, func() tea.Msg {
			item, actual, err := s.IndexedItemVersion(id)
			return conversationLoadedMsg{id: id, expectedHash: hash, hash: actual, item: item, err: err}
		})
	}
	if m.conversationItem.ID == row.ID {
		// Keep refreshing the live trace against the last complete revision
		// while the selected conversation's newer revision loads.
		return m.conversationItem, true
	}
	if m.convItemID != row.ID {
		m.convItemID = row.ID
		m.convTurns, m.convActivities, m.convPartials, m.convLive = 0, 0, 0, 0
		m.convSelection = -1
		m.convFailure = 0
		m.convSelectTop, m.convSelectBottom = 0, 0
		m.convSelectable = nil
		m.conv.SetContent("Loading conversation…")
	}
	return models.Item{}, false
}

func (m model) handleConversationLoaded(msg conversationLoadedMsg) (tea.Model, tea.Cmd) {
	if m.conversationRequestedID == msg.id && m.conversationRequestedHash == msg.expectedHash {
		m.conversationRequestedID, m.conversationRequestedHash = "", ""
	}
	if m.projectPane != 0 || m.draftSelected || m.selected >= len(m.items) {
		return m, nil
	}
	row := m.items[m.selected]
	if row.ID != msg.id || row.Projection == nil || row.Projection.SourceHash != msg.expectedHash {
		return m, nil
	}
	if msg.err != nil {
		m.err = msg.err
		m.conv.SetContent("Unable to load conversation.")
		return m, nil
	}
	if msg.hash != msg.expectedHash {
		// A newer file revision overtook the summary. Refresh metadata before
		// displaying it; never attach new contents to an older source fingerprint.
		return m.requestItemsLoad(m.view, m.showBacklog)
	}
	wasBottom := m.conv.AtBottom()
	turns, activities, partials := m.convTurns, m.convActivities, m.convPartials
	m.conversationItem, m.conversationHash = msg.item, msg.hash
	m.updateConv()
	if wasBottom || m.conv.PastBottom() {
		m.conv.GotoBottom()
		m.newBelow = false
	} else if m.convTurns > turns || m.convActivities > activities || m.convPartials > partials {
		m.newBelow = true
	}
	return m, nil
}

// queueSQLSearch defers filesystem and SQL work to Bubble Tea commands. Field
// clauses remain cheap local predicates over summaries. Search generations
// prevent a slow earlier query from repainting a newer query or file snapshot.
func (m *model) queueSQLSearch(force bool) bool {
	query := m.filterQuery
	terms := parseListFilter(query).terms
	if len(terms) == 0 {
		m.searchGeneration++
		m.searchRequestedQuery = ""
		m.searchAppliedQuery = query
		m.searchMatches = nil
		return false
	}
	if !force && m.searchAppliedQuery == query && m.searchMatches != nil {
		return false
	}
	if !force && m.searchRequestedQuery == query {
		return true
	}
	m.searchGeneration++
	generation := m.searchGeneration
	m.searchRequestedQuery = query
	m.pendingReadCmds = append(m.pendingReadCmds, tea.Tick(35*time.Millisecond, func(time.Time) tea.Msg {
		return searchReadyMsg{query: query, generation: generation}
	}))
	return true
}

func (m model) handleSearchLoaded(msg searchLoadedMsg) (tea.Model, tea.Cmd) {
	if !m.summaryMode || msg.generation != m.searchGeneration || msg.query != m.filterQuery {
		return m, nil
	}
	m.searchRequestedQuery = ""
	if msg.err != nil {
		m.err = msg.err
		return m, nil
	}
	m.searchMatches, m.searchAppliedQuery = msg.matches, msg.query
	m.applyListFilter()
	if m.filterRestoreID != "" {
		m.restoreSelection(m.filterRestoreID)
		m.filterRestoreID = ""
		m.showSelected(false)
	}
	return m, nil
}

func listRows(s *store.Store) ([]models.Item, error) {
	summaries, err := s.ListItemSummaries(store.ListOpts{})
	if err != nil {
		return nil, err
	}
	items := make([]models.Item, 0, len(summaries))
	for _, summary := range summaries {
		items = append(items, summary.ListItem())
	}
	return items, nil
}

func (m model) handleSearchReady(msg searchReadyMsg) (tea.Model, tea.Cmd) {
	if !m.summaryMode || msg.generation != m.searchGeneration || msg.query != m.filterQuery {
		return m, nil
	}
	terms := parseListFilter(msg.query).terms
	s := m.store
	return m, func() tea.Msg {
		matches, err := s.SearchItemIDs(terms)
		return searchLoadedMsg{query: msg.query, generation: msg.generation, matches: matches, err: err}
	}
}
