package tui

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sutracoder/internal/app"
)

// ---- prompt history ----

// maxHistory bounds persisted prompts.
const maxHistory = 500

// history is the ↑/↓ prompt history, persisted as JSON strings per line.
type history struct {
	path    string
	entries []string
	// pos indexes entries while browsing; len(entries) means "not browsing".
	pos   int
	draft string
}

// loadHistory reads persisted history (missing file = empty).
func loadHistory(path string) *history {
	h := &history{path: path}
	if path != "" {
		if f, err := os.Open(path); err == nil {
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
			for sc.Scan() {
				var s string
				if json.Unmarshal(sc.Bytes(), &s) == nil && s != "" {
					h.entries = append(h.entries, s)
				}
			}
			_ = f.Close()
		}
	}
	if len(h.entries) > maxHistory {
		h.entries = h.entries[len(h.entries)-maxHistory:]
	}
	h.pos = len(h.entries)
	return h
}

// add records a submitted prompt (deduplicating consecutive repeats) and
// appends it to the history file.
func (h *history) add(s string) {
	s = strings.TrimSpace(s)
	h.pos = len(h.entries)
	h.draft = ""
	if s == "" || (len(h.entries) > 0 && h.entries[len(h.entries)-1] == s) {
		return
	}
	h.entries = append(h.entries, s)
	h.pos = len(h.entries)
	if h.path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(h.path), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(h.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	b, _ := json.Marshal(s)
	_, _ = f.Write(append(b, '\n'))
	_ = f.Close()
}

// prev moves back in history, stashing the current draft on first use.
func (h *history) prev(current string) (string, bool) {
	if len(h.entries) == 0 || h.pos == 0 {
		return "", false
	}
	if h.pos == len(h.entries) {
		h.draft = current
	}
	h.pos--
	return h.entries[h.pos], true
}

// next moves forward, restoring the draft at the end.
func (h *history) next() (string, bool) {
	if h.pos >= len(h.entries) {
		return "", false
	}
	h.pos++
	if h.pos == len(h.entries) {
		return h.draft, true
	}
	return h.entries[h.pos], true
}

// save compacts the history file to the newest maxHistory entries.
func (h *history) save() {
	if h.path == "" || len(h.entries) == 0 {
		return
	}
	var b strings.Builder
	start := max(len(h.entries)-maxHistory, 0)
	for _, e := range h.entries[start:] {
		j, _ := json.Marshal(e)
		b.Write(j)
		b.WriteByte('\n')
	}
	tmp := h.path + ".tmp"
	if os.WriteFile(tmp, []byte(b.String()), 0o600) == nil {
		_ = os.Rename(tmp, h.path)
	}
}

// ---- completion popup ----

// compItem is one completion candidate.
type compItem struct {
	value string // text inserted
	label string
	desc  string
}

// completion is the slash-command / @file popup state.
type completion struct {
	items []compItem
	sel   int
	// mode is "/" for commands, "@" for files, "" when closed.
	mode string
	// token is the text being completed (without the sigil).
	token string
}

const compMaxVisible = 8

func (c *completion) active() bool { return c.mode != "" && len(c.items) > 0 }

func (c *completion) close() { *c = completion{} }

func (c *completion) height() int { return min(len(c.items), compMaxVisible) }

func (c *completion) move(d int) {
	if len(c.items) == 0 {
		return
	}
	c.sel = (c.sel + d + len(c.items)) % len(c.items)
}

// wantsEnter reports whether enter should accept rather than submit: only
// when the typed command is an incomplete prefix of the selection.
func (c *completion) wantsEnter(input string) bool {
	if !c.active() {
		return false
	}
	if c.mode == "@" {
		return true
	}
	return strings.TrimSpace(input) != c.items[c.sel].value
}

// update recomputes candidates from the input.
func (c *completion) update(input string, ctrl Controller) {
	prevSel := ""
	if c.active() {
		prevSel = c.items[c.sel].value
	}
	c.items, c.mode, c.token = nil, "", ""
	if ctrl == nil {
		return
	}
	switch {
	case strings.HasPrefix(input, "/") && !strings.ContainsAny(input, " \n"):
		c.mode, c.token = "/", strings.ToLower(input[1:])
		var prefix, contains []compItem
		for _, cmd := range ctrl.Commands() {
			it := commandItem(cmd)
			switch {
			case strings.HasPrefix(cmd.Name, c.token):
				prefix = append(prefix, it)
			case strings.Contains(cmd.Name, c.token):
				contains = append(contains, it)
			}
		}
		c.items = append(prefix, contains...)
	default:
		word := lastWord(input)
		if !strings.HasPrefix(word, "@") {
			return
		}
		c.mode, c.token = "@", word[1:]
		for _, p := range ctrl.CompleteMention(c.token) {
			c.items = append(c.items, compItem{value: "@" + p, label: p})
		}
	}
	c.sel = 0
	for i, it := range c.items {
		if it.value == prevSel {
			c.sel = i
		}
	}
}

func commandItem(cmd app.CommandInfo) compItem {
	label := "/" + cmd.Name
	if cmd.Args != "" {
		label += " " + cmd.Args
	}
	desc := cmd.Desc
	if cmd.Custom {
		desc = "custom · " + desc
	}
	return compItem{value: "/" + cmd.Name, label: label, desc: desc}
}

// apply returns the input with the selected completion inserted.
func (c *completion) apply(input string) (string, bool) {
	if !c.active() {
		return input, false
	}
	it := c.items[c.sel]
	switch c.mode {
	case "/":
		return it.value + " ", true
	case "@":
		cut := strings.LastIndex(input, "@"+c.token)
		if cut < 0 {
			return input, false
		}
		out := input[:cut] + it.value
		if !strings.HasSuffix(it.value, "/") {
			out += " "
		}
		return out, true
	}
	return input, false
}

// view renders the popup.
func (c *completion) view(width int) string {
	start := 0
	if c.sel >= compMaxVisible {
		start = c.sel - compMaxVisible + 1
	}
	end := min(start+compMaxVisible, len(c.items))
	lines := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		it := c.items[i]
		text := fmt.Sprintf(" %-28s %s", it.label, it.desc)
		if r := []rune(text); len(r) > width-1 {
			text = string(r[:max(width-2, 1)]) + "…"
		}
		if i == c.sel {
			lines = append(lines, compSelStyle.Render(text))
		} else {
			lines = append(lines, compStyle.Render(text))
		}
	}
	return strings.Join(lines, "\n")
}

// lastWord returns the whitespace-delimited token at the end of s.
func lastWord(s string) string {
	if i := strings.LastIndexAny(s, " \n\t"); i >= 0 {
		return s[i+1:]
	}
	return s
}
