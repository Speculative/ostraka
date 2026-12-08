package store

import (
	"fmt"
	"strings"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

const ActivityWorkerFinished = "subthread.worker_finished"

func (s *Store) workerChild(parentID, childID string) (models.Item, error) {
	child, err := s.GetItem(childID)
	if err != nil {
		return models.Item{}, err
	}
	if parentID == "" || child.Parent != parentID {
		return models.Item{}, fmt.Errorf("item %s is not a direct child of dispatch %s", childID, parentID)
	}
	return child, nil
}

// StartWorker saves the assignment and queue state together. A later request
// reuses the child conversation and provider session.
func (s *Store) StartWorker(parentID, childID, assignment string, mode models.AgentMode) (models.Item, error) {
	if mode != models.AgentModeChat && mode != models.AgentModeCode {
		return models.Item{}, fmt.Errorf("worker mode must be chat or code, got %q", mode)
	}
	if strings.TrimSpace(assignment) == "" {
		return models.Item{}, fmt.Errorf("worker assignment must not be blank")
	}
	unlock, err := s.lockItems()
	if err != nil {
		return models.Item{}, err
	}
	defer unlock()
	child, err := s.workerChild(parentID, childID)
	if err != nil {
		return models.Item{}, err
	}
	if mode == models.AgentModeCode {
		parent, err := s.GetItem(parentID)
		if err != nil {
			return models.Item{}, err
		}
		if parent.DispatchMode() == models.AgentModeChat {
			return models.Item{}, fmt.Errorf("CHAT parent %s can only start CHAT workers", parentID)
		}
	}
	if !models.AcceptsDispatchRequest(child.Status) || child.Mode == models.AgentModeGoal {
		return models.Item{}, fmt.Errorf("worker %s requires a live child outside goal mode", childID)
	}
	if child.DelegationPending() || !child.DispatchAcknowledgedAt.IsZero() ||
		child.Status == models.StatusAgentAcknowledged || (child.Status == models.StatusPendingAgent && !child.DispatchHeld) {
		return models.Item{}, fmt.Errorf("child %s already has queued or running work", childID)
	}
	now := time.Now().UTC()
	child.Delegation = &models.Delegation{ID: activityID(now), QueuedAt: now, Assignment: assignment, Mode: mode}
	child.Status = models.StatusPendingAgent
	child.DispatchHeld = false
	return child, WriteItem(child, s.itemPath(child))
}

func (s *Store) StopWorker(parentID, childID string) error {
	unlock, err := s.lockItems()
	if err != nil {
		return err
	}
	defer unlock()
	child, err := s.workerChild(parentID, childID)
	if err != nil {
		return err
	}
	if !child.DelegationPending() {
		return fmt.Errorf("child %s has no pending delegation", childID)
	}
	child.Delegation.StopRequested = true
	if err := WriteItem(child, s.itemPath(child)); err != nil {
		return err
	}
	if child.DispatchAcknowledgedAt.IsZero() {
		return s.finishWorker(child, "stopped")
	}
	return nil
}

// FinishWorker settles a request by generation. The journal is written first,
// so a restart between writes can finish the item without duplicating the wake.
func (s *Store) FinishWorker(childID, requestID, outcome string) error {
	unlock, err := s.lockItems()
	if err != nil {
		return err
	}
	defer unlock()
	child, err := s.GetItem(childID)
	if err != nil {
		return err
	}
	if !child.DelegationPending() || child.Delegation.ID != requestID {
		return nil
	}
	return s.finishWorker(child, outcome)
}

func (s *Store) finishWorker(child models.Item, outcome string) error {
	request := child.Delegation
	if request.StopRequested {
		outcome = "stopped"
	}
	events, err := s.ListActivities(child.Parent)
	if err != nil {
		return err
	}
	recorded := false
	for _, event := range events {
		if event.ID == request.ID {
			outcome = event.Result
			recorded = true
			break
		}
	}
	if !recorded {
		event := models.Activity{
			ID: request.ID, Type: ActivityWorkerFinished, Result: outcome,
			Actor: models.ActorAgent, Timestamp: time.Now().UTC(),
			ChildID: child.ID, ChildTitle: child.Title,
		}
		for i := len(child.Turns) - 1; i >= 0; i-- {
			turn := child.Turns[i]
			if child.DispatchAcknowledgedAt.IsZero() || turn.Timestamp.Before(child.DispatchAcknowledgedAt) {
				break
			}
			if turn.Actor == models.ActorAgent {
				event.TurnContent = turn.Content
				event.TurnTimestamp = turn.Timestamp
				break
			}
		}
		if err := s.appendActivity(child.Parent, event); err != nil {
			return err
		}
	}
	request.Outcome = outcome
	// Pending-agent during an acknowledged run is a newer user request.
	queuedOnlyForWorker := child.DispatchAcknowledgedAt.IsZero()
	for i := len(child.Turns) - 1; queuedOnlyForWorker && i >= 0 && child.Turns[i].Timestamp.After(request.QueuedAt); i-- {
		if child.Turns[i].Actor == models.ActorUser {
			queuedOnlyForWorker = false
		}
	}
	if child.Status == models.StatusAgentAcknowledged ||
		(child.Status == models.StatusPendingAgent && queuedOnlyForWorker) {
		child.Status = models.StatusPendingUser
	}
	child.DispatchAcknowledgedAt = time.Time{}
	return WriteItem(child, s.itemPath(child))
}
