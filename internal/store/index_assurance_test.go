package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

// rawIndexOracle deliberately never consults SQLite or a Store read API.
func rawIndexOracle(t *testing.T, s *Store) ([]models.Item, map[string]string) {
	t.Helper()
	paths, err := s.allPaths()
	if err != nil {
		t.Fatal(err)
	}
	var parsed []models.Item
	hashes := map[string]string{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		item, err := parseItemData(path, data)
		if err != nil {
			continue
		}
		parsed = append(parsed, item)
		if _, ok := hashes[item.ID]; !ok {
			sum := sha256.Sum256(data)
			hashes[item.ID] = hex.EncodeToString(sum[:])
		}
	}
	return s.prepareListing(parsed, ListOpts{}), hashes
}

func TestIndexAPIsReconcileWithoutWatcherOrPrimingRead(t *testing.T) {
	queries := []string{"summaries", "filtered-summaries", "filtered-conversations", "selected", "search", "outgoing", "incoming", "goal"}
	changes := []string{"reactivate", "preserved-stat", "delete-mention-source", "invalid-source", "rebuild", "blocked-cache"}
	for _, change := range changes {
		for _, query := range queries {
			t.Run(change+"/"+query, func(t *testing.T) {
				s, root := indexStore(t)
				root.Status = models.StatusArchived
				root.Group = "old-team"
				if err := os.Remove(s.itemPath(models.Item{ID: root.ID, Channel: root.Channel, Status: models.StatusActive})); err != nil {
					t.Fatal(err)
				}
				if err := WriteItem(root, s.itemPath(root)); err != nil {
					t.Fatal(err)
				}
				child := root
				child.ID = "assurance-child"
				child.Parent = root.ID
				child.Group = ""
				child.Title = "old title"
				child.Body = "old-signal @" + root.ID
				child.Turns = nil
				source := root
				source.ID = "mention-source"
				source.Group = ""
				source.Body = "@" + child.ID
				source.Turns = nil
				for _, item := range []models.Item{child, source} {
					if err := WriteItem(item, s.itemPath(item)); err != nil {
						t.Fatal(err)
					}
				}
				// Establish stale entries once, then make only raw filesystem writes. Each
				// subtest's chosen API must be the FIRST index read after those changes.
				if _, err := s.ListItems(ListOpts{}); err != nil {
					t.Fatal(err)
				}
				switch change {
				case "reactivate":
					for _, item := range []*models.Item{&root, &child} {
						oldPath := s.itemPath(*item)
						item.Status = models.StatusActive
						item.Title = "new title"
						item.Body = "new-signal @" + root.ID
						item.Turns = append(item.Turns, models.Turn{Actor: models.ActorUser, Timestamp: time.Now().UTC(), Content: "reactivated reply"})
						if item.ID == root.ID {
							item.Group = "new-team"
							item.Mode = models.AgentModeGoal
						}
						if err := WriteItem(*item, s.itemPath(*item)); err != nil {
							t.Fatal(err)
						}
						if err := os.Remove(oldPath); err != nil {
							t.Fatal(err)
						}
					}
				case "preserved-stat":
					for _, item := range []models.Item{root, child, source} {
						path := s.itemPath(item)
						stat, err := os.Stat(path)
						if err != nil {
							t.Fatal(err)
						}
						data, err := os.ReadFile(path)
						if err != nil {
							t.Fatal(err)
						}
						edited := strings.NewReplacer("old-team", "new-team", "old title", "new title", "old-signal", "new-signal", "@"+child.ID, strings.Repeat("x", len(child.ID)+1)).Replace(string(data))
						if len(edited) != len(data) {
							t.Fatal("fixture changed size")
						}
						if err = os.WriteFile(path, []byte(edited), 0600); err != nil {
							t.Fatal(err)
						}
						if err = os.Chtimes(path, stat.ModTime(), stat.ModTime()); err != nil {
							t.Fatal(err)
						}
					}
				case "delete-mention-source":
					if err := os.Remove(s.itemPath(source)); err != nil {
						t.Fatal(err)
					}
				case "invalid-source":
					if err := os.WriteFile(s.itemPath(child), []byte("invalid source"), 0600); err != nil {
						t.Fatal(err)
					}
				case "rebuild", "blocked-cache":
					if err := os.RemoveAll(filepath.Join(s.Root, "cache")); err != nil {
						t.Fatal(err)
					}
					if change == "blocked-cache" {
						if err := os.WriteFile(filepath.Join(s.Root, "cache"), []byte("blocked"), 0600); err != nil {
							t.Fatal(err)
						}
					}
				}
				// A fresh Store also models another CLI process/restart, without relying on
				// in-memory invalidation or watcher delivery from the writer.
				reader := &Store{Root: s.Root}
				all, hashes := rawIndexOracle(t, s)
				byID := map[string]models.Item{}
				for _, item := range all {
					byID[item.ID] = item
				}
				switch query {
				case "summaries", "filtered-summaries":
					opts := ListOpts{}
					if query == "filtered-summaries" {
						opts.Parent = &root.ID
					}
					want := s.prepareListing(all, opts)
					got, err := reader.ListItemSummaries(opts)
					if err != nil {
						t.Fatal(err)
					}
					if len(got) != len(want) {
						t.Fatalf("count %d want %d", len(got), len(want))
					}
					for i, row := range got {
						expected := summarizeItem(want[i])
						expected.SourceHash = hashes[row.ID]
						if !reflect.DeepEqual(row, expected) {
							t.Fatalf("summary stale: %+v want %+v", row, expected)
						}
					}
				case "filtered-conversations":
					opts := ListOpts{Parent: &root.ID}
					got, err := reader.ListItems(opts)
					if err != nil || !reflect.DeepEqual(got, s.prepareListing(all, opts)) {
						t.Fatalf("conversation mismatch: %+v %v", got, err)
					}
				case "selected":
					got, hash, err := reader.IndexedItemVersion(child.ID)
					want, exists := byID[child.ID]
					if !exists {
						if err == nil {
							t.Fatal("invalid item returned from cache")
						}
						break
					}
					if err != nil || !reflect.DeepEqual(got, want) || hash != hashes[child.ID] {
						t.Fatalf("selected mismatch: %+v want %+v hash %s: %v", got, want, hash, err)
					}
				case "search":
					for _, term := range []string{"old-signal", "new-signal", "old-team", "new-team", "reactivated reply"} {
						want := map[string]bool{}
						for _, item := range all {
							prefix, suffix := itemSearchParts(item)
							if strings.Contains(prefix+strings.ToLower(item.Group)+"\n"+suffix, term) {
								want[item.ID] = true
							}
						}
						got, err := reader.SearchItemIDs([]string{term})
						if err != nil || !reflect.DeepEqual(got, want) {
							t.Fatalf("search %s: %v want %v: %v", term, got, want, err)
						}
					}
				case "outgoing", "incoming":
					ids := map[string]bool{}
					var got []models.Item
					var err error
					if query == "incoming" {
						for _, id := range byID[root.ID].Backlinks {
							ids[id] = true
						}
						got, err = reader.BacklinkItems(root.ID)
					} else {
						for _, id := range byID[root.ID].Mentions {
							ids[id] = true
						}
						got, err = reader.MentionedItems(root.ID)
					}
					want := itemsWithIDs(all, ids)
					if err != nil || !reflect.DeepEqual(got, want) {
						t.Fatalf("relation mismatch: %+v want %+v: %v", got, want, err)
					}
				case "goal":
					got, found, err := reader.GoalMetadata()
					wantFound := change == "reactivate"
					if err != nil || found != wantFound {
						t.Fatalf("goal found %v want %v: %v", found, wantFound, err)
					}
					if found && !reflect.DeepEqual(got, summarizeItem(byID[root.ID]).Item) {
						t.Fatalf("stale goal: %+v", got)
					}
				}
			})
		}
	}
}

