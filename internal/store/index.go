package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Speculative/ostraka/internal/debuglog"
	"github.com/Speculative/ostraka/internal/models"
	_ "modernc.org/sqlite"
)

// ItemSummary is sufficient for scheduling and list ordering without loading
// conversation text. Item.Body and Item.Turns are always empty. Derived fields
// are tied to the same SHA-256 as the parsed metadata in the SQLite row.
type ItemSummary struct {
	models.Item
	TurnCount         int
	LastUserTurn      int // one-based ordinal, zero when no user turn exists
	LastActivity      time.Time
	SourceHash        string `json:"-"`
	LastAgentActivity time.Time
}

// ListItem preserves summary metadata on a lightweight UI row.
func (summary ItemSummary) ListItem() models.Item {
	item := summary.Item
	lastActor := models.ActorAgent
	if summary.TurnCount > 0 && summary.LastUserTurn == summary.TurnCount {
		lastActor = models.ActorUser
	}
	item.Projection = &models.ItemProjection{SourceHash: summary.SourceHash, TurnCount: summary.TurnCount, LastActor: lastActor, LastActivity: summary.LastActivity, LastAgentActivity: summary.LastAgentActivity}
	return item
}

type indexedItem struct {
	item    models.Item
	summary ItemSummary
}

func summarizeItem(item models.Item) ItemSummary {
	summary := ItemSummary{Item: item, TurnCount: len(item.Turns), LastActivity: item.Created}
	if len(item.Turns) > 0 {
		summary.LastActivity = item.Turns[len(item.Turns)-1].Timestamp
	}
	for i, turn := range item.Turns {
		if turn.Actor == models.ActorAgent && turn.Timestamp.After(summary.LastAgentActivity) {
			summary.LastAgentActivity = turn.Timestamp
		}
		if turn.Actor == models.ActorUser {
			summary.LastUserTurn = i + 1
		}
	}
	summary.Body, summary.Turns = "", nil
	return summary
}

// ListItemSummaries reconciles against authoritative files before returning.
// It hashes every file, including archived items: timestamps alone cannot
// detect same-size manual edits with a restored modification time.
func (s *Store) ListItemSummaries(opts ListOpts) ([]ItemSummary, error) {
	if opts == (ListOpts{}) {
		return s.listAllItemSummaries(opts)
	}
	defer debuglog.Span("store.summaries")()
	if opts.Channel != nil {
		if err := ValidateChannel(*opts.Channel); err != nil {
			return nil, err
		}
	}
	for attempt := 0; ; attempt++ {
		var summaries []ItemSummary
		unstable, err := s.readQueryIndex(func(db *sql.DB) error {
			var queryErr error
			summaries, queryErr = querySummaryRows(db, opts)
			return queryErr
		})
		if err != nil {
			records, changed, readErr := s.indexedSnapshot(true)
			if readErr != nil {
				return nil, readErr
			}
			raw := make([]models.Item, 0, len(records))
			byID := map[string]ItemSummary{}
			for _, record := range records {
				raw = append(raw, record.summary.Item)
				if _, ok := byID[record.summary.ID]; !ok {
					byID[record.summary.ID] = record.summary
				}
			}
			summaries = nil
			for _, item := range s.prepareListing(raw, opts) {
				summary := byID[item.ID]
				summary.Item = item
				summaries = append(summaries, summary)
			}
			unstable = changed
		}
		if !unstable || attempt == listRetries {
			return summaries, nil
		}
	}
}

func (s *Store) listAllItemSummaries(opts ListOpts) ([]ItemSummary, error) {
	defer debuglog.Span("store.summaries")()
	if opts.Channel != nil {
		if err := ValidateChannel(*opts.Channel); err != nil {
			return nil, err
		}
	}
	for attempt := 0; ; attempt++ {
		records, unstable, err := s.indexedSnapshot(true)
		if err != nil {
			return nil, err
		}
		items := make([]models.Item, 0, len(records))
		byID := make(map[string]ItemSummary, len(records))
		for _, record := range records {
			items = append(items, record.summary.Item)
			if _, ok := byID[record.summary.ID]; !ok {
				byID[record.summary.ID] = record.summary
			}
		}
		items = s.prepareListing(items, opts)
		result := make([]ItemSummary, 0, len(items))
		for _, item := range items {
			summary := byID[item.ID]
			summary.Item = item
			result = append(result, summary)
		}
		if !unstable || attempt == listRetries {
			return result, nil
		}
	}
}

// indexedSnapshot uses SQLite only as a disposable acceleration layer. If the
// index is unavailable/corrupt, fall back to the original file parser. No item
// mutation depends on committing index changes. Closing each connection keeps
// short-lived CLI Store instances from leaking handles.

