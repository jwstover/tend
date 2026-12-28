package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/wire"
)

const (
	chunkSize    = 32 << 10
	maxStreams   = 128
	maxResponses = 256
	// writeTimeout drops a client that has stopped reading altogether.
	writeTimeout = 30 * time.Second
)

// conn is one client. Its reader goroutine answers requests, and its writer
// goroutine is the only one that writes: responses first, then events, then
// one chunk of one stream. Nothing that queues for it ever waits for the
// socket.
type conn struct {
	s      *server
	nc     *net.UnixConn
	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}

	// Set by hello, and used by the reader goroutine alone.
	greeted    bool
	compatible bool
	caller     api.Caller

	mu         sync.Mutex
	responses  []response
	gone       bool // the writer has stopped
	subscribed bool
	held       bool // subscribed, and the snapshot is still being built
	snapshot   *api.SnapshotEvent
	events     []*event
	seq        uint64
	heartbeat  bool // one is due
	streams    map[uint32]*stream
	order      []uint32 // open streams, the next to serve first
	lastStream uint32
}

type response struct {
	body []byte
	then func()
}

type event struct {
	name, id string
	build    func(seq uint64) any
}

type stream struct {
	path   string
	done   func() bool
	offset int64 // writer only
	file   *os.File
	credit int64
	idle   bool // at the end of a file that may still grow
}

func newConn(ctx context.Context, s *server, nc *net.UnixConn) *conn {
	ctx, cancel := context.WithCancel(ctx)
	return &conn{
		s: s, nc: nc, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1),
		// TODO(owner): a paired device's connections say so (tend task #341).
		caller:  api.CallerLocal,
		streams: map[uint32]*stream{},
	}
}

func (c *conn) close() {
	c.cancel()
	c.nc.Close()
}

func (c *conn) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func (c *conn) read() {
	defer func() {
		c.close()
		c.s.drop(c)
	}()
	for {
		typ, body, err := wire.ReadFrame(c.nc)
		if err != nil {
			if !errors.Is(err, io.EOF) && c.ctx.Err() == nil {
				c.s.log.Info("connection lost", "err", err)
			}
			return
		}
		if typ != api.FrameJSON {
			continue // input for a terminal, and there are none yet
		}
		var m wire.Message
		if err := json.Unmarshal(body, &m); err != nil {
			c.respond(wire.Message{ID: json.RawMessage("null"),
				Error: &wire.Error{Code: wire.CodeParse, Message: "not a JSON-RPC message"}}, nil)
			continue
		}
		if m.Method == "" {
			continue
		}
		result, then, err := c.s.handle(c, m)
		if len(m.ID) == 0 { // a notification gets no answer
			if then != nil {
				then()
			}
			continue
		}
		reply := wire.Message{ID: m.ID}
		if err == nil {
			reply.Result, err = json.Marshal(result)
		}
		if err != nil {
			var rpc *wire.Error
			if !errors.As(err, &rpc) {
				c.s.log.Error("method failed", "method", m.Method, "err", err)
				rpc = &wire.Error{Code: wire.CodeInternal, Message: err.Error()}
			}
			reply.Result, reply.Error = nil, rpc
		}
		if !c.respond(reply, then) {
			return
		}
	}
}

// respond queues a response. It reports false for a client that sends
// requests without ever reading the answers.
func (c *conn) respond(m wire.Message, then func()) bool {
	m.JSONRPC = "2.0"
	body, err := json.Marshal(m)
	if err != nil {
		c.s.log.Error("encoding a response", "err", err)
		return false
	}
	if len(body) > wire.MaxBody {
		// Writing it would end the connection, which reads as a lost one.
		return c.respond(wire.Message{ID: m.ID, Error: &wire.Error{
			Code: wire.CodeInternal, Message: "the answer is too large to send"}}, then)
	}
	c.mu.Lock()
	switch {
	case c.gone:
		c.mu.Unlock()
		if then != nil {
			then()
		}
		return false
	case len(c.responses) >= maxResponses:
		c.mu.Unlock()
		return false
	}
	c.responses = append(c.responses, response{body: body, then: then})
	c.mu.Unlock()
	c.signal()
	return true
}

// abandon runs what was to follow the responses that will not be written:
// unsent, what was asked for still happens.
func (c *conn) abandon() {
	c.mu.Lock()
	unsent := c.responses
	c.responses, c.gone = nil, true
	c.mu.Unlock()
	for _, r := range unsent {
		if r.then != nil {
			r.then()
		}
	}
}

// hold starts collecting events ahead of a snapshot, so that nothing that
// changes while it is built is lost.
func (c *conn) hold() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.subscribed, c.held = true, true
	c.events, c.snapshot = nil, nil
}

func (c *conn) sendSnapshot(snap api.SnapshotEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.snapshot, c.held = &snap, false
	c.signal()
}

func (c *conn) publish(name, id string, build func(seq uint64) any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.subscribed {
		return
	}
	for _, e := range c.events {
		if e.name == name && e.id == id {
			e.build = build
			return
		}
	}
	c.events = append(c.events, &event{name: name, id: id, build: build})
	c.signal()
}

// tick sends the heartbeat and has idle streams look at their files again.
func (c *conn) tick() {
	beat := time.NewTicker(c.s.opts.Heartbeat)
	follow := time.NewTicker(followInterval)
	defer beat.Stop()
	defer follow.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-beat.C:
			c.mu.Lock()
			c.heartbeat = c.subscribed
			c.mu.Unlock()
			c.signal()
		case <-follow.C:
			c.mu.Lock()
			waiting := false
			for _, st := range c.streams {
				waiting = waiting || st.idle
				st.idle = false
			}
			c.mu.Unlock()
			if waiting {
				c.signal()
			}
		}
	}
}

