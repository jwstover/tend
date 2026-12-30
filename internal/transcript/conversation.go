package transcript

import (
	"bytes"
	"encoding/json"
	"slices"

	"github.com/jwstover/tend/internal/api"
)

// Conversation folds the bytes of a session.transcript stream, or of a
// saved file, into the items they make. It is written to as the bytes come,
// split anywhere.
//
// Offset is where to resume: the bytes of the saved lines folded so far.
// Lines marked unsaved are not in the file, so they do not count. A client
// that loses its stream calls Discard and opens another at Offset.
//
// Items keep the order they were first saved in. Unsaved ones come after
// them until they are saved.
type Conversation struct {
	offset  int64
	partial []byte // a line not ended yet

	order []string
	items map[string]api.TranscriptItem

	liveOrder []string
	live      map[string]api.TranscriptItem
}

// NewConversation is a conversation with nothing in it.
func NewConversation() *Conversation {
	return &Conversation{items: map[string]api.TranscriptItem{}, live: map[string]api.TranscriptItem{}}
}

// NewConversationAt folds a stream that starts offset bytes into the file,
// for a reader that only wants the end. The line offset falls inside cannot
// be read and is skipped, so what began before it is missing.
func NewConversationAt(offset int64) *Conversation {
	c := NewConversation()
	c.offset = offset
	return c
}

// Write folds in the next bytes of the stream. It never fails.
func (c *Conversation) Write(p []byte) (int, error) {
	n := len(p)
	for {
		line, rest, ended := bytes.Cut(p, []byte("\n"))
		if !ended {
			c.partial = append(c.partial, line...)
			return n, nil
		}
		p = rest
		whole := line
		if len(c.partial) > 0 {
			c.partial = append(c.partial, line...)
			whole = c.partial
		}
		c.line(whole)
		c.partial = c.partial[:0]
	}
}

func (c *Conversation) line(line []byte) {
	var item api.TranscriptItem
	ok := json.Unmarshal(line, &item) == nil && item.ID != ""
	if ok && item.Unsaved {
		if _, saved := c.items[item.ID]; saved {
			return // sent before the saved one, and seen after it
		}
		if _, have := c.live[item.ID]; !have {
			c.liveOrder = append(c.liveOrder, item.ID)
		}
		c.live[item.ID] = item
		return
	}
	// A saved line counts towards the offset whether or not it can be read.
	c.offset += int64(len(line)) + 1
	if !ok {
		return
	}
	if _, have := c.items[item.ID]; !have {
		c.order = append(c.order, item.ID)
	}
	c.items[item.ID] = item
	if _, have := c.live[item.ID]; have {
		delete(c.live, item.ID)
		c.liveOrder = slices.DeleteFunc(c.liveOrder, func(id string) bool { return id == item.ID })
	}
}

// Offset is the byte of the file to resume from.
func (c *Conversation) Offset() int64 { return c.offset }

// Discard drops a line cut off by a lost stream, and the unsaved items: the
// next stream sends both again.
func (c *Conversation) Discard() {
	c.partial = c.partial[:0]
	c.liveOrder = nil
	clear(c.live)
}

// Items is the conversation: the saved items, then the unsaved ones.
func (c *Conversation) Items() []api.TranscriptItem {
	out := make([]api.TranscriptItem, 0, len(c.order)+len(c.liveOrder))
	for _, id := range c.order {
		out = append(out, c.items[id])
	}
	for _, id := range c.liveOrder {
		out = append(out, c.live[id])
	}
	return out
}
