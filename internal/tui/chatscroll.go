package tui

// Where the chat view is in the conversation. A place is a block and a line
// within it, never a line of the whole: the whole is not rendered, and
// blocks change height as output arrives and is folded.

// chatPos is a line: line within entry.
type chatPos struct{ entry, line int }

// entryLines is one block as shown, its blank line included.
func (a app) entryLines(i int) []string {
	c := a.chat
	e := c.entries[i]
	var lines []string
	if e.perm != nil {
		lines = a.permissionLines(*e.perm)
	} else {
		lines = c.cache.block(a.styles, e, a.chatOpen(e.id), !c.composing && c.selected == e.id)
	}
	if e.gap && len(lines) > 0 {
		return append([]string{""}, lines...)
	}
	return lines
}

// chatOpen reports whether a tool call is unfolded.
func (a app) chatOpen(id string) bool { return a.chat.allOpen != a.chat.toggled[id] }

// tailPos is the top line when the view is at the end.
func (a app) tailPos(page int) chatPos {
	need := page
	for i := len(a.chat.entries) - 1; i >= 0; i-- {
		n := len(a.entryLines(i))
		if n >= need {
			return chatPos{i, n - need}
		}
		need -= n
	}
	return chatPos{}
}

// linesFrom counts the lines from p on, as far as limit.
func (a app) linesFrom(p chatPos, limit int) int {
	n := -p.line
	for i := p.entry; i < len(a.chat.entries) && n < limit; i++ {
		n += len(a.entryLines(i))
	}
	return n
}

// topPos is the first line shown.
func (a app) topPos() chatPos {
	page := a.chatPage()
	if !a.chat.bottom {
		if i, ok := a.chat.index[a.chat.anchor]; ok {
			p := chatPos{i, max(min(a.chat.line, len(a.entryLines(i))-1), 0)}
			if a.linesFrom(p, page) >= page {
				return p
			}
		}
	}
	return a.tailPos(page)
}

// moveTo puts p at the top, or follows the end if p is within a page of it.
func (a *app) moveTo(p chatPos) {
	page := a.chatPage()
	if len(a.chat.entries) == 0 || a.linesFrom(p, page+1) <= page {
		a.chat.bottom = true
		return
	}
	a.chat.bottom = false
	a.chat.anchor, a.chat.line = a.chat.entries[p.entry].id, p.line
}

func (a *app) chatScroll(by int) {
	if len(a.chat.entries) == 0 {
		return
	}
	p := a.topPos()
	p.line += by
	for p.line < 0 && p.entry > 0 {
		p.entry--
		p.line += len(a.entryLines(p.entry))
	}
	p.line = max(p.line, 0)
	for p.entry < len(a.chat.entries)-1 {
		n := len(a.entryLines(p.entry))
		if p.line < n {
			break
		}
		p.entry, p.line = p.entry+1, p.line-n
	}
	a.moveTo(p)
}

// chatWindow is the lines on screen, and the entries they are of.
func (a app) chatWindow() (lines []string, first, last int) {
	page := a.chatPage()
	if len(a.chat.entries) == 0 {
		return nil, 0, -1
	}
	p := a.topPos()
	lines = make([]string, 0, page)
	for i := p.entry; i < len(a.chat.entries) && len(lines) < page; i++ {
		block := a.entryLines(i)
		if i == p.entry {
			block = block[min(p.line, len(block)):]
		}
		lines = append(lines, block[:min(len(block), page-len(lines))]...)
		last = i
	}
	return lines, p.entry, last
}

// selectTool moves the selection to the next tool call in a direction,
// starting from what is on screen, and brings it into view.
func (a *app) selectTool(dir int) {
	c := &a.chat
	_, first, last := a.chatWindow()
	from := last + 1
	if dir > 0 {
		from = first - 1
	}
	if i, ok := c.index[c.selected]; ok && i >= first && i <= last {
		from = i
	}
	for i := from + dir; i >= 0 && i < len(c.entries); i += dir {
		if !c.entries[i].tool() {
			continue
		}
		c.selected = c.entries[i].id
		a.showEntry(i)
		return
	}
}

// showEntry scrolls so that a block's first line is on screen.
func (a *app) showEntry(i int) {
	_, first, last := a.chatWindow()
	if i > first && i < last {
		return
	}
	gap := 0
	if a.chat.entries[i].gap {
		gap = 1
	}
	a.moveTo(chatPos{i, gap})
}

// toggleOutput folds or unfolds the selected tool call, or with none on
// screen the last one that is.
func (a *app) toggleOutput() {
	c := &a.chat
	_, first, last := a.chatWindow()
	i, ok := c.index[c.selected]
	if !ok || i < first || i > last {
		for i = last; i >= first && !c.entries[i].tool(); i-- {
		}
		if i < first || i < 0 {
			return
		}
		c.selected = c.entries[i].id
	}
	// Following the end would move the line being read out from under it.
	following := c.bottom && i == len(c.entries)-1
	p := a.topPos()
	c.toggled[c.selected] = !c.toggled[c.selected]
	if !following {
		a.moveTo(p)
		a.showEntry(i)
	}
}

// foldAll unfolds every tool call, or folds them all if they are.
func (a *app) foldAll() {
	a.chat.allOpen = !a.chat.allOpen
	clear(a.chat.toggled)
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}
