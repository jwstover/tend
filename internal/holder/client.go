package holder

// A daemon's end of a holder.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

var (
	// ErrDisconnected is a connection lost while the holder lives: attach
	// again from the last record's Next.
	ErrDisconnected = errors.New("the connection to the holder was lost")
	// ErrEnded is a line sent to a session that is over.
	ErrEnded = errors.New("the session has ended")
)

// Conn reads a holder's log and sends it lines. Next and Send may be used
// from different goroutines.
type Conn struct {
	h    *Holder
	next int64

	nc   net.Conn // nil when reading the file of a holder that has gone
	file *os.File
	r    *bufio.Reader

	greeted  bool
	protocol int
	ended    bool

	mu  sync.Mutex // guards nc and file, and is never held over a write
	wmu sync.Mutex // one write at a time
}

// Attach reads the holder's log from offset from, which is 0 or the Next of
// a record. A live holder's log goes on as it grows; a holder that has gone
// is read from its file.
func (h *Holder) Attach(from int64) (*Conn, error) {
	c := &Conn{h: h, next: from}
	nc, err := net.Dial("unix", h.spec.Socket)
	if err != nil {
		if h.Alive() {
			return nil, fmt.Errorf("%w: %w", ErrDisconnected, err)
		}
		return c, c.openFile()
	}
	greet, _ := json.Marshal(hello{Protocol: ProtocolVersion, From: from})
	if _, err := nc.Write(append(greet, '\n')); err != nil {
		nc.Close()
		return nil, fmt.Errorf("%w: %w", ErrDisconnected, err)
	}
	c.nc, c.r = nc, bufio.NewReaderSize(nc, 1<<16)
	return c, nil
}

func (c *Conn) openFile() error {
	f, err := os.Open(inDir(c.h.dir, logFile))
	if err != nil {
		return fmt.Errorf("opening the holder's log: %w", err)
	}
	if _, err := f.Seek(c.next, io.SeekStart); err != nil {
		f.Close()
		return err
	}
	c.file, c.r = f, bufio.NewReaderSize(f, 1<<16)
	return nil
}

// Close drops the connection, which unblocks Next. The holder goes on.
func (c *Conn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nc != nil {
		return c.nc.Close()
	}
	if c.file != nil {
		return c.file.Close()
	}
	return nil
}

// Next returns the next record, waiting for one. After the end record it
// returns io.EOF. A log that stops without one, its holder gone, gets an end
// with ReasonHolderDied.
func (c *Conn) Next() (Record, error) {
	for {
		if c.ended {
			return Record{}, io.EOF
		}
		line, err := c.r.ReadBytes('\n')
		if err == nil {
			if c.nc != nil && !c.greeted {
				if err := c.greet(line); err != nil {
					return Record{}, err
				}
				continue
			}
			c.next += int64(len(line))
			rec := ParseRecord(bytes.TrimSuffix(line, []byte("\n")))
			rec.Next = c.next
			c.ended = rec.Kind == Ended
			return rec, nil
		}
		// Half a record is dropped, and next stays before it.
		if c.nc != nil {
			if errors.Is(err, net.ErrClosed) || c.holderStays() {
				return Record{}, fmt.Errorf("%w: %w", ErrDisconnected, err)
			}
			c.mu.Lock()
			_ = c.nc.Close()
			c.nc = nil
			err = c.openFile()
			c.mu.Unlock()
			if err != nil {
				return Record{}, err
			}
			continue
		}
		if !errors.Is(err, io.EOF) {
			return Record{}, fmt.Errorf("reading the holder's log: %w", err)
		}
		c.ended = true
		return Record{Kind: Ended, Next: c.next, End: &End{Reason: ReasonHolderDied,
			Detail: "the holder stopped without saying why"}}, nil
	}
}

// holderStays reports whether the holder is still there a moment after it
// hung up: a dying process closes its socket before it lets go of its lock.
func (c *Conn) holderStays() bool {
	for deadline := time.Now().Add(500 * time.Millisecond); c.h.Alive(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			return true
		}
	}
	return false
}

func (c *Conn) greet(line []byte) error {
	var greet hello
	if err := json.Unmarshal(line, &greet); err != nil {
		return fmt.Errorf("the holder's greeting: %w", err)
	}
	if greet.Protocol < minProtocol {
		return fmt.Errorf("the holder speaks protocol %d, older than %d", greet.Protocol, minProtocol)
	}
	c.greeted, c.protocol = true, greet.Protocol
	return nil
}

// Send sends line to the agent under key. A key the log has is ignored, so
// sending again after a crash is safe; the line has been taken once it
// comes back from Next. A key holds no space or newline, a line no newline.
func (c *Conn) Send(key string, line []byte) error {
	if key == "" || bytes.ContainsAny([]byte(key), " \n") {
		return fmt.Errorf("bad key %q", key)
	}
	if bytes.IndexByte(line, '\n') >= 0 {
		return errors.New("a line cannot hold a newline")
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.mu.Lock()
	nc := c.nc
	c.mu.Unlock()
	if nc == nil {
		return ErrEnded
	}
	msg := append(append(append([]byte(key), ' '), line...), '\n')
	// Whatever went wrong, attaching again and resending is safe.
	if _, err := nc.Write(msg); err != nil {
		return fmt.Errorf("%w: %w", ErrDisconnected, err)
	}
	return nil
}
