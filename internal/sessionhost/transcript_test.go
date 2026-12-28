package sessionhost_test

// The transcripts of sessions, against the same real processes as the rest.

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/store"
	"github.com/jwstover/tend/internal/task"
	"github.com/jwstover/tend/internal/transcript"
)

// files are the rig's transcripts.
func (r *rig) files() []string {
	r.t.Helper()
	names, err := transcript.Names(r.db)
	if err != nil {
		r.t.Fatal(err)
	}
	return names
}

// saved is the one transcript, and its lines.
func (r *rig) saved() (*transcript.Conversation, []string) {
	r.t.Helper()
	names := r.files()
	if len(names) != 1 {
		r.t.Fatalf("transcripts = %q, want one", names)
	}
	b, err := os.ReadFile(transcript.Path(r.db, names[0]))
	if err != nil {
		r.t.Fatal(err)
	}
	c := transcript.NewConversation()
	_, _ = c.Write(b)
	return c, strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// said is the conversation's messages and tool calls, in order.
func said(items []api.TranscriptItem) []string {
	var out []string
	for _, item := range items {
		switch item.Kind {
		case api.TranscriptUserMessage, api.TranscriptAgentText:
			out = append(out, string(item.Kind)+" "+item.Text)
		case api.TranscriptToolCall:
			out = append(out, "call "+item.Text+" "+string(item.Input))
		case api.TranscriptToolResult:
			out = append(out, "result "+string(item.Output))
		}
	}
	return out
}

// noneTwice fails if any line was written twice.
func noneTwice(t *testing.T, lines []string) {
	t.Helper()
	seen := map[string]bool{}
	for _, line := range lines {
		var item api.TranscriptItem
		if err := json.Unmarshal([]byte(line), &item); err != nil {
			t.Fatalf("unreadable line %q: %v", line, err)
		}
		item.At = time.Time{}
		b, _ := json.Marshal(item)
		if seen[string(b)] {
			t.Errorf("saved twice: %s", b)
		}
		seen[string(b)] = true
	}
}

// mixed is what the turn "mix n" says.
func mixed(n int) []string {
	out := []string{"user_message mix " + strconv.Itoa(n)}
	for i := range n {
		k := strconv.Itoa(i)
		out = append(out, "agent_text a"+k+" b"+k, `call call `+k+` {"n":`+k+`}`, `result "did `+k+`"`)
	}
	return out
}

func (r *rig) stopped(id api.SessionID) {
	r.t.Helper()
	if err := r.act(api.MethodSessionStop, id); err != nil {
		r.t.Fatal(err)
	}
	r.status(id, api.StatusEnded)
	r.eventually("the holder to go", func() bool { return r.holders() == 0 })
}

// following is a client reading a session's transcript.
type following struct {
	conv    *transcript.Conversation // the follower's until done
	unsaved chan string
	done    chan error
}

func (r *rig) follow(id api.SessionID) *following {
	r.t.Helper()
	f := &following{conv: transcript.NewConversation(), unsaved: make(chan string, 1000), done: make(chan error, 1)}
	client := r.dial()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	r.t.Cleanup(cancel)
	go func() {
		f.done <- client.FollowTranscript(ctx, id, f.conv, func() {
			for _, item := range f.conv.Items() {
				if item.Unsaved {
					select {
					case f.unsaved <- item.Text:
					default:
					}
				}
			}
		})
	}()
	return f
}

func (f *following) end(t *testing.T) []api.TranscriptItem {
	t.Helper()
	if err := <-f.done; err != nil {
		t.Fatalf("following: %v", err)
	}
	return f.conv.Items()
}

func TestTranscriptFollowedLive(t *testing.T) {
	r := newRig(t, "")
	sess := r.start("one", "slow 30")
	live := r.follow(sess.ID)
	select {
	case text := <-live.unsaved:
		if !strings.HasPrefix(text, "0 ") {
			t.Errorf("unsaved text = %q", text)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("no unsaved text was sent")
	}
	r.sent("slow 30")
	// Cut off and resumed by a new daemon.
	r.kill()
	r.revive()
	r.status(sess.ID, api.StatusIdle)
	if err := r.prompt(sess.ID, "say again"); err != nil {
		t.Fatal(err)
	}
	r.status(sess.ID, api.StatusIdle)
	r.stopped(sess.ID)

	got := live.end(t)
	file, lines := r.saved()
	noneTwice(t, lines)
	if !reflect.DeepEqual(got, file.Items()) || live.conv.Offset() != file.Offset() {
		t.Errorf("the follower has %d items to %d, the file %d to %d", len(got), live.conv.Offset(),
			len(file.Items()), file.Offset())
	}
	// One that comes after it all gets the same.
	late := r.follow(sess.ID)
	if after := late.end(t); !reflect.DeepEqual(after, got) {
		t.Errorf("a late follower has %d items, want %d", len(after), len(got))
	}
	var text string
	for i := range 30 {
		text += strconv.Itoa(i) + " "
	}
	recap := "LABEL: fake work done\nRECAP: The fake did it."
	want(t, "said", said(got), "user_message slow 30", "agent_text "+text, "user_message say again", "agent_text you said say again")
	if !slices.ContainsFunc(got, func(i api.TranscriptItem) bool { return i.Kind == api.TranscriptOther && i.Text == recap }) {
		t.Error("the recap is not in the transcript")
	}
	for _, item := range got {
		if item.At.IsZero() {
			t.Errorf("item %s has no time", item.ID)
		}
		if item.Kind == api.TranscriptUserMessage && (item.From == nil || item.From.Caller != api.CallerLocal) {
			t.Errorf("item %s is from %+v", item.ID, item.From)
		}
	}
}

func TestKillingTheDaemonLosesAndDoublesNoItem(t *testing.T) {
	r := newRig(t, "")
	sess := r.start("one", "")
	live := r.follow(sess.ID)
	var expect []string
	for turn := range 4 {
		n := 25 + turn
		if err := r.prompt(sess.ID, "mix "+strconv.Itoa(n)); err != nil {
			t.Fatal(err)
		}
		expect = append(expect, mixed(n)...)
		for range 4 {
			time.Sleep(time.Duration(rand.IntN(200)) * time.Millisecond)
			r.kill()
			r.revive()
		}
		r.status(sess.ID, api.StatusIdle)
	}
	r.stopped(sess.ID)
	file, lines := r.saved()
	noneTwice(t, lines)
	if got := said(file.Items()); !slices.Equal(got, expect) {
		t.Errorf("said %d, want %d:\n%s", len(got), len(expect), strings.Join(got, "\n"))
	}
	if got := live.end(t); !reflect.DeepEqual(got, file.Items()) {
		t.Errorf("the follower has %d items, the file %d", len(got), len(file.Items()))
	}
}

// What the agent wrote with no daemon to read it is saved when the session is
// ended by the next one, and when the agent itself goes.
func TestTranscriptOfASessionThatEnds(t *testing.T) {
	t.Run("ignores the interrupt", func(t *testing.T) {
		r := newRig(t, "")
		r.flag("ignore-cancel", true)
		sess := r.start("one", "slow 200")
		r.sent("slow 200")
		time.Sleep(300 * time.Millisecond)
		r.stopped(sess.ID)
		file, _ := r.saved()
		got := said(file.Items())
		if len(got) != 2 || !strings.HasPrefix(got[1], "agent_text 0 1 2 ") {
			t.Errorf("said %q", got)
		}
	})
	t.Run("exits", func(t *testing.T) {
		r := newRig(t, "")
		sess := r.start("one", "exit")
		r.status(sess.ID, api.StatusEnded)
		r.eventually("the holder to go", func() bool { return r.holders() == 0 })
		file, lines := r.saved()
		noneTwice(t, lines)
		want(t, "said", said(file.Items()), "user_message exit")
		last := file.Items()[len(file.Items())-1]
		if last.Kind != api.TranscriptOther || !strings.Contains(string(last.Data), `"exited"`) {
			t.Errorf("last item = %+v", last)
		}
	})
}

func TestTranscriptAcrossIdleCloses(t *testing.T) {
	r := newRig(t, "200ms")
	sess := r.start("one", "say one")
	r.eventually("an idle close", func() bool { return r.holders() == 0 })
	for _, text := range []string{"say two", "say three"} {
		if err := r.prompt(sess.ID, text); err != nil {
			t.Fatal(err)
		}
		r.sent(text)
		r.eventually("an idle close", func() bool { return r.holders() == 0 })
	}
	file, lines := r.saved()
	noneTwice(t, lines)
	want(t, "said", said(file.Items()),
		"user_message say one", "agent_text you said say one",
		"user_message say two", "agent_text you said say two",
		"user_message say three", "agent_text you said say three")
}

func TestDeletingATaskDeletesItsTranscripts(t *testing.T) {
	ctx := context.Background()
	for _, running := range []bool{false, true} {
		t.Run("running="+strconv.FormatBool(running), func(t *testing.T) {
			r := newRig(t, "")
			taskID, _ := strconv.ParseInt(string(r.taskID), 10, 64)
			s, err := store.Open(ctx, r.db)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			child, err := s.AddChild(ctx, taskID, "a sub-task")
			if err != nil {
				t.Fatal(err)
			}
			r.taskID = api.TaskID(strconv.FormatInt(child.ID, 10))
			prompt := "say hi"
			if running {
				prompt = "slow 100"
			}
			sess := r.start("one", prompt)
			r.sent(prompt)
			r.eventually("a transcript", func() bool { return len(r.files()) == 1 })
			if !running {
				r.stopped(sess.ID)
				r.kill() // the deleting needs no daemon
			}
			// The parent: the sub-task and its session go with it.
			if err := s.DeleteTask(ctx, taskID); err != nil {
				t.Fatal(err)
			}
			if !running && len(r.files()) != 0 {
				t.Errorf("transcripts = %q", r.files())
			}
			r.eventually("the holder to go", func() bool { return r.holders() == 0 })
			r.eventually("no transcript", func() bool { return len(r.files()) == 0 })
		})
	}
}

func TestTranscriptOfASessionInATerminal(t *testing.T) {
	r := newRig(t, "")
	ctx := context.Background()
	s, err := store.Open(ctx, r.db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	taskID, _ := strconv.ParseInt(string(r.taskID), 10, 64)
	made, err := s.CreateHostedSession(ctx, taskID, "ext", r.cwd, "devhub", "devhub")
	if err != nil {
		t.Fatal(err)
	}
	stream, err := r.client.OpenStream(ctx, api.MethodSessionTranscript, api.SessionTranscriptParams{
		SessionID: api.SessionID(strconv.FormatInt(made.ID, 10)),
	})
	if kindOf(err) != api.ErrUnsupported {
		t.Errorf("stream %v, err %v", stream, err)
	}
}

// A holder that could not be started has no log, and nothing may wait for
// one.
func TestTranscriptOfAHolderThatNeverStarted(t *testing.T) {
	gone := filepath.Join(t.TempDir(), "gone")
	t.Setenv(envGone, gone)
	r := newRig(t, "")
	sess := r.start("one", "say one")
	r.status(sess.ID, api.StatusIdle)
	r.stopped(sess.ID)
	if err := os.WriteFile(gone, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.act(api.MethodSessionResume, sess.ID); err == nil {
		t.Fatal("resumed with no agent to run")
	}
	got := r.follow(sess.ID).end(t)
	want(t, "said", said(got), "user_message say one", "agent_text you said say one")
}

// The holder is killed, so its log stops with no end record and a message
// half written.
func TestTranscriptOfAHolderThatDied(t *testing.T) {
	r := newRig(t, "")
	sess := r.start("one", "slow 200")
	r.sent("slow 200")
	time.Sleep(300 * time.Millisecond)
	pids, err := filepath.Glob(r.db + ".holders/*/pid.json")
	if err != nil || len(pids) != 1 {
		t.Fatalf("holders = %q, %v", pids, err)
	}
	var p struct{ PID int }
	b, err := os.ReadFile(pids[0])
	if err == nil {
		err = json.Unmarshal(b, &p)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(p.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	r.status(sess.ID, api.StatusEnded)
	r.eventually("the holder to go", func() bool { return r.holders() == 0 })
	file, lines := r.saved()
	noneTwice(t, lines)
	got := said(file.Items())
	if len(got) != 2 || !strings.HasPrefix(got[1], "agent_text 0 1 2 ") {
		t.Errorf("said %q", got)
	}
}

// A daemon that stops between releasing a session and reading its log to the
// end leaves a holder no session names. The next one saves it all the same.
func TestTranscriptOfAReleasedHolder(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, "")
	sess := r.start("one", "slow 10")
	r.sent("slow 10")
	r.kill()
	// The rest of the reply is written with no daemon to read it.
	r.eventually("the turn to end", func() bool { return len(r.did("ran.txt")) == 1 })
	s, err := store.Open(ctx, r.db)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id, _ := strconv.ParseInt(string(sess.ID), 10, 64)
	held, err := s.GetSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReleaseSession(ctx, id, held.Holder, task.SessionEnded, ""); err != nil {
		t.Fatal(err)
	}
	r.revive()
	r.eventually("the holder to go", func() bool { return r.holders() == 0 })
	file, lines := r.saved()
	noneTwice(t, lines)
	want(t, "said", said(file.Items()), "user_message slow 10", "agent_text 0 1 2 3 4 5 6 7 8 9 ")
}
