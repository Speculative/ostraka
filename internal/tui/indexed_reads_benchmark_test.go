package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/Speculative/ostraka/internal/store"
	tea "github.com/charmbracelet/bubbletea"
)

// eagerListRead reproduces the former list read, before summaries/SQL search.
func eagerListRead(s *store.Store, v listView, showBacklog bool, generation uint64) tea.Msg {
	items, err := s.ListItems(store.ListOpts{})
	if err != nil {
		return errMsg(err)
	}
	backlog, err := s.BacklogOrderFor(items)
	if err != nil {
		return errMsg(err)
	}
	children, err := s.ChildOrdersFor(items)
	if err != nil {
		return errMsg(err)
	}
	shown, hidden := v.prepare(items, showBacklog)
	return itemsLoadedMsg{items: shown, allItems: items, backlogOrder: backlog, childOrders: children, hiddenBacklog: hidden, view: v, showBacklog: showBacklog, generation: generation}
}

func BenchmarkTUIIndexedReads(b *testing.B) {
	s, err := store.NewStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	root := models.Item{ID: "long-archive", Channel: models.ChannelInbox, Type: models.TypeThread, Mode: models.AgentModeCode, Status: models.StatusArchived, Title: "Long archive", Created: time.Now().UTC(), Body: "opening"}
	for i := 0; i < 2000; i++ {
		root.Turns = append(root.Turns, models.Turn{Actor: models.ActorUser, Timestamp: root.Created.Add(time.Duration(i) * time.Second), Content: strings.Repeat("A long reply with ordinary text and @other-item mentions. ", 20)})
	}
	if err = store.WriteItem(root, s.Root+"/ARCHIVE/"+root.ID+".md"); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		child := root
		child.ID = fmt.Sprintf("child-%d", i)
		child.Parent = root.ID
		child.Turns = root.Turns[:10]
		if err = store.WriteItem(child, s.Root+"/ARCHIVE/"+child.ID+".md"); err != nil {
			b.Fatal(err)
		}
	}
	if _, err = s.CreateItem(models.ChannelInbox, "Current work", "Selected current conversation.", models.TypeThread, models.StatusActive, ""); err != nil {
		b.Fatal(err)
	}
	base := newModel(s, nil, nil)
	base.width, base.height = 120, 40
	base = base.recalcLayout()
	// Exclude the cold index build from all warm-path measurements.
	if _, err = s.ListItemSummaries(store.ListOpts{}); err != nil {
		b.Fatal(err)
	}
	for _, mode := range []string{"eager-load", "summary-load", "summary-and-selected", "eager-filter-key", "sql-filter-key"} {
		b.Run(mode, func(b *testing.B) {
			m := base
			if strings.Contains(mode, "filter-key") {
				var msg tea.Msg
				if mode == "eager-filter-key" {
					msg = eagerListRead(s, m.view, m.showBacklog, m.itemsLoadGeneration)
				} else {
					msg = loadItemsCmd(s, m.view, m.showBacklog, m.itemsLoadGeneration)()
				}
				next, cmd := m.Update(msg)
				m = runReadCmd(b, next.(model), cmd)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if strings.Contains(mode, "filter-key") {
					m.filterQuery = fmt.Sprintf("missing-needle-%d", i)
					m.applyListFilter()
					// Measure event-loop work only. SQL is benchmarked independently;
					// commands would run asynchronously in the real Bubble Tea program.
					m.pendingReadCmds = nil
					continue
				}
				m = base
				var msg tea.Msg
				if mode == "eager-load" {
					msg = eagerListRead(s, m.view, m.showBacklog, m.itemsLoadGeneration)
				} else {
					msg = loadItemsCmd(s, m.view, m.showBacklog, m.itemsLoadGeneration)()
				}
				if err, ok := msg.(errMsg); ok {
					b.Fatal(err)
				}
				next, cmd := m.Update(msg)
				m = next.(model)
				if mode == "summary-and-selected" {
					m = runReadCmd(b, m, cmd)
				}
			}
			b.StopTimer()
			if mode == "summary-and-selected" && m.conversationItem.Body == "" {
				b.Fatal("selected conversation did not load")
			}
		})
	}
}
