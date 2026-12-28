package daemonclient

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/transcript"
)

// FollowTranscript reads a session's transcript into conv from where conv
// has got to, and goes on as it grows, opening the stream again whenever the
// connection is lost. changed, if not nil, is called after each piece is
// folded in; conv must be used only from it until FollowTranscript returns.
// It returns nil once the session is over and all of it has been read.
func (c *Client) FollowTranscript(ctx context.Context, session api.SessionID, conv *transcript.Conversation, changed func()) error {
	backoff := reconnectMin
	buf := make([]byte, 32<<10)
	for {
		conv.Discard()
		s, err := c.OpenStream(ctx, api.MethodSessionTranscript,
			api.SessionTranscriptParams{SessionID: session, Offset: conv.Offset()})
		if err == nil {
			stop := context.AfterFunc(ctx, func() { _ = s.Close() })
			for err == nil {
				var n int
				n, err = s.Read(buf)
				if n > 0 {
					backoff = reconnectMin
					_, _ = conv.Write(buf[:n])
					if changed != nil {
						changed()
					}
				}
			}
			stop()
			_ = s.Close()
			if errors.Is(err, io.EOF) {
				return nil
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !errors.Is(err, ErrDisconnected) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, reconnectMax)
	}
}
