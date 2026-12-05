package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Speculative/ostraka/internal/models"
)

func TestIndexedSearchMatchesLiteralSubstringSemantics(t *testing.T) {
	s, root := indexStore(t)
	content := "Unicode café Ελληνικά 世界您好 punctuation %_ quotes \"two words\"\nacross lines tiny xy"
	child, err := s.CreateItem(models.ChannelInbox, "Child title", content, models.TypeThread, models.StatusPendingUser, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AddTurn(child.ID, models.ActorAgent, "Only in reply: NEEDLE-42"); err != nil {
		t.Fatal(err)
	}
	all, err := s.ListItems(ListOpts{})
	if err != nil {
		t.Fatal(err)
	}
	cases := [][]string{{}, {"needle-42"}, {"ONLY IN REPLY"}, {"café"}, {"世界您"}, {"Ελληνικά"}, {"%_"}, {"xy"}, {"\"two words\""}, {"words\"\nacross"}, {"needle", "café"}, {"needle", "missing"}, {"\x00"}, {"child title\nUnicode"}}
	for _, terms := range cases {
		t.Run(strings.Join(terms, "+"), func(t *testing.T) {
			expected := make(map[string]bool)
			for _, item := range all {
				prefix, suffix := itemSearchParts(item)
				text := prefix + strings.ToLower(item.Group) + "\n" + suffix
				match := true
				for _, term := range terms {
					if !strings.Contains(text, strings.ToLower(term)) {
						match = false
						break
					}
				}
				if match {
					expected[item.ID] = true
				}
			}
			got, err := s.SearchItemIDs(terms)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, expected) {
				t.Fatalf("terms %q: got %v want %v", terms, got, expected)
			}
		})
	}
	// Confirm that the actual FTS path, rather than parser fallback, works.
	called := false
	if _, _, err = s.readIndex(true, func(db *sql.DB) error {
		called = true
		var id string
		if err := db.QueryRow(`SELECT items.id FROM item_search JOIN items ON items.path=item_search.path WHERE item_search MATCH '"nee"'`).Scan(&id); err != nil {
			return err
		}
		if id != child.ID {
			t.Fatalf("unexpected FTS match: %s", id)
		}
		return nil
	}); err != nil || !called {
		t.Fatalf("FTS query failed: %v", err)
	}
}

func TestIndexedSearchTracksGroupAndSourceChanges(t *testing.T) {
	s, root := indexStore(t)
	child, err := s.CreateItem(models.ChannelInbox, "Child", "original-body", models.TypeThread, models.StatusActive, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetGroup(root.ID, "first-group"); err != nil {
		t.Fatal(err)
	}
	assertSearch := func(term string, want bool) {
		t.Helper()
		ids, err := s.SearchItemIDs([]string{term})
		if err != nil {
			t.Fatal(err)
		}
		if ids[child.ID] != want {
			t.Fatalf("search %q child match=%v want=%v", term, ids[child.ID], want)
		}
	}
	assertSearch("first-group", true)
	if _, err = s.SetGroup(root.ID, "second-group"); err != nil {
		t.Fatal(err)
	}
	assertSearch("first-group", false)
	assertSearch("second-group", true)
	// Exact cross-field phrases retain the old search vocabulary as well.
	assertSearch("second-group\nchild", true)
	path := s.itemPath(child)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte(strings.Replace(string(data), "original-body", "modified-body", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	assertSearch("original-body", false)
	assertSearch("modified-body", true)
	if _, err = s.SetStatus(child.ID, models.StatusArchived); err != nil {
		t.Fatal(err)
	}
	assertSearch("modified-body", true)
	if err = os.Remove(filepath.Join(s.Root, archiveDir, child.ID+".md")); err != nil {
		t.Fatal(err)
	}
	assertSearch("modified-body", false)
}

func TestIndexedConversationUsesOnlySelectedPayload(t *testing.T) {
	s, item := indexStore(t)
	unrelated, err := s.CreateItem(models.ChannelInbox, "Unrelated", "other", models.TypeThread, models.StatusActive, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.ListItems(ListOpts{}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(s.Root, "cache", "items.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE items SET item=? WHERE id=?", []byte("invalid unrelated payload"), unrelated.ID); err != nil {
		t.Fatal(err)
	}
	db.Close()
	selected, err := s.IndexedItem(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(selected, item) {
		t.Fatalf("selected conversation mismatch: %+v", selected)
	}
	// A full index read would repair this unrelated payload. It must remain
	// untouched when requesting only the selected conversation.
	db, err = sql.Open("sqlite", filepath.Join(s.Root, "cache", "items.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var payload []byte
	if err = db.QueryRow("SELECT item FROM items WHERE id=?", unrelated.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if string(payload) != "invalid unrelated payload" {
		t.Fatal("unrelated conversation was decoded/repaired")
	}
}

func TestIndexedSearchFallsBackWithoutSQLite(t *testing.T) {
	s, item := indexStore(t)
	if err := os.WriteFile(filepath.Join(s.Root, "cache"), []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	ids, err := s.SearchItemIDs([]string{"conversation-only-sentinel"})
	if err != nil || !reflect.DeepEqual(ids, map[string]bool{item.ID: true}) {
		t.Fatalf("fallback search: %v, %v", ids, err)
	}
	selected, err := s.IndexedItem(item.ID)
	if err != nil || !reflect.DeepEqual(selected, item) {
		t.Fatalf("fallback selected item: %+v, %v", selected, err)
	}
}

func TestIndexedSearchUsesCanonicalDuplicatePath(t *testing.T) {
	s, item := indexStore(t)
	duplicate := item
	duplicate.Status = models.StatusArchived
	duplicate.Body = "canonical archived copy"
	duplicate.Turns = nil
	if err := WriteItem(duplicate, s.itemPath(duplicate)); err != nil {
		t.Fatal(err)
	}
	ids, err := s.SearchItemIDs([]string{"conversation-only-sentinel"})
	if err != nil || ids[item.ID] {
		t.Fatalf("search matched noncanonical duplicate: %v, %v", ids, err)
	}
	ids, err = s.SearchItemIDs([]string{"canonical archived copy"})
	if err != nil || !ids[item.ID] {
		t.Fatalf("search missed canonical duplicate: %v, %v", ids, err)
	}
}

func TestIndexedItemVersionsMatchSummaryHashes(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		s, item := indexStore(t)
		if fallback {
			if err := os.WriteFile(filepath.Join(s.Root, "cache"), []byte("blocked"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		summaries, err := s.ListItemSummaries(ListOpts{})
		if err != nil {
			t.Fatal(err)
		}
		loaded, hash, err := s.IndexedItemVersion(item.ID)
		if err != nil || len(summaries) != 1 || hash == "" || summaries[0].SourceHash != hash || !reflect.DeepEqual(loaded, item) {
			t.Fatalf("version mismatch (fallback=%v): summaries=%+v hash=%s err=%v", fallback, summaries, hash, err)
		}
		previous := hash
		if _, err = s.AddTurn(item.ID, models.ActorUser, "changed source"); err != nil {
			t.Fatal(err)
		}
		summaries, err = s.ListItemSummaries(ListOpts{})
		if err != nil {
			t.Fatal(err)
		}
		loaded, hash, err = s.IndexedItemVersion(item.ID)
		if err != nil || hash == previous || hash != summaries[0].SourceHash || len(loaded.Turns) != 2 {
			t.Fatalf("changed version mismatch (fallback=%v): %s, %v", fallback, hash, err)
		}
	}
}
