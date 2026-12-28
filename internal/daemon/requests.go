package daemon

// Every method that changes something goes through here (tend tasks #322
// section 8, #328). The request is saved before the daemon acts and its
// result once known, so a repeat gets the first result and a daemon that
// dies partway never makes something happen twice.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/jwstover/tend/internal/api"
	"github.com/jwstover/tend/internal/request"
	"github.com/jwstover/tend/internal/wire"
)

// Requests is where requests are saved. *store.Store is the one used.
type Requests interface {
	Request(ctx context.Context, deviceID, id string) (request.Record, bool, error)
	SaveRequest(ctx context.Context, r request.Record) error
	WriteRequest(ctx context.Context, r request.Record, do func(context.Context, request.Tx) ([]byte, error)) error
	FinishRequest(ctx context.Context, r request.Record) error
	UnfinishedRequests(ctx context.Context) ([]request.Record, error)
	PruneRequests(ctx context.Context, before time.Time) (int64, error)
}

// Action carries out one method that changes something. It is one of two
// kinds: set Write, or set Do and Check.
//
// An error that is a *wire.Error is a refusal: it is saved, and a repeat
// gets it again.
type Action struct {
	// Write is a change to the database alone. It runs in the transaction
	// that saves the request and its result, so it happens exactly once
	// with nothing to check. It writes through tx, which it asserts to an
	// interface of the store methods it needs, and does nothing else: any
	// error, refusal or not, undoes its writes.
	Write func(ctx context.Context, tx request.Tx, req Request) (any, error)

	// Do is a change outside the database. It is called after the request
	// is saved. A *wire.Error from it means it did not happen; after any
	// other error Check is asked. ctx ends when the daemon stops, and the
	// request is then left for the next daemon to check.
	Do func(ctx context.Context, req Request) (any, error)
	// Check says whether Do happened, for a request that was not finished.
	// The result is the one Do would have returned, when it Happened. It
	// must answer DidNotHappen only when the change neither happened nor
	// still can, as Do is then called again. An error is CannotTell.
	Check func(ctx context.Context, req Request) (Outcome, any, error)
	// Hint tells a person how to find out, when nothing else can. It ends
	// the outcome_unknown message.
	Hint string
}

// Outcome is Check's answer.
type Outcome int

// The outcomes. The zero value is the safe one.
const (
	CannotTell Outcome = iota
	Happened
	DidNotHappen
)

// Request is one change as an Action sees it, the first time and after a
// restart.
type Request struct {
	ID     api.RequestID
	Method string
	// Params is the method's parameters, request_id included.
	Params   json.RawMessage
	Caller   api.Caller
	DeviceID api.DeviceID
}

const (
	maxRequestID  = 200
	pruneInterval = time.Hour
	defaultHint   = "Check whether it did, and only if it did not, do it again."
)

// daemonControl is daemon.stop and daemon.restart. Saving one is all there
// is to write: the daemon that saved it stops, and a daemon that is asked
// again finds it saved and stays.
var daemonControl = Action{Write: func(context.Context, request.Tx, Request) (any, error) {
	return api.Empty{}, nil
}}

func isDaemonControl(method string) bool {
	return method == api.MethodDaemonStop || method == api.MethodDaemonRestart
}

// changingMethods are the API's methods whose parameters carry a request_id.
func changingMethods() map[string]bool {
	out := map[string]bool{}
	for _, m := range api.Methods() {
		for i := range m.Params.NumField() {
			name, _, _ := strings.Cut(m.Params.Field(i).Tag.Get("json"), ",")
			if name == "request_id" && m.Params.Field(i).Type == reflect.TypeFor[api.RequestID]() {
				out[m.Name] = true
			}
		}
	}
	return out
}

// checkActions refuses a wiring mistake that would let a change go unsaved.
func checkActions(actions map[string]Action, handlers map[string]Handler) error {
	for method, a := range actions {
		write, outside := a.Write != nil, a.Do != nil && a.Check != nil
		if write == outside || (write && (a.Do != nil || a.Check != nil)) {
			return fmt.Errorf("action %s needs Write, or Do and Check", method)
		}
		if handlers[method] != nil || isDaemonControl(method) {
			return fmt.Errorf("action %s is answered elsewhere", method)
		}
	}
	for method := range changingMethods() {
		if handlers[method] != nil {
			return fmt.Errorf("%s changes something, so it needs an Action, not a Handler", method)
		}
	}
	return nil
}

// requestParams reads the request_id and puts the parameters in one form,
// so that the same ones compare equal however they were encoded.
func requestParams(raw json.RawMessage) (id string, canonical []byte, err error) {
	bad := func(message string) error {
		return &wire.Error{Code: wire.CodeInvalidParams, Message: "bad parameters: " + message}
	}
	fields := map[string]any{}
	if len(raw) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.UseNumber() // a large number must not be rounded
		if err := dec.Decode(&fields); err != nil {
			return "", nil, bad(err.Error())
		}
	}
	if v, ok := fields["request_id"]; ok {
		if id, ok = v.(string); !ok {
			return "", nil, bad("request_id must be a string")
		}
	}
	canonical, err = json.Marshal(fields)
	if err != nil {
		return "", nil, bad(err.Error())
	}
	return id, canonical, nil
}

