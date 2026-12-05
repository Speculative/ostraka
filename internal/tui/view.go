package tui

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

// listView is what the item list is showing. The inbox is one kind of view;
// the archive is another. Archive is a lifecycle state rather than a channel.
type listView struct {
	channel models.Channel
	archive bool
}

func channelView(ch models.Channel) listView { return listView{channel: ch} }

var archiveView = listView{archive: true}

func (v listView) label() string {
	if v.archive {
		return "Archive"
	}
	ch := string(v.channel)
	return string(ch[0]-32) + ch[1:] // channel names are ASCII lowercase
}

// includes reports whether an item belongs in this view.
//
// Terminal items live in the archive and nowhere else: the store already moves
// them to ARCHIVE/ on disk, and leaving them in their original channel made
// that move invisible — the channel list grew forever and mostly held things
// nobody was going to act on.
func (v listView) includes(item models.Item, showBacklog bool) bool {
	terminal := models.TerminalStatuses[item.Status]
	if v.archive {
		return terminal
	}
	if terminal || item.Channel != v.channel {
		return false
	}
	return showBacklog || item.Status != models.StatusBacklog
}

// statusRank orders the list by who owes the next move: work the agent is
// running now, then work queued for it, then work waiting on the user, then
// everything at rest. The top of the list is where attention should go.
var statusRank = map[models.Status]int{
	models.StatusAgentAcknowledged: 0,
	models.StatusPendingAgent:      1,
	models.StatusPendingUser:       2,
	models.StatusActive:            3,
	models.StatusProposed:          4,
	models.StatusBacklog:           5,
	models.StatusArchived:          6,
}

// rankOf places statuses this build does not know about at the end rather than
// the beginning — an item written by a newer CLI should not silently claim the
// most urgent row in the list.
func rankOf(s models.Status) int {
	if r, ok := statusRank[s]; ok {
		return r
	}
	return len(statusRank)
}

// lastActivity is when the item last changed hands. The body is the opening
// statement, so an item with no turns yet is as old as its creation.
func lastActivity(item models.Item) time.Time {
	if item.Projection != nil {
		return item.Projection.LastActivity
	}
	if n := len(item.Turns); n > 0 {
		return item.Turns[n-1].Timestamp
	}
	return item.Created
}

// sortForDisplay orders by status, then most recent activity first within a
// status. Stable so that items sharing a rank and a timestamp keep whatever
// order the store gave them rather than shuffling between reloads.
func sortForDisplay(items []models.Item) {
	sort.SliceStable(items, func(i, j int) bool {
		ri, rj := rankOf(items[i].Status), rankOf(items[j].Status)
		if ri != rj {
			return ri < rj
		}
		return lastActivity(items[i]).After(lastActivity(items[j]))
	})
}

// prepare filters every item in the store down to this view and orders it,
// also reporting how many backlog items it suppressed. The list says so rather
// than omitting them silently: a row you cannot see and were not told about is
// indistinguishable from one that was lost.
func (v listView) prepare(all []models.Item, showBacklog bool) ([]models.Item, int) {
	out := make([]models.Item, 0, len(all))
	hidden := 0
	for _, item := range all {
		switch {
		case v.includes(item, showBacklog):
			out = append(out, item)
		case !showBacklog && v.includes(item, true):
			// Excluded only by the backlog filter, not by channel or status.
			hidden++
		}
	}
	sortForDisplay(out)
	return out, hidden
}

// rootID identifies the shallow tree owner used by the inbox renderer. A
// malformed grandchild is still displayed under its recorded parent; the
// store rejects new ones, while the UI remains tolerant of older files.
func rootID(item models.Item) string {
	if item.Parent != "" {
		return item.Parent
	}
	return item.ID
}

// prepareGrouped filters and sorts roots as families, then expands each root
// into its direct children unless that root is folded. The returned slice is
// still a flat selection model, which keeps keyboard navigation and existing
// conversation code simple while rendering a one-level tree.
func (v listView) prepareGrouped(all []models.Item, showBacklog bool, collapsed map[string]bool) ([]models.Item, int) {
	return v.prepareGroupedWithOrder(all, showBacklog, collapsed, nil)
}

// prepareGroupedWithOrder is the family sorter used by the live TUI. Explicit
// backlog positions order parked roots, regardless of their children's status.
func (v listView) prepareGroupedWithOrder(all []models.Item, showBacklog bool, collapsed map[string]bool, backlogOrder []string) ([]models.Item, int) {
	return v.prepareGroupedWithOrderAndContext(all, all, showBacklog, collapsed, backlogOrder)
}

