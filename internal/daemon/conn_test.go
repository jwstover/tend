package daemon

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jwstover/tend/internal/wire"
)

func TestAnAnswerTooLargeToSendIsAnError(t *testing.T) {
	c := &conn{wake: make(chan struct{}, 1)}
	big, err := json.Marshal(strings.Repeat("x", wire.MaxBody))
	if err != nil {
		t.Fatal(err)
	}
	if !c.respond(wire.Message{ID: json.RawMessage("7"), Result: big}, nil) || len(c.responses) != 1 {
		t.Fatalf("queued %d responses, want one", len(c.responses))
	}
	var m wire.Message
	if err := json.Unmarshal(c.responses[0].body, &m); err != nil {
		t.Fatal(err)
	}
	if string(m.ID) != "7" || m.Error == nil || m.Result != nil {
		t.Errorf("answer = id %s, error %v, want an error for 7", m.ID, m.Error)
	}
}