// change answers a method that changes something. fresh reports that this
// call is the one that carried it out, rather than a repeat.
func (s *server) change(c *conn, method string, raw json.RawMessage) (result any, fresh bool, err error) {
	id, canonical, err := requestParams(raw)
	if err != nil {
		return nil, false, err
	}
	if id == "" {
		return nil, false, wire.Errorf(api.ErrInvalid, "%s changes something, so it needs a request_id", method)
	}
	if len(id) > maxRequestID {
		return nil, false, wire.Errorf(api.ErrInvalid, "request_id is longer than %d bytes", maxRequestID)
	}
	action, ok := s.actions[method]
	if !ok {
		return nil, false, wire.Errorf(api.ErrUnsupported, "this daemon does not do %s yet", method)
	}
	// Changes wait until those a dead daemon left are settled, so that they
	// happen in the order asked. Stopping must not wait for that.
	if !isDaemonControl(method) {
		select {
		case <-s.recovered:
		case <-c.ctx.Done():
			return nil, false, errStopping()
		}
	}
	// TODO(owner): a paired device's connections carry its id (tend task #341).
	rec := request.Record{ID: id, Method: method, Params: canonical}

	release, err := s.claim(c.ctx, rec)
	if err != nil {
		return nil, false, err
	}
	defer release()
	// Once started, a change is not abandoned because its client left.
	ctx := context.WithoutCancel(s.ctx)
	old, found, err := s.requests.Request(ctx, rec.DeviceID, rec.ID)
	if err != nil {
		return nil, false, err
	}
	if found {
		if old.Method != rec.Method || string(old.Params) != string(rec.Params) {
			return nil, false, wire.Errorf(api.ErrInvalid,
				"request_id %s was already used for another request", id)
		}
		if old.State == request.Pending {
			if old, err = s.settle(old); err != nil {
				return nil, false, err
			}
		}
		result, err = answer(old)
		return result, false, err
	}
	if action.Write != nil {
		rec, err = s.write(ctx, rec, action, c.caller)
	} else {
		rec.State = request.Pending
		if err = s.requests.SaveRequest(ctx, rec); err == nil {
			rec, err = s.carryOut(rec, action)
		}
	}
	if err != nil {
		return nil, false, err
	}
	s.signalChanged()
	result, err = answer(rec)
	return result, true, err
}

// claim waits until no other call is working on rec's id, and takes it.
// This is the only daemon for the database, so memory is enough.
func (s *server) claim(ctx context.Context, rec request.Record) (release func(), err error) {
	key := rec.DeviceID + "\x00" + rec.ID
	for {
		s.claimMu.Lock()
		held, busy := s.claims[key]
		if !busy {
			done := make(chan struct{})
			s.claims[key] = done
			s.claimMu.Unlock()
			return func() {
				s.claimMu.Lock()
				delete(s.claims, key)
				s.claimMu.Unlock()
				close(done)
			}, nil
		}
		s.claimMu.Unlock()
		select {
		case <-held:
		case <-ctx.Done():
			return nil, errStopping()
		}
	}
}

// write carries out a database action. A failure that is not a refusal
// leaves nothing behind, so the same request can be sent again.
func (s *server) write(ctx context.Context, rec request.Record, a Action, caller api.Caller) (request.Record, error) {
	var result []byte
	err := s.requests.WriteRequest(ctx, rec, func(ctx context.Context, tx request.Tx) ([]byte, error) {
		v, err := a.Write(ctx, tx, requestOf(rec, caller))
		if err != nil {
			return nil, err
		}
		result, err = json.Marshal(v)
		return result, err
	})
	if err == nil {
		rec.State, rec.Result = request.Done, result
		return rec, nil
	}
	var refusal *wire.Error
	if !errors.As(err, &refusal) {
		return rec, err
	}
	rec.State = request.Refused
	if rec.Result, err = json.Marshal(refusal); err != nil {
		return rec, err
	}
	return rec, s.requests.SaveRequest(ctx, rec)
}

