package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/Speculative/ostraka/internal/models"
)

// itemSearchParts matches the TUI's case-insensitive substring vocabulary.
// Group is assembled separately because inheritance depends on another file.
func itemSearchParts(item models.Item) (string, string) {
	prefix := strings.Join([]string{item.ID, string(item.Channel), string(item.Type), string(item.Status)}, "\n") + "\n"
	var suffix strings.Builder
	suffix.WriteString(item.Title)
	suffix.WriteByte('\n')
	suffix.WriteString(item.Body)
	suffix.WriteByte('\n')
	for _, turn := range item.Turns {
		suffix.WriteString(string(turn.Actor))
		suffix.WriteByte('\n')
		suffix.WriteString(turn.Content)
		suffix.WriteByte('\n')
	}
	return strings.ToLower(prefix), strings.ToLower(suffix.String())
}

// SearchItemIDs performs ANDed literal substring searches over item metadata,
// bodies and replies. Trigram FTS supplies candidates for terms of 3+ runes;
// instr verifies literal matches and handles shorter terms without changing
// the existing substring semantics into word/token search.
func (s *Store) SearchItemIDs(terms []string) (map[string]bool, error) {
	for attempt := 0; ; attempt++ {
		result := make(map[string]bool)
		_, unstable, err := s.readIndex(true, func(db *sql.DB) error {
			var queryErr error
			result, queryErr = querySearchIDs(db, terms)
			return queryErr
		})
		if err != nil {
			// Preserve behavior if SQLite is unavailable; this exceptional path may
			// parse the source, but never returns stale search results.
			result = make(map[string]bool)
			items, listErr := s.ListItems(ListOpts{})
			if listErr != nil {
				return nil, listErr
			}
			for _, item := range items {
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
					result[item.ID] = true
				}
			}
			return result, nil
		}
		if !unstable || attempt == listRetries {
			return result, nil
		}
	}
}

// IndexedItem loads just one cached conversation after verifying source
// hashes. Mutations/dispatch admission continue to use authoritative GetItem.
func (s *Store) IndexedItem(id string) (models.Item, error) {
	item, _, err := s.IndexedItemVersion(id)
	return item, err
}

// IndexedItemVersion returns the hash for the exact decoded conversation.
func (s *Store) IndexedItemVersion(id string) (models.Item, string, error) {
	for attempt := 0; ; attempt++ {
		var item models.Item
		var hash string
		records, unstable, err := s.readIndex(true, func(db *sql.DB) error {
			var data []byte
			if err := db.QueryRow("SELECT item,sha256 FROM items WHERE id=? AND summary IS NOT NULL ORDER BY path LIMIT 1", id).Scan(&data, &hash); err != nil {
				return err
			}
			return json.Unmarshal(data, &item)
		})
		if err != nil {
			path, pathErr := s.pathForID(id)
			if pathErr != nil {
				return models.Item{}, "", pathErr
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return models.Item{}, "", readErr
			}
			parsed, parseErr := parseItemData(path, data)
			if parseErr != nil {
				return models.Item{}, "", parseErr
			}
			sum := sha256.Sum256(data)
			return s.inheritGroup(parsed), hex.EncodeToString(sum[:]), nil
		}
		metadata := make([]models.Item, 0, len(records))
		for _, record := range records {
			metadata = append(metadata, record.summary.Item)
		}
		for _, summary := range s.prepareListing(metadata, ListOpts{}) {
			if summary.ID == id {
				item.Group = summary.Group
				item.Backlinks = summary.Backlinks
				break
			}
		}
		if !unstable || attempt == listRetries {
			if item.ID == "" {
				return models.Item{}, "", fmt.Errorf("item %q not found", id)
			}
			return item, hash, nil
		}
	}
}

func querySearchIDs(db *sql.DB, terms []string) (map[string]bool, error) {
	result := make(map[string]bool)

	query := "SELECT items.id FROM item_search JOIN items ON items.path=item_search.path WHERE items.path IN (SELECT MIN(path) FROM items WHERE summary IS NOT NULL GROUP BY id)"
	var args []any
	var phrases []string
	for _, term := range terms {
		term = strings.ToLower(term)
		query += " AND instr(item_search.text,?)>0"
		args = append(args, term)
		// NUL terminates FTS strings; instr still handles it literally.
		if utf8.RuneCountInString(term) >= 3 && !strings.ContainsRune(term, 0) {
			// One trigram is enough to supply a superset of candidates.
			// Matching every overlapping trigram as a phrase becomes
			// expensive when a long history repeats the same text.
			anchor := string([]rune(term)[:3])
			phrases = append(phrases, `"`+strings.ReplaceAll(anchor, `"`, `""`)+`"`)
		}
	}
	if len(phrases) > 0 {
		query += " AND item_search MATCH ?"
		args = append(args, strings.Join(phrases, " AND "))
	}
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		result[id] = true
	}
	return result, rows.Err()
}
