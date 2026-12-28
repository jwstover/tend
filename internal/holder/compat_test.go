package holder

// Protocol 1 as first released, written out by hand. A daemon must go on
// talking to a holder that speaks it, and a holder to a daemon that does,
// so nothing here or in testdata/v1 is ever changed: a later protocol adds
// its own.

import (
	"bufio"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
)

// v1Env puts the files of a protocol 1 holder where a manager looks.
func v1Env(t *testing.T) (*env, *Holder) {
	t.Helper()
	e := newEnv(t)
	dir := filepath.Join(e.m.root, name("", "old"))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{specFile, pidFile, logFile} {
		b, err := os.ReadFile(filepath.Join("testdata", "v1", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(inDir(dir, f), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h, outcome := e.m.Lookup("", "old")
	if outcome != Created {
		t.Fatal(outcome)
	}
	return e, h
}

func TestReadsVersion1Files(t *testing.T) {
	_, h := v1Env(t)
	recs := drain(t, attach(t, h, 0))
	if len(recs) != 4 || recs[0].Kind != ToAgent || recs[0].Key != "new" || string(recs[1].Data) != `{"id":"new","result":{}}` {
		t.Fatalf("%+v", recs)
	}
	if recs[2].Kind != '?' { // a kind this build does not know is handed on to be skipped
		t.Fatalf("%q", recs[2].Raw)
	}
	if end := *recs[3].End; end.Reason != ReasonExited || end.ExitCode != 1 {
		t.Fatalf("%+v", end)
	}
}

func TestTalksToVersion1Holder(t *testing.T) {
	e, h := v1Env(t)
	h.spec.Socket = filepath.Join(e.socketDir, "v1")
	lock, err := lockDir(h.dir) // it lives
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	l, err := net.Listen("unix", h.spec.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	said := make(chan string, 2)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		first, _ := r.ReadString('\n')
		said <- first
		_, _ = io.WriteString(c, `{"protocol":1,"from":0,"unheard_of":true}`+"\n"+"< hello\n")
		line, _ := r.ReadString('\n')
		said <- line
		_, _ = io.WriteString(c, "> "+line+`! {"reason":"stopped","unheard_of":1}`+"\n")
	}()
	c := attach(t, h, 0)
	if got := <-said; got != `{"protocol":1,"from":0}`+"\n" {
		t.Fatalf("greeting %q", got)
	}
	if r := next(t, c); string(r.Data) != "hello" || r.Next != 8 {
		t.Fatalf("%+v", r)
	}
	if err := c.Send("k", []byte(`{"a": 1}`)); err != nil {
		t.Fatal(err)
	}
	if got := <-said; got != "k {\"a\": 1}\n" {
		t.Fatalf("line %q", got)
	}
	recs := drain(t, c)
	if len(recs) != 2 || recs[0].Key != "k" || recs[1].End.Reason != ReasonStopped {
		t.Fatalf("%+v", recs)
	}
}

func TestServesVersion1Daemon(t *testing.T) {
	e := newEnv(t)
	h := e.start(agentRequest("r", "echo"))
	c, err := net.Dial("unix", h.spec.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := io.WriteString(c, `{"protocol":1,"from":0}`+"\n"+"k hi\n"); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(c)
	for _, want := range []string{`{"protocol":1,"from":0}`, "> k hi", "< echo hi"} {
		if got, err := r.ReadString('\n'); err != nil || got != want+"\n" {
			t.Fatalf("got %q %v, want %q", got, err, want)
		}
	}
}