func TestTargetedIndexConcurrentReconciliationKeepsHashesPaired(t *testing.T) {
	s, item := indexStore(t)
	versions := make([]models.Item, 9)
	hashes := map[string]string{}
	for i := range versions {
		versions[i] = item
		versions[i].Title = fmt.Sprintf("revision-%d", i)
		path := filepath.Join(t.TempDir(), "version.md")
		if err := WriteItem(versions[i], path); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		hashes[versions[i].Title] = hex.EncodeToString(sum[:])
	}
	if err := WriteItem(versions[0], s.itemPath(item)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListItems(ListOpts{}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			reader := &Store{Root: s.Root}
			for j := 0; j < 8; j++ {
				got, hash, err := reader.IndexedItemVersion(item.ID)
				if err != nil || hashes[got.Title] != hash {
					t.Errorf("selected hash/content mismatch %s %s: %v", got.Title, hash, err)
					return
				}
				status := models.StatusActive
				rows, err := reader.ListItemSummaries(ListOpts{Status: &status})
				if err != nil || len(rows) != 1 {
					t.Errorf("summary snapshot %v: %v", rows, err)
					return
				}
				if hashes[rows[0].Title] != rows[0].SourceHash {
					t.Error("summary hash/content mismatch")
					return
				}
				matches, err := reader.SearchItemIDs([]string{"revision-"})
				if err != nil || !matches[item.ID] {
					t.Errorf("search snapshot %v: %v", matches, err)
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for _, version := range versions[1:] {
			if err := WriteItem(version, s.itemPath(version)); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	close(start)
	wg.Wait()
	// After writers settle, the first targeted read must converge to raw source.
	got, hash, err := s.IndexedItemVersion(item.ID)
	all, oracleHashes := rawIndexOracle(t, s)
	if err != nil || len(all) != 1 || !reflect.DeepEqual(got, all[0]) || hash != oracleHashes[item.ID] {
		t.Fatalf("final convergence mismatch: %+v %s: %v", got, hash, err)
	}
}
