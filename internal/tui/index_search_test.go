package tui

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/Speculative/ostraka/internal/store"
)

func TestSQLSearchMatchesTUIVocabulary(t *testing.T) {
	s, err := store.NewStore(filepath.Join(t.TempDir(), ".ostraka"))
	if err != nil {
		t.Fatal(err)
	}
	root, err := s.CreateItem(models.ChannelInbox, "Root heading", "café body", models.TypeThread, models.StatusActive, "")
	if err != nil {
		t.Fatal(err)
	}
	child, err := s.CreateItem(models.ChannelInbox, "Child heading", "opening text", models.TypeThread, models.StatusActive, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetGroup(root.ID, "release-group"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AddTurn(child.ID, models.ActorAgent, "Reply has a unique NEEDLE."); err != nil {
		t.Fatal(err)
	}
	all, err := s.ListItems(store.ListOpts{})
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"needle", "CAFÉ", "release-group", `"child heading"`, `"release-group\nchild"`, "needle reply", "xy", "user", "inbox", "missing"} {
		t.Run(query, func(t *testing.T) {
			f := parseListFilter(query)
			expected := map[string]bool{}
			for _, item := range filterItems(all, query) {
				expected[item.ID] = true
			}
			got, err := s.SearchItemIDs(f.terms)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, expected) {
				t.Fatalf("SQL/TUI search mismatch: %v versus %v", got, expected)
			}
		})
	}
}
