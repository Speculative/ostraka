package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/Speculative/ostraka/internal/store"
	tea "github.com/charmbracelet/bubbletea"
)

func watcherFixture(t *testing.T) (model, *store.Store, string) {
	t.Helper()
	s, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root, err := s.CreateItem(models.ChannelInbox, "Root", strings.Repeat("history line\n\n", 80), models.TypeThread, models.StatusAgentAcknowledged, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.Root, "supervisor"), 0755); err != nil {
		t.Fatal(err)
	}
	m := newModel(s, nil, nil)
	m.width, m.height = 100, 20
	m.showBacklog, m.backlogVisibilityInitialized = true, true
	m = m.recalcLayout()
	next, _ := m.Update(loadItemsCmd(s, m.view, m.showBacklog, m.itemsLoadGeneration)())
	m = finishSelectedRead(t, next.(model))
	if m.conv.TotalLineCount() <= m.conv.Height {
		t.Fatal("fixture is not scrollable")
	}
	return m, s, root.ID
}

func applyWatcher(m model, live bool) model {
	next, _ := m.Update(watchEventMsg{liveOnly: live})
	return next.(model)
}

func TestLiveRefreshPreservesJournalNotifications(t *testing.T) {
	for _, journal := range []string{"activity", "partial"} {
		for _, bottom := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/bottom=%v", journal, bottom), func(t *testing.T) {
				m, s, id := watcherFixture(t)
				if bottom {
					m.conv.GotoBottom()
				} else {
					m.conv.GotoTop()
				}
				offset := m.conv.YOffset
				var err error
				if journal == "activity" {
					_, err = s.CreateItem(models.ChannelInbox, "New child", "body", models.TypeThread, models.StatusPendingUser, id)
				} else {
					err = s.AppendPartialTrace(id, models.PartialTrace{ID: "trace-1", Timestamp: time.Now().UTC(), Status: "interrupted", Content: "retained progress"})
				}
				if err != nil {
					t.Fatal(err)
				}
				// A live event can overtake the journal's durable event in Bubble Tea.
				m = applyWatcher(m, true)
				if !bottom && !m.newBelow {
					t.Fatal("live refresh consumed journal update without raising notification")
				}
				if bottom && (!m.conv.AtBottom() || m.newBelow) {
					t.Fatal("bottom reader lost its anchor or received an unread marker")
				}
				if !bottom && m.conv.YOffset != offset {
					t.Fatal("scrolled reader moved")
				}
				m = applyWatcher(m, false)
				next, _ := m.Update(loadItemsCmd(s, m.view, m.showBacklog, m.itemsLoadGeneration)())
				m = next.(model)
				if !bottom && !m.newBelow {
					t.Fatal("durable reload lost journal notification")
				}
			})
		}
	}
}

func TestLiveRefreshDuringReplyCompletion(t *testing.T) {
	for _, bottom := range []bool{false, true} {
		t.Run(fmt.Sprintf("bottom=%v", bottom), func(t *testing.T) {
			m, s, id := watcherFixture(t)
			path := filepath.Join(s.Root, "supervisor", "live-"+id+".txt")
			snapshot := "\x00ostraka-live-start " + time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano) + "\nworking progress\n"
			if err := os.WriteFile(path, []byte(snapshot), 0600); err != nil {
				t.Fatal(err)
			}
			m = applyWatcher(m, true)
			if m.convLive == 0 {
				t.Fatal("live trace missing")
			}
			if bottom {
				m.conv.GotoBottom()
			} else {
				m.conv.GotoTop()
			}
			offset := m.conv.YOffset
			if _, err := s.AddTurn(id, models.ActorAgent, "Completed response"); err != nil {
				t.Fatal(err)
			}
			m = applyWatcher(m, false)
			loaded := loadItemsCmd(s, m.view, m.showBacklog, m.itemsLoadGeneration)()
			// The live event must not invalidate the in-flight durable load.
			generation := m.itemsLoadGeneration
			m = applyWatcher(m, true)
			if m.itemsLoadGeneration != generation {
				t.Fatal("live refresh invalidated durable load")
			}
			next, _ := m.Update(loaded)
			m = finishSelectedRead(t, next.(model))
			if m.convLive != 0 || !strings.Contains(watcherConversation(m), "Completed response") {
				t.Fatal("reply did not replace live trace")
			}
			if bottom && !m.conv.AtBottom() {
				t.Fatal("completion lost bottom anchor")
			}
			if !bottom && (!m.newBelow || m.conv.YOffset != offset) {
				t.Fatal("completion moved scrolled reader or omitted notification")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			m = applyWatcher(m, true)
			if m.convLive != 0 || m.convTurns != 1 {
				t.Fatal("live removal changed persisted reply")
			}
		})
	}
}

