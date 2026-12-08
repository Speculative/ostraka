package store

import (
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

func TestQueuedWorkerStopPreservesUserTurnAndWakesParent(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent, err := st.CreateItem(models.ChannelInbox, "parent", "", models.TypeThread, models.StatusPendingUser, "")
	if err != nil {
		t.Fatal(err)
	}
	child, err := st.CreateSubthreadBy(parent.ID, "worker", "", models.TypeThread, models.StatusPendingUser, models.ActorAgent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartWorker(child.ID, child.ID, "invalid owner", models.AgentModeChat); err == nil {
		t.Fatal("accepted non-parent delegation")
	}
	queued, err := st.StartWorker(parent.ID, child.ID, "\nInspect the checkout.\n", models.AgentModeChat)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartWorker(parent.ID, child.ID, "duplicate", models.AgentModeChat); err == nil {
		t.Fatal("accepted a second outstanding request")
	}
	if _, err := st.AddTurn(child.ID, models.ActorUser, "Follow up separately."); err != nil {
		t.Fatal(err)
	}
	if err := st.StopWorker(parent.ID, child.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishWorker(child.ID, queued.Delegation.ID, "failed"); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetItem(child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != models.StatusPendingAgent || got.DispatchMode() != models.AgentModeCode ||
		got.Delegation.Outcome != "stopped" || got.Delegation.Assignment != queued.Delegation.Assignment {
		t.Fatalf("unexpected settled child: %+v, delegation: %+v", got, got.Delegation)
	}
	stale, err := st.AdmitScheduledDispatch(child.ID, models.AgentModeChat, time.Time{}, queued.Delegation.ID)
	if err != nil || stale.ID != "" {
		t.Fatalf("stale worker admitted: %+v, %v", stale, err)
	}
	if wake, err := st.QueueChildActivity(parent); err != nil || !wake {
		t.Fatalf("parent wake = %v, %v", wake, err)
	}
	events, err := st.PendingActivities(parent.ID)
	if err != nil || len(events) != 1 || events[0].ID != queued.Delegation.ID || events[0].Result != "stopped" {
		t.Fatalf("unexpected worker events: %+v, %v", events, err)
	}
}

func TestWorkerExecutionMode(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent, err := st.CreateItem(models.ChannelInbox, "parent", "", models.TypeThread, models.StatusPendingUser, "")
	if err != nil {
		t.Fatal(err)
	}
	child, err := st.CreateSubthreadBy(parent.ID, "worker", "", models.TypeThread, models.StatusPendingUser, models.ActorAgent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetMode(child.ID, models.AgentModeChat); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetMode(parent.ID, models.AgentModeChat); err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartWorker(parent.ID, child.ID, "Edit the code.", models.AgentModeCode); err == nil {
		t.Fatal("accepted CODE worker from a CHAT parent")
	}
	if _, err := st.SetMode(parent.ID, models.AgentModeCode); err != nil {
		t.Fatal(err)
	}
	if _, err := st.StartWorker(parent.ID, child.ID, "Start a goal.", models.AgentModeGoal); err == nil {
		t.Fatal("accepted GOAL worker")
	}
	queued, err := st.StartWorker(parent.ID, child.ID, "Edit the code.", models.AgentModeCode)
	if err != nil {
		t.Fatal(err)
	}
	admitted, err := st.AdmitScheduledDispatch(child.ID, models.AgentModeCode, time.Time{}, queued.Delegation.ID)
	if err != nil {
		t.Fatal(err)
	}
	if admitted.ID != child.ID || admitted.Mode != models.AgentModeChat || admitted.DispatchMode() != models.AgentModeCode {
		t.Fatalf("unexpected CODE worker snapshot: %+v", admitted)
	}
	if err := st.FinishWorker(child.ID, queued.Delegation.ID, "replied"); err != nil {
		t.Fatal(err)
	}
	settled, err := st.GetItem(child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if settled.DispatchMode() != models.AgentModeChat || settled.Delegation.Mode != models.AgentModeCode {
		t.Fatalf("worker mode leaked into regular mode: %+v", settled)
	}
	legacy := models.Item{Mode: models.AgentModeCode, Delegation: &models.Delegation{}}
	if legacy.DispatchMode() != models.AgentModeChat {
		t.Fatalf("legacy delegation dispatch mode = %s", legacy.DispatchMode())
	}
}

func TestGoalWorkerReplySurvivesEndingGoal(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent, err := st.CreateItem(models.ChannelInbox, "parent", "", models.TypeThread, models.StatusPendingUser, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetMode(parent.ID, models.AgentModeGoal); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddTurn(parent.ID, models.ActorUser, "Coordinate the worker."); err != nil {
		t.Fatal(err)
	}
	child, err := st.CreateSubthreadBy(parent.ID, "worker", "", models.TypeThread, models.StatusPendingUser, models.ActorAgent)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := st.StartWorker(parent.ID, child.ID, "Edit the code.", models.AgentModeCode)
	if err != nil {
		t.Fatal(err)
	}
	admitted, err := st.AdmitScheduledDispatch(child.ID, models.AgentModeCode, time.Time{}, worker.Delegation.ID)
	if err != nil || admitted.ID == "" {
		t.Fatalf("worker admission = %+v, %v", admitted, err)
	}
	if _, err := st.AddAgentTurnWithReviewBy(parent.ID, "A false parent reply.", child.ID); err == nil {
		t.Fatal("worker could post for its parent")
	}
	if _, err := st.AddAgentTurnWithReviewBy(child.ID, "A false worker reply.", parent.ID); err == nil {
		t.Fatal("parent could post for its worker")
	}
	const reply = "The code has been edited."
	if _, err := st.AddAgentTurnWithReviewBy(child.ID, reply, child.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishWorker(child.ID, worker.Delegation.ID, "replied"); err != nil {
		t.Fatal(err)
	}
	during, err := st.PendingActivities(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(during) != 2 || during[0].TurnContent != reply || during[1].TurnContent != "" {
		t.Fatalf("expected a goal child turn and a separate outcome without a repeated excerpt: %+v", during)
	}
	if _, err := st.EndGoal(parent.ID); err != nil {
		t.Fatal(err)
	}
	after, err := st.PendingActivities(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 || after[0].Type != ActivityWorkerFinished || after[0].TurnContent != reply {
		t.Fatalf("expected worker outcome with reply after goal ended: %+v", after)
	}
}

func TestConcurrentWorkerRepliesPreserveUserRequestsAndParentJournal(t *testing.T) {
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent, err := st.CreateItem(models.ChannelInbox, "parent", "", models.TypeThread, models.StatusPendingUser, "")
	if err != nil {
		t.Fatal(err)
	}
	var workers []models.Item
	for _, title := range []string{"first", "second", "third", "fourth"} {
		child, err := st.CreateSubthreadBy(parent.ID, title, "", models.TypeThread, models.StatusPendingUser, models.ActorAgent)
		if err != nil {
			t.Fatal(err)
		}
		worker, err := st.StartWorker(parent.ID, child.ID, title, models.AgentModeCode)
		if err != nil {
			t.Fatal(err)
		}
		if admitted, err := st.AdmitScheduledDispatch(child.ID, models.AgentModeCode, time.Time{}, worker.Delegation.ID); err != nil || admitted.ID == "" {
			t.Fatalf("worker admission = %+v, %v", admitted, err)
		}
		workers = append(workers, worker)
	}
	other, err := NewStore(st.Root)
	if err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	results := make(chan error, len(workers)*2)
	for _, worker := range workers {
		go func() {
			<-start
			if _, err := other.AddAgentTurnWithReviewBy(worker.ID, "Worker result.", worker.ID); err != nil {
				results <- err
				return
			}
			results <- other.FinishWorker(worker.ID, worker.Delegation.ID, "replied")
		}()
		go func() {
			<-start
			_, err := st.AddTurn(worker.ID, models.ActorUser, "Queue another turn.")
			results <- err
		}()
	}
	close(start)
	for range cap(results) {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	for _, worker := range workers {
		item, err := st.GetItem(worker.ID)
		if err != nil {
			t.Fatal(err)
		}
		if item.Status != models.StatusPendingAgent || len(item.Turns) != 2 || !item.DispatchAcknowledgedAt.IsZero() {
			t.Fatalf("worker reply or newer user request was lost: %+v", item)
		}
	}
	pending, err := st.PendingActivities(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != len(workers) {
		t.Fatalf("worker outcome was lost: %+v", pending)
	}
	for _, event := range pending {
		if event.Type != ActivityWorkerFinished || event.Result != "replied" || event.TurnContent != "Worker result." {
			t.Fatalf("invalid outcome: %+v", event)
		}
	}
}