func (c *conn) write() {
	defer c.close()
	defer c.abandon()
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for id := range c.streams {
			c.removeStream(id)
		}
	}()
	buf := make([]byte, chunkSize)
	for {
		sent, err := c.writeNext(buf)
		if err != nil {
			if c.ctx.Err() == nil {
				c.s.log.Info("connection dropped", "err", err)
			}
			return
		}
		if sent {
			continue
		}
		select {
		case <-c.ctx.Done():
			return
		case <-c.wake:
		}
	}
}

// writeNext writes the most urgent thing waiting, if anything is.
func (c *conn) writeNext(buf []byte) (bool, error) {
	if c.ctx.Err() != nil {
		return false, c.ctx.Err()
	}
	c.mu.Lock()
	if len(c.responses) > 0 {
		r := c.responses[0]
		c.responses = c.responses[1:]
		c.mu.Unlock()
		err := c.frame(api.FrameJSON, r.body)
		if r.then != nil {
			r.then() // even unsent, what was asked for happens
		}
		return true, err
	}
	var name string
	var payload any
	switch {
	case c.snapshot != nil:
		c.seq++
		c.snapshot.Seq = c.seq
		name, payload = api.EventSnapshot, *c.snapshot
		c.snapshot = nil
	case c.subscribed && !c.held && len(c.events) > 0:
		e := c.events[0]
		c.events = c.events[1:]
		c.seq++
		name, payload = e.name, e.build(c.seq)
	case c.heartbeat && !c.held:
		c.heartbeat = false
		name, payload = api.EventHeartbeat, api.HeartbeatEvent{Seq: c.seq}
	}
	c.mu.Unlock()
	if name != "" {
		params, err := json.Marshal(payload)
		if err != nil {
			return false, err
		}
		body, err := json.Marshal(wire.Message{JSONRPC: "2.0", Method: name, Params: params})
		if err != nil {
			return false, err
		}
		return true, c.frame(api.FrameJSON, body)
	}
	return c.writeChunk(buf)
}

func (c *conn) frame(typ byte, body []byte) error {
	if err := c.nc.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return err
	}
	return wire.WriteFrame(c.nc, typ, body)
}

// writeChunk sends the next chunk of the first stream that has both credit
// and something to send, and moves it to the back. A stream without either
// is passed over, so it holds nothing up.
func (c *conn) writeChunk(buf []byte) (bool, error) {
	c.mu.Lock()
	order := slices.Clone(c.order)
	c.mu.Unlock()
	for _, id := range order {
		c.mu.Lock()
		st := c.streams[id]
		if st == nil || st.credit <= 0 || st.idle {
			c.mu.Unlock()
			continue
		}
		limit := min(int64(len(buf)), st.credit)
		file := st.file
		c.mu.Unlock()

		// Asked before reading: a file that was complete then has been read
		// to its end if the read finds nothing.
		done := st.done == nil || st.done()
		n := 0
		var err error
		if file == nil {
			file, err = os.Open(st.path)
		}
		if err == nil {
			n, err = file.ReadAt(buf[:limit], st.offset)
		}

		c.mu.Lock()
		if c.streams[id] != st { // closed meanwhile
			c.mu.Unlock()
			if file != nil {
				file.Close()
			}
			continue
		}
		st.file = file
		missing := file == nil && errors.Is(err, fs.ErrNotExist) // not written yet
		if err != nil && !errors.Is(err, io.EOF) && !missing {
			c.mu.Unlock()
			// Ending the stream would pass a part off as the whole.
			return false, err
		}
		end := false
		switch {
		case n > 0:
			st.offset += int64(n)
			st.credit -= int64(n)
		case done:
			end = true
			c.removeStream(id)
		default:
			st.idle = true
			c.mu.Unlock()
			continue
		}
		if i := slices.Index(c.order, id); i >= 0 {
			c.order = append(slices.Delete(c.order, i, i+1), id)
		}
		c.mu.Unlock()
		if end {
			n = 0
		}
		return true, c.frame(api.FrameStream, wire.StreamBody(id, buf[:n]))
	}
	return false, nil
}

func (c *conn) openStream(path string, offset int64, done func() bool) (api.StreamResult, error) {
	if offset < 0 {
		return api.StreamResult{}, wire.Errorf(api.ErrInvalid, "offset %d is negative", offset)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.streams) >= maxStreams {
		return api.StreamResult{}, wire.Errorf(api.ErrBusy, "too many open streams")
	}
	c.lastStream++
	c.streams[c.lastStream] = &stream{path: path, offset: offset, done: done}
	c.order = append(c.order, c.lastStream)
	return api.StreamResult{Stream: c.lastStream}, nil
}

func (c *conn) credit(id uint32, n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if st := c.streams[id]; st != nil {
		st.credit += n
		st.idle = false
		c.signal()
	}
}

func (c *conn) closeStream(id uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeStream(id)
}

// removeStream forgets a stream; c.mu is held.
func (c *conn) removeStream(id uint32) {
	st := c.streams[id]
	if st == nil {
		return
	}
	if st.file != nil {
		st.file.Close()
	}
	delete(c.streams, id)
	if i := slices.Index(c.order, id); i >= 0 {
		c.order = slices.Delete(c.order, i, i+1)
	}
}