// prepareGroupedWithOrderAndContext lets a filtered list use the full snapshot
// to decide whether a backlog child belongs under a non-backlog parent.
func (v listView) prepareGroupedWithOrderAndContext(all, contextItems []models.Item, showBacklog bool, collapsed map[string]bool, backlogOrder []string) ([]models.Item, int) {
	return v.prepareGroupedWithOrdersAndContext(all, contextItems, showBacklog, collapsed, backlogOrder, nil)
}

func (v listView) prepareGroupedWithOrdersAndContext(all, contextItems []models.Item, showBacklog bool, collapsed map[string]bool, backlogOrder []string, childOrders map[string][]string) ([]models.Item, int) {
	// Unit-level view tests and a partially written legacy file may have no
	// stable ID. Grouping such rows would merge unrelated roots under the empty
	// map key, so retain the old flat behavior until IDs are available.
	for _, item := range all {
		if item.ID == "" {
			return v.prepare(all, showBacklog)
		}
	}
	visible := make(map[string]models.Item)
	byID := make(map[string]models.Item, len(contextItems))
	for _, item := range contextItems {
		byID[item.ID] = item
	}
	hidden := 0
	for _, item := range all {
		pinnedBacklogChild := v.isBacklogChildOfNonBacklogParent(item, byID)
		if v.includes(item, showBacklog) || pinnedBacklogChild {
			visible[item.ID] = item
		} else if !showBacklog && v.includes(item, true) {
			hidden++
		}
	}

	groups := make(map[string][]models.Item)
	for _, item := range visible {
		groups[rootID(item)] = append(groups[rootID(item)], item)
	}
	type itemFamily struct {
		key         string
		root        models.Item
		members     []models.Item
		rootVisible bool
		ghost       bool
	}
	families := make([]itemFamily, 0, len(groups))
	for id, family := range groups {
		root, rootVisible := visible[id]
		ghost := false
		if !rootVisible {
			if parent, ok := byID[id]; v.archive && ok {
				// Keep archived children under a display-only copy of their live
				// parent. The parent still belongs to its channel; this ghost only
				// supplies the archive family heading and stable folding key.
				root = parent
				ghost = true
			} else {
				// A dangling parent reference has no useful heading to render.
				// Keep every child reachable as a detached archive row.
				root = family[0]
			}
		}
		families = append(families, itemFamily{
			key: id, root: root, members: family, rootVisible: rootVisible, ghost: ghost,
		})
	}
	backlogPositions := make(map[string]int, len(backlogOrder))
	for i, id := range backlogOrder {
		backlogPositions[id] = i
	}
	type familySortInfo struct {
		rank     int
		activity time.Time
	}
	sortInfo := make(map[string]familySortInfo, len(families))
	for _, family := range families {
		info := familySortInfo{rank: rankOf(family.root.Status), activity: lastActivity(family.root)}
		if parent, ok := byID[family.key]; !v.archive && ok && parent.Status == models.StatusBacklog {
			info.rank = rankOf(models.StatusBacklog)
		}
		if v.archive {
			info.rank = memberRank(family.members)
			info.activity = time.Time{}
			for _, item := range family.members {
				if activity := lastActivity(item); activity.After(info.activity) {
					info.activity = activity
				}
			}
		}
		sortInfo[family.key] = info
	}
	if !v.archive {
		// Family rank and activity used to scan every item from inside the sort
		// comparator. Aggregate them once so list preparation stays O(items +
		// families log families), including during local backlog previews.
		for _, item := range all {
			key := rootID(item)
			info, ok := sortInfo[key]
			if !ok {
				continue
			}
			if parent, ok := byID[key]; !ok || parent.Status != models.StatusBacklog {
				if rank := rankOf(item.Status); rank < info.rank {
					info.rank = rank
				}
			}
			if activity := lastActivity(item); activity.After(info.activity) {
				info.activity = activity
			}
			sortInfo[key] = info
		}
	}
	sort.SliceStable(families, func(i, j int) bool {
		left, right := sortInfo[families[i].key], sortInfo[families[j].key]
		ri, rj := left.rank, right.rank
		if ri != rj {
			return ri < rj
		}
		if ri == rankOf(models.StatusBacklog) {
			pi, iok := backlogPositions[families[i].key]
			pj, jok := backlogPositions[families[j].key]
			switch {
			case iok && jok && pi != pj:
				return pi < pj
			case iok != jok:
				return iok
			}
		}
		ai, aj := left.activity, right.activity
		if !ai.Equal(aj) {
			return ai.After(aj)
		}
		return families[i].key < families[j].key
	})

	out := make([]models.Item, 0, len(visible))
	for _, family := range families {
		members := append([]models.Item(nil), family.members...)
		positions := make(map[string]int)
		if !v.archive {
			order := childOrders[family.key]
			for i, id := range order {
				positions[id] = i
			}
		}
		sort.SliceStable(members, func(i, j int) bool {
			if family.rootVisible {
				if members[i].ID == family.root.ID && members[j].ID != family.root.ID {
					return true
				}
				if members[j].ID == family.root.ID && members[i].ID != family.root.ID {
					return false
				}
			}
			pi, iok := positions[members[i].ID]
			pj, jok := positions[members[j].ID]
			if iok && jok && pi != pj {
				return pi < pj
			}
			if iok != jok {
				return iok
			}
			if !members[i].Created.Equal(members[j].Created) {
				return members[i].Created.Before(members[j].Created)
			}
			return members[i].ID < members[j].ID
		})
		if !family.rootVisible && !family.ghost {
			// The parent is absent, rather than merely outside this view. Do not
			// imply that one child is the parent of its siblings.
			for _, member := range members {
				member.Parent = ""
				out = append(out, member)
			}
			continue
		}
		out = append(out, family.root)
		if v.familyCollapsed(family.root, collapsed) {
			continue
		}
		for _, child := range members {
			if child.ID != family.root.ID {
				out = append(out, child)
			}
		}
	}
	return out, hidden
}

