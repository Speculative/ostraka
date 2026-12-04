package tui

import (
	"testing"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/Speculative/ostraka/internal/store"
	tea "github.com/charmbracelet/bubbletea"
)

func TestGoQueuesWithoutAddingTurn(t *testing.T) {
	st, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	item, err := st.CreateItem(models.ChannelInbox, "continue", "body", models.TypeThread, models.StatusActive, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddTurn(item.ID, models.ActorAgent, "Ready for more."); err != nil {
		t.Fatal(err)
	}
	item, err = st.GetItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	sup := &fakeSupervisor{}
	m := newModel(st, nil, sup)
	m.items = []models.Item{item}
	m.allItems = []models.Item{item}
	next, cmd := m.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'G'}})
	if cmd == nil {
		t.Fatal("Go did not schedule a status write")
	}
	saved := cmd().(statusSavedMsg)
	if saved.err != nil {
		t.Fatal(saved.err)
	}
	_, _ = next.(model).Update(saved)
	got, err := st.GetItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != models.StatusPendingAgent || len(got.Turns) != len(item.Turns) || len(sup.enqueued) != 1 || sup.enqueued[0] != item.ID {
		t.Fatalf("Go: status=%s turns=%d queued=%v", got.Status, len(got.Turns), sup.enqueued)
	}
}

func TestGoIgnoresUnavailableItems(t *testing.T) {
	for _, status := range []models.Status{models.StatusBacklog, models.StatusArchived, models.StatusProposed, models.StatusPendingAgent, models.StatusAgentAcknowledged} {
		t.Run(string(status), func(t *testing.T) {
			m := newModel(nil, nil, nil)
			m.items = []models.Item{{ID: "item", Status: status}}
			_, cmd := m.handleNavKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'G'}})
			if cmd != nil {
				t.Fatal("unavailable item queued")
			}
		})
	}
}
