package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// fakeCmd is an agent that records every line it receives and answers each
// prompt with numbered updates (some large) and one permission request.
func fakeCmd(args []string) error {
	got, err := os.Create(args[0])
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(os.Stdout, 700) // small, so lines arrive in pieces
	seq := 0
	say := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = w.Write(append(b, '\n'))
		_ = w.Flush()
	}
	r := bufio.NewReaderSize(os.Stdin, 1<<16)
	var turn json.RawMessage
	for {
		l, err := r.ReadBytes('\n')
		if err != nil {
			return nil // like the real adapter: stdin closed, so leave
		}
		_, _ = got.Write(l)
		var m rpcMsg
		if err := json.Unmarshal(l, &m); err != nil {
			fmt.Fprintln(got, "BROKEN")
			continue
		}
		updates := func(n int) {
			for range n {
				size := 40
				if seq%400 == 399 {
					size = 1 << 20
				}
				say(map[string]any{"method": "session/update", "params": map[string]any{"seq": seq, "pad": strings.Repeat("x", size)}})
				seq++
				if seq%7 == 0 {
					time.Sleep(time.Millisecond)
				}
			}
		}
		switch {
		case m.Method == "session/prompt":
			turn = m.ID
			updates(40)
			say(map[string]any{"id": seq, "method": "session/request_permission", "params": map[string]any{
				"options": []any{map[string]any{"optionId": "ok", "kind": "allow_once"}}}})
		case m.Method == "":
			updates(40)
			say(map[string]any{"id": turn, "result": map[string]any{"stopReason": "end_turn"}})
		case m.Method == "session/new":
			say(map[string]any{"id": m.ID, "result": map[string]any{"sessionId": "fake"}})
		default:
			say(map[string]any{"id": m.ID, "result": map[string]any{}})
		}
	}
}

// fuzzCmd runs daemons against the fake agent and SIGKILLs each after a random
// time, until the script is done, then checks every message crossed once.
func fuzzCmd(args []string) error {
	fs := flag.NewFlagSet("fuzz", flag.ExitOnError)
	rounds := fs.Int("rounds", 5, "sessions to run")
	turns := fs.Int("turns", 40, "prompts per session")
	maxLife := fs.Duration("life", 40*time.Millisecond, "longest a daemon lives")
	_ = fs.Parse(args)
	self, _ := os.Executable()
	for round := range *rounds {
		dir, err := os.MkdirTemp("", "acph-fuzz")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		got := filepath.Join(dir, "got")
		if err := startHolder(dir, []string{self, "fake", got}); err != nil {
			return err
		}
		if err := waitFor(filepath.Join(dir, sockName)); err != nil {
			return err
		}
		daemonArgs := []string{"daemon", "-dir", dir, "-cwd", dir, "-perm", "allow"}
		for i := range *turns {
			daemonArgs = append(daemonArgs, fmt.Sprintf("turn %d", i))
		}
		kills, halves := 0, 0
		for {
			d := exec.Command(self, daemonArgs...)
			d.Stderr = os.Stderr
			if err := d.Start(); err != nil {
				return err
			}
			loaded := filepath.Join(dir, "loaded")
			_ = waitFor(loaded)
			_ = os.Remove(loaded)
			done := make(chan error, 1)
			go func() { done <- d.Wait() }()
			select {
			case err := <-done:
				if err != nil {
					return fmt.Errorf("daemon: %w", err)
				}
			case <-time.After(time.Duration(rand.Int64N(int64(*maxLife)))):
				_ = d.Process.Kill()
				<-done
				kills++
				if rand.IntN(3) == 0 { // a daemon that died halfway through writing a line
					if c, err := net.Dial("unix", filepath.Join(dir, sockName)); err == nil {
						_, _ = io.WriteString(c, "{\"from\":0}\nhalf-"+fmt.Sprint(kills)+" {\"jsonrpc\":\"2.0\",\"id\":\"ha")
						_ = c.Close()
						halves++
					}
				}
				continue
			}
			break
		}
		if err := checkFuzz(dir, got, *turns); err != nil {
			return fmt.Errorf("round %d after %d kills: %w", round, kills, err)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "holder.stderr")); len(b) > 0 { // a race report, or a failed write
			return fmt.Errorf("holder complained: %s", b)
		}
		st, _ := os.Stat(filepath.Join(dir, logName))
		fmt.Printf("round %d: ok, %d turns, %d daemons killed, %d half lines, %.1f MiB log\n", round, *turns, kills, halves, float64(st.Size())/(1<<20))
		stopHolder(dir)
	}
	return nil
}

func checkFuzz(dir, got string, turns int) error {
	// What the agent received: whole lines, each request once, in order.
	b, err := os.ReadFile(got)
	if err != nil {
		return err
	}
	seen, prompts, answers := map[string]bool{}, 0, 0
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var m rpcMsg
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			return fmt.Errorf("the agent got a broken line: %.80q", l)
		}
		k := m.Method + string(m.ID)
		if seen[k] {
			return fmt.Errorf("the agent got %s twice", k)
		}
		seen[k] = true
		switch m.Method {
		case "session/prompt":
			if want := fmt.Sprintf(`"prompt-%d"`, prompts); string(m.ID) != want {
				return fmt.Errorf("prompt %s, want %s", m.ID, want)
			}
			prompts++
		case "":
			answers++
		}
	}
	if prompts != turns || answers != turns {
		return fmt.Errorf("%d prompts and %d answers, want %d", prompts, answers, turns)
	}
	// What the daemons applied: every update once, in order, byte for byte the log.
	n, err := checkJournal(dir)
	if err != nil {
		return err
	}
	if n != turns*80 {
		return fmt.Errorf("%d updates applied, want %d", n, turns*80)
	}
	return nil
}

// checkJournal checks that the records applied across all daemons are exactly
// the holder's log so far, and returns how many session updates they hold.
func checkJournal(dir string) (updates int, err error) {
	j, err := os.ReadFile(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		return 0, err
	}
	log, err := os.ReadFile(filepath.Join(dir, logName))
	if err != nil {
		return 0, err
	}
	var applied strings.Builder
	for _, l := range strings.Split(strings.TrimSpace(string(j)), "\n") {
		var e journalEntry
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			return 0, err
		}
		applied.WriteString(e.Rec + "\n")
		var m struct {
			Method string
			Params struct{ Seq *int }
		}
		if strings.HasPrefix(e.Rec, "< ") && json.Unmarshal([]byte(e.Rec[2:]), &m) == nil && m.Method == "session/update" {
			if m.Params.Seq != nil && *m.Params.Seq != updates {
				return 0, fmt.Errorf("applied update %d, want %d", *m.Params.Seq, updates)
			}
			updates++
		}
	}
	if !strings.HasPrefix(string(log), applied.String()) {
		return 0, errors.New("what was applied is not a prefix of the log")
	}
	return updates, nil
}

func waitFor(path string) error {
	for range 10000 {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		time.Sleep(time.Millisecond)
	}
	return fmt.Errorf("%s never appeared", path)
}