func (v listView) isBacklogChildOfNonBacklogParent(item models.Item, byID map[string]models.Item) bool {
	if v.archive || item.Status != models.StatusBacklog || item.Parent == "" {
		return false
	}
	parent, ok := byID[item.Parent]
	return ok && parent.Status != models.StatusBacklog
}

// familyCollapsed gives archived roots a tidy default while retaining an
// explicit false value after the user expands one. Ghost roots are live, so
// they default open and expose the archived children they stand in for.
func (v listView) familyCollapsed(root models.Item, collapsed map[string]bool) bool {
	if folded, set := collapsed[root.ID]; set {
		return folded
	}
	return v.archive && models.TerminalStatuses[root.Status]
}

func (v listView) familyRank(key string, root models.Item, visible, all []models.Item) int {
	if v.archive {
		return memberRank(visible)
	}
	if root.Status == models.StatusBacklog {
		return rankOf(models.StatusBacklog)
	}
	rank := rankOf(root.Status)
	for _, item := range all {
		if rootID(item) == key && rankOf(item.Status) < rank {
			rank = rankOf(item.Status)
		}
	}
	return rank
}

func memberRank(items []models.Item) int {
	rank := len(statusRank)
	for _, item := range items {
		if rankOf(item.Status) < rank {
			rank = rankOf(item.Status)
		}
	}
	return rank
}

type familySummary struct {
	hasChildren bool
	open        int
	done        int
}

func summarizeFamilies(items []models.Item) map[string]familySummary {
	summaries := make(map[string]familySummary)
	for _, item := range items {
		key := rootID(item)
		summary := summaries[key]
		if item.Parent != "" {
			summary.hasChildren = true
		}
		if models.TerminalStatuses[item.Status] {
			summary.done++
		} else if item.ID != key {
			summary.open++
		}
		summaries[key] = summary
	}
	return summaries
}

func familyCounts(root models.Item, all []models.Item) (open, done int) {
	for _, item := range all {
		if rootID(item) != root.ID {
			continue
		}
		if models.TerminalStatuses[item.Status] {
			done++
		} else if item.ID != root.ID {
			open++
		}
	}
	return open, done
}

// listMinContentWidth is the narrowest the list column ever gets: listWidth
// floors at 24 and the panel spends 2 on padding. Anything wider than this
// wraps, and a marker broken across two lines reads as a typo rather than a
// sentence — which is exactly how the first version of this label looked.
const listMinContentWidth = 22

// hiddenBacklogLabel is the marker the list shows in place of the rows it is
// suppressing. It names the key that reveals them, because the count alone
// tells you something is missing without telling you how to get it back.
//
// Kept short enough to fit listMinContentWidth unwrapped, which rules out the
// longer "— b to show" phrasing at an 80-column terminal.
func hiddenBacklogLabel(n int) string {
	switch {
	case n <= 0:
		return ""
	case n == 1:
		return "1 backlog item (b)"
	default:
		return fmt.Sprintf("%d backlog items (b)", n)
	}
}

// hiddenBacklogRow centres the label between horizontal rules, filling the
// column exactly. When the column is too narrow for a rule on each side the
// label is rendered alone: a one-sided or single-dash rule reads as damage
// rather than decoration, and the label is the part that carries meaning.
func hiddenBacklogRow(label string, width int) string {
	if label == "" {
		return ""
	}
	// One space of breathing room either side of the text.
	pad := width - len([]rune(label)) - 2
	if pad < 2 || width <= 0 {
		return label
	}
	left := pad / 2
	return strings.Repeat("─", left) + " " + label + " " + strings.Repeat("─", pad-left)
}
