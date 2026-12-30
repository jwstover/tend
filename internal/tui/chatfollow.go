package tui

// Following a session's transcript. One goroutine reads the stream and owns
// the conversation it folds; what it hands the update loop is a copy of the
// items, the latest one only, so a fast stream never queues up redraws.

import (
	"context"
	"errors"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/transcript"
)

// chatRedrawEvery is the most often a streaming conversation is redrawn.
const chatRedrawEvery = 50 * time.Millisecond

type chatFollow struct {
	ctx    context.Context
	cancel context.CancelFunc
	conv   *transcript.Conversation // the reader goroutine's while it runs

	updates chan chatUpdate
	ended   chan error
	// Both are touched only by next, one call at a time.
	last time.Time
	// done and holder are set from Update once the stream is over: a
	// session with another holder since has been resumed.
	done   bool
	holder string
	// from and size are where the preview's stream began and how much was
	// saved then; open sets them before anything is read.
	from, size int64
}

// chatUpdate is the conversation so far and the byte of the file it is at.
type chatUpdate struct {
	items  []api.TranscriptItem
	offset int64
}

func (f *chatFollow) stop() {
	if f != nil {
		f.cancel()
	}
}

// outlived reports a stream that ended with an earlier agent process than
// the session now has, so there is more to follow.
func (f *chatFollow) outlived(holder string) bool {
	return f != nil && f.done && holder != "" && holder != f.holder
}

type chatItemsMsg struct {
	follow *chatFollow
	items  []api.TranscriptItem // nil when there is nothing new
	offset int64
	ended  bool
	err    error
}

// startChatFollow follows the session in view from the beginning.
func (a *app) startChatFollow() tea.Cmd {
	return a.follow(transcript.NewConversation())
}

// restartChatFollow goes on from where the ended stream got to.
func (a *app) restartChatFollow() tea.Cmd {
	return a.follow(a.chat.follow.conv)
}

func (a *app) follow(conv *transcript.Conversation) tea.Cmd {
	f := newChatFollow(a.ctx)
	f.conv = conv
	a.chat.follow = f
	return f.start(a.sessions, a.chat.id, func(context.Context) (*transcript.Conversation, error) { return conv, nil })
}

func newChatFollow(parent context.Context) *chatFollow {
	ctx, cancel := context.WithCancel(parent)
	return &chatFollow{
		ctx: ctx, cancel: cancel,
		updates: make(chan chatUpdate, 1), ended: make(chan error, 1),
	}
}

// start reads session id into the conversation open gives.
func (f *chatFollow) start(sessions SessionControl, id int64,
	open func(context.Context) (*transcript.Conversation, error)) tea.Cmd {
	// The goroutine starts inside a Cmd, so Update does no I/O.
	return func() tea.Msg {
		conv, err := open(f.ctx)
		if err != nil {
			return chatItemsMsg{follow: f, ended: true, err: err}
		}
		go func() {
			f.ended <- sessions.Follow(f.ctx, id, conv, func() {
				select { // drop the copy nobody has taken yet
				case <-f.updates:
				default:
				}
				f.updates <- chatUpdate{conv.Items(), conv.Offset()} // never blocks: only this sends
			})
		}()
		return f.next()()
	}
}

// next waits for the conversation to change or the stream to end.
func (f *chatFollow) next() tea.Cmd {
	return func() tea.Msg {
		if wait := chatRedrawEvery - time.Since(f.last); wait > 0 && !f.last.IsZero() {
			select {
			case <-time.After(wait):
			case <-f.ctx.Done():
				return nil
			}
		}
		defer func() { f.last = time.Now() }()
		select {
		case u := <-f.updates:
			return chatItemsMsg{follow: f, items: u.items, offset: u.offset}
		case err := <-f.ended:
			msg := chatItemsMsg{follow: f, ended: true, err: err}
			select { // the last change may still be waiting
			case u := <-f.updates:
				msg.items, msg.offset = u.items, u.offset
			default:
			}
			return msg
		case <-f.ctx.Done():
			return nil
		}
	}
}

func (a *app) applyChatItems(msg chatItemsMsg) tea.Cmd {
	if msg.follow != nil && (msg.follow == a.av.chat.follow || msg.follow == a.rv.chat.follow) {
		return a.applyPreviewItems(msg)
	}
	// A stream of a view since left, or replaced.
	if a.mode != modeChat || msg.follow != a.chat.follow {
		return nil
	}
	if msg.items != nil {
		a.chat.items = msg.items
		a.chatRender()
	}
	if !msg.ended {
		return msg.follow.next()
	}
	if msg.err != nil {
		if !errors.Is(msg.err, context.Canceled) {
			a.chat.problem = "cannot follow the conversation: " + msg.err.Error()
		}
		return nil
	}
	msg.follow.done, msg.follow.holder = true, a.chat.sess.Holder
	// It may have been resumed already.
	return a.loadChatSession()
}
