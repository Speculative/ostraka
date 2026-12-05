package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

func indexStore(t *testing.T) (*Store, models.Item) {
	t.Helper()
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	item, err := s.CreateItem(models.ChannelInbox, "Original", "opening @other-item", models.TypeThread, models.StatusActive, "")
	if err != nil {
		t.Fatal(err)
	}
	item, err = s.AddTurn(item.ID, models.ActorUser, "conversation-only-sentinel")
	if err != nil {
		t.Fatal(err)
	}
	return s, item
}

func TestIndexHashesExactSourceAndDetectsPreservedStatEdit(t *testing.T) {
	s, item := indexStore(t)
	before, err := s.ListItems(ListOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != 1 || len(before[0].Turns) != 1 {
		t.Fatalf("cold listing: %+v", before)
	}
	path := s.itemPath(item)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = []byte(strings.Replace(string(data), "Original", "Modified", 1))
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	// A different Store models an external CLI process/restart.
	other, err := NewStore(s.Root)
	if err != nil {
		t.Fatal(err)
	}
	after, err := other.ListItems(ListOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 || after[0].Title != "Modified" {
		t.Fatalf("stale index after same-size/same-time edit: %+v", after)
	}
	db, err := sql.Open("sqlite", filepath.Join(s.Root, "cache", "items.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var hash string
	var summary []byte
	if err = db.QueryRow("SELECT sha256,summary FROM items").Scan(&hash, &summary); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if hash != hex.EncodeToString(sum[:]) {
		t.Fatalf("index hash %s does not match source", hash)
	}
	if strings.Contains(string(summary), "conversation-only-sentinel") {
		t.Fatal("summary contains conversation text")
	}
	summaries, err := other.ListItemSummaries(ListOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].TurnCount != 1 || summaries[0].LastUserTurn != 1 || summaries[0].Body != "" || len(summaries[0].Turns) != 0 || !summaries[0].LastActivity.Equal(item.Turns[0].Timestamp) {
		t.Fatalf("bad summary: %+v", summaries)
	}
}

func TestIndexCrossFileDependenciesMovesAndRebuild(t *testing.T) {
	s, root := indexStore(t)
	child, err := s.CreateItem(models.ChannelInbox, "Child", "body", models.TypeThread, models.StatusActive, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ListItemSummaries(ListOpts{}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetGroup(root.ID, "new-group"); err != nil {
		t.Fatal(err)
	}
	source, err := s.CreateItem(models.ChannelInbox, "Mention", "@"+child.ID, models.TypeThread, models.StatusActive, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetStatus(child.ID, models.StatusArchived); err != nil {
		t.Fatal(err)
	}
	all, err := s.ListItems(ListOpts{})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range all {
		if item.ID == child.ID {
			if item.Group != "new-group" || item.Status != models.StatusArchived || !reflect.DeepEqual(item.Backlinks, []string{source.ID}) {
				t.Fatalf("stale relationship/move: %+v", item)
			}
		}
	}
	// Discarding the index must be lossless.
	if err = os.RemoveAll(filepath.Join(s.Root, "cache")); err != nil {
		t.Fatal(err)
	}
	rebuilt, err := s.ListItems(ListOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(all, rebuilt) {
		t.Fatal("rebuild changed listing")
	}
	// Deletions must disappear from the index and from derived backlinks.
	if err = os.Remove(s.itemPath(source)); err != nil {
		t.Fatal(err)
	}
	all, err = s.ListItems(ListOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("deleted item retained: %d", len(all))
	}
	for _, item := range all {
		if item.ID == child.ID && len(item.Backlinks) != 0 {
			t.Fatal("deleted mention retained")
		}
	}
}

func TestIndexInvalidFilesAndUnavailableIndex(t *testing.T) {
	for _, mode := range []string{"corrupt-db", "unwritable-cache", "invalid-item"} {
		t.Run(mode, func(t *testing.T) {
			s, item := indexStore(t)
			if _, err := s.ListItems(ListOpts{}); err != nil {
				t.Fatal(err)
			}
			cache := filepath.Join(s.Root, "cache")
			switch mode {
			case "corrupt-db":
				if err := os.WriteFile(filepath.Join(cache, "items.sqlite"), []byte("not sqlite"), 0600); err != nil {
					t.Fatal(err)
				}
			case "unwritable-cache":
				if err := os.RemoveAll(cache); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(cache, []byte("a file blocks cache creation"), 0600); err != nil {
					t.Fatal(err)
				}
			case "invalid-item":
				if err := os.WriteFile(s.itemPath(item), []byte("invalid"), 0600); err != nil {
					t.Fatal(err)
				}
				all, err := s.ListItems(ListOpts{})
				if err != nil || len(all) != 0 {
					t.Fatalf("invalid file retained stale item: %+v, %v", all, err)
				}
				if err := WriteItem(item, s.itemPath(item)); err != nil {
					t.Fatal(err)
				}
			}
			all, err := s.ListItems(ListOpts{})
			if err != nil || len(all) != 1 || !reflect.DeepEqual(all[0], item) {
				t.Fatalf("fallback/recovery mismatch: %+v, %v", all, err)
			}
		})
	}
}

func TestIndexConcurrentReadersAndExternalWrites(t *testing.T) {
	s, item := indexStore(t)
	if _, err := s.ListItems(ListOpts{}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			other := &Store{Root: s.Root}
			for j := 0; j < 8; j++ {
				rows, _, err := other.readIndex(true)
				if err != nil {
					t.Error(err)
					return
				}
				if len(rows) != 1 || rows[0].summary.ID != item.ID {
					t.Error("partial index snapshot")
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 8; i++ {
			if _, err := s.AddTurn(item.ID, models.ActorUser, "external update"); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	wg.Wait()
	summaries, err := s.ListItemSummaries(ListOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].TurnCount != 9 || summaries[0].LastUserTurn != 9 {
		t.Fatalf("final update missing: %+v", summaries)
	}
}

func BenchmarkItemIndex(b *testing.B) {
	s, err := NewStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	base := models.Item{ID: "long-item", Title: "Long archived history", Channel: models.ChannelInbox, Type: models.TypeThread, Status: models.StatusArchived, Mode: models.AgentModeCode, Created: time.Now().UTC(), Body: "opening"}
	for i := 0; i < 2000; i++ {
		base.Turns = append(base.Turns, models.Turn{Actor: models.ActorUser, Timestamp: base.Created.Add(time.Duration(i) * time.Second), Content: strings.Repeat("A long reply with ordinary text and @other-item mentions. ", 20)})
	}
	if err := WriteItem(base, s.itemPath(base)); err != nil {
		b.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		child := base
		child.ID = base.ID + "-" + time.Duration(i).String()
		child.Parent = base.ID
		child.Turns = base.Turns[:10]
		if err := WriteItem(child, s.itemPath(child)); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := s.ListItems(ListOpts{}); err != nil {
		b.Fatal(err)
	}
	for _, mode := range []string{"parse-files", "indexed-full", "indexed-summaries", "full-text-search", "indexed-search", "indexed-selected", "sql-search-only", "legacy-goal-summaries", "sql-goal-summaries", "legacy-mentioned", "sql-mentioned", "legacy-children", "sql-children", "legacy-backlog", "summary-backlog", "legacy-reparent-validation", "summary-reparent-validation"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			var queryDB *sql.DB
			if mode == "sql-search-only" {
				queryDB, err = sql.Open("sqlite", filepath.Join(s.Root, "cache", "items.sqlite"))
				if err != nil {
					b.Fatal(err)
				}
				defer queryDB.Close()
				if err = queryDB.Ping(); err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				switch mode {
				case "legacy-reparent-validation":
					all, err := s.ListItems(ListOpts{})
					if err != nil {
						b.Fatal(err)
					}
					byID := map[string]models.Item{}
					for _, item := range all {
						byID[item.ID] = item
					}
					if byID[base.ID].ID == "" {
						b.Fatal("missing root")
					}
				case "summary-reparent-validation":
					if _, err := s.ReparentItem(base.ID, base.ID, false); err == nil {
						b.Fatal("self move allowed")
					}

				case "legacy-children":
					all, err := s.ListItems(ListOpts{})
					if err != nil {
						b.Fatal(err)
					}
					count := 0
					for _, item := range all {
						if item.Parent == base.ID {
							count++
						}
					}
					if count != 100 {
						b.Fatal(count)
					}
				case "sql-children":
					items, err := s.ListItems(ListOpts{Parent: &base.ID})
					if err != nil || len(items) != 100 {
						b.Fatalf("children %d %v", len(items), err)
					}
				case "legacy-backlog":
					all, err := s.ListItems(ListOpts{})
					if err != nil {
						b.Fatal(err)
					}
					if _, err = s.BacklogOrderFor(all); err != nil {
						b.Fatal(err)
					}
				case "summary-backlog":
					if _, err := s.BacklogOrder(); err != nil {
						b.Fatal(err)
					}

				case "legacy-mentioned":
					item, err := s.GetItem(base.ID + "-0s")
					if err != nil {
						b.Fatal(err)
					}
					all, err := s.ListItems(ListOpts{})
					if err != nil {
						b.Fatal(err)
					}
					ids := map[string]bool{}
					for _, id := range item.Mentions {
						ids[id] = true
					}
					if len(itemsWithIDs(all, ids)) != 0 {
						b.Fatal("unexpected match")
					}
				case "sql-mentioned":
					items, err := s.MentionedItems(base.ID + "-0s")
					if err != nil || len(items) != 0 {
						b.Fatalf("mentions: %d %v", len(items), err)
					}

				case "legacy-goal-summaries":
					records, _, err := s.readIndex(true)
					if err != nil || len(records) != 101 {
						b.Fatalf("legacy summaries: %d %v", len(records), err)
					}
				case "sql-goal-summaries":
					_, found, err := s.GoalMetadata()
					if err != nil || found {
						b.Fatalf("goal: %v %v", found, err)
					}

				case "parse-files":
					paths, err := s.allPaths()
					if err != nil {
						b.Fatal(err)
					}
					var items []models.Item
					for _, path := range paths {
						item, err := ParseItem(path)
						if err != nil {
							b.Fatal(err)
						}
						items = append(items, item)
					}
					if len(s.prepareListing(items, ListOpts{})) != 101 {
						b.Fatal("lost items")
					}
				case "indexed-full":
					items, err := s.ListItems(ListOpts{})
					if err != nil || len(items) != 101 {
						b.Fatalf("listing: %d, %v", len(items), err)
					}
				case "full-text-search":
					items, err := s.ListItems(ListOpts{})
					if err != nil {
						b.Fatal(err)
					}
					matches := 0
					for _, item := range items {
						prefix, suffix := itemSearchParts(item)
						if strings.Contains(prefix+strings.ToLower(item.Group)+"\n"+suffix, "ordinary text") {
							matches++
						}
					}
					if matches != 101 {
						b.Fatal("search lost items")
					}
				case "indexed-search":
					ids, err := s.SearchItemIDs([]string{"ordinary text"})
					if err != nil || len(ids) != 101 {
						b.Fatalf("search: %d, %v", len(ids), err)
					}
				case "sql-search-only":
					ids, err := querySearchIDs(queryDB, []string{"ordinary text"})
					if err != nil || len(ids) != 101 {
						b.Fatalf("search: %d, %v", len(ids), err)
					}
				case "indexed-selected":
					item, err := s.IndexedItem(base.ID + "-0s")
					if err != nil || len(item.Turns) != 10 {
						b.Fatalf("selected item: %d, %v", len(item.Turns), err)
					}

				case "indexed-summaries":
					items, err := s.ListItemSummaries(ListOpts{})
					if err != nil || len(items) != 101 {
						b.Fatalf("listing: %d, %v", len(items), err)
					}
				}
			}
		})
	}
}

func TestIndexRepairsRowsAndRebuildsOldSchema(t *testing.T) {
	for _, mode := range []string{"bad-payload", "old-version"} {
		t.Run(mode, func(t *testing.T) {
			s, item := indexStore(t)
			if _, err := s.ListItems(ListOpts{}); err != nil {
				t.Fatal(err)
			}
			db, err := sql.Open("sqlite", filepath.Join(s.Root, "cache", "items.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec("UPDATE items SET summary=?,item=?", []byte("invalid json"), []byte("invalid json")); err != nil {
				db.Close()
				t.Fatal(err)
			}
			if mode == "old-version" {
				if _, err = db.Exec("PRAGMA user_version=0"); err != nil {
					db.Close()
					t.Fatal(err)
				}
			}
			db.Close()
			// Use readIndex directly: fallback to file parsing would hide a failure
			// to repair the disposable cache.
			records, _, err := s.readIndex(false)
			if err != nil || len(records) != 1 || !reflect.DeepEqual(records[0].item, item) {
				t.Fatalf("repair failed: %+v, %v", records, err)
			}
		})
	}
}
