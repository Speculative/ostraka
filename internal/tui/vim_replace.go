package tui

import (
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
)

// The replace history records the text displaced immediately before the
// cursor. A zero rune denotes an insertion, such as typing at the end of a line.
type vimReplacement struct {
	original rune
	previous *vimReplacement
}

func (m model) handleVimReplace(msg tea.KeyMsg) (model, tea.Cmd, bool) {
	key := msg.String()
	if !msg.Paste {
		switch key {
		case "esc":
			m.vim.replaceMode = false
			m.vim.replaceLast = nil
			if !m.vim.replaying && m.input.Value() != m.vim.insertBefore.text {
				m.vim.lastKeys = append(vimCopyKeys(m.vim.commandKeys), msg)
				m.vim.lastPatch = nil
			}
			m.vim.commandKeys = nil
			next, cmd, handled := m.handleVimEdit(msg)
			result, cmd := next.scheduleDraftCheckpoint(cmd)
			return result.(model), cmd, handled
		case "ctrl+s", "ctrl+c", "ctrl+n", "pgup", "pgdown", "shift+tab":
			return m, nil, false
		}
	}

	if !m.vim.replaying {
		m.vim.commandKeys = append(m.vim.commandKeys[:len(m.vim.commandKeys):len(m.vim.commandKeys)], vimCopyKeys([]tea.KeyMsg{msg})...)
	}
	var typed []rune
	switch {
	case msg.Paste:
		m.vim.replaceLast = nil
		return m, nil, false
	case msg.Type == tea.KeyRunes:
		typed = msg.Runes
	case isSpaceKey(msg):
		typed = []rune{' '}
	case key == "enter" && m.mode != modeTitle:
		typed = []rune{'\n'}
	case key == "backspace", key == "ctrl+h":
	default:
		m.vim.replaceLast = nil
		return m, nil, false
	}

	before := m.vimSnapshot()
	r := []rune(before.text)
	p := before.cursor
	history := m.vim.replaceLast
	if len(typed) == 0 && (key == "backspace" || key == "ctrl+h") {
		if history == nil || p == 0 {
			return m, nil, true
		}
		p--
		if history.original == 0 {
			r = append(r[:p], r[p+1:]...)
		} else {
			r[p] = history.original
		}
		history = history.previous
	} else {
		// Build the replacement and keep the existing logical line separator.
		end := p
		replacement := make([]rune, 0, len(typed))
		for _, c := range typed {
			if unicode.IsControl(c) && (c != '\n' || key != "enter") {
				continue
			}
			var original rune
			if c != '\n' && end < len(r) && r[end] != '\n' {
				original = r[end]
				end++
			} else if m.input.CharLimit > 0 && p+len(r)-end >= m.input.CharLimit {
				break
			}
			replacement = append(replacement, c)
			history = &vimReplacement{original, history}
			p++
		}
		r = append(append(r[:before.cursor:before.cursor], replacement...), r[end:]...)
	}

	if text := string(r); text != before.text {
		vp := textareaViewport(&m.input)
		offset := vp.YOffset
		m.input.SetValue(text)
		// SetValue resets the scroll position. Keep the previous offset as
		// the starting point and clamp it against the new wrapped layout.
		vp.YOffset = offset
		if m.input.Value() != text {
			// Keep the original text if the widget rejected an extra line.
			m.input.SetValue(before.text)
			vp.YOffset = offset
			setTextareaLogicalCursor(&m.input, before.cursor)
			return m, nil, true
		}
	}
	setTextareaLogicalCursor(&m.input, p)
	m.vim.replaceLast = history
	if m.mode != modeTitle {
		m = m.recalcLayout()
	}
	next, cmd := m.scheduleDraftCheckpoint(nil)
	return next.(model), cmd, true
}
