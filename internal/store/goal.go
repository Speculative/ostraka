package store

import (
	"fmt"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

// GoalItem returns the sole goal-mode item, including an armed goal. Callers
// must fail closed if this invariant was broken by a manual file edit.
func (s *Store) GoalItem() (models.Item, bool, error) {
	metadata, found, err := s.GoalMetadata()
	if err != nil || !found {
		return models.Item{}, found, err
	}
	item, err := s.GetItem(metadata.ID)
	return item, err == nil, err
}

// GoalMetadata returns goal state without loading conversation text. Each
// query reconciles source hashes, including external CLI/manual changes.
func (s *Store) GoalMetadata() (models.Item, bool, error) {
	mode := models.AgentModeGoal
	items, err := s.ListItemSummaries(ListOpts{Mode: &mode})
	if err != nil {
		return models.Item{}, false, err
	}
	var goal models.Item
	found := false
	for _, item := range items {
		if item.Mode != models.AgentModeGoal {
			continue
		}
		if found {
			return models.Item{}, false, fmt.Errorf("multiple goal-mode items: %s and %s", goal.ID, item.ID)
		}
		goal, found = item.Item, true
	}
	return goal, found, nil
}

// EndGoal requires the initiating item ID. The CLI also checks the
// dispatch-scoped caller marker so a child cannot stop its parent's loop.
func (s *Store) EndGoal(itemID string) (models.Item, error) {
	unlock, err := s.lockItems()
	if err != nil {
		return models.Item{}, err
	}
	defer unlock()
	goal, found, err := s.GoalItem()
	if err != nil {
		return models.Item{}, err
	}
	if !found || goal.ID != itemID {
		return models.Item{}, fmt.Errorf("item %s does not own goal mode", itemID)
	}
	return s.setMode(itemID, models.AgentModeCode)
}

// GoalAllows checks whether a dispatch can run during an active goal.
// Chat can run across families. Code is limited to the goal's direct children
// when the goal is on a root item.
func GoalAllows(goal, item models.Item) bool {
	return item.DispatchMode() == models.AgentModeChat || goal.ID == item.ID ||
		(goal.Parent == "" && item.Parent == goal.ID)
}

// GoalDispatchReady checks whether an automatic continuation can be queued.
func GoalDispatchReady(item models.Item) bool {
	return item.Mode == models.AgentModeGoal && item.Goal != nil && !item.Goal.Paused &&
		item.Status != models.StatusAgentAcknowledged && item.Status != models.StatusBacklog &&
		item.Status != models.StatusProposed && !models.TerminalStatuses[item.Status]
}

// AcknowledgeDispatch rechecks both the normal status admission and the goal
// boundary under the same lock used by mode changes and goal cancellation.
func (s *Store) AcknowledgeDispatch(itemID string, expectedGoal time.Time) (bool, error) {
	item, err := s.AdmitDispatch(itemID, "", expectedGoal)
	return item.ID != "", err
}

// AdmitDispatch returns the exact conversation snapshot admitted into the
// scheduler's selected mode. A newer mode or goal is reconsidered by polling.
func (s *Store) AdmitDispatch(itemID string, expectedMode models.AgentMode, expectedGoal time.Time) (models.Item, error) {
	return s.admitDispatch(itemID, expectedMode, expectedGoal, nil)
}

// AdmitScheduledDispatch also validates the scheduler's worker slot reservation.
func (s *Store) AdmitScheduledDispatch(itemID string, expectedMode models.AgentMode, expectedGoal time.Time, workerID string) (models.Item, error) {
	return s.admitDispatch(itemID, expectedMode, expectedGoal, &workerID)
}

func (s *Store) admitDispatch(itemID string, expectedMode models.AgentMode, expectedGoal time.Time, workerID *string) (models.Item, error) {
	unlock, err := s.lockItems()
	if err != nil {
		return models.Item{}, err
	}
	defer unlock()
	item, err := s.GetItem(itemID)
	if err != nil {
		return models.Item{}, err
	}
	if workerID != nil {
		actual := ""
		if item.DelegationPending() {
			actual = item.Delegation.ID
		}
		if *workerID != actual {
			return models.Item{}, nil
		}
	}
	// A user turn can queue another request while a provider is still running.
	if !item.DispatchAcknowledgedAt.IsZero() {
		return models.Item{}, nil
	}
	if item.DelegationPending() && item.Delegation.StopRequested {
		return models.Item{}, nil
	}
	if expectedMode != "" && item.DispatchMode() != expectedMode {
		return models.Item{}, nil
	}
	if expectedGoal.IsZero() {
		if item.Status != models.StatusPendingAgent || item.DispatchHeld || (item.Mode == models.AgentModeGoal && item.Goal == nil) {
			return models.Item{}, nil
		}
	} else if !GoalDispatchReady(item) || !item.Goal.StartedAt.Equal(expectedGoal) {
		return models.Item{}, nil
	}
	goal, found, err := s.GoalItem()
	if err != nil {
		return models.Item{}, err
	}
	if found && goal.Goal != nil && (goal.Goal.Paused || !GoalAllows(goal, item)) {
		return models.Item{}, nil
	}
	item.DispatchAcknowledgedAt = time.Now().UTC()
	item.Status = models.StatusAgentAcknowledged
	item.DispatchHeld = false
	if err := WriteItem(item, s.itemPath(item)); err != nil {
		return models.Item{}, err
	}
	return item, nil
}

// SetGoalPaused preserves the initiating prompt and generation while stopping
// automatic scheduling across supervisor restarts.
func (s *Store) SetGoalPaused(itemID string, startedAt time.Time, paused bool) error {
	unlock, err := s.lockItems()
	if err != nil {
		return err
	}
	defer unlock()
	goal, err := s.GetItem(itemID)
	if err != nil {
		return err
	}
	if goal.Mode != models.AgentModeGoal || goal.Goal == nil || !goal.Goal.StartedAt.Equal(startedAt) {
		return nil
	}
	goal.Goal.Paused = paused
	return WriteItem(goal, s.itemPath(goal))
}

// FinishDispatch settles an unanswered dispatch while preserving a status
// changed by the user or by an agent reply during the run.
func (s *Store) FinishDispatch(itemID string, status models.Status, held bool) error {
	unlock, err := s.lockItems()
	if err != nil {
		return err
	}
	defer unlock()
	item, err := s.GetItem(itemID)
	if err != nil {
		return err
	}
	if item.Status == models.StatusAgentAcknowledged {
		item.Status = status
		item.DispatchHeld = held
	} else if item.DispatchAcknowledgedAt.IsZero() {
		return nil
	}
	if item.DispatchAcknowledgedAt.After(item.ActivityWakeAfter) {
		item.ActivityWakeAfter = item.DispatchAcknowledgedAt
	}
	item.DispatchAcknowledgedAt = time.Time{}
	return WriteItem(item, s.itemPath(item))
}

// ClearDispatchAcknowledgment discards timing for a dispatch that has ended.
func (s *Store) ClearDispatchAcknowledgment(itemID string) error {
	unlock, err := s.lockItems()
	if err != nil {
		return err
	}
	defer unlock()
	item, err := s.GetItem(itemID)
	if err != nil {
		return err
	}
	if item.DispatchAcknowledgedAt.IsZero() {
		return nil
	}
	item.DispatchAcknowledgedAt = time.Time{}
	return WriteItem(item, s.itemPath(item))
}
