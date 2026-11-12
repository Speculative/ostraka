package tui

import (
	"strings"
	"testing"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

type pauseSupervisor struct {
	fakeSupervisor
	paused bool
}

func (s *pauseSupervisor) DispatchesPaused() bool { return s.paused }
func (s *pauseSupervisor) ToggleDispatchPause() bool {
	s.paused = !s.paused
	return s.paused
}

func TestPauseWarningTakesPriorityAcrossViewsAndWidths(t *testing.T) {
	sup := &pauseSupervisor{paused: true}
	m := newModel(nil, nil, sup)
	m.allItems = []models.Item{{ID: "goal", Mode: models.AgentModeGoal, Goal: &models.Goal{Prompt: "work"}}}
	for _, pane := range []int{0, 1, 2, reviewProjectPane} {
		m.projectPane = pane
		for _, width := range []int{20, 40, 80, 160} {
			m.width = width
			header := m.renderHeader()
			plain := ansi.Strip(header)
			if !strings.HasPrefix(plain, "PAUSED · P resume") {
				t.Fatalf("pane %d width %d hides pause or recovery: %q", pane, width, plain)
			}
			if strings.Contains(plain, "goal active") || lipgloss.Width(header) != width || lipgloss.Height(header) != 1 {
				t.Fatalf("pane %d width %d misleading status or wrong geometry: %q", pane, width, header)
			}
			if width >= 40 && !strings.Contains(plain, "No new work starts") {
				t.Fatalf("missing pause scope: %q", plain)
			}
		}
	}
	sup.ToggleDispatchPause()
	m.projectPane = 0
	if plain := ansi.Strip(m.renderHeader()); strings.Contains(plain, "PAUSED") || !strings.Contains(plain, "goal active: goal") {
		t.Fatalf("resume did not restore normal header: %q", plain)
	}
}

// A renderer must never fall back to the store-reading pause query when the
// supervisor supplies its cheap process-local snapshot.
type snapshotPauseSupervisor struct{ pauseSupervisor }

func (s *snapshotPauseSupervisor) DispatchPauseSnapshot() bool { return s.paused }
func (s *snapshotPauseSupervisor) DispatchesPaused() bool {
	panic("rendering queried pause state from the store")
}

func TestPauseRenderingUsesLoadedGoalAndLocalSnapshot(t *testing.T) {
	sup := &snapshotPauseSupervisor{}
	m := newModel(nil, nil, sup)
	m.width = 100
	for _, tc := range []struct {
		name                 string
		local, durable, want bool
	}{
		{"running", false, false, false},
		{"local pause", true, false, true},
		{"durable pause", false, true, true},
		{"both", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sup.paused = tc.local
			m.allItems = []models.Item{{ID: "owner", Mode: models.AgentModeGoal, Goal: &models.Goal{Prompt: "work", Paused: tc.durable}}}
			if got := strings.Contains(ansi.Strip(m.renderHeader()), "PAUSED"); got != tc.want {
				t.Fatalf("header pause = %v, want %v", got, tc.want)
			}
			m.renderFooter()
		})
	}
}
