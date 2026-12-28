package wire

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFrames(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteFrame(&buf, 1, StreamBody(7, []byte("hi"))); err != nil {
		t.Fatal(err)
	}
	if want := []byte{0, 0, 0, 6, 1, 0, 0, 0, 7, 'h', 'i'}; !bytes.Equal(buf.Bytes(), want) {
		t.Fatalf("frame = %v", buf.Bytes())
	}
	typ, body, err := ReadFrame(&buf)
	if err != nil || typ != 1 {
		t.Fatal(typ, err)
	}
	if id, data, err := ParseStreamBody(body); err != nil || id != 7 || string(data) != "hi" {
		t.Fatal(id, data, err)
	}
	huge := binary.BigEndian.AppendUint32(nil, MaxBody+1)
	if _, _, err := ReadFrame(bytes.NewReader(append(huge, 0))); !errors.Is(err, ErrFrameTooLarge) {
		t.Errorf("err = %v", err)
	}
}

func TestPathsFollowTheDatabaseAlone(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	a, err := PathsFor(filepath.Join(dir, "tend.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	b, err := PathsFor(filepath.Join(link, "tend.db"))
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Errorf("%+v != %+v", a, b)
	}
	other, err := PathsFor(filepath.Join(dir, "other.db"))
	if err != nil {
		t.Fatal(err)
	}
	if other.Socket == a.Socket || len(a.Socket) > 100 {
		t.Errorf("sockets %s and %s", a.Socket, other.Socket)
	}
}
