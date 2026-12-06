package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/Speculative/ostraka/internal/store"
)

func TestNewRetainsOrphanedLiveTraceAsInterrupted(t *testing.T) {
	root := filepath.Join(t.TempDir(), ".ostraka")
	st, err := store.NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(supervisorDir(root), 0755); err != nil {
		t.Fatal(err)
	}
	item, err := st.CreateItem(models.ChannelInbox, "trace", "body", models.TypeThread, models.StatusAgentAcknowledged, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(livePath(root, item.ID), []byte("orphaned output\n"), 0644); err != nil {
		t.Fatal(err)
	}

	s := New(root)
	traces, err := st.ListPartialTraces(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(traces) != 1 || traces[0].Status != "interrupted" || traces[0].Content != "orphaned output\n" {
		t.Fatalf("recovered traces = %+v", traces)
	}
	activities, err := st.ListActivities(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(activities) != 1 || activities[0].Type != store.ActivityAgentInterrupted {
		t.Fatalf("recovered activities = %+v", activities)
	}
	if got := ReadLive(root, item.ID); got != "" {
		t.Fatalf("orphaned live trace survived recovery: %q", got)
	}
	s.Shutdown()
}

type emittingTraceHarness struct {
	noModelDiscovery
	store        *store.Store
	itemID       string
	post         bool
	err          error
	trailingText string
}

func (h *emittingTraceHarness) RunTurn(_ context.Context, _ string, _ string, _ string, _ string, onEvent func(string)) (TurnResult, error) {
	onEvent("thinking")
	onEvent("tool output")
	if h.post {
		if _, err := h.store.AddTurn(h.itemID, models.ActorAgent, "answer"); err != nil {
			return TurnResult{}, err
		}
	}
	return TurnResult{SessionID: "trace-session", TrailingText: h.trailingText}, h.err
}

func TestDispatchRetainsPartialTraceAndLinksPostedTurn(t *testing.T) {
	h := &emittingTraceHarness{post: true, trailingText: "redundant provider reply"}
	s, st := newStoreBackedSupervisor(t, h)
	item, err := st.CreateItem(models.ChannelInbox, "trace", "body", models.TypeThread, models.StatusPendingAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	h.store, h.itemID = st, item.ID

	s.dispatch(enqueueMsg{itemID: item.ID})

	updated, err := st.GetItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	traces, err := st.ListPartialTraces(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(traces) != 1 || traces[0].Status != "completed" || traces[0].Content != "thinking\ntool output" {
		t.Fatalf("traces = %+v", traces)
	}
	if len(updated.Turns) != 1 || updated.Turns[0].Content != "answer" || !traces[0].TurnTimestamp.Equal(updated.Turns[0].Timestamp) {
		t.Fatalf("trace turn timestamp = %v, turns = %+v", traces[0].TurnTimestamp, updated.Turns)
	}
	if got := ReadLive(s.root, item.ID); got != "" {
		t.Fatalf("live log survived dispatch: %q", got)
	}
}

func TestDispatchRecoversReplyWithReviewAndLinksTrace(t *testing.T) {
	h := &emittingTraceHarness{trailingText: "Recovered answer.\n\nSecond paragraph."}
	s, st := newStoreBackedSupervisor(t, h)
	item, err := st.CreateItem(models.ChannelInbox, "trace", "body", models.TypeThread, models.StatusPendingAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	review, err := st.CreateReview(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	thread, err := st.CreateReviewThread(review.ID, nil, models.ActorUser, "Why did this change?")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddReviewReply(review.ID, thread.Number, models.ActorAgent, "Review thread answer."); err != nil {
		t.Fatal(err)
	}

	s.dispatch(enqueueMsg{itemID: item.ID})

	updated, err := st.GetItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Status != models.StatusPendingUser || len(updated.Turns) != 1 {
		t.Fatalf("status = %s, turns = %+v", updated.Status, updated.Turns)
	}
	reply := updated.Turns[0]
	if reply.Actor != models.ActorAgent || !strings.HasPrefix(reply.Content, h.trailingText) ||
		!strings.Contains(reply.Content, "Review thread answer.") {
		t.Fatalf("recovered reply = %+v", reply)
	}
	traces, err := st.ListPartialTraces(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(traces) != 1 || traces[0].Status != "completed" || !traces[0].TurnTimestamp.Equal(reply.Timestamp) {
		t.Fatalf("traces = %+v, reply timestamp = %v", traces, reply.Timestamp)
	}
}

func TestDispatchRetainsStandaloneTraceWhenNoTurnWasPosted(t *testing.T) {
	h := &emittingTraceHarness{}
	s, st := newStoreBackedSupervisor(t, h)
	item, err := st.CreateItem(models.ChannelInbox, "trace", "body", models.TypeThread, models.StatusPendingAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	s.dispatch(enqueueMsg{itemID: item.ID})

	updated, err := st.GetItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	traces, err := st.ListPartialTraces(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.Turns) != 0 || len(traces) != 1 || !traces[0].TurnTimestamp.IsZero() || traces[0].Status != "completed" {
		t.Fatalf("standalone trace = %+v, item turns = %+v", traces, updated.Turns)
	}
}

func TestFailedDispatchRetainsStandaloneTraceWhenNoTurnWasPosted(t *testing.T) {
	h := &emittingTraceHarness{err: context.DeadlineExceeded, trailingText: "unfinished provider reply"}
	s, st := newStoreBackedSupervisor(t, h)
	item, err := st.CreateItem(models.ChannelInbox, "trace", "body", models.TypeThread, models.StatusPendingAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	s.dispatch(enqueueMsg{itemID: item.ID})

	traces, err := st.ListPartialTraces(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(traces) != 1 || !traces[0].TurnTimestamp.IsZero() || traces[0].Status != "failed" {
		t.Fatalf("failed standalone trace = %+v", traces)
	}
}

type noOutputHarness struct {
	noModelDiscovery
	err error
}

func (h *noOutputHarness) RunTurn(_ context.Context, _ string, _ string, _ string, _ string, _ func(string)) (TurnResult, error) {
	return TurnResult{SessionID: "no-output-session"}, h.err
}

func TestNoOutputRunRecordsNoFinalResponseMarker(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "completed", err: nil},
		{name: "failed", err: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &noOutputHarness{err: tc.err}
			s, st := newStoreBackedSupervisor(t, h)
			item, err := st.CreateItem(models.ChannelInbox, "trace", "body", models.TypeThread, models.StatusPendingAgent, "")
			if err != nil {
				t.Fatal(err)
			}
			s.dispatch(enqueueMsg{itemID: item.ID})

			activities, err := st.ListActivities(item.ID)
			if err != nil {
				t.Fatal(err)
			}
			ended := false
			for _, activity := range activities {
				if activity.Type == store.ActivityAgentEndedWithoutFinalResponse {
					ended = true
					break
				}
			}
			if !ended {
				t.Fatalf("no-output activities = %+v", activities)
			}
		})
	}
}

type blockingTraceHarness struct {
	noModelDiscovery
	running chan struct{}
	once    bool
}

func (h *blockingTraceHarness) RunTurn(ctx context.Context, _ string, _ string, _ string, _ string, onEvent func(string)) (TurnResult, error) {
	onEvent("partial before interrupt")
	if !h.once {
		h.once = true
		close(h.running)
	}
	<-ctx.Done()
	return TurnResult{SessionID: "interrupted-session", TrailingText: "unfinished provider reply"}, nil
}

func TestInterruptRetainsTraceAndAddsActivity(t *testing.T) {
	h := &blockingTraceHarness{running: make(chan struct{})}
	s, st := newStoreBackedSupervisor(t, h)
	item, err := st.CreateItem(models.ChannelInbox, "trace", "body", models.TypeThread, models.StatusPendingAgent, "")
	if err != nil {
		t.Fatal(err)
	}
	s.Start()
	s.Enqueue(item.ID)
	select {
	case <-h.running:
	case <-time.After(2 * time.Second):
		t.Fatal("harness never started")
	}
	if err := s.Interrupt(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, busy := s.Busy(); !busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("interrupted dispatch did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	s.Shutdown()

	traces, err := st.ListPartialTraces(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(traces) != 1 || traces[0].Status != "interrupted" || !traces[0].TurnTimestamp.IsZero() {
		t.Fatalf("traces = %+v", traces)
	}
	activities, err := st.ListActivities(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	interrupted := false
	for _, activity := range activities {
		if activity.Type == store.ActivityAgentInterrupted {
			interrupted = true
			break
		}
	}
	if !interrupted {
		t.Fatalf("activities = %+v", activities)
	}
}