// indexedSnapshot uses SQLite only as a disposable acceleration layer. If the
// index is unavailable/corrupt, fall back to the original file parser. No item
// mutation depends on committing index changes. Closing each connection keeps
// short-lived CLI Store instances from leaking handles.
func (s *Store) indexedSnapshot(summariesOnly bool) ([]indexedItem, bool, error) {
	records, unstable, err := s.readIndex(summariesOnly)
	if err == nil {
		return records, unstable, nil
	}
	debuglog.Event("store.index.fallback")
	paths, err := s.allPaths()
	if err != nil {
		return nil, false, err
	}
	records = nil
	unstable = false
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				unstable = true
			}
			continue
		}
		item, err := parseItemData(path, data)
		if err != nil {
			if os.IsNotExist(err) {
				unstable = true
			}
			continue
		}
		record := indexedItem{summary: summarizeItem(item)}
		sum := sha256.Sum256(data)
		record.summary.SourceHash = hex.EncodeToString(sum[:])
		if !summariesOnly {
			record.item = item
		}
		records = append(records, record)
	}
	after, err := s.allPaths()
	if err != nil {
		return nil, false, err
	}
	return records, unstable || !sameStrings(paths, after), nil
}

func (s *Store) readIndex(summariesOnly bool, queries ...func(*sql.DB) error) ([]indexedItem, bool, error) {
	return s.readIndexMode(summariesOnly, true, queries...)
}

// readQueryIndex reconciles hashes without hydrating unrelated payloads or
// summaries. Cross-file search/group derivation is needed only after changes.
func (s *Store) readQueryIndex(queries ...func(*sql.DB) error) (bool, error) {
	_, unstable, err := s.readIndexMode(true, false, queries...)
	return unstable, err
}

