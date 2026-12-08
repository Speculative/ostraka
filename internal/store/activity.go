package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

const activityDir = "ACTIVITY"

// ActivityType values are intentionally strings: the activity journal is a
// small protocol boundary shared by the store, TUI, and supervisor.
const (
	ActivitySubthreadCreated               = "subthread.created"
	ActivitySubthreadTurn                  = "subthread.turn"
	ActivitySubthreadClosed                = "subthread.closed"
	ActivitySubthreadMoved                 = "subthread.moved"
	ActivitySubthreadUnparented            = "subthread.unparented"
	ActivitySubthreadDeleted               = "subthread.deleted"
	ActivityItemRenamed                    = "item.renamed"
	ActivityItemGroupChanged               = "item.group_changed"
	ActivityProjectBriefChanged            = "project.brief_changed"
	ActivityProjectInstructionsChanged     = "project.instructions_changed"
	ActivityAgentInterrupted               = "agent.interrupted"
	ActivityAgentEndedWithoutFinalResponse = "agent.ended_without_final_response"
	ActivityAgentSessionStarted            = "agent.session_started"
)

func (s *Store) activityPath(rootID string) string {
	return filepath.Join(s.Root, activityDir, rootID+".json")
}

func (s *Store) ListActivities(rootID string) ([]models.Activity, error) {
	b, err := os.ReadFile(s.activityPath(rootID))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var activities []models.Activity
	if err := json.Unmarshal(b, &activities); err != nil {
		return nil, fmt.Errorf("parse activities for %s: %w", rootID, err)
	}
	return activities, nil
}

// ActivityConversationTime anchors a session start to the same dispatch
// acknowledgment as its reply. The journal keeps the actual event time.
func ActivityConversationTime(activity models.Activity, turns []models.Turn) time.Time {
	if activity.Type == ActivityAgentSessionStarted {
		for _, turn := range turns {
			if turn.Actor == models.ActorAgent && !turn.AcknowledgedAt.IsZero() &&
				!activity.Timestamp.Before(turn.AcknowledgedAt) && !activity.Timestamp.After(turn.Timestamp) {
				return turn.AcknowledgedAt
			}
		}
	}
	return activity.Timestamp
}

// PendingActivities returns unhandled user activity and child turns belonging
// to the current root goal. Reading does not consume notifications: failed or
// reply-less dispatches must leave them available for retry.
func (s *Store) PendingActivities(rootID string) ([]models.Activity, error) {
	unlock, err := s.lockItems()
	if err != nil {
		return nil, err
	}
	defer unlock()
	all, err := s.ListActivities(rootID)
	if err != nil {
		return nil, err
	}
	owner, err := s.GetItem(rootID)
	if err != nil {
		return nil, err
	}
	all, err = s.recoverGoalChildTurns(owner, all)
	if err != nil {
		return nil, err
	}
	type childReply struct {
		childID   string
		timestamp time.Time
	}
	goalReplies := make(map[childReply]bool)
	inCurrentGoal := func(activity models.Activity) bool {
		return owner.Parent == "" && owner.Mode == models.AgentModeGoal && owner.Goal != nil &&
			owner.Goal.StartedAt.Equal(activity.GoalStartedAt)
	}
	for _, activity := range all {
		if activity.Type == ActivitySubthreadTurn && activity.Actor == models.ActorAgent && inCurrentGoal(activity) {
			goalReplies[childReply{activity.ChildID, activity.Timestamp.UTC()}] = true
		}
	}
	var pending []models.Activity
	for _, activity := range all {
		if activity.Handled {
			continue
		}
		switch activity.Type {
		case ActivitySubthreadTurn:
			if !inCurrentGoal(activity) {
				continue
			}
		case ActivityWorkerFinished:
			// The same goal already has this reply, even if it acknowledged
			// the turn before the provider finished. Keep the durable excerpt
			// available in case the goal ends before the outcome is delivered.
			if goalReplies[childReply{activity.ChildID, activity.TurnTimestamp.UTC()}] {
				activity.TurnContent = ""
			}
		default:
			if activity.Actor == models.ActorAgent {
				continue
			}
		}
		pending = append(pending, activity)
	}
	return pending, nil
}

