package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"fmt"
	"github.com/Speculative/ostraka/internal/debuglog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

var channelDirs = map[models.Channel]string{
	models.ChannelInbox: "INBOX",
}

const archiveDir = "ARCHIVE"

const itemIDAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"

var itemIDEncoding = base32.NewEncoding(itemIDAlphabet).WithPadding(base32.NoPadding)

type ListOpts struct {
	Channel *models.Channel
	Status  *models.Status
	Group   *string
	Parent  *string
	Mode    *models.AgentMode
}

var groupRe = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// ValidateGroup accepts the small, stable identifier vocabulary used by the
// item grouping feature. An empty group means ungrouped and is valid when
// clearing an existing assignment.
func ValidateGroup(group string) error {
	if group == "" {
		return nil
	}
	if group == "none" || len(group) > 64 || !groupRe.MatchString(group) {
		return fmt.Errorf("group %q must be a lowercase slug (for example v1 or post-v1)", group)
	}
	return nil
}

type Store struct {
	Root string
}

func ValidateChannel(channel models.Channel) error {
	if !models.ValidChannel(channel) {
		return fmt.Errorf("unsupported channel %q (only inbox is supported)", channel)
	}
	return nil
}

func FindRoot(start string) (string, error) {
	dir := start
	for {
		candidate := filepath.Join(dir, ".ostraka")
		if info, err := os.Stat(candidate); err == nil && info.IsDir() {
			return candidate, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("no .ostraka/ directory found in %s or any parent", start)
}

func NewStore(root string) (*Store, error) {
	subdirs := append(dirValues(), archiveDir, activityDir, partialTraceDir, reviewDir)
	for _, sub := range subdirs {
		if err := os.MkdirAll(filepath.Join(root, sub), 0755); err != nil {
			return nil, err
		}
	}
	return &Store{Root: root}, nil
}

func dirValues() []string {
	dirs := make([]string, 0, len(channelDirs))
	for _, d := range channelDirs {
		dirs = append(dirs, d)
	}
	return dirs
}

func (s *Store) allPaths() ([]string, error) {
	var paths []string
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		subdir := filepath.Join(s.Root, e.Name())
		files, err := filepath.Glob(filepath.Join(subdir, "*.md"))
		if err != nil {
			return nil, err
		}
		paths = append(paths, files...)
	}
	return paths, nil
}

func (s *Store) pathForID(id string) (string, error) {
	paths, err := s.allPaths()
	if err != nil {
		return "", err
	}
	for _, p := range paths {
		if filepath.Base(p) == id+".md" {
			return p, nil
		}
	}
	return "", fmt.Errorf("item %q not found", id)
}

func (s *Store) itemPath(item models.Item) string {
	item.Status = models.NormalizeStatus(item.Status)
	if models.TerminalStatuses[item.Status] {
		return filepath.Join(s.Root, archiveDir, item.ID+".md")
	}
	return filepath.Join(s.Root, channelDirs[item.Channel], item.ID+".md")
}

// listRetries bounds the re-scan below. One retry closes the window in
// practice; the cap is only there so a pathological writer cannot spin us.
const listRetries = 2

func (s *Store) ListItems(opts ListOpts) ([]models.Item, error) {
	defer debuglog.Span("store.list")()
	if opts.Channel != nil {
		if err := ValidateChannel(*opts.Channel); err != nil {
			return nil, err
		}
	}
	for attempt := 0; ; attempt++ {
		items, unstable, err := s.listOnce(opts)
		if err != nil {
			return nil, err
		}
		// A path that existed during the directory scan but not by the time we
		// read it is an item being moved between a channel and the archive,
		// not a missing one. Re-scanning finds it at its new location; dropping
		// it would report the item as gone for one reload, which is enough to
		// lose the selection sitting on it.
		if !unstable || attempt == listRetries {
			return items, nil
		}
	}
}

func (s *Store) listOnce(opts ListOpts) (items []models.Item, unstable bool, err error) {
	if opts != (ListOpts{}) {
		unstable, err = s.readQueryIndex(func(db *sql.DB) error {
			where, args := itemWhere(opts)
			var queryErr error
			items, queryErr = queryConversations(db, where, args...)
			return queryErr
		})
		if err == nil {
			return items, unstable, nil
		}
	}

	records, unstable, err := s.indexedSnapshot(false)
	if err != nil {
		return nil, false, err
	}
	parsed := make([]models.Item, 0, len(records))
	for _, record := range records {
		parsed = append(parsed, record.item)
	}
	return s.prepareListing(parsed, opts), unstable, nil
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	set := make(map[string]struct{}, len(a))
	for _, s := range a {
		set[s] = struct{}{}
	}
	for _, s := range b {
		if _, ok := set[s]; !ok {
			return false
		}
	}
	return true
}

func (s *Store) GetItem(id string) (models.Item, error) {
	defer debuglog.Span("store.get")()
	path, err := s.pathForID(id)
	if err != nil {
		return models.Item{}, err
	}
	item, err := ParseItem(path)
	if err != nil {
		return models.Item{}, err
	}
	return s.inheritGroup(item), nil
}

func (s *Store) inheritGroup(item models.Item) models.Item {
	if item.Parent == "" {
		return item
	}
	rootID := item.Parent
	seen := map[string]bool{item.ID: true}
	for rootID != "" && !seen[rootID] {
		seen[rootID] = true
		path, err := s.pathForID(rootID)
		if err != nil {
			item.Group = ""
			return item
		}
		parent, err := ParseItem(path)
		if err != nil {
			item.Group = ""
			return item
		}
		if parent.Parent == "" {
			item.Group = parent.Group
			return item
		}
		rootID = parent.Parent
	}
	item.Group = ""
	return item
}

// RenameItem changes an item's single-line title without changing its body,
// turns, or filesystem location.
func (s *Store) RenameItem(id, title string) (models.Item, error) {
	return s.RenameItemBy(id, title, models.ActorUser)
}

// RenameItemBy records which actor changed the item's title. Agent-authored
// changes remain visible in the root journal without prompting the same agent.
func (s *Store) RenameItemBy(id, title string, actor models.Actor) (models.Item, error) {
	unlock, err := s.lockItems()
	if err != nil {
		return models.Item{}, err
	}
	defer unlock()
	if err := ValidateTitle(title); err != nil {
		return models.Item{}, err
	}
	path, err := s.pathForID(id)
	if err != nil {
		return models.Item{}, err
	}
	item, err := ParseItem(path)
	if err != nil {
		return models.Item{}, err
	}
	oldTitle := item.Title
	item.Title = strings.TrimSpace(title)
	if item.Title == oldTitle {
		return item, nil
	}
	if err := WriteItem(item, path); err != nil {
		return models.Item{}, err
	}
	rootID := item.ID
	if item.Parent != "" {
		rootID = item.Parent
	}
	if err := s.appendActivity(rootID, models.Activity{
		ID:            activityID(time.Now().UTC()),
		Type:          ActivityItemRenamed,
		ItemID:        item.ID,
		ItemTitle:     item.Title,
		PreviousTitle: oldTitle,
		ChildID:       childActivityID(item),
		ChildTitle:    childActivityTitle(item),
		Result:        "renamed",
		Actor:         actor,
		Timestamp:     time.Now().UTC(),
	}); err != nil {
		return models.Item{}, err
	}
	return item, nil
}

// SetMode changes the execution mode persisted with an item. Chat mode is a
// prompt-level read-only instruction; code mode is serialized against other
// code dispatches, while chat dispatches can overlap with either mode.
func (s *Store) SetMode(id string, mode models.AgentMode) (models.Item, error) {
	unlock, err := s.lockItems()
	if err != nil {
		return models.Item{}, err
	}
	defer unlock()
	return s.setMode(id, mode)
}

func (s *Store) setMode(id string, mode models.AgentMode) (models.Item, error) {
	if !models.ValidAgentMode(mode) {
		return models.Item{}, fmt.Errorf("unsupported agent mode %q", mode)
	}
	path, err := s.pathForID(id)
	if err != nil {
		return models.Item{}, err
	}
	item, err := ParseItem(path)
	if err != nil {
		return models.Item{}, err
	}
	if item.Mode == mode {
		return item, nil
	}
	if item.DelegationPending() {
		return models.Item{}, fmt.Errorf("stop worker %s before changing its mode", id)
	}
	if mode == models.AgentModeGoal {
		goal, found, err := s.GoalItem()
		if err != nil {
			return models.Item{}, err
		}
		if found && goal.ID != id {
			return models.Item{}, fmt.Errorf("goal mode already belongs to item %s", goal.ID)
		}
	}
	item.Goal = nil
	item.Mode = mode
	if err := WriteItem(item, path); err != nil {
		return models.Item{}, err
	}
	return item, nil
}

func (s *Store) CreateItem(channel models.Channel, title, body string, itemType models.ItemType, status models.Status, parent string) (models.Item, error) {
	return s.CreateItemBy(channel, title, body, itemType, status, parent, models.ActorUser)
}

func (s *Store) CreateItemBy(channel models.Channel, title, body string, itemType models.ItemType, status models.Status, parent string, actor models.Actor) (models.Item, error) {
	return s.CreateItemWithGroupBy(channel, title, body, itemType, status, parent, "", actor)
}

// CreateItemWithGroup creates an item and assigns a group to a new root. A
// child always inherits its root's group and cannot create a second grouping
// axis of its own.
func (s *Store) CreateItemWithGroup(channel models.Channel, title, body string, itemType models.ItemType, status models.Status, parent, group string) (models.Item, error) {
	return s.CreateItemWithGroupBy(channel, title, body, itemType, status, parent, group, models.ActorUser)
}

func (s *Store) CreateItemWithGroupBy(channel models.Channel, title, body string, itemType models.ItemType, status models.Status, parent, group string, actor models.Actor) (models.Item, error) {
	unlock, err := s.lockItems()
	if err != nil {
		return models.Item{}, err
	}
	defer unlock()
	status = models.NormalizeStatus(status)
	if err := ValidateChannel(channel); err != nil {
		return models.Item{}, err
	}
	if err := ValidateGroup(group); err != nil {
		return models.Item{}, err
	}
	if parent != "" && group != "" {
		return models.Item{}, fmt.Errorf("group can only be assigned to a root item")
	}
	if err := ValidateTitle(title); err != nil {
		return models.Item{}, err
	}
	var parentItem models.Item
	if parent != "" {
		var err error
		parentItem, err = s.GetItem(parent)
		if err != nil {
			return models.Item{}, fmt.Errorf("parent %q: %w", parent, err)
		}
		if parentItem.Parent != "" {
			return models.Item{}, fmt.Errorf("parent %q is a subthread; subthreads cannot be nested", parent)
		}
		if models.TerminalStatuses[parentItem.Status] {
			return models.Item{}, fmt.Errorf("cannot create a subthread under terminal item %q", parent)
		}
	}
	// An agent's active child under a root goal is delegated work. Decision
	// children remain pending-user and never dispatch just because they exist.
	if parent != "" && actor == models.ActorAgent && status == models.StatusActive && parentItem.Mode == models.AgentModeGoal && parentItem.Goal != nil {
		status = models.StatusPendingAgent
	}
	// Check collisions across the complete namespace so live and archived
	// items, including legacy timestamp IDs, can coexist safely.
	paths, err := s.allPaths()
	if err != nil {
		return models.Item{}, err
	}
	existing := make(map[string]bool, len(paths))
	for _, p := range paths {
		existing[filepath.Base(p[:len(p)-3])] = true // strip .md
	}

	now := time.Now().UTC()
	item := models.Item{
		Channel: channel,
		Type:    itemType,
		Status:  status,
		Mode:    models.AgentModeCode,
		Created: now,
		Parent:  parent,
		Group:   group,
		Title:   strings.TrimSpace(title),
		Body:    body,
	}
	item.Mentions = itemMentionIDs(item.Body, nil)
	for {
		id, err := newItemID()
		if err != nil {
			return models.Item{}, err
		}
		if existing[id] {
			continue
		}
		release, acquired, err := s.reserveItemID(id)
		if err != nil {
			return models.Item{}, err
		}
		if !acquired {
			continue
		}
		item.ID = id
		err = WriteItem(item, s.itemPath(item))
		release()
		if err != nil {
			return models.Item{}, err
		}
		break
	}
	if parent == "" && item.Status == models.StatusBacklog {
		if err := s.addBacklogRoot(item.ID); err != nil {
			return models.Item{}, err
		}
	}
	if parent != "" {
		if err := s.appendChildOrderIfPresent(parent, item.ID); err != nil {
			return models.Item{}, err
		}
		if err := s.addSubthreadActivity(parentItem, item, ActivitySubthreadCreated, "", actor); err != nil {
			return models.Item{}, err
		}
	}
	return item, nil
}

// SetGroup assigns group to the root owning id. Passing an empty group clears
// the assignment. The returned item is the root whose frontmatter changed.
func (s *Store) SetGroup(id, group string) (models.Item, error) {
	return s.SetGroupBy(id, group, models.ActorUser)
}

func (s *Store) SetGroupBy(id, group string, actor models.Actor) (models.Item, error) {
	unlock, err := s.lockItems()
	if err != nil {
		return models.Item{}, err
	}
	defer unlock()
	if err := ValidateGroup(group); err != nil {
		return models.Item{}, err
	}
	item, err := s.GetItem(id)
	if err != nil {
		return models.Item{}, err
	}
	rootID := item.ID
	if item.Parent != "" {
		rootID = item.Parent
	}
	root, err := s.GetItem(rootID)
	if err != nil {
		return models.Item{}, fmt.Errorf("root %q: %w", rootID, err)
	}
	if root.Parent != "" {
		return models.Item{}, fmt.Errorf("item %q has an invalid nested parent", id)
	}
	oldGroup := root.Group
	if oldGroup == group {
		return root, nil
	}
	root.Group = group
	if err := WriteItem(root, s.itemPath(root)); err != nil {
		return models.Item{}, err
	}
	result := group
	if result == "" {
		result = "none"
	}
	previous := oldGroup
	if previous == "" {
		previous = "none"
	}
	if err := s.appendActivity(root.ID, models.Activity{
		ID:            activityID(time.Now().UTC()),
		Type:          ActivityItemGroupChanged,
		ItemID:        root.ID,
		ItemTitle:     root.Title,
		Group:         group,
		PreviousGroup: oldGroup,
		Result:        previous + " → " + result,
		Actor:         actor,
		Timestamp:     time.Now().UTC(),
	}); err != nil {
		return models.Item{}, err
	}
	return root, nil
}

func newItemID() (string, error) {
	// Five bytes encode to eight base32 symbols: 40 bits of project-local
	// entropy. Grouping the symbols makes IDs easier to scan and type.
	var random [5]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("generate item ID: %w", err)
	}
	encoded := itemIDEncoding.EncodeToString(random[:])
	return encoded[:4] + "-" + encoded[4:], nil
}