// carryOut does a saved, pending outside action and records how it went.
func (s *server) carryOut(rec request.Record, a Action) (request.Record, error) {
	req := requestOf(rec, callerOf(rec))
	v, err := a.Do(s.ctx, req)
	if err == nil {
		return s.finish(rec, request.Done, v)
	}
	var refusal *wire.Error
	if errors.As(err, &refusal) {
		return s.finish(rec, request.Refused, refusal)
	}
	if s.ctx.Err() != nil {
		return rec, errStopping()
	}
	s.log.Error("carrying out a request", "method", rec.Method, "request_id", rec.ID, "err", err)
	happened, v, checkErr := a.Check(s.ctx, req)
	switch {
	case s.ctx.Err() != nil:
		return rec, errStopping()
	case checkErr == nil && happened == Happened:
		return s.finish(rec, request.Done, v)
	case checkErr == nil && happened == DidNotHappen:
		return s.finish(rec, request.Refused, &wire.Error{Code: wire.CodeInternal, Message: err.Error()})
	}
	return s.unknown(rec, a, checkErr)
}

// settle finishes a request that was saved and never finished: it records
// what happened, does it now if it clearly did not, and otherwise gives up
// on it for good. The caller has claimed it.
func (s *server) settle(rec request.Record) (request.Record, error) {
	a := s.actions[rec.Method]
	if a.Check == nil {
		// A database action is never left pending, so this is a method
		// this daemon does not know, or knows as another kind.
		return s.unknown(rec, a, nil)
	}
	happened, v, err := a.Check(s.ctx, requestOf(rec, callerOf(rec)))
	switch {
	case s.ctx.Err() != nil:
		return rec, errStopping()
	case err == nil && happened == Happened:
		return s.finish(rec, request.Done, v)
	case err == nil && happened == DidNotHappen:
		s.log.Info("carrying out a request left unfinished", "method", rec.Method, "request_id", rec.ID)
		return s.carryOut(rec, a)
	}
	return s.unknown(rec, a, err)
}

func (s *server) unknown(rec request.Record, a Action, why error) (request.Record, error) {
	hint := a.Hint
	if hint == "" {
		hint = defaultHint
	}
	s.log.Warn("cannot tell whether a request happened", "method", rec.Method, "request_id", rec.ID, "err", why)
	return s.finish(rec, request.Unknown, wire.Errorf(api.ErrOutcomeUnknown,
		"tend cannot tell whether %s happened: the daemon stopped or failed partway through it. "+
			"It will not try again. %s", rec.Method, hint))
}

// finish records how a pending request ended, stopping daemon or not.
func (s *server) finish(rec request.Record, state request.State, v any) (request.Record, error) {
	result, err := json.Marshal(v)
	if err != nil {
		return rec, fmt.Errorf("encoding the result of %s: %w", rec.Method, err)
	}
	done := rec
	done.State, done.Result = state, result
	if err := s.requests.FinishRequest(context.WithoutCancel(s.ctx), done); err != nil {
		return rec, err
	}
	return done, nil
}

// answer is what a finished request is answered with, first time and every
// time after.
func answer(rec request.Record) (any, error) {
	if rec.State == request.Done {
		return json.RawMessage(rec.Result), nil
	}
	var refusal wire.Error
	if err := json.Unmarshal(rec.Result, &refusal); err != nil {
		return nil, fmt.Errorf("reading the saved error of request %s: %w", rec.ID, err)
	}
	return nil, &refusal
}

func requestOf(rec request.Record, caller api.Caller) Request {
	return Request{
		ID: api.RequestID(rec.ID), Method: rec.Method, Params: rec.Params,
		Caller: caller, DeviceID: api.DeviceID(rec.DeviceID),
	}
}

func callerOf(rec request.Record) api.Caller {
	if rec.DeviceID != "" {
		return api.CallerDevice
	}
	return api.CallerLocal
}

func errStopping() error {
	return &wire.Error{Code: wire.CodeInternal, Message: "the tend daemon is stopping; send the request again"}
}

// recoverRequests settles, oldest first, what an earlier daemon left
// unfinished. One that fails here stays pending, and is settled when it is
// sent again or the daemon next starts.
func (s *server) recoverRequests() {
	defer close(s.recovered)
	left, err := s.requests.UnfinishedRequests(s.ctx)
	if err != nil {
		s.log.Error("looking for unfinished requests", "err", err)
		return
	}
	for _, rec := range left {
		release, err := s.claim(s.ctx, rec)
		if err != nil {
			return
		}
		if _, err := s.settle(rec); err != nil && s.ctx.Err() == nil {
			s.log.Error("settling a request", "method", rec.Method, "request_id", rec.ID, "err", err)
		}
		release()
		if s.ctx.Err() != nil {
			return
		}
	}
}

// prune deletes old finished requests, now and every hour.
func (s *server) prune() {
	tick := time.NewTicker(pruneInterval)
	defer tick.Stop()
	for {
		n, err := s.requests.PruneRequests(s.ctx, time.Now().Add(-request.Retention))
		switch {
		case err != nil && s.ctx.Err() == nil:
			s.log.Error("deleting old requests", "err", err)
		case n > 0:
			s.log.Info("deleted old requests", "count", n)
		}
		select {
		case <-s.ctx.Done():
			return
		case <-tick.C:
		}
	}
}