// QueueChildActivity checks and saves a root wake under the same lock as
// lifecycle changes. The summary filters out journals unlikely to need a write.
func (s *Store) QueueChildActivity(root models.Item) (bool, error) {
	if !canWakeForChildActivity(root) {
		return false, nil
	}
	activities, err := s.ListActivities(root.ID)
	if err != nil || !hasChildWake(root, activities) {
		return false, err
	}
	unlock, err := s.lockItems()
	if err != nil {
		return false, err
	}
	defer unlock()
	root, err = s.GetItem(root.ID)
	if err != nil || !canWakeForChildActivity(root) {
		return false, err
	}
	activities, err = s.ListActivities(root.ID)
	if err != nil || !hasChildWake(root, activities) {
		return false, err
	}
	root.Status = models.StatusPendingAgent
	root.DispatchHeld = false
	if err := WriteItem(root, s.itemPath(root)); err != nil {
		return false, err
	}
	return true, nil
}

func canWakeForChildActivity(item models.Item) bool {
	return item.Parent == "" && item.Goal == nil &&
		models.AcceptsDispatchRequest(item.Status) && item.Status != models.StatusAgentAcknowledged &&
		item.DispatchAcknowledgedAt.IsZero() && (item.Status != models.StatusPendingAgent || item.DispatchHeld)
}

func hasChildWake(item models.Item, activities []models.Activity) bool {
	// A hold saved before the wake cutoff existed still needs manual retry.
	if item.DispatchHeld && item.ActivityWakeAfter.IsZero() {
		return false
	}
	for _, event := range activities {
		if !event.Handled &&
			(item.ActivityWakeAfter.IsZero() || event.Timestamp.After(item.ActivityWakeAfter)) &&
			(event.Type == ActivityWorkerFinished || (event.Actor != models.ActorAgent &&
				(event.Type == ActivitySubthreadClosed || event.Type == ActivitySubthreadDeleted))) {
			return true
		}
	}
	return false
}

func (s *Store) markActivities(rootID string, ids map[string]bool) error {
	activities, err := s.ListActivities(rootID)
	if err != nil {
		return err
	}
	changed := false
	for i := range activities {
		if ids[activities[i].ID] && !activities[i].Handled {
			activities[i].Handled = true
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return writeJSONAtomic(s.activityPath(rootID), activities)
}

// MarkActivitiesHandled is called only after the root provider run has both
// succeeded and posted an agent turn. Keeping the operation explicit prevents
// a failed dispatch from silently losing a child decision.
func (s *Store) MarkActivitiesHandled(rootID string, ids []string) error {
	unlock, err := s.lockItems()
	if err != nil {
		return err
	}
	defer unlock()
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return s.markActivities(rootID, set)
}

// AddActivity records a non-turn timeline event. It is used by the supervisor
// for agent lifecycle events, while subthread lifecycle events continue to use
// the more specific store methods below.
func (s *Store) AddActivity(itemID string, activity models.Activity) error {
	unlock, err := s.lockItems()
	if err != nil {
		return err
	}
	defer unlock()
	if activity.Timestamp.IsZero() {
		activity.Timestamp = time.Now().UTC()
	}
	return s.appendActivity(itemID, activity)
}

// AgentSessionLabel returns the provider and, when recorded, the model and
// effort selected for a fresh agent session. Older activity records have no
// model or effort fields, so they naturally retain their provider-only label.
func AgentSessionLabel(activity models.Activity) string {
	provider := strings.TrimSpace(activity.Result)
	if provider == "" {
		provider = "provider"
	}
	parts := []string{provider}
	if model := strings.TrimSpace(activity.Model); model != "" {
		parts = append(parts, model)
	}
	if effort := strings.TrimSpace(activity.Effort); effort != "" {
		parts = append(parts, effort)
	}
	return strings.Join(parts, " ")
}

func activityID(now time.Time) string {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		return now.Format("20060102-150405.000000000")
	}
	return now.Format("20060102-150405.000000000") + "-" + hex.EncodeToString(b)
}

func (s *Store) appendActivity(rootID string, activity models.Activity) error {
	if activity.Actor == models.ActorAgent && activity.Type != ActivitySubthreadTurn && activity.Type != ActivityWorkerFinished {
		// The agent already knows about changes made during its own dispatch.
		// Keep them in the timeline, but do not feed them back as root work.
		activity.Handled = true
	}
	if strings.TrimSpace(activity.ID) == "" {
		activity.ID = activityID(activity.Timestamp)
	}
	activities, err := s.ListActivities(rootID)
	if err != nil {
		return err
	}
	activities = append(activities, activity)
	return writeJSONAtomic(s.activityPath(rootID), activities)
}

func writeJSONAtomic(path string, value any) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'))
}