func (s *Store) readIndexMode(summariesOnly, projectRecords bool, queries ...func(*sql.DB) error) ([]indexedItem, bool, error) {
	dir := filepath.Join(s.Root, "cache")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, false, err
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "items.sqlite"))
	if err != nil {
		return nil, false, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA busy_timeout=5000"); err != nil {
		return nil, false, err
	}
	// Serialize index reconciliation across processes, without taking the item
	// mutation lock (callers may already own it). Files remain authoritative and
	// are read again on every query, so later writes cannot strand stale rows.
	if _, err = db.Exec("BEGIN IMMEDIATE"); err != nil {
		return nil, false, err
	}
	defer db.Exec("ROLLBACK") // harmless after COMMIT
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return nil, false, err
	}
	// Increment when the parser or derivation semantics change.
	const indexVersion = 5
	if version != indexVersion {
		if _, err = db.Exec("DROP TABLE IF EXISTS item_mentions"); err != nil {
			return nil, false, err
		}
		if _, err = db.Exec("DROP TABLE IF EXISTS item_search"); err != nil {
			return nil, false, err
		}
		if _, err = db.Exec("DROP TABLE IF EXISTS items"); err != nil {
			return nil, false, err
		}
		if _, err = db.Exec(fmt.Sprintf("PRAGMA user_version=%d", indexVersion)); err != nil {
			return nil, false, err
		}
	}
	if _, err = db.Exec(`CREATE TABLE IF NOT EXISTS items (
  path TEXT PRIMARY KEY, sha256 TEXT NOT NULL, summary BLOB, item BLOB,
  id TEXT, parent TEXT, status TEXT, mode TEXT, channel TEXT,
  search_prefix TEXT, search_suffix TEXT, search_group TEXT
 )`); err != nil {
		return nil, false, err
	}
	for _, statement := range []string{
		"CREATE INDEX IF NOT EXISTS items_id ON items(id)",
		"CREATE TABLE IF NOT EXISTS item_mentions(path TEXT NOT NULL,target TEXT NOT NULL,PRIMARY KEY(path,target))",
		"CREATE INDEX IF NOT EXISTS mentions_target ON item_mentions(target,path)",
		"CREATE INDEX IF NOT EXISTS items_parent_status ON items(parent,status)",
		"CREATE INDEX IF NOT EXISTS items_mode ON items(mode)",
		"CREATE INDEX IF NOT EXISTS items_status ON items(status)",
		"CREATE VIRTUAL TABLE IF NOT EXISTS item_search USING fts5(path UNINDEXED, text, tokenize='trigram', detail='none', columnsize=0)",
	} {
		if _, err = db.Exec(statement); err != nil {
			return nil, false, err
		}
	}

	type cached struct {
		hash          string
		group         sql.NullString
		valid         bool
		summary, item []byte
	}
	cache := make(map[string]cached)
	query := "SELECT path, sha256, summary, item, search_group, summary IS NOT NULL FROM items"
	if summariesOnly {
		query = "SELECT path, sha256, summary, NULL, search_group, summary IS NOT NULL FROM items"
	}
	if !projectRecords {
		query = "SELECT path,sha256,NULL,NULL,search_group,summary IS NOT NULL FROM items"
	}
	rows, err := db.Query(query)
	if err != nil {
		return nil, false, err
	}
	for rows.Next() {
		var path string
		var row cached
		if err = rows.Scan(&path, &row.hash, &row.summary, &row.item, &row.group, &row.valid); err != nil {
			rows.Close()
			return nil, false, err
		}
		cache[path] = row
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, false, err
	}
	paths, err := s.allPaths()
	if err != nil {
		return nil, false, err
	}
	var records []indexedItem
	pathsByID := make(map[string][]string)
	searchGroups := make(map[string]sql.NullString)
	buffer := make([]byte, 32*1024)
	unstable := false
	changed := false
	for _, path := range paths {
		// Paths are relative so a project and its index can move together.
		key, err := filepath.Rel(s.Root, path)
		if err != nil {
			return nil, false, err
		}
		previous, exists := cache[key]
		searchGroups[key] = previous.group
		delete(cache, key)
		hash, err := hashIndexFile(path, buffer)
		if err != nil {
			if os.IsNotExist(err) {
				unstable = true
			}
			changed = true
			if _, err = db.Exec("DELETE FROM item_mentions WHERE path=?", key); err != nil {
				return nil, false, err
			}
			if _, err = db.Exec("DELETE FROM item_search WHERE path=?", key); err != nil {
				return nil, false, err
			}
			if _, err = db.Exec("DELETE FROM items WHERE path=?", key); err != nil {
				return nil, false, err
			}
			continue
		}
		record := indexedItem{}
		if exists && previous.hash == hash {
			if !projectRecords {
				continue
			}
			if previous.summary == nil {
				continue
			} // unchanged invalid item
			err = json.Unmarshal(previous.summary, &record.summary)
			if err == nil && !summariesOnly {
				err = json.Unmarshal(previous.item, &record.item)
			}
			if err == nil {
				record.summary.SourceHash = hash
				records = append(records, record)
				pathsByID[record.summary.ID] = append(pathsByID[record.summary.ID], key)
				continue
			}
			// An undecodable row is disposable; repair it from the source bytes.
		}
		changed = true
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, false, err
		}
		// Rehash the exact bytes being parsed if the writer replaced the
		// file between hashing it and reading its changed contents.
		sum := sha256.Sum256(data)
		hash = hex.EncodeToString(sum[:])
		item, parseErr := parseItemData(path, data)
		var summaryJSON, itemJSON []byte
		if parseErr == nil {
			record.summary = summarizeItem(item)
			record.item = item
			summaryJSON, err = json.Marshal(record.summary)
			if err != nil {
				return nil, false, err
			}
			itemJSON, err = json.Marshal(item)
			if err != nil {
				return nil, false, err
			}
		}
		prefix, suffix := itemSearchParts(item)
		if _, err = db.Exec("DELETE FROM item_mentions WHERE path=?", key); err != nil {
			return nil, false, err
		}
		if parseErr == nil {
			for _, target := range item.Mentions {
				if _, err = db.Exec("INSERT OR IGNORE INTO item_mentions(path,target) VALUES(?,?)", key, target); err != nil {
					return nil, false, err
				}
			}
		}
		if _, err = db.Exec("DELETE FROM item_search WHERE path=?", key); err != nil {
			return nil, false, err
		}
		if _, err = db.Exec(`INSERT OR REPLACE INTO items(
          path,sha256,summary,item,id,parent,status,mode,channel,search_prefix,search_suffix,search_group
        ) VALUES(?,?,?,?,?,?,?,?,?,?,?,NULL)`, key, hash, summaryJSON, itemJSON,
			item.ID, item.Parent, item.Status, item.Mode, item.Channel, prefix, suffix); err != nil {
			return nil, false, err
		}
		searchGroups[key] = sql.NullString{}
		if parseErr == nil {
			pathsByID[record.summary.ID] = append(pathsByID[record.summary.ID], key)
			record.summary.SourceHash = hash
			if summariesOnly {
				record.item = models.Item{}
			}
			records = append(records, record)
		}
	}
	for path := range cache {
		changed = true
		if _, err = db.Exec("DELETE FROM item_mentions WHERE path=?", path); err != nil {
			return nil, false, err
		}
		if _, err = db.Exec("DELETE FROM item_search WHERE path=?", path); err != nil {
			return nil, false, err
		}
		if _, err = db.Exec("DELETE FROM items WHERE path=?", path); err != nil {
			return nil, false, err
		}
	}
	if !projectRecords && changed {
		// Rehydrate metadata only when source changes can affect inheritance.
		// Unchanged query-only reads never deserialize the archive summaries.
		records = nil
		pathsByID = make(map[string][]string)
		rows, err := db.Query("SELECT path,summary FROM items WHERE summary IS NOT NULL ORDER BY path")
		if err != nil {
			return nil, false, err
		}
		for rows.Next() {
			var path string
			var data []byte
			var record indexedItem
			if err = rows.Scan(&path, &data); err != nil {
				rows.Close()
				return nil, false, err
			}
			if err = json.Unmarshal(data, &record.summary); err != nil {
				rows.Close()
				return nil, false, err
			}
			records = append(records, record)
			pathsByID[record.summary.ID] = append(pathsByID[record.summary.ID], path)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, false, err
		}
	}
	if projectRecords || changed {
		// Group inheritance depends on other verified files. Rebuild only search
		// entries whose resolved group changed; the stored prefix/suffix let SQL
		// do this without loading or decoding conversation text in Go.
		metadata := make([]models.Item, 0, len(records))
		for _, record := range records {
			metadata = append(metadata, record.summary.Item)
		}
		for _, item := range s.prepareListing(metadata, ListOpts{}) {
			for _, path := range pathsByID[item.ID] {
				previous := searchGroups[path]
				if previous.Valid && previous.String == item.Group {
					continue
				}
				if _, err = db.Exec("UPDATE items SET search_group=? WHERE path=?", item.Group, path); err != nil {
					return nil, false, err
				}
				if _, err = db.Exec("DELETE FROM item_search WHERE path=?", path); err != nil {
					return nil, false, err
				}
				if _, err = db.Exec(`INSERT INTO item_search(path,text)
          SELECT path,search_prefix || ? || char(10) || search_suffix FROM items WHERE path=?`, strings.ToLower(item.Group), path); err != nil {
					return nil, false, err
				}
			}
		}
	}

	for _, query := range queries {
		if err = query(db); err != nil {
			return nil, false, err
		}
	}
	after, err := s.allPaths()
	if err != nil {
		return nil, false, err
	}
	if _, err = db.Exec("COMMIT"); err != nil {
		return nil, false, err
	}
	return records, unstable || !sameStrings(paths, after), nil
}

