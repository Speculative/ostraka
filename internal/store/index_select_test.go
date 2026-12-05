package store

import (
	"database/sql"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

func TestSQLFilteredListingsMatchSource(t *testing.T) {
	s, root := indexStore(t)
	child, err := s.CreateItem(models.ChannelInbox, "Child", "@"+root.ID, models.TypeThread, models.StatusPendingUser, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetGroup(root.ID, "inherited"); err != nil {
		t.Fatal(err)
	}
	// Compare SQL outputs against a fresh parse, including cross-file backlinks
	// whose source is outside the requested filter.
	paths, err := s.allPaths()
	if err != nil {
		t.Fatal(err)
	}
	var parsed []models.Item
	for _, path := range paths {
		item, err := ParseItem(path)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, item)
	}
	group, empty, mode := "inherited", "", models.AgentModeCode
	cases := []ListOpts{{}, {Parent: &root.ID}, {Parent: &empty}, {Group: &group}, {Status: &child.Status}, {Mode: &mode}, {Parent: &root.ID, Status: &child.Status}}
	for _, opts := range cases {
		want := s.prepareListing(parsed, opts)
		got, err := s.ListItems(opts)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("full listing mismatch: %+v\ngot %+v\nwant %+v", opts, got, want)
		}
		summaries, err := s.ListItemSummaries(opts)
		if err != nil {
			t.Fatal(err)
		}
		if len(summaries) != len(want) {
			t.Fatalf("summary count %d want %d", len(summaries), len(want))
		}
		for i, summary := range summaries {
			// ItemSummary deliberately omits bodies and turns.
			wantSummary := summarizeItem(want[i])
			if !reflect.DeepEqual(summary.Item, wantSummary.Item) {
				t.Fatalf("summary mismatch: %+v want %+v", summary.Item, wantSummary.Item)
			}
			if summary.SourceHash == "" {
				t.Fatal("missing verified source hash")
			}
		}
	}
	// A targeted query must not decode or repair an unrelated summary.
	_, err = s.readQueryIndex(func(db *sql.DB) error {
		_, err := db.Exec("UPDATE items SET summary=? WHERE id=?", []byte("invalid json"), child.ID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	mode = models.AgentModeGoal
	if _, found, err := s.GoalMetadata(); err != nil || found {
		t.Fatalf("goal lookup: %v %v", found, err)
	}
	_, err = s.readQueryIndex(func(db *sql.DB) error {
		var data []byte
		if err := db.QueryRow("SELECT summary FROM items WHERE id=?", child.ID).Scan(&data); err != nil {
			return err
		}
		if json.Valid(data) {
			t.Fatal("unrelated summary was decoded/repaired")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTargetedConversationsAndRelationsMatchSource(t *testing.T) {
	s, root := indexStore(t)
	child, err := s.CreateItem(models.ChannelInbox, "Child", "@"+root.ID, models.TypeThread, models.StatusActive, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetGroup(root.ID, "inherited"); err != nil {
		t.Fatal(err)
	}
	for step := 0; step < 3; step++ {
		if step == 1 {
			if _, err = s.AddTurn(root.ID, models.ActorUser, "mention @"+child.ID); err != nil {
				t.Fatal(err)
			}
		}
		if step == 2 {
			// Direct file writes bypass watcher notifications and Store mutations.
			item, err := s.GetItem(child.ID)
			if err != nil {
				t.Fatal(err)
			}
			item.Body = "no outgoing mentions"
			if err = WriteItem(item, s.itemPath(item)); err != nil {
				t.Fatal(err)
			}
		}
		all, err := s.ListItems(ListOpts{})
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range all {
			got, err := s.IndexedItem(want.ID)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("selected parity step %d: %+v want %+v, %v", step, got, want, err)
			}
			for _, incoming := range []bool{false, true} {
				ids := map[string]bool{}
				if incoming {
					for _, id := range want.Backlinks {
						ids[id] = true
					}
				} else {
					for _, id := range want.Mentions {
						ids[id] = true
					}
				}
				expected := itemsWithIDs(all, ids)
				got, err := s.relatedItems(want.ID, incoming)
				if err != nil || !reflect.DeepEqual(got, expected) {
					t.Fatalf("relation parity step %d incoming %v: %+v want %+v, %v", step, incoming, got, expected, err)
				}
			}
		}
	}
}

func TestSummaryBacklogOrderPreservesFamilyReplyActivity(t *testing.T) {
	s, root := indexStore(t)
	root.Status = models.StatusBacklog
	root.Turns = []models.Turn{{Actor: models.ActorUser, Timestamp: root.Created.Add(time.Hour), Content: "root reply"}}
	if err := WriteItem(root, s.itemPath(root)); err != nil {
		t.Fatal(err)
	}
	other := root
	other.ID = "other-backlog-root"
	other.Created = root.Created.Add(time.Minute)
	other.Turns = nil
	if err := WriteItem(other, s.itemPath(other)); err != nil {
		t.Fatal(err)
	}
	child := root
	child.ID = "archived-child"
	child.Parent = other.ID
	child.Status = models.StatusArchived
	child.Turns = []models.Turn{{Actor: models.ActorAgent, Timestamp: root.Created.Add(2 * time.Hour), Content: "latest family reply"}}
	if err := WriteItem(child, s.itemPath(child)); err != nil {
		t.Fatal(err)
	}
	full, err := s.ListItems(ListOpts{})
	if err != nil {
		t.Fatal(err)
	}
	want, err := s.BacklogOrderFor(full)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.BacklogOrder()
	if err != nil || !reflect.DeepEqual(got, want) || len(got) != 2 || got[0] != other.ID {
		t.Fatalf("order %v want %v: %v", got, want, err)
	}
}
