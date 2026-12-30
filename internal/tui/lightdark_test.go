package tui

import (
	"context"
	"image/color"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// The terminal's background reply restyles what was already drawn: list
// rows and headings, and the markdown body with its code.
func TestBackgroundColorSwitchesPalette(t *testing.T) {
	ctx := context.Background()
	m, s := newTestApp(t)
	tk, err := s.AddTask(ctx, "readable")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetBody(ctx, tk.ID, "plain `inline`\n\n```go\nfunc main() { return }\n```\n"); err != nil {
		t.Fatal(err)
	}
	m = drive(t, m, tea.WindowSizeMsg{Width: 160, Height: 40})
	m = drive(t, m, m.(app).loadTasks(modeList)())
	if !m.(app).showDetail {
		m = drive(t, m, keyPress(']'))
	}

	dark := m.View().Content
	m = drive(t, m, tea.BackgroundColorMsg{Color: color.White})
	light := m.View().Content
	m = drive(t, m, tea.BackgroundColorMsg{}) // an unreadable reply changes nothing
	if m.View().Content != light {
		t.Error("a reply without a color changed the view")
	}
	m = drive(t, m, tea.BackgroundColorMsg{Color: color.Black})

	const (
		darkSel, lightSel     = "48;2;26;39;68", "48;2;233;240;247" // AccentBg
		darkInbox, lightInbox = "38;2;232;131;58", "38;2;194;65;12" // heading
		darkBody, lightBody   = "38;5;252", "38;5;234"              // glamour text
		darkChip, lightChip   = "48;5;236", "48;5;254"              // inline code
	)
	for _, c := range []string{darkSel, darkInbox, darkBody, darkChip} {
		if !strings.Contains(dark, c) {
			t.Errorf("dark view lacks %s", c)
		}
		if strings.Contains(light, c) {
			t.Errorf("light view still has dark color %s", c)
		}
	}
	for _, c := range []string{lightSel, lightInbox, lightBody, lightChip} {
		if !strings.Contains(light, c) {
			t.Errorf("light view lacks %s", c)
		}
	}
	if got := m.View().Content; got != dark {
		t.Error("switching back to dark did not restore the dark view")
	}
}

// Glamour registers its own code block colors once per process, so a body
// rendered dark first must not leave its colors in a later light one.
func TestLightCodeBlockIgnoresEarlierDarkRender(t *testing.T) {
	const md = "```go\nfunc main() { return }\n```\n"
	render := func(isDark bool) string {
		r, err := newBodyRenderer(60, isDark)
		if err != nil {
			t.Fatal(err)
		}
		out, err := r.Render(md)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	render(true)
	// chroma's github theme draws keywords in black.
	if light := render(false); !strings.Contains(light, "38;5;16mfunc") {
		t.Errorf("light code block is not in the light theme: %q", light)
	}
}

// The background is asked for again and again, not only at startup, and
// the asking stops with the program.
func TestBackgroundTickerKeepsAsking(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	asked := make(chan tea.Msg)
	stopped := make(chan struct{})
	go func() {
		runBackgroundTicker(ctx, time.Millisecond, func(m tea.Msg) { asked <- m })
		close(stopped)
	}()
	for range 2 {
		if got := <-asked; got != tea.RequestBackgroundColor() {
			t.Fatalf("sent %T, want a background color request", got)
		}
	}
	cancel()
	for {
		select {
		case <-asked:
		case <-stopped:
			return
		}
	}
}
