package store

import (
	"database/sql"
	"encoding/json"
	"reflect"
	"testing"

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
