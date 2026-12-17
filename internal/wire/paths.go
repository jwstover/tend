package wire

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// Paths are where the daemon of one database lives.
type Paths struct {
	DB     string // the database, absolute with symlinks resolved
	Dir    string // the directory holding the socket, open to the user only
	Socket string
	Lock   string
	Log    string // beside the database
}

// PathsFor derives a database's daemon paths from the database path alone.
//
// The socket directory deliberately ignores $XDG_RUNTIME_DIR and $TMPDIR: a
// shell, cron and launchd can each see different values, and two processes
// that disagree would start two daemons for one database. It is short, too,
// as a socket path is limited to about 100 bytes.
func PathsFor(dbPath string) (Paths, error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return Paths{}, fmt.Errorf("resolving %s: %w", dbPath, err)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	} else if dir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		abs = filepath.Join(dir, filepath.Base(abs))
	}
	uid := strconv.Itoa(os.Getuid())
	dir := filepath.Join("/tmp", "tend-"+uid)
	if runtime := filepath.Join("/run/user", uid); isDir(runtime) {
		dir = filepath.Join(runtime, "tend")
	}
	sum := sha256.Sum256([]byte(abs))
	name := filepath.Join(dir, hex.EncodeToString(sum[:8]))
	return Paths{DB: abs, Dir: dir, Socket: name + ".sock", Lock: name + ".lock", Log: abs + ".daemon.log"}, nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// EnsureDir creates the socket directory, or checks that the one there is
// this user's alone: in /tmp anyone could have made it first.
func EnsureDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("checking %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s belongs to another user", dir)
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("closing %s to other users: %w", dir, err)
		}
	}
	return nil
}
