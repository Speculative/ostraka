package tui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/Speculative/ostraka/internal/store"
)

func TestIndexQueriesDoNotTriggerWatcherRefreshes(t *testing.T) {
	s, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateItem(models.ChannelInbox, "Indexed item", "body", models.TypeThread, models.StatusActive, ""); err != nil {
		t.Fatal(err)
	}
	// Directory creation can produce one root event. The index files themselves
	// must live outside the watched state directories to avoid refresh loops.
	if err = os.MkdirAll(filepath.Join(s.Root, "cache"), 0700); err != nil {
		t.Fatal(err)
	}
	ch, err := startWatcher(s.Root)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err = s.ListItemSummaries(store.ListOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case event := <-ch:
		t.Fatalf("index queries generated UI refresh: %+v", event)
	case <-time.After(100 * time.Millisecond):
	}
}
