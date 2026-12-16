package store_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
	"github.com/Speculative/ostraka/internal/store"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "*.md")
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(content)
	f.Close()
	return f.Name()
}

func TestParseRoundTrip(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	item := models.Item{
		ID:      "20240101-120000",
		Channel: models.ChannelInbox,
		Type:    models.TypeThread,
		Status:  models.StatusActive,
		Created: now,
		Body:    "Should we use fsnotify or polling?",
	}

	path := filepath.Join(t.TempDir(), "item.md")
	if err := store.WriteItem(item, path); err != nil {
		t.Fatal(err)
	}
	got, err := store.ParseItem(path)
	if err != nil {
		t.Fatal(err)
	}

	if got.ID != item.ID {
		t.Errorf("ID: got %q want %q", got.ID, item.ID)
	}
	if got.Channel != item.Channel {
		t.Errorf("Channel: got %q want %q", got.Channel, item.Channel)
	}
	if got.Status != item.Status {
		t.Errorf("Status: got %q want %q", got.Status, item.Status)
	}
	if got.Body != item.Body {
		t.Errorf("Body: got %q want %q", got.Body, item.Body)
	}
	if !got.Created.Equal(item.Created) {
		t.Errorf("Created: got %v want %v", got.Created, item.Created)
	}
}

func TestParseWithTurns(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	item := models.Item{
		ID:      "20240101-120000",
		Channel: models.ChannelInbox,
		Type:    models.TypeThread,
		Status:  models.StatusPendingUser,
		Created: now,
		Body:    "Task body",
		Turns: []models.Turn{
			{Actor: models.ActorAgent, Timestamp: now, Content: "Agent response"},
			{Actor: models.ActorUser, Timestamp: now.Add(time.Minute), Content: "User reply"},
		},
	}

	path := filepath.Join(t.TempDir(), "item.md")
	if err := store.WriteItem(item, path); err != nil {
		t.Fatal(err)
	}
	got, err := store.ParseItem(path)
	if err != nil {
		t.Fatal(err)
	}

	if len(got.Turns) != 2 {
		t.Fatalf("want 2 turns, got %d", len(got.Turns))
	}
	if got.Turns[0].Actor != models.ActorAgent {
		t.Errorf("turn[0] actor: got %q want %q", got.Turns[0].Actor, models.ActorAgent)
	}
	if got.Turns[0].Content != "Agent response" {
		t.Errorf("turn[0] content: got %q", got.Turns[0].Content)
	}
	if got.Turns[1].Actor != models.ActorUser {
		t.Errorf("turn[1] actor: got %q want %q", got.Turns[1].Actor, models.ActorUser)
	}
}