// reserveItemID prevents concurrent creators from publishing the same ID in
// different item directories. A reservation left by a crash only removes one
// random value from the 40-bit namespace; later creations simply choose again.
func (s *Store) reserveItemID(id string) (release func(), acquired bool, err error) {
	path := filepath.Join(s.Root, ".item-id-"+id)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if os.IsExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return nil, false, err
	}
	return func() { _ = os.Remove(path) }, true, nil
}

// CreateSubthread accepts either a root or one of its children and always
// attaches the new item directly to the root. This is the store-level guard
// behind the product's one-level tree invariant.
func (s *Store) CreateSubthread(contextID string, title, body string, itemType models.ItemType, status models.Status) (models.Item, error) {
	return s.CreateSubthreadBy(contextID, title, body, itemType, status, models.ActorUser)
}

func (s *Store) CreateSubthreadBy(contextID string, title, body string, itemType models.ItemType, status models.Status, actor models.Actor) (models.Item, error) {
	context, err := s.GetItem(contextID)
	if err != nil {
		return models.Item{}, err
	}
	rootID := context.ID
	if context.Parent != "" {
		rootID = context.Parent
	}
	item, err := s.CreateItemBy(context.Channel, title, body, itemType, status, rootID, actor)
	if err != nil {
		return models.Item{}, err
	}
	item.Group = context.Group
	return item, nil
}

