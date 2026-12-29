// Package transcript is the saved form of an agent session's conversation
// (tend task #333): one file per session of api.TranscriptItem values, one
// JSON object per line, and the fold that turns those lines back into a
// conversation. A holder's log is deleted when its session ends, so these
// files are the only lasting record.
//
// The file only grows, as far as anyone reading it can tell: a later line
// with the same id replaces the earlier one. Its format follows the API's
// "only add" rule (testdata/released holds a sample of each release). It
// imports only internal/api; what the items are made from is
// internal/transcript/fromacp.
package transcript

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/jwstover/tend/internal/api"
)

const (
	dirSuffix  = ".transcripts"
	fileSuffix = ".jsonl"
)

// Dir is where the transcripts of the database at dbPath are kept.
func Dir(dbPath string) string {
	if abs, err := filepath.Abs(dbPath); err == nil {
		dbPath = abs
	}
	// The database's own directory, wherever it was reached from.
	if real, err := filepath.EvalSymlinks(dbPath); err == nil {
		dbPath = real
	}
	return dbPath + dirSuffix
}

// Path is the file of the transcript called name.
func Path(dbPath, name string) string {
	return filepath.Join(Dir(dbPath), name+fileSuffix)
}

// Encode is items as they are saved, one line each.
func Encode(items ...api.TranscriptItem) ([]byte, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	for _, item := range items {
		if err := enc.Encode(item); err != nil {
			return nil, fmt.Errorf("encoding transcript item %s: %w", item.ID, err)
		}
	}
	return out.Bytes(), nil
}

// Append writes items after the first size bytes of the file at path, which
// are what has been committed, and returns the new size once they are on
// disk. Anything past size is left by a write that was never committed, so
// no reader has seen it, and it is dropped. The file and its directory are
// open to the user alone.
func Append(path string, size int64, items []api.TranscriptItem) (int64, error) {
	data, err := Encode(items...)
	if err != nil {
		return size, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return size, fmt.Errorf("creating the transcript directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return size, fmt.Errorf("closing the transcript directory to others: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return size, fmt.Errorf("opening a transcript: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return size, err
	}
	switch {
	case info.Size() > size:
		if err := f.Truncate(size); err != nil {
			return size, fmt.Errorf("dropping an unfinished write: %w", err)
		}
	case info.Size() < size:
		// Committed lines were lost, by the machine or by hand. What is
		// left is kept, and a broken last line is ended.
		size = info.Size()
		if size > 0 {
			last := make([]byte, 1)
			if _, err := f.ReadAt(last, size-1); err != nil {
				return size, err
			}
			if last[0] != '\n' {
				data = append([]byte("\n"), data...)
			}
		}
	}
	if _, err := f.WriteAt(data, size); err != nil {
		return size, fmt.Errorf("writing a transcript: %w", err)
	}
	if err := f.Sync(); err != nil {
		return size, fmt.Errorf("writing a transcript: %w", err)
	}
	return size + int64(len(data)), nil
}

// Read is the items of a saved transcript, in the order of the file. A line
// that cannot be read is skipped.
func Read(r io.Reader) (*Conversation, error) {
	c := NewConversation()
	if _, err := io.Copy(c, r); err != nil {
		return nil, err
	}
	return c, nil
}

// Remove deletes the transcript called name, if there is one.
func Remove(dbPath, name string) error {
	err := os.Remove(Path(dbPath, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Names lists the transcripts there are.
func Names(dbPath string) ([]string, error) {
	entries, err := os.ReadDir(Dir(dbPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), fileSuffix); ok {
			out = append(out, name)
		}
	}
	return out, nil
}
