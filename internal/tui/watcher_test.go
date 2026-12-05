package tui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/store"
)

func TestStartWatcherSignalsForLiveProgress(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "supervisor"), 0755); err != nil {
		t.Fatal(err)
	}

	watchCh, err := startWatcher(root)
	if err != nil {
		t.Fatal(err)
	}

	livePath := filepath.Join(root, "supervisor", "live-item-1.txt")
	if err := os.WriteFile(livePath, []byte("working\n"), 0644); err != nil {
		t.Fatal(err)
	}

	select {
	case <-watchCh:
	case <-time.After(time.Second):
		t.Fatal("watcher did not signal for a live progress write")
	}
}

func TestStartWatcherSignalsForReviewReply(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "REVIEWS"), 0755); err != nil {
		t.Fatal(err)
	}
	watchCh, err := startWatcher(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "REVIEWS", "review.json"), []byte(`{"reply":"answer"}`), 0644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-watchCh:
	case <-time.After(time.Second):
		t.Fatal("watcher did not signal for review-only update")
	}
}

func TestStartWatcherSignalsForSharedDrafts(t *testing.T) {
	root := t.TempDir()
	watchCh, err := startWatcher(root)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.NewStore(root)
	if err != nil {
		t.Fatal(err)
	}
	// Drain store initialization events before testing draft-only changes.
	time.Sleep(50 * time.Millisecond)
	select {
	case <-watchCh:
	default:
	}
	for _, content := range []string{"first draft", "replacement draft", ""} {
		if err := s.SaveDraft("shared", content); err != nil {
			t.Fatal(err)
		}
		select {
		case <-watchCh:
		case <-time.After(time.Second):
			t.Fatalf("watcher did not signal for draft %q", content)
		}
		// Let the atomic-write burst finish before the next mutation.
		time.Sleep(50 * time.Millisecond)
		select {
		case <-watchCh:
		default:
		}
	}
}

func TestLiveWatcherRefreshDoesNotReloadItems(t *testing.T) {
	watchCh := make(chan watchEventMsg, 1)
	watchCh <- watchEventMsg{liveOnly: true}
	m := newModel(nil, watchCh, nil)
	m.itemsLoadGeneration = 12
	next, cmd := m.Update(watchEventMsg{liveOnly: true})
	if got := next.(model).itemsLoadGeneration; got != 12 {
		t.Fatalf("live refresh requested a full store load: generation %d", got)
	}
	if got := cmd(); got != (watchEventMsg{liveOnly: true}) {
		t.Fatalf("live refresh should only rearm watcher, got %T", got)
	}
}

func TestWatcherIgnoresDiagnosticsAndAtomicStaging(t *testing.T) {
	root := t.TempDir()
	supervisor := filepath.Join(root, "supervisor")
	if err := os.Mkdir(supervisor, 0755); err != nil {
		t.Fatal(err)
	}
	ch, err := startWatcher(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"debug.jsonl", "debug.jsonl.1", ".atomic-staging"} {
		if err := os.WriteFile(filepath.Join(supervisor, name), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case msg := <-ch:
		t.Fatalf("non-state writes triggered a refresh: %+v", msg)
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.WriteFile(filepath.Join(supervisor, "live-item.txt"), []byte("progress"), 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-ch:
		if !msg.liveOnly {
			t.Fatal("live progress requested a full store refresh")
		}
	case <-time.After(time.Second):
		t.Fatal("no live refresh")
	}
}
