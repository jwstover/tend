package daemon

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"sync"
)

// Source is where a stream's bytes come from. Read gives the next of them
// without waiting: none, and not done, means there are none yet, and it is
// asked again shortly. done means there will be no more. An error drops the
// connection. Read is called by one goroutine; Close may be called while it
// runs, and more than once.
type Source interface {
	Read(p []byte) (n int, done bool, err error)
	Close() error
}

// fileSource follows a file.
type fileSource struct {
	path   string
	done   func() bool
	offset int64 // Read's alone

	mu     sync.Mutex
	file   *os.File
	closed bool
}

func (s *fileSource) Read(p []byte) (int, bool, error) {
	// Asked before reading: a file that was complete then has been read to
	// its end if the read finds nothing.
	done := s.done == nil || s.done()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return 0, true, nil
	}
	if s.file == nil {
		file, err := os.Open(s.path)
		if errors.Is(err, fs.ErrNotExist) { // not written yet
			return 0, done, nil
		}
		if err != nil {
			return 0, false, err
		}
		s.file = file
	}
	n, err := s.file.ReadAt(p, s.offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, false, err
	}
	s.offset += int64(n)
	return n, n == 0 && done, nil
}

func (s *fileSource) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}
