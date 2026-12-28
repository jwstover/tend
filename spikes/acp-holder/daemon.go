package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// The daemon stands in for tend's: it drives one scripted ACP session through a
// holder and can be killed at any instruction. All it knows is in journal.jsonl,
// where applying a log record and moving the offset past it are one write. In
// tend that is one SQLite transaction.

type journalEntry struct {
	Next int64  `json:"next"` // log offset after this record
	Rec  string `json:"rec"`
}

type rpcMsg struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  json.RawMessage `json:"error,omitempty"`
}

type daemon struct {
	dir     string
	cwd     string
	prompts []string
	resume  string // load this session instead of starting one
	perm    string // allow | reject | ask (wait for the file "answer")
	conn    net.Conn
	journal *os.File

	next     int64
	taken    map[string]bool            // our keys seen back in the log
	replies  map[string]json.RawMessage // result or error by request id
	session  string
	pendPerm map[string]json.RawMessage // agent's request id -> params
	exited   bool
}

func call(id, method string, params any) string {
	b, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// startHolder starts a holder for argv detached from this process.
func startHolder(dir string, argv []string) error { return spawnHolder(dir, argv, nil) }

func spawnHolder(dir string, argv []string, attr *syscall.SysProcAttr) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(self, append([]string{"hold", dir}, argv...)...)
	cmd.SysProcAttr = attr
	if cmd.Stderr, err = os.Create(filepath.Join(dir, "holder.stderr")); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func (d *daemon) load() error {
	d.taken, d.replies, d.pendPerm = map[string]bool{}, map[string]json.RawMessage{}, map[string]json.RawMessage{}
	path := filepath.Join(d.dir, "journal.jsonl")
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	whole := bytes.LastIndexByte(b, '\n') + 1 // a torn last write was never applied
	for _, l := range bytes.Split(b[:whole], []byte("\n")) {
		if len(l) == 0 {
			continue
		}
		var e journalEntry
		if err := json.Unmarshal(l, &e); err != nil {
			return fmt.Errorf("journal: %w", err)
		}
		d.apply(e.Rec)
		d.next = e.Next
	}
	if err := os.WriteFile(path, b[:whole], 0o600); err != nil {
		return err
	}
	d.journal, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	return err
}

// apply folds one log record into the state. It has no side effects, so it runs
// the same live and when the journal is read back.
func (d *daemon) apply(rec string) {
	switch rec[0] {
	case '!':
		d.exited = true
	case '>':
		key, body, _ := strings.Cut(rec[2:], " ")
		d.taken[key] = true
		var m rpcMsg
		if json.Unmarshal([]byte(body), &m) == nil && m.Method == "" {
			delete(d.pendPerm, string(m.ID)) // our answer is in the log: settled
		}
	case '<':
		var m rpcMsg
		if json.Unmarshal([]byte(rec[2:]), &m) != nil {
			return
		}
		switch {
		case m.Method != "" && m.ID != nil:
			d.pendPerm[string(m.ID)] = m.Params
		case m.ID != nil:
			var id string
			_ = json.Unmarshal(m.ID, &id)
			if m.Error != nil {
				d.replies[id] = m.Error
			} else {
				d.replies[id] = m.Result
			}
			if id == "new" {
				var r struct{ SessionID string }
				_ = json.Unmarshal(m.Result, &r)
				d.session = r.SessionID
			}
		}
	}
}

// wanted is everything the script says should have been sent by now. Sending is
// idempotent, so after a crash the daemon simply works this out again.
func (d *daemon) wanted() (out [][2]string, finished bool) {
	step := func(id, method string, params any) bool {
		if _, ok := d.replies[id]; ok {
			return true
		}
		out = append(out, [2]string{id, call(id, method, params)})
		return false
	}
	// Answers first: the turn is waiting for them.
	for id, params := range d.pendPerm {
		verdict := d.perm
		if verdict == "ask" {
			b, err := os.ReadFile(filepath.Join(d.dir, "answer"))
			if err != nil {
				continue
			}
			verdict = strings.TrimSpace(string(b))
		}
		var p struct {
			Options []struct{ OptionID, Kind string }
		}
		_ = json.Unmarshal(params, &p)
		for _, o := range p.Options {
			if o.Kind == verdict+"_once" {
				body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"outcome":{"outcome":"selected","optionId":%q}}}`, id, o.OptionID)
				out = append(out, [2]string{"answer-" + strings.Trim(id, `"`), body})
			}
		}
	}
	newMethod, newParams := "session/new", map[string]any{"cwd": d.cwd, "mcpServers": []any{}}
	if d.resume != "" {
		newMethod, d.session = "session/load", d.resume
		newParams["sessionId"] = d.resume
	}
	if !step("init", "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}) ||
		!step("new", newMethod, newParams) ||
		!step("model", "session/set_config_option", map[string]any{"sessionId": d.session, "configId": "model", "value": "haiku"}) ||
		!step("mode", "session/set_config_option", map[string]any{"sessionId": d.session, "configId": "mode", "value": "default"}) {
		return out, false
	}
	for i, p := range d.prompts {
		if !step(fmt.Sprintf("prompt-%d", i), "session/prompt", map[string]any{
			"sessionId": d.session, "prompt": []any{map[string]any{"type": "text", "text": p}}}) {
			return out, false
		}
	}
	return out, true
}

