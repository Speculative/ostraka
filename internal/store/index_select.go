package store

import (
	"database/sql"
	"encoding/json"
	"github.com/Speculative/ostraka/internal/models"
	"sort"
	"strings"
)

const canonicalItems = "path IN (SELECT MIN(path) FROM items WHERE summary IS NOT NULL GROUP BY id)"

func itemWhere(opts ListOpts) (string, []any) {
	where := "summary IS NOT NULL AND " + canonicalItems
	var args []any
	for _, field := range []struct {
		name  string
		value any
		set   bool
	}{
		{"channel", opts.Channel, opts.Channel != nil}, {"status", opts.Status, opts.Status != nil},
		{"search_group", opts.Group, opts.Group != nil}, {"parent", opts.Parent, opts.Parent != nil},
		{"mode", opts.Mode, opts.Mode != nil},
	} {
		if field.set {
			where += " AND " + field.name + "=?"
			args = append(args, field.value)
		}
	}
	return where, args
}

func querySummaryRows(db *sql.DB, opts ListOpts) ([]ItemSummary, error) {
	where, args := itemWhere(opts)
	rows, err := db.Query("SELECT summary,sha256,search_group FROM items WHERE "+where+" ORDER BY path", args...)
	if err != nil {
		return nil, err
	}
	var result []ItemSummary
	for rows.Next() {
		var data []byte
		var summary ItemSummary
		var group sql.NullString
		if err = rows.Scan(&data, &summary.SourceHash, &group); err != nil {
			rows.Close()
			return nil, err
		}
		if err = json.Unmarshal(data, &summary); err != nil {
			rows.Close()
			return nil, err
		}
		summary.Group = group.String
		result = append(result, summary)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(result))
	for _, summary := range result {
		ids = append(ids, summary.ID)
	}
	backlinks, err := queryBacklinks(db, ids)
	if err != nil {
		return nil, err
	}
	for i := range result {
		result[i].Backlinks = backlinks[result[i].ID]
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Created.Before(result[j].Created) })
	return result, nil
}

func queryBacklinks(db *sql.DB, ids []string) (map[string][]string, error) {
	result := map[string][]string{}
	// Batch to stay below SQLite's bind limit even for very large projects.
	for start := 0; start < len(ids); start += 400 {
		end := start + 400
		if end > len(ids) {
			end = len(ids)
		}
		args := make([]any, 0, end-start)
		for _, id := range ids[start:end] {
			args = append(args, id)
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
		rows, err := db.Query(`SELECT item_mentions.target,items.id FROM item_mentions
   JOIN items ON items.path=item_mentions.path WHERE items.`+canonicalItems+`
   AND item_mentions.target IN (`+placeholders+`) ORDER BY items.path`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var target, source string
			if err = rows.Scan(&target, &source); err != nil {
				rows.Close()
				return nil, err
			}
			result[target] = append(result[target], source)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

// relatedItems decodes only matching conversations. Callers retain the source
// parser fallback for index failures; existence is checked in the verified index.
func (s *Store) relatedItems(id string, incoming bool) ([]models.Item, error) {
	for attempt := 0; ; attempt++ {
		var result []models.Item
		unstable, err := s.readQueryIndex(func(db *sql.DB) error {
			var exists int
			if err := db.QueryRow("SELECT 1 FROM items WHERE id=? AND summary IS NOT NULL LIMIT 1", id).Scan(&exists); err != nil {
				return err
			}

			predicate := `id IN (SELECT target FROM item_mentions JOIN items AS source ON source.path=item_mentions.path WHERE source.id=? AND source.` + canonicalItems + `)`
			if incoming {
				predicate = `path IN (SELECT path FROM item_mentions WHERE target=?)`
			}
			var err error
			result, err = queryConversations(db, canonicalItems+" AND "+predicate, id)
			return err
		})
		if err != nil {
			return nil, err
		}
		if !unstable || attempt == listRetries {
			return result, nil
		}
	}
}

func queryConversations(db *sql.DB, predicate string, args ...any) (result []models.Item, err error) {
	rows, err := db.Query("SELECT item,search_group FROM items WHERE "+predicate+" ORDER BY path", args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var data []byte
		var item models.Item
		var group sql.NullString
		if err = rows.Scan(&data, &group); err != nil {
			rows.Close()
			return nil, err
		}
		if err = json.Unmarshal(data, &item); err != nil {
			rows.Close()
			return nil, err
		}
		item.Group = group.String
		result = append(result, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(result))
	for _, item := range result {
		ids = append(ids, item.ID)
	}
	backlinks, err := queryBacklinks(db, ids)
	if err != nil {
		return nil, err
	}
	for i := range result {
		result[i].Backlinks = backlinks[result[i].ID]
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Created.Before(result[j].Created) })
	return result, nil
}
