package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/Speculative/ostraka/internal/store"
	"github.com/Speculative/ostraka/internal/supervisor"
)

// BenchmarkLiveWatcherRefresh measures one delivered live-progress notification,
// including a changed live snapshot, conversation refresh, and View. Durable
// uses the current persistent-change path: supervisor scan, asynchronous
// summary load, then itemsLoadedMsg. Both paths benefit from the SQL index.
// The commands are run serially here to measure total work, not event-loop
// scheduling latency. No provider or watcher goroutine is started.
func BenchmarkLiveWatcherRefresh(b *testing.B) {
	for _, children := range []int{0, 100, 500} {
		b.Run(fmt.Sprintf("children=%d", children), func(b *testing.B) {
			st, err := store.NewStore(filepath.Join(b.TempDir(), ".ostraka"))
			if err != nil {
				b.Fatal(err)
			}
			root, err := st.CreateItem(models.ChannelInbox, "Long-running goal", "Benchmark root", models.TypeThread, models.StatusAgentAcknowledged, "")
			if err != nil {
				b.Fatal(err)
			}
			reply := strings.Repeat("Progress with **markdown**, `code`, and ordinary text.\n\n", 8)
			for i := 0; i < 100; i++ {
				if _, err := st.AddTurn(root.ID, models.ActorAgent, fmt.Sprintf("Reply %d\n\n%s", i, reply)); err != nil {
					b.Fatal(err)
				}
			}
			for i := 0; i < children; i++ {
				child, err := st.CreateItem(models.ChannelInbox, fmt.Sprintf("Child %d", i), reply, models.TypeThread, models.StatusPendingUser, root.ID)
				if err != nil {
					b.Fatal(err)
				}
				for j := 0; j < 5; j++ {
					if _, err := st.AddTurn(child.ID, models.ActorAgent, reply); err != nil {
						b.Fatal(err)
					}
				}
				// Archived children still participate in ListItems and root activity.
				if i%2 == 0 {
					if _, err := st.SetStatus(child.ID, models.StatusArchived); err != nil {
						b.Fatal(err)
					}
				}
			}
			sup := supervisor.New(st.Root)
			if err := os.WriteFile(filepath.Join(st.Root, "supervisor", "live-"+root.ID+".txt"), []byte("Live benchmark progress"), 0600); err != nil {
				b.Fatal(err)
			}
			for _, durable := range []bool{true, false} {
				name := "current"
				if durable {
					name = "durable"
				}
				b.Run(name, func(b *testing.B) {
					m := newModel(st, nil, sup)
					m.width, m.height = 120, 40
					m = m.recalcLayout()
					loaded := loadItemsCmd(st, m.view, m.showBacklog, m.itemsLoadGeneration)()
					next, _ := m.Update(loaded)
					m = next.(model)
					for i, it := range m.items {
						if it.ID == root.ID {
							m.selected = i
							break
						}
					}
					m.updateConv()
					m = finishSelectedRead(b, m)
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						if err := os.WriteFile(filepath.Join(st.Root, "supervisor", "live-"+root.ID+".txt"), []byte(fmt.Sprintf("Live benchmark progress %d", i)), 0600); err != nil {
							b.Fatal(err)
						}
						next, _ := m.Update(watchEventMsg{liveOnly: !durable})
						m = next.(model)
						if durable {
							loaded := loadItemsCmd(st, m.view, m.showBacklog, m.itemsLoadGeneration)()
							if err, ok := loaded.(errMsg); ok {
								b.Fatal(err)
							}
							next, _ = m.Update(loaded)
							m = next.(model)
						}
						_ = m.View()
					}
					b.StopTimer()
					if !strings.Contains(m.conv.View(), fmt.Sprintf("Live benchmark progress %d", b.N-1)) {
						b.Fatal("live progress missing from conversation")
					}
				})
			}
		})
	}
}