func TestParseTurnsWithEmptyBody(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	item := models.Item{
		ID: "empty-body", Channel: models.ChannelInbox, Created: now,
		Turns: []models.Turn{
			{Actor: models.ActorUser, Timestamp: now, Content: "LGTM, please commit"},
			{Actor: models.ActorAgent, Timestamp: now.Add(time.Minute), Content: "Committed."},
		},
	}
	path := filepath.Join(t.TempDir(), "item.md")
	if err := store.WriteItem(item, path); err != nil {
		t.Fatal(err)
	}
	got, err := store.ParseItem(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Body != "" || !reflect.DeepEqual(got.Turns, item.Turns) {
		t.Fatalf("empty-body conversation did not round trip: body=%q turns=%#v", got.Body, got.Turns)
	}
}

func TestParseMentionsFromBodyAndTurns(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	item := models.Item{
		ID:      "20240101-120000",
		Channel: models.ChannelInbox,
		Type:    models.TypeThread,
		Status:  models.StatusActive,
		Created: now,
		Body:    "See @20240101-120001 and @20240101-120001 again.",
		Turns: []models.Turn{{
			Actor:     models.ActorUser,
			Timestamp: now,
			Content:   "Also see @20240101-120002.",
		}},
	}

	path := filepath.Join(t.TempDir(), "item.md")
	if err := store.WriteItem(item, path); err != nil {
		t.Fatal(err)
	}
	got, err := store.ParseItem(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"20240101-120001", "20240101-120002"}
	if !reflect.DeepEqual(got.Mentions, want) {
		t.Fatalf("mentions = %v, want %v", got.Mentions, want)
	}
}

func TestMentionIDsWithTrailingPunctuation(t *testing.T) {
	got := store.MentionIDs("See @reference-thing. Also @reference-thing, then @other-item!")
	want := []string{"reference-thing", "other-item"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mentions = %v, want %v", got, want)
	}
}

func TestUnknownFrontmatterIsIgnoredAndDroppedOnWrite(t *testing.T) {
	path := writeTemp(t, `---
id: 20240101-120000
channel: inbox
type: thread
status: active
created: 2024-01-01T12:00:00Z
related: [20240101-120001]
future_field:
  nested: value
---
Body without a mention.
`)
	item, err := store.ParseItem(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(item.Mentions) != 0 {
		t.Fatalf("unknown related field created mentions: %v", item.Mentions)
	}
	if err := store.WriteItem(item, path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "related:") || strings.Contains(string(data), "future_field:") {
		t.Fatalf("unknown frontmatter survived rewrite: %s", data)
	}
}

func TestParseWithParent(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	item := models.Item{
		ID:      "20240101-120001",
		Channel: models.ChannelInbox,
		Type:    models.TypeThread,
		Status:  models.StatusActive,
		Created: now,
		Parent:  "20240101-120000",
		Body:    "Sub-question",
	}

	path := filepath.Join(t.TempDir(), "item.md")
	if err := store.WriteItem(item, path); err != nil {
		t.Fatal(err)
	}
	got, err := store.ParseItem(path)
	if err != nil {
		t.Fatal(err)
	}

	if got.Parent != "20240101-120000" {
		t.Errorf("Parent: got %q want %q", got.Parent, "20240101-120000")
	}
}

func TestParseRejectsUnsupportedChannel(t *testing.T) {
	path := writeTemp(t, `---
id: 20240101-120000
channel: asks
type: thread
status: active
created: 2024-01-01T12:00:00Z
---
old ask
`)
	if _, err := store.ParseItem(path); err == nil {
		t.Fatal("ParseItem accepted an unsupported channel")
	}
}

func TestParseNormalizesLegacyStatuses(t *testing.T) {
	for legacy, want := range map[string]models.Status{
		"done":     models.StatusArchived,
		"proposed": models.StatusBacklog,
	} {
		t.Run(legacy, func(t *testing.T) {
			path := writeTemp(t, `---
id: 20240101-120000
channel: inbox
type: thread
status: `+legacy+`
created: 2024-01-01T12:00:00Z
---
old item
`)
			item, err := store.ParseItem(path)
			if err != nil {
				t.Fatal(err)
			}
			if item.Status != want || item.Body != "old item" {
				t.Fatalf("parsed status = %q, body = %q; want %q and the original body", item.Status, item.Body, want)
			}
		})
	}
}

func TestWriteNormalizesLegacyDoneStatus(t *testing.T) {
	path := filepath.Join(t.TempDir(), "item.md")
	item := models.Item{
		ID:      "20240101-120000",
		Channel: models.ChannelInbox,
		Type:    models.TypeThread,
		Status:  models.Status("done"),
		Created: time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC),
		Body:    "completed item",
	}
	if err := store.WriteItem(item, path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "status: done") || !strings.Contains(string(data), "status: archived") {
		t.Fatalf("legacy status was not normalized:\n%s", data)
	}
}

func TestParseMultilineTurnContent(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	item := models.Item{
		ID:      "20240101-120000",
		Channel: models.ChannelInbox,
		Type:    models.TypeThread,
		Status:  models.StatusActive,
		Created: now,
		Body:    "Session open",
		Turns: []models.Turn{
			{Actor: models.ActorAgent, Timestamp: now, Content: "Line one\nLine two\nLine three"},
		},
	}

	path := filepath.Join(t.TempDir(), "item.md")
	if err := store.WriteItem(item, path); err != nil {
		t.Fatal(err)
	}
	got, err := store.ParseItem(path)
	if err != nil {
		t.Fatal(err)
	}

	if got.Turns[0].Content != "Line one\nLine two\nLine three" {
		t.Errorf("multiline content: got %q", got.Turns[0].Content)
	}
}

func TestParseMissingFrontmatter(t *testing.T) {
	path := writeTemp(t, "no frontmatter here\n")
	_, err := store.ParseItem(path)
	if err == nil {
		t.Error("expected error for missing frontmatter")
	}
}

func TestValidateTitleRejectsMultiLineAndEmpty(t *testing.T) {
	for _, bad := range []string{"", "   ", "two\nlines", "carriage\rreturn", "trailing\n"} {
		if err := store.ValidateTitle(bad); err == nil {
			t.Errorf("ValidateTitle(%q) = nil, want an error", bad)
		}
	}
	for _, ok := range []string{"a", "A normal title", "  padded  "} {
		if err := store.ValidateTitle(ok); err != nil {
			t.Errorf("ValidateTitle(%q) = %v, want nil", ok, err)
		}
	}
}

func TestDeriveTitleTakesFirstLine(t *testing.T) {
	if got := store.DeriveTitle("first line\n\nsecond paragraph"); got != "first line" {
		t.Errorf("got %q, want %q", got, "first line")
	}
}

func TestDeriveTitleBoundsLength(t *testing.T) {
	// The whole point of deriving is to rescue pre-title items whose bodies run
	// to paragraphs; an unbounded derive would reproduce the problem.
	got := store.DeriveTitle(strings.Repeat("word ", 100))
	if n := len([]rune(got)); n > 80 {
		t.Errorf("derived title is %d runes, want <= 80", n)
	}
	if !strings.HasSuffix(got, "\u2026") {
		t.Errorf("truncated title %q should be marked with an ellipsis", got)
	}
}

func TestDeriveTitleIsAlwaysValid(t *testing.T) {
	// Every legacy item must survive the round trip through the fallback.
	for _, body := range []string{"one line", "first\nsecond", strings.Repeat("x", 500)} {
		if err := store.ValidateTitle(store.DeriveTitle(body)); err != nil {
			t.Errorf("DeriveTitle(%q) produced an invalid title: %v", body, err)
		}
	}
}