func TestLiveRefreshContinuesAfterSubmittingFollowUp(t *testing.T) {
	m, s, id := watcherFixture(t)
	sup := &fakeSupervisor{busyID: id}
	m.sup = sup
	path := filepath.Join(s.Root, "supervisor", "live-"+id+".txt")
	header := "\x00ostraka-live-start " + time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano) + "\n"
	writeProgress := func(progress string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(header+progress), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeProgress("Progress before submit")
	m = applyWatcher(m, true)
	m.conv.GotoBottom()
	if !strings.Contains(m.conv.View(), "Progress before submit") {
		t.Fatal("initial live progress is outside the viewport")
	}

	next, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'t'}})
	m = next.(model)
	if m.mode != modeCompose {
		t.Fatal("turn composer did not open")
	}
	m.input.SetValue("A short follow-up")
	next, reload := m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	m = next.(model)
	if m.err != nil || len(sup.enqueued) != 1 || sup.enqueued[0] != id {
		t.Fatalf("follow-up was not queued: enqueued=%v err=%v", sup.enqueued, m.err)
	}
	// Provider progress can arrive while the submit-triggered reload is pending.
	writeProgress("Progress during reload")
	m = applyWatcher(m, true)
	if !strings.Contains(m.conv.View(), "Progress during reload") {
		t.Fatal("pending submit reload prevented live progress from rendering")
	}
	next, readConversation := m.Update(reload())
	m = next.(model)
	if readConversation == nil || m.conversationRequestedID != id {
		t.Fatal("summary reload did not schedule the selected conversation read")
	}
	writeProgress("Progress during conversation read")
	m = applyWatcher(m, true)
	if !strings.Contains(m.conv.View(), "Progress during conversation read") {
		t.Fatal("pending conversation read prevented live progress from rendering")
	}
	m = runReadCmd(t, m, readConversation)

	writeProgress("Progress after reload")
	m = applyWatcher(m, true)
	view := m.conv.View()
	if !m.conv.AtBottom() || !strings.Contains(view, "A short follow-up") ||
		!strings.Contains(view, "Progress after reload") {
		t.Fatalf("bottom viewport stopped following the active run after submit: %q", view)
	}
}

func watcherConversation(m model) string {
	m.conv.Height = m.conv.TotalLineCount()
	m.conv.GotoTop()
	return m.conv.View()
}

func TestWatchEventCoalescingPreservesDurableChanges(t *testing.T) {
	for _, events := range [][]bool{{true, true}, {false, true}, {true, false}, {true, false, true, true}, {false, false, true}} {
		t.Run(fmt.Sprint(events), func(t *testing.T) {
			ch := make(chan watchEventMsg, 1)
			wantLive := true
			for _, live := range events {
				coalesceWatchEvent(ch, watchEventMsg{liveOnly: live})
				wantLive = wantLive && live
			}
			if len(ch) != 1 {
				t.Fatal("burst did not coalesce to one event")
			}
			if got := <-ch; got.liveOnly != wantLive {
				t.Fatalf("coalesced event = %+v, want liveOnly=%v", got, wantLive)
			}
			// Once consumed, a fresh live burst must remain live-only.
			coalesceWatchEvent(ch, watchEventMsg{liveOnly: true})
			if !(<-ch).liveOnly {
				t.Fatal("consumed durable event contaminated next burst")
			}
		})
	}
}

func TestLiveOnlyRefreshPreservesReaderPosition(t *testing.T) {
	for _, bottom := range []bool{false, true} {
		t.Run(fmt.Sprintf("bottom=%v", bottom), func(t *testing.T) {
			m, s, id := watcherFixture(t)
			if bottom {
				m.conv.GotoBottom()
			} else {
				m.conv.GotoTop()
			}
			offset, generation := m.conv.YOffset, m.itemsLoadGeneration
			path := filepath.Join(s.Root, "supervisor", "live-"+id+".txt")
			if err := os.WriteFile(path, []byte(strings.Repeat("streaming output\n", 40)), 0600); err != nil {
				t.Fatal(err)
			}
			m = applyWatcher(m, true)
			if m.convLive == 0 {
				t.Fatal("progress missing")
			}
			if m.newBelow {
				t.Fatal("live output raised a durable-content notification")
			}
			if m.itemsLoadGeneration != generation {
				t.Fatal("live output requested reload")
			}
			if bottom && !m.conv.AtBottom() {
				t.Fatal("live output lost bottom anchor")
			}
			if !bottom && m.conv.YOffset != offset {
				t.Fatal("live output moved scrolled reader")
			}
		})
	}
}