// prepareListing derives cross-file relationships after loading raw indexed
// records. Inherited groups/backlinks must not be cached under a child's hash:
// changing only its parent or a mentioning file changes those relationships.
func (s *Store) prepareListing(parsed []models.Item, opts ListOpts) []models.Item {
	unique := make([]models.Item, 0, len(parsed))
	byID := make(map[string]models.Item, len(parsed))
	for _, item := range parsed {
		if _, ok := byID[item.ID]; !ok {
			byID[item.ID] = item
			unique = append(unique, item)
		}
	}
	backlinks := make(map[string][]string)
	for _, item := range unique {
		for _, id := range item.Mentions {
			backlinks[id] = appendUnique(backlinks[id], item.ID)
		}
	}
	var result []models.Item
	for _, item := range unique {
		if item.Parent != "" {
			item.Group = ""
			seen := map[string]bool{item.ID: true}
			for parentID := item.Parent; parentID != "" && !seen[parentID]; {
				seen[parentID] = true
				parent, ok := byID[parentID]
				if !ok {
					break
				}
				if parent.Parent == "" {
					item.Group = parent.Group
					break
				}
				parentID = parent.Parent
			}
		}
		item.Backlinks = backlinks[item.ID]
		if opts.Parent != nil && item.Parent != *opts.Parent {
			continue
		}
		if opts.Mode != nil && item.Mode != *opts.Mode {
			continue
		}
		if opts.Group != nil && item.Group != *opts.Group {
			continue
		}
		if opts.Channel != nil && item.Channel != *opts.Channel {
			continue
		}
		if opts.Status != nil && item.Status != *opts.Status {
			continue
		}
		result = append(result, item)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Created.Before(result[j].Created) })
	return result
}

func hashIndexFile(path string, buffer []byte) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.CopyBuffer(hash, struct{ io.Reader }{file}, buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// listMetadataItems is for ordering and validation only. Its projections must
// never be written back as complete conversations.
func (s *Store) listMetadataItems(opts ListOpts) ([]models.Item, error) {
	summaries, err := s.ListItemSummaries(opts)
	if err != nil {
		return nil, err
	}
	items := make([]models.Item, 0, len(summaries))
	for _, summary := range summaries {
		items = append(items, summary.ListItem())
	}
	return items, nil
}
