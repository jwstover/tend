package transcript_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/transcript"
)

var update = flag.Bool("update", false, "rewrite testdata/sample.jsonl")

// sample has an item of every kind, and every field of an item.
func sample() []api.TranscriptItem {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	item := func(id string, kind api.TranscriptKind) api.TranscriptItem {
		return api.TranscriptItem{ID: id, Kind: kind, At: at}
	}
	user := item("h:0", api.TranscriptUserMessage)
	user.From, user.Text = &api.Actor{Caller: api.CallerDevice, DeviceID: "phone"}, "list <the> files & stop"
	thinking := item("h:1", api.TranscriptThinking)
	thinking.Text = "ls will do"
	call := item("h:2", api.TranscriptToolCall)
	call.ToolCallID, call.ToolName, call.Text = "t1", "Bash", "ls"
	call.Input, call.Data = json.RawMessage(`{"command":"ls"}`), json.RawMessage(`{"status":"pending"}`)
	result := item("h:2:result", api.TranscriptToolResult)
	result.ToolCallID, result.ToolName, result.Output = "t1", "Bash", json.RawMessage(`"a\nb"`)
	plan := item("h:plan:p:1", api.TranscriptPlan)
	plan.Data = json.RawMessage(`{"entries":[{"content":"ls","status":"completed"}]}`)
	text := item("h:3", api.TranscriptAgentText)
	text.Text = "Two files."
	usage := item("h:4", api.TranscriptUsage)
	usage.Data = json.RawMessage(`{"used":12,"size":100}`)
	other := item("h:5", api.TranscriptOther)
	other.Data = json.RawMessage(`{"method":"something/new"}`)
	// A later line with the same id replaces the earlier one.
	again := call
	again.Text = "ls -a"
	return []api.TranscriptItem{user, thinking, call, result, plan, text, usage, other, again}
}

// The current sample is what is written today. The release workflow keeps a
// copy of it for each release.
func TestSampleIsCurrent(t *testing.T) {
	got, err := transcript.Encode(sample()...)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("testdata", "sample.jsonl")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("testdata/sample.jsonl is out of date (-update rewrites it): %v", err)
	}
	// Every kind and every field is in it, so that a release's copy holds
	// all there is to break.
	kinds, set := map[string]bool{}, map[string]bool{}
	for _, item := range sample() {
		kinds[string(item.Kind)] = true
		v := reflect.ValueOf(item)
		for i := range v.NumField() {
			if !v.Field(i).IsZero() {
				set[v.Type().Field(i).Name] = true
			}
		}
	}
	for _, k := range api.TranscriptKind("").Values() {
		if !kinds[k] {
			t.Errorf("the sample has no %s item", k)
		}
	}
	for f := range reflect.TypeFor[api.TranscriptItem]().Fields() {
		if !set[f.Name] && f.Name != "Unsaved" { // never saved
			t.Errorf("the sample sets no %s", f.Name)
		}
	}
}

