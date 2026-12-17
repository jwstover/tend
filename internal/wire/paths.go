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
	// OtherSocket is the socket's other possible place. A daemon started
	// before the user logged in listens there.
	OtherSocket string
	Lock        string // beside the database
	Log         string // beside the database
}

// RunUserDir holds the per-user runtime directories. It is a variable for
// tests.
var RunUserDir = "/run/user"

// PathsFor derives a database's daemon paths. The lock and log follow from
// the database path alone, so there is one daemon whatever else differs
// between processes. The socket directory depends on whether
// /run/user/<uid> exists, which changes at login and logout, so both places
// it can be are returned.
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
	dir, other := filepath.Join("/tmp", "tend-"+uid), filepath.Join(RunUserDir, uid, "tend")
	if isDir(filepath.Dir(other)) {
		dir, other = other, dir
	}
	sum := sha256.Sum256([]byte(abs))
	name := hex.EncodeToString(sum[:8]) + ".sock"
	return Paths{
		DB: abs, Dir: dir,
		Socket: filepath.Join(dir, name), OtherSocket: filepath.Join(other, name),
		Lock: abs + ".daemon.lock", Log: abs + ".daemon.log",
	}, nil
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