// AddMention creates a directed mention from firstID to secondID by
// appending @secondID to the first item's text. Only the mentioner is written,
// so reparenting or editing either endpoint cannot leave a reciprocal edge
// index out of sync.
func (s *Store) AddMention(firstID, secondID string) (models.Item, error) {
	unlock, err := s.lockItems()
	if err != nil {
		return models.Item{}, err
	}
	defer unlock()
	first, err := s.GetItem(firstID)
	if err != nil {
		return models.Item{}, err
	}
	second, err := s.GetItem(secondID)
	if err != nil {
		return models.Item{}, err
	}
	if first.ID == second.ID {
		return models.Item{}, fmt.Errorf("an item cannot be related to itself")
	}
	if !contains(first.Mentions, second.ID) {
		first.Body = appendMention(first.Body, second.ID)
		first.Mentions = MentionIDs(first.Body)
	}
	if err := WriteItem(first, s.itemPath(first)); err != nil {
		return models.Item{}, err
	}
	return first, nil
}

// MentionedItems returns the items named by id's outgoing @mentions.
func (s *Store) MentionedItems(id string) ([]models.Item, error) {
	if result, err := s.relatedItems(id, false); err == nil {
		return result, nil
	}

	item, err := s.GetItem(id)
	if err != nil {
		return nil, err
	}
	all, err := s.ListItems(ListOpts{})
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool)
	for _, mentionedID := range item.Mentions {
		ids[mentionedID] = true
	}
	return itemsWithIDs(all, ids), nil
}