// A transcript written by any release still opens, with nothing lost: every
// field of every line is one this build still reads, as the same type.
// Never edit format1.jsonl or anything in released/.
func TestOlderTranscriptsOpen(t *testing.T) {
	released, err := filepath.Glob(filepath.Join("testdata", "released", "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range append(released, filepath.Join("testdata", "format1.jsonl")) {
		t.Run(filepath.Base(path), func(t *testing.T) {
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lines := bufio.NewScanner(bytes.NewReader(b))
			ids := map[string]bool{}
			for lines.Scan() {
				var item api.TranscriptItem
				d := json.NewDecoder(bytes.NewReader(lines.Bytes()))
				d.DisallowUnknownFields()
				if err := d.Decode(&item); err != nil {
					t.Fatalf("%s: %v", lines.Bytes(), err)
				}
				var was, now map[string]any
				again, err := transcript.Encode(item)
				if err != nil {
					t.Fatal(err)
				}
				_ = json.Unmarshal(lines.Bytes(), &was)
				_ = json.Unmarshal(again, &now)
				if !reflect.DeepEqual(was, now) {
					t.Errorf("read back as %s, was %s", again, lines.Bytes())
				}
				if !slices.Contains(api.TranscriptKind("").Values(), string(item.Kind)) {
					t.Errorf("unknown kind %q", item.Kind)
				}
				ids[item.ID] = true
			}
			c, err := transcript.Read(bytes.NewReader(b))
			if err != nil {
				t.Fatal(err)
			}
			if len(c.Items()) != len(ids) || c.Offset() != int64(len(b)) {
				t.Errorf("%d items to offset %d, want %d to %d", len(c.Items()), c.Offset(), len(ids), len(b))
			}
		})
	}
}

// stream is a saved transcript with unsaved items between its lines, as
// session.transcript sends one, and the file alone.
func stream(t *testing.T) (sent, file []byte) {
	t.Helper()
	for i, item := range sample() {
		if i%2 == 0 {
			partial := item
			partial.Unsaved, partial.Text = true, "half"
			b, err := transcript.Encode(partial)
			if err != nil {
				t.Fatal(err)
			}
			sent = append(sent, b...)
		}
		b, err := transcript.Encode(item)
		if err != nil {
			t.Fatal(err)
		}
		sent, file = append(sent, b...), append(file, b...)
	}
	return sent, file
}

// A client cut off anywhere, and given the file again from its offset, ends
// with what one that was never cut off has.
func TestResumeAfterEveryByte(t *testing.T) {
	sent, file := stream(t)
	whole := transcript.NewConversation()
	_, _ = whole.Write(sent)
	want := whole.Items()
	if len(want) != 8 || whole.Offset() != int64(len(file)) {
		t.Fatalf("%d items to %d, want 8 to %d", len(want), whole.Offset(), len(file))
	}
	for cut := range len(sent) + 1 {
		c := transcript.NewConversation()
		_, _ = c.Write(sent[:cut])
		c.Discard()
		_, _ = c.Write(file[c.Offset():])
		if !reflect.DeepEqual(c.Items(), want) {
			t.Fatalf("cut at %d: %+v", cut, c.Items())
		}
	}
	// And from any offset of the file itself, keeping what came before.
	for cut := range len(file) + 1 {
		c := transcript.NewConversation()
		for rest := file; len(rest) > 0; {
			n := min(len(rest), 1+rand.IntN(40))
			if len(file)-len(rest) < cut {
				n = min(n, cut-(len(file)-len(rest)))
			}
			_, _ = c.Write(rest[:n])
			rest = rest[n:]
		}
		if !reflect.DeepEqual(c.Items(), want) {
			t.Fatalf("split at %d: %+v", cut, c.Items())
		}
	}
}

func TestAppend(t *testing.T) {
	path := transcript.Path(filepath.Join(t.TempDir(), "tend.db"), "s")
	items := sample()
	first, err := transcript.Append(path, 0, items[:1])
	if err != nil {
		t.Fatal(err)
	}
	// Written and never committed: the next write drops it.
	if _, err := transcript.Append(path, first, items[1:2]); err != nil {
		t.Fatal(err)
	}
	size, err := transcript.Append(path, first, items[2:3])
	if err != nil {
		t.Fatal(err)
	}
	read := func() []string {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		c, err := transcript.Read(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, item := range c.Items() {
			ids = append(ids, item.ID)
		}
		return ids
	}
	if got := read(); !slices.Equal(got, []string{"h:0", "h:2"}) {
		t.Errorf("items = %q", got)
	}
	for p, mode := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700} {
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s: %v %v, want %v", p, info.Mode(), err, mode)
		}
	}
	// Committed lines that are gone: what is left stays readable.
	if err := os.Truncate(path, first+3); err != nil {
		t.Fatal(err)
	}
	if _, err := transcript.Append(path, size, items[5:6]); err != nil {
		t.Fatal(err)
	}
	if got := read(); !slices.Equal(got, []string{"h:0", "h:3"}) {
		t.Errorf("after a loss = %q", got)
	}
}

// A reader of only the end starts inside a line, which it skips.
func TestConversationAtAnOffset(t *testing.T) {
	data, err := transcript.Encode(
		api.TranscriptItem{ID: "a", Kind: api.TranscriptUserMessage, Text: "first"},
		api.TranscriptItem{ID: "b", Kind: api.TranscriptAgentText, Text: "second"},
	)
	if err != nil {
		t.Fatal(err)
	}
	c := transcript.NewConversationAt(10)
	_, _ = c.Write(data[10:])
	if items := c.Items(); len(items) != 1 || items[0].ID != "b" {
		t.Errorf("items = %+v", items)
	}
	if c.Offset() != int64(len(data)) {
		t.Errorf("offset = %d, want %d", c.Offset(), len(data))
	}
}
