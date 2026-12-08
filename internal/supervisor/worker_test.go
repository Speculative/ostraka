package supervisor

import (
	"strings"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

func TestParallelWorkersReportToOrdinaryParent(t *testing.T) {
	h := &goalHarness{calls: make(chan goalCall, 8)}
	s, st := newStoreBackedSupervisor(t, h)
	root, err := st.CreateItem(models.ChannelInbox, "parent", "", models.TypeThread, models.StatusPendingAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	defer s.Shutdown()
	parent := nextGoalCall(t, h)
	if parent.id != root.ID || !strings.Contains(parent.prompt, "worker start") {
		t.Fatalf("unexpected parent dispatch: %+v", parent)
	}

	children := make(map[string]bool)
	for _, title := range []string{"reader one", "reader two"} {
		child, err := st.CreateSubthread(root.ID, title, "", models.TypeThread, models.StatusPendingUser)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.StartWorker(root.ID, child.ID, "Inspect "+title, models.AgentModeChat); err != nil {
			t.Fatal(err)
		}
		children[child.ID] = true
	}
	first, second := nextGoalCall(t, h), nextGoalCall(t, h)
	for _, call := range []goalCall{first, second} {
		if !children[call.id] || !strings.Contains(call.prompt, "Execution mode: CHAT") ||
			!strings.Contains(call.prompt, "Inspect reader") || !strings.Contains(call.prompt, root.ID) {
			t.Fatalf("unexpected worker dispatch: %+v", call)
		}
		delete(children, call.id)
	}
	if _, err := st.AddTurn(first.id, models.ActorAgent, "Found the answer."); err != nil {
		t.Fatal(err)
	}
	close(first.release)
	if err := st.StopWorker(root.ID, second.id); err != nil {
		t.Fatal(err)
	}
	// The parent is still running, so both outcomes can arrive before it yields.
	waitForWorkerOutcome := func(id, outcome string) {
		t.Helper()
		awaitWorkerCondition(t, func() bool {
			item, err := st.GetItem(id)
			return err == nil && item.Delegation.Outcome == outcome && item.Mode == models.AgentModeCode
		})
	}
	waitForWorkerOutcome(first.id, "replied")
	waitForWorkerOutcome(second.id, "stopped")
	if _, err := st.AddTurn(root.ID, models.ActorAgent, "Waiting for the worker results."); err != nil {
		t.Fatal(err)
	}
	close(parent.release)

	followup := nextGoalCall(t, h)
	if followup.id != root.ID || !strings.Contains(followup.prompt, "Found the answer.") ||
		!strings.Contains(followup.prompt, "result=stopped") {
		t.Fatalf("unexpected follow-up: %+v", followup)
	}
	if _, err := st.AddTurn(root.ID, models.ActorAgent, "Worker results reviewed."); err != nil {
		t.Fatal(err)
	}
	close(followup.release)
	awaitWorkerCondition(t, func() bool {
		pending, err := st.PendingActivities(root.ID)
		return err == nil && len(pending) == 0
	})
}

func awaitWorkerCondition(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for worker state")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCodeWorkersShareOnlyTheirParentsWriteSlot(t *testing.T) {
	h := &goalHarness{calls: make(chan goalCall, 8)}
	s, st := newStoreBackedSupervisor(t, h)
	parent, err := st.CreateItem(models.ChannelInbox, "parent", "", models.TypeThread, models.StatusPendingAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	defer s.Shutdown()
	parentCall := nextGoalCall(t, h)
	if parentCall.id != parent.ID || !strings.Contains(parentCall.prompt, "--mode code") {
		t.Fatalf("unexpected parent dispatch: %+v", parentCall)
	}
	unrelated, err := st.CreateItem(models.ChannelInbox, "other writer", "", models.TypeThread, models.StatusPendingAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	s.Enqueue(unrelated.ID)

	assignments := make(map[string]string)
	for _, path := range []string{"alpha.go", "beta.go"} {
		child, err := st.CreateSubthreadBy(parent.ID, path, "", models.TypeThread, models.StatusPendingUser, models.ActorAgent)
		if err != nil {
			t.Fatal(err)
		}
		assignment := "Edit " + path
		if _, err := st.StartWorker(parent.ID, child.ID, assignment, models.AgentModeCode); err != nil {
			t.Fatal(err)
		}
		assignments[child.ID] = assignment
		s.Enqueue(child.ID)
	}
	first, second := nextGoalCall(t, h), nextGoalCall(t, h)
	for _, call := range []goalCall{first, second} {
		assignment, found := assignments[call.id]
		if !found || !strings.Contains(call.prompt, assignment) ||
			!strings.Contains(call.prompt, "Execution mode: CODE.") ||
			!strings.Contains(call.prompt, "shared checkout") {
			t.Fatalf("unexpected writer dispatch: %+v", call)
		}
		delete(assignments, call.id)
	}

	// Park the parent so its outcome notifications cannot wake it during
	// this test. The still-running workers must retain their write scope.
	if _, err := st.SetStatus(parent.ID, models.StatusBacklog); err != nil {
		t.Fatal(err)
	}
	close(parentCall.release)
	awaitWorkerCondition(t, func() bool {
		item, err := st.GetItem(parent.ID)
		return err == nil && item.DispatchAcknowledgedAt.IsZero()
	})
	s.Enqueue(unrelated.ID)
	select {
	case call := <-h.calls:
		t.Fatalf("dispatch while the workers own the write slot: %+v", call)
	case <-time.After(100 * time.Millisecond):
	}

	close(first.release)
	close(second.release)
	if call := nextGoalCall(t, h); call.id != unrelated.ID {
		t.Fatalf("dispatch after workers settled = %s, want %s", call.id, unrelated.ID)
	} else {
		close(call.release)
	}
}

func TestGoalWorkerStopAndCtrlC(t *testing.T) {
	h := &goalHarness{calls: make(chan goalCall, 8)}
	s, st := newStoreBackedSupervisor(t, h)
	root, err := st.CreateItem(models.ChannelInbox, "goal", "", models.TypeThread, models.StatusActive, "")
	if err != nil {
		t.Fatal(err)
	}
	root = armGoal(t, st, root)
	s.Start()
	defer s.Shutdown()
	parent := nextGoalCall(t, h)
	if parent.id != root.ID {
		t.Fatalf("unexpected goal dispatch: %+v", parent)
	}
	for _, title := range []string{"first", "second"} {
		child, err := st.CreateSubthreadBy(root.ID, title, "", models.TypeThread, models.StatusPendingUser, models.ActorAgent)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.StartWorker(root.ID, child.ID, title, models.AgentModeCode); err != nil {
			t.Fatal(err)
		}
		s.Enqueue(child.ID)
	}
	first, second := nextGoalCall(t, h), nextGoalCall(t, h)
	if err := st.StopWorker(root.ID, first.id); err != nil {
		t.Fatal(err)
	}
	awaitWorkerCondition(t, func() bool {
		item, err := st.GetItem(first.id)
		return err == nil && item.Delegation.Outcome == "stopped"
	})
	if s.DispatchesPaused() {
		t.Fatal("parent stop paused the goal")
	}
	if err := s.InterruptItem(second.id); err != nil {
		t.Fatal(err)
	}
	if !s.DispatchesPaused() {
		t.Fatal("Ctrl+C on a running worker did not preserve the goal pause")
	}
	awaitWorkerCondition(t, func() bool {
		item, err := st.GetItem(second.id)
		return err == nil && item.Delegation.Outcome == "interrupted"
	})
	owner, err := st.GetItem(root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if owner.DispatchAcknowledgedAt.IsZero() || owner.Goal == nil || !owner.Goal.Paused {
		t.Fatalf("goal owner was interrupted or lost its pause: %+v", owner)
	}
	close(parent.release)
	awaitWorkerCondition(t, func() bool {
		item, err := st.GetItem(root.ID)
		return err == nil && item.DispatchAcknowledgedAt.IsZero()
	})
	if s.ToggleDispatchPause() {
		t.Fatal("goal did not resume")
	}
	next := nextGoalCall(t, h)
	if next.id != root.ID || !strings.Contains(next.prompt, "result=stopped") ||
		!strings.Contains(next.prompt, "result=interrupted") {
		t.Fatalf("goal continuation did not get both worker outcomes: %+v", next)
	}
}
