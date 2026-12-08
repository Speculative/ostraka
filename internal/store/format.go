package store

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Speculative/ostraka/internal/models"

	"gopkg.in/yaml.v3"
)

const turnSep = "\n\n---\n"

var attributionRe = regexp.MustCompile(`^\*\*(\w+) · ([^ ·]+)(?: · acknowledged ([^ ]+))?\*\*$`)

// mentionRe deliberately recognizes a conservative item-ID-shaped token.
// The store still treats unresolved mentions as text: once an item with that
// ID exists, backlink traversal will discover it without any index update.
var mentionRe = regexp.MustCompile(`(^|[^A-Za-z0-9_-])@([A-Za-z0-9]+(-[A-Za-z0-9]+)*)`)

type frontmatter struct {
	Delegation             *delegationFrontmatter `yaml:"delegation,omitempty"`
	DispatchAcknowledgedAt time.Time              `yaml:"dispatch_acknowledged_at,omitempty"`
	ActivityWakeAfter      time.Time              `yaml:"activity_wake_after,omitempty"`
	DispatchHeld           bool                   `yaml:"dispatch_held,omitempty"`
	ID                     string                 `yaml:"id"`
	Channel                string                 `yaml:"channel"`
	Type                   string                 `yaml:"type"`
	Status                 string                 `yaml:"status"`
	Mode                   string                 `yaml:"mode,omitempty"`
	Goal                   *goalFrontmatter       `yaml:"goal,omitempty"`
	Created                string                 `yaml:"created"`
	Parent                 string                 `yaml:"parent,omitempty"`
	Group                  string                 `yaml:"group,omitempty"`
	Title                  string                 `yaml:"title,omitempty"`
}

type goalFrontmatter models.Goal

func (g goalFrontmatter) MarshalYAML() (any, error) {
	type plainGoal goalFrontmatter
	return quoteYAMLText(plainGoal(g), "prompt", g.Prompt)
}

type delegationFrontmatter models.Delegation

func (d delegationFrontmatter) MarshalYAML() (any, error) {
	type plainDelegation delegationFrontmatter
	return quoteYAMLText(plainDelegation(d), "assignment", d.Assignment)
}

// yaml.v3's literal-block encoder can discard leading blank lines.
func quoteYAMLText(value any, field, text string) (any, error) {
	var node yaml.Node
	if err := node.Encode(value); err != nil {
		return nil, err
	}
	for i := 0; i < len(node.Content); i += 2 {
		if node.Content[i].Value == field {
			node.Content[i+1].Style = yaml.DoubleQuotedStyle
			node.Content[i+1].Value = text
			break
		}
	}
	return &node, nil
}

// titleMaxLen bounds a derived title. Only items written before title existed
// need deriving, and their bodies run to paragraphs; the cut keeps one of them
// from being a de facto multi-line title again.
const titleMaxLen = 80

// DeriveTitle produces a single-line title from a body. It is the fallback for
// items written before the title field existed: they are read with a derived
// title and gain a real one the next time they are written, so no separate
// migration step is needed.
func DeriveTitle(body string) string {
	line := body
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimSpace(line)
	if r := []rune(line); len(r) > titleMaxLen {
		line = strings.TrimRight(string(r[:titleMaxLen-1]), " ") + "…"
	}
	return line
}

// ErrTitleNotSingleLine rejects a title that would break list rendering.
// Sanitising silently would store something other than what was typed.
var ErrTitleNotSingleLine = fmt.Errorf("title must be a single non-empty line")

// ValidateTitle enforces the single-line rule at the one place every caller —
// CLI and TUI alike — has to pass through.
func ValidateTitle(title string) error {
	if strings.TrimSpace(title) == "" || strings.ContainsAny(title, "\n\r") {
		return ErrTitleNotSingleLine
	}
	return nil
}

// MentionIDs extracts distinct @mention IDs in encounter order. Mentions are
// embedded in item text so they travel with the item during moves, exports,
// and manual edits; there is no second relation index to keep synchronized.
func MentionIDs(text string) []string {
	matches := mentionRe.FindAllStringSubmatch(text, -1)
	ids := make([]string, 0, len(matches))
	seen := make(map[string]bool, len(matches))
	for _, match := range matches {
		if len(match) < 3 || seen[match[2]] {
			continue
		}
		seen[match[2]] = true
		ids = append(ids, match[2])
	}
	return ids
}