// BacklinkItems returns items whose text mentions id after source verification.
func (s *Store) BacklinkItems(id string) ([]models.Item, error) {
	if result, err := s.relatedItems(id, true); err == nil {
		return result, nil
	}

	if _, err := s.GetItem(id); err != nil {
		return nil, err
	}
	all, err := s.ListItems(ListOpts{})
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool)
	for _, candidate := range all {
		if contains(candidate.Mentions, id) {
			ids[candidate.ID] = true
		}
	}
	return itemsWithIDs(all, ids), nil
}

func itemsWithIDs(items []models.Item, ids map[string]bool) []models.Item {
	var out []models.Item
	for _, item := range items {
		if ids[item.ID] {
			out = append(out, item)
		}
	}
	return out
}

func contains(values []string, value string) bool {
	for _, existing := range values {
		if existing == value {
			return true
		}
	}
	return false
}

func appendMention(body, id string) string {
	mention := "@" + id
	if strings.TrimSpace(body) == "" {
		return mention
	}
	return strings.TrimRight(body, "\n") + "\n\n" + mention
}

func appendUnique(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func (s *Store) AddTurn(id string, actor models.Actor, content string) (models.Item, error) {
	unlock, err := s.lockItems()
	if err != nil {
		return models.Item{}, err
	}
	defer unlock()
	return s.addTurnLocked(id, actor, content)
}

// AddCommitRequestTurn queues an explicit approval in a mode that can write.
func (s *Store) AddCommitRequestTurn(id, content string) (models.Item, error) {
	unlock, err := s.lockItems()
	if err != nil {
		return models.Item{}, err
	}
	defer unlock()
	return s.appendTurnLocked(id, models.ActorUser, content, true)
}

// addTurnLocked appends a turn while the caller owns the item mutation lock.
// Review operations use the same transition after taking the review lock first
// so their durable receipt and the corresponding item turn can be reconciled.
func (s *Store) addTurnLocked(id string, actor models.Actor, content string) (models.Item, error) {
	return s.appendTurnLocked(id, actor, content, false)
}

func (s *Store) appendTurnLocked(id string, actor models.Actor, content string, commitRequest bool) (models.Item, error) {
	path, err := s.pathForID(id)
	if err != nil {
		return models.Item{}, err
	}
	item, err := ParseItem(path)
	if err != nil {
		return models.Item{}, err
	}
	if err := s.validateChildStatusTransition(item, item.Status); err != nil {
		return models.Item{}, err
	}
	if commitRequest && item.DelegationPending() {
		return models.Item{}, fmt.Errorf("stop worker %s before requesting a commit", id)
	}
	if commitRequest && models.TerminalStatuses[item.Status] {
		return models.Item{}, fmt.Errorf("reopen the destination item before requesting a commit")
	}
	before := item
	acknowledged := time.Time{}
	if actor == models.ActorAgent {
		acknowledged = item.DispatchAcknowledgedAt
		// Only the first reply inherits the dispatch's place in the timeline.
		// Keep the running marker until unwind to protect a queued follow-up.
		for i := len(item.Turns) - 1; !acknowledged.IsZero() && i >= 0; i-- {
			if item.Turns[i].Actor == models.ActorAgent {
				if !item.Turns[i].Timestamp.Before(acknowledged) {
					acknowledged = time.Time{}
				}
				break
			}
		}
	}
	item.Turns = append(item.Turns, models.Turn{
		AcknowledgedAt: acknowledged,
		Actor:          actor,
		Timestamp:      time.Now().UTC(),
		Content:        content,
	})
	item.Mentions = itemMentionIDs(item.Body, item.Turns)
	if actor == models.ActorUser && item.Mode == models.AgentModeGoal && item.Goal == nil {
		if models.TerminalStatuses[item.Status] || item.Status == models.StatusBacklog || item.Status == models.StatusProposed {
			return models.Item{}, fmt.Errorf("goal mode requires a live item")
		}
		if strings.TrimSpace(content) == "" {
			return models.Item{}, fmt.Errorf("goal must not be blank")
		}
		item.Goal = &models.Goal{Prompt: content, StartedAt: item.Turns[len(item.Turns)-1].Timestamp}
		item.Status = models.StatusPendingAgent
	}
	if actor == models.ActorUser && (models.AcceptsDispatchRequest(item.Status) || commitRequest) {
		item.Status = models.StatusPendingAgent
		item.DispatchHeld = false
		if commitRequest && item.Mode == models.AgentModeChat {
			item.Mode = models.AgentModeCode
		}
	}
	// Pending-agent with a running marker is a newer request than the reply.
	if actor == models.ActorAgent && (item.Status != models.StatusPendingAgent || item.DispatchAcknowledgedAt.IsZero()) {
		if next, ok := StatusAfterAgentTurn(item.Status); ok {
			if err := s.validateChildStatusTransition(item, next); err != nil {
				return models.Item{}, err
			}
			item.Status = next
			item.DispatchHeld = false
		}
	}
	// A status change can move the file between channel and archive
	// directories, so re-derive the path rather than writing to the one the
	// item was read from.
	newPath := s.itemPath(item)
	if err := WriteItem(item, newPath); err != nil {
		return models.Item{}, err
	}
	if newPath != path {
		// Write the new location before dropping the old one. The reverse order
		// leaves a window where the item exists nowhere, and a concurrent reload
		// would show it as deleted.
		if err := os.Remove(path); err != nil {
			return models.Item{}, err
		}
	}
	if before.Status != item.Status {
		if err := s.reconcileBacklogMembership(before, item); err != nil {
			return models.Item{}, err
		}
	}
	if err := s.recordGoalChildTurn(item); err != nil {
		return models.Item{}, err
	}
	return item, nil
}

// StatusAfterAgentTurn gives the status an item moves to once the agent has
// spoken, and whether it moves at all. An agent turn hands the ball back to
// the user, mirroring the advance to pending-agent that a user turn triggers;
// without it an item stays flagged for the agent after it has already been
// answered and keeps resurfacing in the pending-agent queue.
//
// Backlog and the terminal statuses are left alone: those are parked states,
// and an agent turn is not a request for the user to do anything.
func StatusAfterAgentTurn(current models.Status) (models.Status, bool) {
	switch current {
	case models.StatusActive, models.StatusPendingAgent, models.StatusAgentAcknowledged:
		return models.StatusPendingUser, true
	}
	return current, false
}

func (s *Store) SetStatus(id string, status models.Status) (models.Item, error) {
	return s.SetStatusBy(id, status, models.ActorUser)
}

func (s *Store) SetStatusBy(id string, status models.Status, actor models.Actor) (models.Item, error) {
	return s.setStatusBy(id, status, actor, false)
}

// ChangeStatusBy applies the user-facing activation semantics atomically.
func (s *Store) ChangeStatusBy(id string, status models.Status, actor models.Actor) (models.Item, error) {
	return s.setStatusBy(id, status, actor, true)
}

func (s *Store) setStatusBy(id string, status models.Status, actor models.Actor, activate bool) (models.Item, error) {
	unlock, err := s.lockItems()
	if err != nil {
		return models.Item{}, err
	}
	defer unlock()
	return s.setStatusLocked(id, status, actor, activate)
}

// RequestDispatch queues explicit Go or Start from the latest lifecycle state.
func (s *Store) RequestDispatch(id string, allowParked bool) (models.Item, error) {
	unlock, err := s.lockItems()
	if err != nil {
		return models.Item{}, err
	}
	defer unlock()
	item, err := s.GetItem(id)
	if err != nil {
		return models.Item{}, err
	}
	if item.Status == models.StatusAgentAcknowledged ||
		(!models.AcceptsDispatchRequest(item.Status) &&
			!(allowParked && (item.Status == models.StatusBacklog || item.Status == models.StatusProposed))) {
		return item, nil
	}
	return s.setStatusLocked(id, models.StatusPendingAgent, models.ActorUser, false)
}

func (s *Store) setStatusLocked(id string, status models.Status, actor models.Actor, activate bool) (models.Item, error) {
	status = models.NormalizeStatus(status)
	oldPath, err := s.pathForID(id)
	if err != nil {
		return models.Item{}, err
	}
	item, err := ParseItem(oldPath)
	if err != nil {
		return models.Item{}, err
	}
	if item.DelegationPending() {
		return models.Item{}, fmt.Errorf("stop worker %s before changing its status", id)
	}
	if activate && status == models.StatusActive {
		status = item.StatusOnActivation()
	}
	if err := s.validateChildStatusTransition(item, status); err != nil {
		return models.Item{}, err
	}
	if models.TerminalStatuses[status] && item.Parent == "" {
		children, err := s.listMetadataItems(ListOpts{Parent: &item.ID})
		if err != nil {
			return models.Item{}, err
		}
		for _, child := range children {
			if child.Parent == item.ID && !models.TerminalStatuses[child.Status] {
				return models.Item{}, fmt.Errorf("cannot close root %q while subthread %q is still open", item.ID, child.ID)
			}
		}
	}
	if item.Mode == models.AgentModeGoal && (models.TerminalStatuses[status] || status == models.StatusBacklog || status == models.StatusProposed) {
		return models.Item{}, fmt.Errorf("end goal mode for item %s before parking or archiving it", id)
	}
	oldStatus := item.Status
	item.Status = status
	item.DispatchHeld = false
	if activate && (status == models.StatusPendingUser || status == models.StatusBacklog || models.TerminalStatuses[status]) {
		item.ActivityWakeAfter = time.Now().UTC()
	}
	newPath := s.itemPath(item)
	if err := WriteItem(item, newPath); err != nil {
		return models.Item{}, err
	}
	// Only after the new file exists, so the item is never absent from both
	// locations at once. A reader that lands in between sees it twice, which
	// is harmless — a reader that saw it in neither would show it as gone.
	if newPath != oldPath {
		if err := os.Remove(oldPath); err != nil {
			return models.Item{}, err
		}
	}
	if item.Parent != "" && !models.TerminalStatuses[oldStatus] && models.TerminalStatuses[status] {
		root, rootErr := s.GetItem(item.Parent)
		if rootErr != nil {
			return models.Item{}, rootErr
		}
		if err := s.appendActivity(root.ID, models.Activity{
			ID:         activityID(time.Now().UTC()),
			Type:       ActivitySubthreadClosed,
			ChildID:    item.ID,
			ChildTitle: item.Title,
			Result:     string(status),
			Actor:      actor,
			Timestamp:  time.Now().UTC(),
		}); err != nil {
			return models.Item{}, err
		}
	}
	if err := s.reconcileBacklogMembership(models.Item{ID: item.ID, Parent: item.Parent, Status: oldStatus}, item); err != nil {
		return models.Item{}, err
	}
	return item, nil
}

// validateChildStatusTransition preserves the one-level family lifecycle:
// once a root is archived, every child must remain archived as well. A child
// can become live again only after its parent is reopened or the child is
// moved to a different root. Keeping this check in the store covers CLI,
// TUI, and supervisor status transitions alike.
func (s *Store) validateChildStatusTransition(item models.Item, status models.Status) error {
	if item.Parent == "" || models.TerminalStatuses[status] {
		return nil
	}
	parent, err := s.GetItem(item.Parent)
	if err != nil {
		return fmt.Errorf("parent %q for child %q: %w", item.Parent, item.ID, err)
	}
	if models.TerminalStatuses[parent.Status] {
		return fmt.Errorf("cannot set child %q to %q while parent %q is archived; unarchive the parent or reparent the child first", item.ID, status, parent.ID)
	}
	return nil
}

func (s *Store) DeleteItem(id string) error {
	return s.DeleteItemBy(id, models.ActorUser)
}

func (s *Store) DeleteItemBy(id string, actor models.Actor) error {
	unlock, err := s.lockItems()
	if err != nil {
		return err
	}
	defer unlock()
	path, err := s.pathForID(id)
	if err != nil {
		return err
	}
	deleted, err := ParseItem(path)
	if err != nil {
		return err
	}
	if deleted.DelegationPending() {
		return fmt.Errorf("stop worker %s before deleting it", id)
	}
	if deleted.Mode == models.AgentModeGoal {
		return fmt.Errorf("end goal mode for item %s before deleting it", id)
	}
	items, err := s.listMetadataItems(ListOpts{Parent: &id})
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.Parent == id {
			return fmt.Errorf("cannot delete item %q while it has subthreads", id)
		}
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	if err := s.deletePartialTraces(id); err != nil {
		return err
	}
	if deleted.Parent == "" {
		if err := s.removeBacklogRoot(deleted.ID); err != nil {
			return err
		}
	} else {
		if err := s.appendActivity(deleted.Parent, models.Activity{
			ID:         activityID(time.Now().UTC()),
			Type:       ActivitySubthreadDeleted,
			ChildID:    deleted.ID,
			ChildTitle: deleted.Title,
			Result:     "deleted",
			Actor:      actor,
			Timestamp:  time.Now().UTC(),
		}); err != nil {
			return err
		}
	}
	return nil
}

func childActivityID(item models.Item) string {
	if item.Parent == "" {
		return ""
	}
	return item.ID
}

func childActivityTitle(item models.Item) string {
	if item.Parent == "" {
		return ""
	}
	return item.Title
}
