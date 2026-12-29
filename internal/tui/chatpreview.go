package tui

// The agents view's preview of a chat session: the end of its conversation,
// followed while the session is selected. It reads the same stream as the
// chat view, from near the end of the file, and renders only the last
// blocks, folded. Nothing is answered from here.

import (
	"context"
	"errors"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/transcript"
)

const (
	// previewTail is how many bytes of a saved conversation are read: far
	// more than a pane shows, and quick however long the conversation is.
	previewTail = 256 << 10
	// previewLines is how far back the pane can be scrolled.
	previewLines = 200
)

// chatPreview is the followed conversation of the selected chat session; id
// 0 is none.
type chatPreview struct {
	id     int64
	follow *chatFollow
	items  []api.TranscriptItem
	perms  []task.SessionPermission
	cache  *chatCache
	// answered says something has arrived, and failed that the stream could
	// not be read.
	answered, failed bool
	// whole reads from the start: the end had nothing to show.
	whole bool
}

type chatPreviewMsg struct {
	id    int64
	perms []task.SessionPermission
}

// syncChatPreview follows the conversation the pane should be showing, and
// stops following any other.
func (a *app) syncChatPreview() tea.Cmd {
	var want int64
	row, ok := a.selectedAgent()
	if ok && a.mode == modeAgents && !a.av.hidePreview && row.sess.Agent != "" && row.previewable() {
		if _, _, detailW := a.agentsWidths(); detailW > 0 {
			want = row.sess.ID
		}
	}
	p := &a.av.chat
	if p.id != want {
		p.follow.stop()
		*p = chatPreview{id: want}
	}
	if want == 0 {
		return nil
	}
	cmds := []tea.Cmd{a.loadPreviewPerms(want)}
	// Also after a stream that ended with an earlier agent process.
	if p.follow == nil || p.follow.outlived(row.sess.Holder) {
		p.follow = newChatFollow(a.ctx)
		p.failed = false
		store, id, f, whole := a.store, want, p.follow, p.whole
		cmds = append(cmds, p.follow.start(a.sessions, id, func(ctx context.Context) (*transcript.Conversation, error) {
			saved, err := store.SessionTranscript(ctx, id)
			if err != nil {
				return nil, err
			}
			if f.size = saved.Size; !whole {
				f.from = max(f.size-previewTail, 0)
			}
			return transcript.NewConversationAt(f.from), nil
		}))
	}
	return tea.Batch(cmds...)
}

func (a app) loadPreviewPerms(id int64) tea.Cmd {
	return func() tea.Msg {
		perms, err := a.store.OpenPermissions(a.ctx, id)
		if err != nil {
			return nil
		}
		return chatPreviewMsg{id: id, perms: perms}
	}
}

func (a *app) applyPreviewPerms(msg chatPreviewMsg) {
	p := &a.av.chat
	if p.id != msg.id || len(p.perms) == 0 && len(msg.perms) == 0 {
		return
	}
	p.perms = msg.perms
	a.renderAgentPane()
}

func (a *app) applyPreviewItems(msg chatItemsMsg) tea.Cmd {
	p := &a.av.chat
	p.answered = true
	if msg.items != nil {
		p.items = msg.items
	}
	// The end of a long command's output, or one huge line, shows nothing:
	// read it all instead.
	if f := msg.follow; f.from > 0 && (msg.offset >= f.size || msg.ended) && !shows(p.items) {
		f.stop()
		p.follow, p.items, p.answered, p.whole = nil, nil, false, true
		return a.syncChatPreview()
	}
	var next tea.Cmd
	switch {
	case !msg.ended:
		next = msg.follow.next()
	default:
		msg.follow.done = true
		if row, ok := a.selectedAgent(); ok {
			msg.follow.holder = row.sess.Holder
		}
		p.failed = msg.err != nil && !errors.Is(msg.err, context.Canceled)
	}
	if a.mode == modeAgents {
		a.renderAgentPane()
	}
	return next
}

// shows reports whether any item is one the conversation draws.
func shows(items []api.TranscriptItem) bool {
	return slices.ContainsFunc(items, func(it api.TranscriptItem) bool {
		switch it.Kind {
		case api.TranscriptUserMessage, api.TranscriptAgentText, api.TranscriptThinking,
			api.TranscriptPlan, api.TranscriptToolCall:
			return true
		}
		return false
	})
}

// chatPreviewLines is the end of the selected session's conversation at the
// pane's width.
func (a *app) chatPreviewLines(row agentRow, width int) []string {
	s, p := a.styles, &a.av.chat
	note := func(text string) []string { return []string{"  " + s.Muted.Render(text)} }
	if p.id != row.sess.ID {
		return note("loading conversation" + s.Glyphs.Ellipsis)
	}
	inner := max(width-3, 20)
	if p.cache == nil || p.cache.width != inner {
		p.cache = newChatCache(inner)
	}
	p.cache.cwd = row.sess.Cwd
	running, stopped := p.cache.running(p.items, row.sess.Holder)
	entries := p.cache.entries(p.items, stopped, running)

	var blocks [][]string
	total := 0
	for i := len(entries) - 1; i >= 0 && total < previewLines; i-- {
		block := p.cache.block(s, entries[i], false, false)
		if entries[i].gap {
			block = append([]string{""}, block...)
		}
		blocks = append(blocks, block)
		total += len(block)
	}
	var out []string
	for i := len(blocks) - 1; i >= 0; i-- {
		for _, l := range blocks[i] {
			out = append(out, " "+l)
		}
	}
	if len(out) == 0 {
		switch {
		case !p.answered:
			out = note("loading conversation" + s.Glyphs.Ellipsis)
		default:
			out = note("no conversation yet")
		}
	}
	for _, t := range running {
		if t.turn {
			continue
		}
		out = append(out, "", " "+s.Accent.Render("▸ running  ")+
			s.Dimmed.Render(truncTail(oneLine(t.name), max(width-14, 10), s.Glyphs.Ellipsis)))
	}
	for _, perm := range p.perms {
		out = append(out, "", " "+chatAlert(s).Bold(true).Render("Approval needed: ")+
			s.Title.Render(truncTail(oneLine(perm.Title), max(width-20, 10), s.Glyphs.Ellipsis)))
		out = append(out, note("⏎ opens the chat to answer it")...)
	}
	return strings.Split(strings.Join(out, "\n"), "\n")
}
