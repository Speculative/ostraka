package store

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

func goalStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func goalTestItem(t *testing.T, s *Store, parent string) models.Item {
	t.Helper()
	item, err := s.CreateItem(models.ChannelInbox, "work", "body", models.TypeThread, models.StatusActive, parent)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func TestGoalCapturesInitiatingTurnAndEndsByOwnerID(t *testing.T) {
	s := goalStore(t)
	item := goalTestItem(t, s, "")
	other := goalTestItem(t, s, "")
	if _, err := s.SetMode(item.ID, models.AgentModeGoal); err != nil {
		t.Fatal(err)
	}
	armed, found, err := s.GoalItem()
	if err != nil || !found || armed.Goal != nil {
		t.Fatalf("armed = %+v, %v, %v", armed, found, err)
	}
	if ok, err := s.AcknowledgeDispatch(item.ID, time.Time{}); err != nil || ok {
		t.Fatalf("armed dispatch = %v, %v", ok, err)
	}
	if _, err := s.AddTurn(item.ID, models.ActorUser, "\nFinish this exact goal.\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTurn(item.ID, models.ActorUser, "Later steering"); err != nil {
		t.Fatal(err)
	}
	item, err = s.GetItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Goal == nil || item.Goal.Prompt != "\nFinish this exact goal.\n" || !item.Goal.StartedAt.Equal(item.Turns[0].Timestamp) {
		t.Fatalf("goal = %+v prompt=%q turn time=%s", item.Goal, item.Goal.Prompt, item.Turns[0].Timestamp)
	}
	if _, err := s.EndGoal(other.ID); err == nil {
		t.Fatal("wrong item ended goal")
	}
	oldGoal := item.Goal.StartedAt
	if _, err := s.EndGoal(item.ID); err != nil {
		t.Fatal(err)
	}
	if ready, err := s.AcknowledgeDispatch(item.ID, oldGoal); err != nil || ready {
		t.Fatalf("cancelled goal admitted = %v, %v", ready, err)
	}
	if _, err := s.SetMode(item.ID, models.AgentModeGoal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTurn(item.ID, models.ActorUser, "New goal"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AcknowledgeDispatch(item.ID, oldGoal); err != nil || ok {
		t.Fatalf("old generation admitted = %v, %v", ok, err)
	}
	if err := s.SetGoalPaused(item.ID, oldGoal, true); err != nil {
		t.Fatal(err)
	}
	current, err := s.GetItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Goal == nil || current.Goal.Paused {
		t.Fatal("old generation paused its replacement")
	}
}

func TestConcurrentGoalArmingHasOneOwner(t *testing.T) {
	s := goalStore(t)
	first, second := goalTestItem(t, s, ""), goalTestItem(t, s, "")
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, id := range []string{first.ID, second.ID} {
		wg.Go(func() {
			independent := &Store{Root: s.Root}
			_, err := independent.SetMode(id, models.AgentModeGoal)
			results <- err
		})
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("got %d successful goal owners", successes)
	}
	if _, found, err := s.GoalItem(); err != nil || !found {
		t.Fatalf("owner = %v, %v", found, err)
	}
}

func TestGoalSubmissionRequiresLiveItem(t *testing.T) {
	for _, status := range []models.Status{models.StatusBacklog, models.StatusProposed, models.StatusArchived} {
		t.Run(string(status), func(t *testing.T) {
			s := goalStore(t)
			item, err := s.CreateItem(models.ChannelInbox, "parked", "body", models.TypeThread, status, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.SetMode(item.ID, models.AgentModeGoal); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AddTurn(item.ID, models.ActorUser, "start work"); err == nil || !strings.Contains(err.Error(), "goal mode requires a live item") {
				t.Fatalf("goal submission error = %v", err)
			}
			saved, err := s.GetItem(item.ID)
			if err != nil {
				t.Fatal(err)
			}
			if saved.Status != status || saved.Mode != models.AgentModeGoal || saved.Goal != nil || len(saved.Turns) != 0 {
				t.Fatalf("rejected submission changed item: %+v", saved)
			}
			if _, err := s.SetStatus(item.ID, models.StatusActive); err != nil {
				t.Fatal(err)
			}
			started, err := s.AddTurn(item.ID, models.ActorUser, "start work")
			if err != nil {
				t.Fatal(err)
			}
			if started.Status != models.StatusPendingAgent || started.Goal == nil || started.Goal.Prompt != "start work" {
				t.Fatalf("live item did not start goal: %+v", started)
			}
		})
	}
}

func TestGoalDispatchMembershipAndDelegation(t *testing.T) {
	s := goalStore(t)
	root := goalTestItem(t, s, "")
	other := goalTestItem(t, s, "")
	if _, err := s.SetMode(root.ID, models.AgentModeGoal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTurn(root.ID, models.ActorUser, "Delegate work"); err != nil {
		t.Fatal(err)
	}
	child, err := s.CreateSubthreadBy(root.ID, "delegate", "do work", models.TypeThread, models.StatusActive, models.ActorAgent)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := s.CreateSubthreadBy(root.ID, "question", "pick one", models.TypeThread, models.StatusPendingUser, models.ActorAgent)
	if err != nil {
		t.Fatal(err)
	}
	if child.Status != models.StatusPendingAgent || decision.Status != models.StatusPendingUser {
		t.Fatalf("delegate/decision = %s/%s", child.Status, decision.Status)
	}
	if _, err := s.SetStatus(other.ID, models.StatusPendingAgent); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AcknowledgeDispatch(other.ID, time.Time{}); err != nil || ok {
		t.Fatalf("unrelated root admitted = %v, %v", ok, err)
	}
	if ok, err := s.AcknowledgeDispatch(child.ID, time.Time{}); err != nil || !ok {
		t.Fatalf("delegate admitted = %v, %v", ok, err)
	}
	for _, action := range []func() error{
		func() error { _, err := s.SetStatus(root.ID, models.StatusBacklog); return err },
		func() error { return s.DeleteItem(root.ID) },
		func() error { _, err := s.ReparentItem(root.ID, other.ID, true); return err },
	} {
		if err := action(); err == nil || !strings.Contains(err.Error(), "end goal mode") {
			t.Fatalf("goal lifecycle change = %v", err)
		}
	}
	if _, err := s.EndGoal(root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetMode(child.ID, models.AgentModeGoal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTurn(child.ID, models.ActorUser, "Child-only work"); err != nil {
		t.Fatal(err)
	}
	owner, _, _ := s.GoalItem()
	if GoalAllows(owner, decision) || GoalAllows(owner, root) || !GoalAllows(owner, child) {
		t.Fatal("child goal escaped its item")
	}
	sibling, err := s.CreateSubthreadBy(child.ID, "sibling", "do work", models.TypeThread, models.StatusActive, models.ActorAgent)
	if err != nil {
		t.Fatal(err)
	}
	if sibling.Status != models.StatusPendingAgent {
		t.Fatalf("sibling status = %s, want queued", sibling.Status)
	}
	if ok, err := s.AcknowledgeDispatch(sibling.ID, time.Time{}); err != nil || ok {
		t.Fatalf("sibling admitted during child goal = %v, %v", ok, err)
	}
}

func TestConcurrentGoalActivityWritesPreserveDecisions(t *testing.T) {
	s := goalStore(t)
	item := goalTestItem(t, s, "")
	if err := s.AddActivity(item.ID, models.Activity{ID: "initial", Type: ActivitySubthreadClosed, Actor: models.ActorUser}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errors := make(chan error, 25)
	for range 24 {
		wg.Go(func() {
			independent := &Store{Root: s.Root}
			errors <- independent.AddActivity(item.ID, models.Activity{Type: ActivitySubthreadClosed, Actor: models.ActorUser})
		})
	}
	wg.Go(func() { errors <- s.MarkActivitiesHandled(item.ID, []string{"initial"}) })
	wg.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	activities, err := s.ListActivities(item.ID)
	if err != nil || len(activities) != 25 {
		t.Fatalf("activities = %d, %v", len(activities), err)
	}
	if !activities[0].Handled {
		t.Fatal("marking was lost to a concurrent append")
	}
	pending, err := s.PendingActivities(item.ID)
	if err != nil || len(pending) != 24 {
		t.Fatalf("pending decisions = %d, %v", len(pending), err)
	}
}

func TestGoalChildTurnNotificationsAreScopedAndConsumedByID(t *testing.T) {
	s := goalStore(t)
	root := goalTestItem(t, s, "")
	child := goalTestItem(t, s, root.ID)
	if _, err := s.AddTurn(child.ID, models.ActorAgent, "before goal"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetMode(root.ID, models.AgentModeGoal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTurn(child.ID, models.ActorAgent, "armed only"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTurn(root.ID, models.ActorUser, "goal one"); err != nil {
		t.Fatal(err)
	}
	for _, actor := range []models.Actor{models.ActorAgent, models.ActorUser} {
		if _, err := s.AddTurn(child.ID, actor, string(actor)+" result"); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := s.PendingActivities(root.ID)
	if err != nil || len(pending) != 3 { // user child creation plus two turns
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	var turns []models.Activity
	for _, a := range pending {
		if a.Type == ActivitySubthreadTurn {
			turns = append(turns, a)
		}
	}
	if len(turns) != 2 || turns[0].TurnContent != "agent result" || turns[1].TurnContent != "user result" {
		t.Fatalf("turns = %+v", turns)
	}
	if err := s.MarkActivitiesHandled(root.ID, []string{turns[0].ID}); err != nil {
		t.Fatal(err)
	}
	// A turn arriving after the captured batch must remain unhandled.
	if _, err := s.AddTurn(child.ID, models.ActorAgent, "late result"); err != nil {
		t.Fatal(err)
	}
	pending, err = s.PendingActivities(root.ID)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, a := range pending {
		if a.Type == ActivitySubthreadTurn {
			count++
			if a.ID == turns[0].ID {
				t.Fatal("consumed turn reappeared")
			}
		}
	}
	if count != 2 {
		t.Fatalf("remaining turns = %d", count)
	}
	if _, err := s.EndGoal(root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetMode(root.ID, models.AgentModeGoal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTurn(root.ID, models.ActorUser, "goal two"); err != nil {
		t.Fatal(err)
	}
	pending, err = s.PendingActivities(root.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range pending {
		if a.Type == ActivitySubthreadTurn {
			t.Fatal("previous goal turn leaked into new goal")
		}
	}
	if _, err := s.SetStatusBy(child.ID, models.StatusArchived, models.ActorAgent); err != nil {
		t.Fatal(err)
	}
	pending, err = s.PendingActivities(root.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range pending {
		if a.Type == ActivitySubthreadClosed {
			t.Fatal("agent closure became pending")
		}
	}
}

func TestChildOwnedGoalDoesNotNotifyItsParent(t *testing.T) {
	s := goalStore(t)
	root := goalTestItem(t, s, "")
	child := goalTestItem(t, s, root.ID)
	if _, err := s.SetMode(child.ID, models.AgentModeGoal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTurn(child.ID, models.ActorUser, "isolated goal"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTurn(child.ID, models.ActorAgent, "result"); err != nil {
		t.Fatal(err)
	}
	activities, err := s.ListActivities(root.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range activities {
		if a.Type == ActivitySubthreadTurn {
			t.Fatal("isolated goal turn notified parent")
		}
	}
}

func TestGoalRecoversChildTurnWrittenBeforeNotification(t *testing.T) {
	s := goalStore(t)
	root := goalTestItem(t, s, "")
	if _, err := s.SetMode(root.ID, models.AgentModeGoal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTurn(root.ID, models.ActorUser, "recover replies"); err != nil {
		t.Fatal(err)
	}
	child, err := s.CreateItemWithGroupBy(models.ChannelInbox, "child", "body", models.TypeThread, models.StatusPendingUser, root.ID, "", models.ActorAgent)
	if err != nil {
		t.Fatal(err)
	}
	// Inject the exact on-disk state at the crash boundary: the child turn
	// write completed but the notification write has not happened.
	child.Turns = append(child.Turns, models.Turn{
		Actor: models.ActorAgent, Timestamp: time.Now().UTC(), Content: "surviving reply",
	})
	if err := WriteItem(child, s.itemPath(child)); err != nil {
		t.Fatal(err)
	}
	// Reopen the store as a new process would; recover without any in-memory
	// state from the writer. Include archived direct children in recovery.
	if _, err := s.SetStatusBy(child.ID, models.StatusArchived, models.ActorAgent); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewStore(s.Root)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := reopened.PendingActivities(root.ID)
	if err != nil || len(pending) != 1 || pending[0].TurnContent != "surviving reply" {
		t.Fatalf("recovered batch = %+v, %v", pending, err)
	}
	id := pending[0].ID
	again, err := reopened.PendingActivities(root.ID)
	if err != nil || len(again) != 1 || again[0].ID != id {
		t.Fatalf("recovery duplicated notification: %+v, %v", again, err)
	}
	if err := reopened.MarkActivitiesHandled(root.ID, []string{id}); err != nil {
		t.Fatal(err)
	}
	reopened, err = NewStore(s.Root)
	if err != nil {
		t.Fatal(err)
	}
	pending, err = reopened.PendingActivities(root.ID)
	if err != nil || len(pending) != 0 {
		t.Fatalf("handled notification replayed after restart: %+v, %v", pending, err)
	}
}

func TestGoalCancellationRacesChildTurnAndRejectsOldAdmission(t *testing.T) {
	s := goalStore(t)
	root := goalTestItem(t, s, "")
	child := goalTestItem(t, s, root.ID)
	if _, err := s.SetMode(root.ID, models.AgentModeGoal); err != nil {
		t.Fatal(err)
	}
	root, err := s.AddTurn(root.ID, models.ActorUser, "old goal")
	if err != nil {
		t.Fatal(err)
	}
	old := root.Goal.StartedAt
	start := make(chan struct{})
	results := make(chan error, 2)
	go func() {
		<-start
		_, err := s.AddTurn(child.ID, models.ActorAgent, "racing old reply")
		results <- err
	}()
	go func() {
		<-start
		_, err := s.EndGoal(root.ID)
		results <- err
	}()
	close(start)
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetMode(root.ID, models.AgentModeGoal); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTurn(root.ID, models.ActorUser, "replacement goal"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AcknowledgeDispatch(root.ID, old); err != nil || ok {
		t.Fatalf("old admission accepted: %v, %v", ok, err)
	}
	pending, err := s.PendingActivities(root.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range pending {
		if a.Type == ActivitySubthreadTurn {
			t.Fatalf("old child reply entered replacement goal: %+v", a)
		}
	}
}

func TestDispatchTimingSurvivesConcurrentUserTurn(t *testing.T) {
	s := goalStore(t)
	item := goalTestItem(t, s, "")
	if _, err := s.SetStatus(item.ID, models.StatusPendingAgent); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AcknowledgeDispatch(item.ID, time.Time{}); err != nil || !ok {
		t.Fatalf("ack: %v %v", ok, err)
	}
	acked, err := s.GetItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if acked.DispatchAcknowledgedAt.IsZero() {
		t.Fatal("missing acknowledgment")
	}
	if _, err := s.AddTurn(item.ID, models.ActorUser, "while running"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AcknowledgeDispatch(item.ID, time.Time{}); err != nil || ok {
		t.Fatalf("second admission while first is acknowledged: %v, %v", ok, err)
	}
	item, err = s.AddTurn(item.ID, models.ActorAgent, "done")
	if err != nil {
		t.Fatal(err)
	}
	item, err = s.GetItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	reply := item.Turns[len(item.Turns)-1]
	user := item.Turns[len(item.Turns)-2]
	if !reply.AcknowledgedAt.Equal(acked.DispatchAcknowledgedAt) || !reply.Timestamp.After(user.Timestamp) || !reply.ConversationTime().Before(user.ConversationTime()) {
		t.Fatalf("reply %+v user %+v", reply, user)
	}
	if item.Status != models.StatusPendingAgent {
		t.Fatal("reply consumed the newer dispatch request")
	}
	item, err = s.AddTurn(item.ID, models.ActorAgent, "a second reply during unwind")
	if err != nil {
		t.Fatal(err)
	}
	if !item.Turns[len(item.Turns)-1].AcknowledgedAt.IsZero() {
		t.Fatal("reused acknowledgment")
	}
	if err := s.FinishDispatch(item.ID, models.StatusPendingUser, false); err != nil {
		t.Fatal(err)
	}
	item, err = s.GetItem(item.ID)
	if err != nil || item.Status != models.StatusPendingAgent || !item.DispatchAcknowledgedAt.IsZero() {
		t.Fatalf("completion absorbed a newer request: %+v, %v", item, err)
	}
}

func TestEndedDispatchDoesNotReuseTiming(t *testing.T) {
	s := goalStore(t)
	item := goalTestItem(t, s, "")
	if _, err := s.SetStatus(item.ID, models.StatusPendingAgent); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.AcknowledgeDispatch(item.ID, time.Time{}); err != nil || !ok {
		t.Fatalf("ack: %v %v", ok, err)
	}
	if err := s.ClearDispatchAcknowledgment(item.ID); err != nil {
		t.Fatal(err)
	}
	item, err := s.AddTurn(item.ID, models.ActorAgent, "later manual reply")
	if err != nil {
		t.Fatal(err)
	}
	if !item.Turns[len(item.Turns)-1].AcknowledgedAt.IsZero() {
		t.Fatal("ended dispatch timing reused")
	}
}

func TestChildActivityWakeRespectsHoldAndManualStatus(t *testing.T) {
	s := goalStore(t)
	root := goalTestItem(t, s, "")
	child := goalTestItem(t, s, root.ID)
	closeChild := func(id string) {
		t.Helper()
		if _, err := s.ChangeStatusBy(id, models.StatusArchived, models.ActorUser); err != nil {
			t.Fatal(err)
		}
	}
	checkWake := func(snapshot models.Item, want bool) {
		t.Helper()
		if got, err := s.QueueChildActivity(snapshot); err != nil || got != want {
			t.Fatalf("child wake = %v, err = %v, want %v", got, err, want)
		}
	}
	readRoot := func() models.Item {
		t.Helper()
		item, err := s.GetItem(root.ID)
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	closeChild(child.ID)
	checkWake(root, true)
	ok, err := s.AcknowledgeDispatch(root.ID, time.Time{})
	if err != nil || !ok {
		t.Fatalf("acknowledge = %v, err = %v", ok, err)
	}
	if err := s.FinishDispatch(root.ID, models.StatusPendingAgent, true); err != nil {
		t.Fatal(err)
	}
	held := readRoot()
	checkWake(held, false)
	second := goalTestItem(t, s, root.ID)
	closeChild(second.ID)
	checkWake(held, true)
	if got := readRoot(); got.Status != models.StatusPendingAgent || got.DispatchHeld {
		t.Fatalf("new closure did not release hold: %+v", got)
	}

	// A stale root snapshot with unhandled closures cannot override a
	// subsequent explicit handoff. The events remain in the journal.
	if _, err := s.ChangeStatusBy(root.ID, models.StatusPendingUser, models.ActorUser); err != nil {
		t.Fatal(err)
	}
	checkWake(root, false)
	events, err := s.PendingActivities(root.ID)
	closed := 0
	for _, event := range events {
		if event.Type == ActivitySubthreadClosed {
			closed++
		}
	}
	if err != nil || closed != 2 {
		t.Fatalf("pending closure events = %v, err = %v", events, err)
	}
}

func TestDispatchAdmissionRejectsChangedModeWithoutConsumingRequest(t *testing.T) {
	s := goalStore(t)
	item := goalTestItem(t, s, "")
	if _, err := s.SetStatus(item.ID, models.StatusPendingAgent); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetMode(item.ID, models.AgentModeChat); err != nil {
		t.Fatal(err)
	}
	if got, err := s.AdmitDispatch(item.ID, models.AgentModeCode, time.Time{}); err != nil || got.ID != "" {
		t.Fatalf("stale code slot admitted: %+v, %v", got, err)
	}
	if got, err := s.AdmitDispatch(item.ID, models.AgentModeChat, time.Time{}); err != nil || got.Status != models.StatusAgentAcknowledged {
		t.Fatalf("saved chat request was lost: %+v, %v", got, err)
	}
}