func (d *daemon) send() (finished bool, err error) {
	out, finished := d.wanted()
	for _, m := range out {
		if d.taken[m[0]] {
			continue
		}
		if _, err := fmt.Fprintf(d.conn, "%s %s\n", m[0], m[1]); err != nil {
			return false, err
		}
	}
	return finished, nil
}

func daemonCmd(dir, cwd, perm, resume string, prompts []string) error {
	d := &daemon{dir: dir, cwd: cwd, perm: perm, resume: resume, prompts: prompts}
	if err := d.load(); err != nil {
		return err
	}
	_ = os.WriteFile(filepath.Join(dir, "loaded"), nil, 0o600) // the fuzzer's clock starts here
	for {
		finished, err := d.connect()
		if finished || d.exited {
			return err
		}
		time.Sleep(50 * time.Millisecond) // a closed connection is not a dead holder
	}
}

func (d *daemon) connect() (finished bool, err error) {
	if d.conn, err = net.Dial("unix", filepath.Join(d.dir, sockName)); err != nil {
		return false, err
	}
	defer d.conn.Close()
	if _, err := fmt.Fprintf(d.conn, "{\"from\":%d}\n", d.next); err != nil {
		return false, err
	}
	lines := make(chan string)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		defer close(lines)
		r := bufio.NewReaderSize(d.conn, 1<<16)
		for {
			l, err := r.ReadString('\n')
			if err != nil {
				return
			}
			select {
			case lines <- l:
			case <-stop:
				return
			}
		}
	}()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	if finished, err = d.send(); finished || err != nil {
		return finished, err
	}
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				return false, io.EOF
			}
			d.next += int64(len(l))
			rec := strings.TrimSuffix(l, "\n")
			e, _ := json.Marshal(journalEntry{Next: d.next, Rec: rec})
			if _, err := d.journal.Write(append(e, '\n')); err != nil {
				return false, err
			}
			d.apply(rec)
		case <-tick.C: // an "ask" answer may have turned up
		}
		if finished, err = d.send(); finished || err != nil {
			return finished, err
		}
	}
}

// dialHolder connects to a holder as a client that wants the log from offset from.
func dialHolder(dir string, from int64) (net.Conn, error) {
	c, err := net.Dial("unix", filepath.Join(dir, sockName))
	if err != nil {
		return nil, err
	}
	_, err = fmt.Fprintf(c, "{\"from\":%d}\n", from)
	return c, err
}