func itemMentionIDs(body string, turns []models.Turn) []string {
	ids := MentionIDs(body)
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		seen[id] = true
	}
	for _, turn := range turns {
		for _, id := range MentionIDs(turn.Content) {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func ParseItem(path string) (models.Item, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return models.Item{}, err
	}

	return parseItemData(path, data)
}

// parseItemData parses exactly the bytes whose hash is stored in the index.
func parseItemData(path string, data []byte) (models.Item, error) {
	content := string(data)
	if !strings.HasPrefix(content, "---\n") {
		return models.Item{}, fmt.Errorf("missing frontmatter in %s", path)
	}

	// Find closing ---
	rest := content[4:]
	end := strings.Index(rest, "\n---\n")
	if end == -1 {
		return models.Item{}, fmt.Errorf("unclosed frontmatter in %s", path)
	}

	yamlBlock := rest[:end]
	// Preserve the leading separator when an item has turns but no body.
	// Trim each body/turn only after splitting, or the first turn becomes body.
	body := rest[end+5:]

	var fm frontmatter
	if err := yaml.Unmarshal([]byte(yamlBlock), &fm); err != nil {
		return models.Item{}, fmt.Errorf("bad frontmatter in %s: %w", path, err)
	}
	channel := models.Channel(fm.Channel)
	if err := ValidateChannel(channel); err != nil {
		return models.Item{}, fmt.Errorf("bad channel in %s: %w", path, err)
	}

	created, err := time.Parse(time.RFC3339Nano, fm.Created)
	if err != nil {
		return models.Item{}, fmt.Errorf("bad created timestamp in %s: %w", path, err)
	}

	// Split body from turns
	parts := strings.Split(body, turnSep)
	itemBody := strings.TrimSpace(parts[0])

	var turns []models.Turn
	for _, part := range parts[1:] {
		part = strings.TrimSpace(part)
		lines := strings.SplitN(part, "\n", 2)
		if len(lines) == 0 {
			continue
		}
		m := attributionRe.FindStringSubmatch(lines[0])
		if m == nil {
			continue
		}
		ts, err := time.Parse(time.RFC3339Nano, m[2])
		if err != nil {
			continue
		}
		turnContent := ""
		if len(lines) > 1 {
			turnContent = strings.TrimSpace(lines[1])
		}
		var acknowledged time.Time
		if len(m) > 3 && m[3] != "" {
			acknowledged, err = time.Parse(time.RFC3339Nano, m[3])
			if err != nil {
				return models.Item{}, fmt.Errorf("bad acknowledgment timestamp: %w", err)
			}
		}
		turns = append(turns, models.Turn{
			AcknowledgedAt: acknowledged,
			Actor:          models.Actor(m[1]),
			Timestamp:      ts,
			Content:        turnContent,
		})
	}

	itemType := models.ItemType(fm.Type)
	if itemType == "" {
		itemType = models.TypeThread
	}
	status := models.Status(fm.Status)
	if status == "" {
		status = models.StatusActive
	}
	status = models.NormalizeStatus(status)

	title := fm.Title
	if title == "" {
		title = DeriveTitle(itemBody)
	}

	item := models.Item{
		DispatchAcknowledgedAt: fm.DispatchAcknowledgedAt,
		ActivityWakeAfter:      fm.ActivityWakeAfter,
		DispatchHeld:           fm.DispatchHeld,
		Delegation:             (*models.Delegation)(fm.Delegation),
		ID:                     fm.ID,
		Channel:                channel,
		Type:                   itemType,
		Status:                 status,
		Mode:                   models.NormalizeAgentMode(models.AgentMode(fm.Mode)),
		Goal:                   (*models.Goal)(fm.Goal),
		Created:                created,
		Parent:                 fm.Parent,
		Group:                  fm.Group,
		Title:                  title,
		Body:                   itemBody,
		Turns:                  turns,
	}
	item.Mentions = itemMentionIDs(item.Body, item.Turns)
	return item, nil
}

func WriteItem(item models.Item, path string) error {
	if err := ValidateChannel(item.Channel); err != nil {
		return err
	}
	if item.Parent == "" {
		if err := ValidateGroup(item.Group); err != nil {
			return err
		}
	}
	item.Status = models.NormalizeStatus(item.Status)
	item.Mode = models.NormalizeAgentMode(item.Mode)
	fm := frontmatter{
		DispatchAcknowledgedAt: item.DispatchAcknowledgedAt,
		ActivityWakeAfter:      item.ActivityWakeAfter,
		DispatchHeld:           item.DispatchHeld,
		Delegation:             (*delegationFrontmatter)(item.Delegation),
		ID:                     item.ID,
		Channel:                string(item.Channel),
		Type:                   string(item.Type),
		Status:                 string(item.Status),
		Mode:                   string(item.Mode),
		Goal:                   (*goalFrontmatter)(item.Goal),
		Created:                item.Created.UTC().Format(time.RFC3339Nano),
		Parent:                 item.Parent,
		Title:                  item.Title,
	}
	if item.Parent == "" {
		fm.Group = item.Group
	}

	yamlBytes, err := yaml.Marshal(fm)
	if err != nil {
		return err
	}

	var sb strings.Builder
	sb.WriteString("---\n")
	sb.Write(yamlBytes)
	sb.WriteString("---\n")
	sb.WriteString(item.Body)

	for _, turn := range item.Turns {
		sb.WriteString(turnSep)
		header := fmt.Sprintf("**%s · %s", turn.Actor, turn.Timestamp.UTC().Format(time.RFC3339Nano))
		if !turn.AcknowledgedAt.IsZero() {
			header += " · acknowledged " + turn.AcknowledgedAt.UTC().Format(time.RFC3339Nano)
		}
		sb.WriteString(header + "**\n\n")
		sb.WriteString(turn.Content)
	}

	return writeFileAtomic(path, []byte(sb.String()))
}

// writeFileAtomic writes through a temporary file in the same directory and
// renames it into place.
//
// os.WriteFile truncates before writing, so a reader that arrives mid-write
// sees an empty or partial file. ParseItem then fails and ListItems skips the
// item — it vanishes from the list entirely. That is not theoretical: the TUI
// reloads on every file change and the supervisor writes a status of its own
// milliseconds after the TUI writes one, so reloads land inside write windows
// routinely. Rename is atomic within a filesystem, so a reader sees either the
// whole old file or the whole new one.
//
// The temporary name has no .md suffix, so allPaths's glob cannot pick it up
// even if a crash leaves one behind.
func writeFileAtomic(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op once the rename below succeeds

	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
