package tui

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/workflow"
)

// A streamed log arrives in pieces that need not end on a line; only whole
// lines reach the pane, and the offset counts only those.
func TestLogFollowDeliversWholeLines(t *testing.T) {
	r, w := io.Pipe()
	f := &logFollow{stepRunID: 1, path: "p", rc: r, cancel: func() {}}
	lg := runLog{stepRunID: 1, path: "p", follow: f}
	line := `{"type":"assistant","message":{"content":[{"type":"text","text":"hello"}]}}`

	read := func(chunk string) runLogLoadedMsg {
		t.Helper()
		go func() {
			if chunk == "" {
				w.Close()
				return
			}
			_, _ = w.Write([]byte(chunk))
		}()
		msg := f.next()().(runLogLoadedMsg)
		if !lg.apply(msg) {
			t.Fatalf("piece did not apply: %+v onto offset %d", msg, lg.offset)
		}
		return msg
	}

	if msg := read(line[:10]); msg.done || len(lg.raw) != 0 || lg.offset != 0 {
		t.Fatalf("half a line reached the pane: %+v", lg)
	}
	read(line[10:] + "\n" + line[:5])
	if len(lg.raw) != 1 || !strings.Contains(strings.Join(lg.rendered, "\n"), "hello") || lg.offset != int64(len(line)+1) {
		t.Fatalf("log = %+v, want the one whole line", lg)
	}
	read(line[5:] + "\n")
	if len(lg.raw) != 2 || lg.offset != int64(2*(len(line)+1)) {
		t.Fatalf("log = %+v, want two lines", lg)
	}
	if msg := read(""); !msg.done {
		t.Fatal("the end of the stream was not reported")
	}
}

type pingCounter struct {
	*fakeDaemon
	pings chan struct{}
}

func (p pingCounter) Ping(context.Context) error {
	select {
	case p.pings <- struct{}{}:
	default:
	}
	return nil
}

// The daemon is looked for only while there is a run for it to drive.
func TestDaemonKeeperPingsOnlyForLiveRuns(t *testing.T) {
	_, s := newTestApp(t)
	p := pingCounter{testDaemon, make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runDaemonKeeper(ctx, s, p, 5*time.Millisecond)

	select {
	case <-p.pings:
		t.Fatal("looked for a daemon with nothing to drive")
	case <-time.After(50 * time.Millisecond):
	}
	l := newLiveRun(t, s, workflow.RunRunning)
	select {
	case <-p.pings:
	case <-time.After(3 * time.Second):
		t.Fatalf("no ping with run %d live", l.run.ID)
	}
}
