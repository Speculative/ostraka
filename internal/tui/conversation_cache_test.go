package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Speculative/ostraka/internal/models"
)

func BenchmarkLongConversationRefresh(b *testing.B) {
	m := newModel(nil, nil, nil)
	item := models.Item{ID: "test", Title: "Long goal", Body: "Goal body"}
	for i := 0; i < 40; i++ {
		item.Turns = append(item.Turns, models.Turn{Actor: models.ActorAgent, Timestamp: time.Unix(int64(i), 0), Content: fmt.Sprintf("Reply %d\n\n", i) + strings.Repeat("A completed reply with **formatted text** and implementation details.\n\n", 15)})
	}
	m.items = []models.Item{item}
	m.allItems = m.items
	m.conv.Width = 100
	m.conv.Height = 40
	m.updateConv()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m.updateConv()
	}
}

func TestConversationMarkdownCacheTracksDisplayChanges(t *testing.T) {
	m := newModel(nil, nil, nil)
	m.items = []models.Item{{ID: "test", Title: "Conversation", Body: "See @abcd-efgh", Turns: []models.Turn{{Actor: models.ActorAgent, Content: "An **original** reply."}}}}
	m.allItems = append(m.items, models.Item{ID: "abcd-efgh", Title: "Old title"})
	m.conv.Width, m.conv.Height = 80, 200
	check := func(t *testing.T) {
		t.Helper()
		m.updateConv()
		fresh := m
		fresh.conversationMarkdown = nil
		fresh.updateConv()
		if got, want := m.conv.View(), fresh.conv.View(); got != want {
			t.Fatalf("cached rendering differs from fresh rendering:\n%s\nwant:\n%s", got, want)
		}
	}
	check(t)
	t.Run("unchanged", check)
	t.Run("mention rename", func(t *testing.T) {
		m.allItems[1].Title = "New title with a much longer name"
		check(t)
	})
	t.Run("changed reply", func(t *testing.T) {
		m.items[0].Turns[0].Content = "A **replacement** reply."
		check(t)
		for key := range m.conversationMarkdown {
			if strings.Contains(key.content, "original") {
				t.Fatal("obsolete reply retained")
			}
		}
	})
	t.Run("resize", func(t *testing.T) {
		m.conv.Width = 25
		check(t)
		for key := range m.conversationMarkdown {
			if key.width != 25 {
				t.Fatal("obsolete width retained")
			}
		}
	})
	t.Run("different conversation", func(t *testing.T) {
		m.items = []models.Item{{ID: "other", Body: "Other conversation"}}
		check(t)
		if len(m.conversationMarkdown) != 1 {
			t.Fatalf("retained %d blocks", len(m.conversationMarkdown))
		}
	})
}
