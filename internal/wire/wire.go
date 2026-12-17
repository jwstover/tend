// Package wire is what the daemon and its client share on the socket: the
// frames, the JSON-RPC 2.0 messages inside them, where a database's socket,
// lock and log live, and the checks that keep the socket to its user. It
// depends only on internal/api.
//
// A frame is a 4-byte big-endian body length, a 1-byte type and the body.
// The length counts the body only. A stream frame's body is a 4-byte
// big-endian stream number and the data; one with no data ends the stream.
package wire

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/jwstover/tend/internal/api"
)

// MaxBody is the largest frame body either side accepts, so a bad length
// cannot make a reader allocate gigabytes.
const MaxBody = 16 << 20

// ErrFrameTooLarge is a frame longer than MaxBody.
var ErrFrameTooLarge = errors.New("frame is too large")

const headerLen = 5

// WriteFrame writes one frame with a single Write call.
func WriteFrame(w io.Writer, typ byte, body []byte) error {
	if len(body) > MaxBody {
		return fmt.Errorf("writing %d bytes: %w", len(body), ErrFrameTooLarge)
	}
	buf := make([]byte, headerLen+len(body))
	binary.BigEndian.PutUint32(buf, uint32(len(body)))
	buf[4] = typ
	copy(buf[headerLen:], body)
	_, err := w.Write(buf)
	return err
}

// ReadFrame reads one frame.
func ReadFrame(r io.Reader) (typ byte, body []byte, err error) {
	var head [headerLen]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[:4])
	if n > MaxBody {
		return 0, nil, fmt.Errorf("reading %d bytes: %w", n, ErrFrameTooLarge)
	}
	body = make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return 0, nil, err
	}
	return head[4], body, nil
}

// StreamBody builds a stream frame's body.
func StreamBody(stream uint32, data []byte) []byte {
	body := make([]byte, 4+len(data))
	binary.BigEndian.PutUint32(body, stream)
	copy(body[4:], data)
	return body
}

// ParseStreamBody splits a stream frame's body.
func ParseStreamBody(body []byte) (stream uint32, data []byte, err error) {
	if len(body) < 4 {
		return 0, nil, errors.New("stream frame has no stream number")
	}
	return binary.BigEndian.Uint32(body), body[4:], nil
}

// JSON-RPC 2.0's own error codes.
const (
	CodeParse          = -32700
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternal       = -32603
)

// Message is a JSON-RPC 2.0 request, notification or response.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

// Error is a JSON-RPC error. One with api.ErrorCode carries its kind.
type Error struct {
	Code    int            `json:"code"`
	Message string         `json:"message"`
	Data    *api.ErrorData `json:"data,omitempty"`
}

func (e *Error) Error() string { return e.Message }

// Kind is the error's kind, "" for one of JSON-RPC's own.
func (e *Error) Kind() api.ErrorKind {
	if e.Data == nil {
		return ""
	}
	return e.Data.Kind
}

// Errorf builds an error with a kind.
func Errorf(kind api.ErrorKind, format string, args ...any) *Error {
	return &Error{Code: api.ErrorCode, Message: fmt.Sprintf(format, args...), Data: &api.ErrorData{Kind: kind}}
}
