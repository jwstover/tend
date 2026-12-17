package daemonclient

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/wire"
)

// Event is one event from the daemon.
type Event struct {
	Name string
	// InstanceID is the daemon's that sent it.
	InstanceID string
	// Payload is the event's type in internal/api, by value: api.SnapshotEvent,
	// api.TasksChangedEvent and so on.
	Payload any
}

const (
	reconnectMin = 200 * time.Millisecond
	reconnectMax = 5 * time.Second
)

// Subscription is a live feed of the daemon's events that outlasts its
// connection: after a lost one it connects again, starting a daemon if need
// be, and a new snapshot replaces what the reader had.
type Subscription struct {
	events  chan Event
	silence time.Duration
	notify  chan struct{}

	mu    sync.Mutex
	queue []Event
	err   error
	// Where the connection's events are up to; the reader goroutine's.
	link     *link
	instance string
	synced   bool // a snapshot has arrived and nothing is missing since
	seq      uint64
}

// Events is closed when ctx ends or the subscription can't go on; Err then
// says why.
func (s *Subscription) Events() <-chan Event { return s.events }

// Err is why Events was closed.
func (s *Subscription) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Subscribe starts a subscription, on a connection of its own, that lasts
// until ctx ends or the Client is closed. The first event is a snapshot.
// Heartbeats are checked and not passed on.
func (c *Client) Subscribe(ctx context.Context) (*Subscription, error) {
	s := &Subscription{
		events: make(chan Event), notify: make(chan struct{}, 1), silence: c.opts.SilenceLimit,
	}
	l, err := c.subscribeLink(ctx, s)
	if err != nil {
		return nil, err
	}
	go s.run(ctx, c, l)
	return s, nil
}

func (c *Client) subscribeLink(ctx context.Context, s *Subscription) (*link, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, ErrClosed
	}
	l, err := c.connect(ctx)
	if err != nil {
		c.mu.Unlock()
		return nil, err
	}
	c.links[l] = struct{}{}
	c.mu.Unlock()

	l.mu.Lock()
	l.sub = s
	l.mu.Unlock()
	// The reader may be waiting with no limit; give that read one.
	_ = l.nc.SetReadDeadline(time.Now().Add(s.silence))
	if err := l.call(ctx, api.MethodEventsSubscribe, api.Empty{}, nil); err != nil {
		c.release(l)
		return nil, err
	}
	return l, nil
}

func (c *Client) release(l *link) {
	l.fail(ErrClosed)
	c.mu.Lock()
	delete(c.links, l)
	c.mu.Unlock()
}

func (s *Subscription) run(ctx context.Context, c *Client, l *link) {
	defer close(s.events)
	defer func() {
		if l != nil {
			c.release(l)
		}
	}()
	backoff := reconnectMin
	for {
		s.mu.Lock()
		var next *Event
		if len(s.queue) > 0 {
			e := s.queue[0]
			s.queue = s.queue[1:]
			next = &e
		}
		s.mu.Unlock()
		if next != nil {
			select {
			case s.events <- *next:
			case <-ctx.Done():
				s.fail(ctx.Err())
				return
			}
			continue
		}
		if l != nil {
			select {
			case <-s.notify:
				continue
			case <-ctx.Done():
				s.fail(ctx.Err())
				return
			case <-l.gone:
				c.release(l)
				l = nil
				continue
			}
		}
		// Reconnect. The wait also gives a client that asked for a restart
		// the time to start its own daemon first.
		select {
		case <-ctx.Done():
			s.fail(ctx.Err())
			return
		case <-time.After(backoff):
		}
		var err error
		l, err = c.subscribeLink(ctx, s)
		if err == nil {
			backoff = reconnectMin
			continue
		}
		// Retrying can't mend these, and would turn a clear error into a
		// wait.
		var refused *wire.Error
		if errors.Is(err, ErrClosed) || errors.As(err, &refused) && refused.Kind() == api.ErrUnsupported {
			s.fail(err)
			return
		}
		backoff = min(2*backoff, reconnectMax)
	}
}

func (s *Subscription) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

// receive takes one event off the wire. A gap in seq means something was
// lost, so it subscribes again for a new snapshot.
func (s *Subscription) receive(l *link, name string, params json.RawMessage) {
	s.mu.Lock()
	if l.dead() { // a late frame from a connection already given up
		s.mu.Unlock()
		return
	}
	if s.link != l {
		s.link, s.instance, s.synced, s.seq = l, l.hello.InstanceID, false, 0
		s.queue = nil
	}
	var head struct {
		Seq uint64 `json:"seq"`
	}
	bad := json.Unmarshal(params, &head) != nil
	payload, perr := decodeEvent(name, params)
	switch {
	case bad || perr != nil:
		s.mu.Unlock()
		l.fail(ErrDisconnected)
		return
	case name == api.EventSnapshot:
		s.synced, s.seq = true, head.Seq
		s.queue = nil // the snapshot says all of it
	case !s.synced:
		s.mu.Unlock()
		return // waiting for the new snapshot
	case name == api.EventHeartbeat && head.Seq == s.seq:
		s.mu.Unlock()
		return
	case name != api.EventHeartbeat && head.Seq == s.seq+1:
		s.seq = head.Seq
	default:
		s.synced = false
		s.mu.Unlock()
		// The answer is not waited for: this is the reader.
		_, _, _ = l.send(api.MethodEventsSubscribe, api.Empty{}, true)
		return
	}
	if payload != nil { // an event this client does not know only counts
		last := len(s.queue) - 1
		repeated := name == api.EventTasksChanged && last >= 0 && s.queue[last].Name == name
		if !repeated {
			s.queue = append(s.queue, Event{Name: name, InstanceID: s.instance, Payload: payload})
		}
	}
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func decodeEvent(name string, params json.RawMessage) (any, error) {
	switch name {
	case api.EventSnapshot:
		return decode[api.SnapshotEvent](params)
	case api.EventSessionChanged:
		return decode[api.SessionChangedEvent](params)
	case api.EventRunChanged:
		return decode[api.RunChangedEvent](params)
	case api.EventApprovalChanged:
		return decode[api.ApprovalChangedEvent](params)
	case api.EventTerminalChanged:
		return decode[api.TerminalChangedEvent](params)
	case api.EventTasksChanged:
		return decode[api.TasksChangedEvent](params)
	}
	return nil, nil
}

func decode[T any](raw json.RawMessage) (any, error) {
	var v T
	err := json.Unmarshal(raw, &v)
	return v, err
}
