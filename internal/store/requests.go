package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jwstover/tend/internal/request"
	"github.com/jwstover/tend/internal/store/gen"
)

// ---- api requests --------------------------------------------------------

// Request loads a saved request; ok is false when there is none.
func (s *Store) Request(ctx context.Context, deviceID, id string) (request.Record, bool, error) {
	row, err := s.q.GetRequest(ctx, gen.GetRequestParams{DeviceID: deviceID, RequestID: id})
	if errors.Is(err, sql.ErrNoRows) {
		return request.Record{}, false, nil
	}
	if err != nil {
		return request.Record{}, false, fmt.Errorf("loading request %s: %w", id, err)
	}
	return requestToDomain(row), true, nil
}

// SaveRequest saves a request in the state it is given, finished or not. It
// fails with request.ErrExists when the id is taken.
func (s *Store) SaveRequest(ctx context.Context, r request.Record) error {
	return insertRequest(ctx, s.q, r)
}

// WriteRequest saves r and carries out do, which only writes the database,
// in one transaction: either the writes, the request and its result are all
// committed or none is. do is given a Store bound to the transaction, and
// what it returns becomes the result of the Done request. An error from do
// rolls everything back and is returned as it is.
//
// do must write through the Store it is given: the outer one would wait for
// this transaction's lock. It must also return the errors it gets, as a
// failed write inside it is not undone on its own.
func (s *Store) WriteRequest(ctx context.Context, r request.Record,
	do func(ctx context.Context, tx request.Tx) ([]byte, error),
) error {
	return s.inTx(ctx, func(q *gen.Queries) error {
		// The insert comes first: it takes the write lock up front, so
		// do's reads cannot be overtaken by another process's write.
		r.State, r.Result = request.Pending, nil
		if err := insertRequest(ctx, q, r); err != nil {
			return err
		}
		result, err := do(ctx, &Store{q: q, dsn: s.dsn})
		if err != nil {
			return err
		}
		r.State, r.Result = request.Done, result
		return finishRequest(ctx, q, r)
	})
}

// FinishRequest records how a pending request ended: r's State and Result.
func (s *Store) FinishRequest(ctx context.Context, r request.Record) error {
	return finishRequest(ctx, s.q, r)
}

// UnfinishedRequests lists the pending requests, oldest first.
func (s *Store) UnfinishedRequests(ctx context.Context) ([]request.Record, error) {
	rows, err := s.q.ListUnfinishedRequests(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing unfinished requests: %w", err)
	}
	out := make([]request.Record, 0, len(rows))
	for _, row := range rows {
		out = append(out, requestToDomain(row))
	}
	return out, nil
}

// PruneRequests deletes the requests that finished before before, and
// reports how many.
func (s *Store) PruneRequests(ctx context.Context, before time.Time) (int64, error) {
	n, err := s.q.PruneRequests(ctx, sql.NullString{String: before.UTC().Format(sqliteTimeLayout), Valid: true})
	if err != nil {
		return 0, fmt.Errorf("pruning requests: %w", err)
	}
	return n, nil
}

func insertRequest(ctx context.Context, q *gen.Queries, r request.Record) error {
	n, err := q.InsertRequest(ctx, gen.InsertRequestParams{
		DeviceID: r.DeviceID, RequestID: r.ID, Method: r.Method, Params: string(r.Params),
		State: string(r.State), Result: string(r.Result),
	})
	if err != nil {
		return fmt.Errorf("saving request %s: %w", r.ID, err)
	}
	if n == 0 {
		return fmt.Errorf("saving request %s: %w", r.ID, request.ErrExists)
	}
	return nil
}

func finishRequest(ctx context.Context, q *gen.Queries, r request.Record) error {
	n, err := q.FinishRequest(ctx, gen.FinishRequestParams{
		State: string(r.State), Result: string(r.Result), DeviceID: r.DeviceID, RequestID: r.ID,
	})
	if err != nil {
		return fmt.Errorf("finishing request %s: %w", r.ID, err)
	}
	if n == 0 {
		return fmt.Errorf("finishing request %s: it is not pending", r.ID)
	}
	return nil
}

func requestToDomain(r gen.ApiRequest) request.Record {
	return request.Record{
		DeviceID: r.DeviceID, ID: r.RequestID, Method: r.Method,
		Params: []byte(r.Params), State: request.State(r.State), Result: []byte(r.Result),
	}
}