func (s *Store) addSubthreadActivity(root models.Item, child models.Item, kind, result string, actor models.Actor) error {
	return s.appendActivity(root.ID, models.Activity{
		ID:         activityID(time.Now().UTC()),
		Type:       kind,
		ChildID:    child.ID,
		ChildTitle: child.Title,
		Result:     result,
		Actor:      actor,
		Timestamp:  time.Now().UTC(),
	})
}

// recordGoalChildTurn runs under the item mutation lock. Only turns written
// during an active root goal create notifications; rearming cannot replay them.
func (s *Store) recordGoalChildTurn(child models.Item) error {
	if child.Parent == "" {
		return nil
	}
	owner, err := s.GetItem(child.Parent)
	if err != nil {
		return err
	}
	if owner.Parent != "" || owner.Mode != models.AgentModeGoal || owner.Goal == nil {
		return nil
	}
	turn := child.Turns[len(child.Turns)-1]
	return s.appendActivity(owner.ID, models.Activity{
		Type: ActivitySubthreadTurn, ChildID: child.ID, ChildTitle: child.Title,
		Actor: turn.Actor, Timestamp: turn.Timestamp, TurnContent: turn.Content,
		GoalStartedAt: owner.Goal.StartedAt,
	})
}

// recoverGoalChildTurns repairs a crash between persisting a child reply and
// appending its notification. The item turns are authoritative. Both handled
// and pending journal entries count as delivered/recorded, so recovery never
// recreates a consumed notification. Caller holds the item mutation lock.
func (s *Store) recoverGoalChildTurns(owner models.Item, activities []models.Activity) ([]models.Activity, error) {
	if owner.Parent != "" || owner.Mode != models.AgentModeGoal || owner.Goal == nil {
		return activities, nil
	}
	type turnKey struct {
		child     string
		timestamp time.Time
		actor     models.Actor
	}
	seen := make(map[turnKey]bool)
	for _, a := range activities {
		if a.Type == ActivitySubthreadTurn && a.GoalStartedAt.Equal(owner.Goal.StartedAt) {
			seen[turnKey{a.ChildID, a.Timestamp.UTC(), a.Actor}] = true
		}
	}
	items, err := s.ListItems(ListOpts{Parent: &owner.ID})
	if err != nil {
		return nil, err
	}
	changed := false
	for _, child := range items {
		if child.Parent != owner.ID {
			continue
		}
		for _, turn := range child.Turns {
			key := turnKey{child.ID, turn.Timestamp.UTC(), turn.Actor}
			if turn.Timestamp.Before(owner.Goal.StartedAt) || seen[key] {
				continue
			}
			activities = append(activities, models.Activity{
				ID: activityID(turn.Timestamp), Type: ActivitySubthreadTurn,
				ChildID: child.ID, ChildTitle: child.Title,
				Actor: turn.Actor, Timestamp: turn.Timestamp,
				TurnContent: turn.Content, GoalStartedAt: owner.Goal.StartedAt,
			})
			seen[key] = true
			changed = true
		}
	}
	if changed {
		sort.SliceStable(activities, func(i, j int) bool { return activities[i].Timestamp.Before(activities[j].Timestamp) })
		if err := writeJSONAtomic(s.activityPath(owner.ID), activities); err != nil {
			return nil, err
		}
	}
	return activities, nil
}
