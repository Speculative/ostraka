package tui

import (
	"strings"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
)

// Use the shared Vim commands on the title while keeping the textinput widget
// responsible for single-line insert input and horizontal scrolling.
func (m model) handleVimTitleKey(msg tea.KeyMsg) (model, tea.Cmd, bool) {
	body := m.input
	m.input = textarea.New()
	m.input.CharLimit = m.title.CharLimit
	m.input.MaxHeight = 1
	m.input.SetWidth(m.title.Width)
	m.input.SetValue(m.title.Value())
	m.input.SetCursor(m.title.Position())
	next, cmd, handled := m.handleVimTitleBufferKey(msg)
	if handled {
		next.title.SetValue(next.input.Value())
		next.title.SetCursor(textareaCursorOffset(next.input))
	}
	next.input = body
	return next, cmd, handled
}

func (m model) handleVimTitleBufferKey(msg tea.KeyMsg) (model, tea.Cmd, bool) {
	before := m.vimSnapshot()
	next, cmd, handled := m.handleVimKey(msg)
	if !handled && msg.Paste && next.vim.normal {
		text := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\t", " ").Replace(string(msg.Runes))
		runes := []rune(before.text)
		next.input.SetValue(string(runes[:before.cursor]) + text + string(runes[before.cursor:]))
		setTextareaCursorOffset(&next.input, vimNormalCursor([]rune(next.input.Value()), before.cursor+len([]rune(text))))
		next.vimRemember(before)
		if !next.vim.replaying && next.input.Value() != before.text {
			next.vim.lastKeys, next.vim.lastPatch = vimCopyKeys([]tea.KeyMsg{msg}), nil
		}
		result, checkpoint := next.scheduleDraftCheckpoint(cmd)
		return result.(model), checkpoint, true
	}
	return next, cmd, handled
}

func (m model) newItemEditorFooter(action string) string {
	if m.mentionPicker.open {
		return "INSERT  " + action
	}
	switch {
	case m.vim.visual && m.vim.visualLine:
		return "VISUAL LINE  d/c/y selection  esc normal  " + action
	case m.vim.visual:
		return "VISUAL  d/c/y selection  esc normal  " + action
	case m.vim.normal:
		return "NORMAL  i/a insert  esc keep draft  " + action
	default:
		return "INSERT  esc normal  " + action
	}
}
