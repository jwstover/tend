package wire

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
)

// Dial connects to the daemon at whichever of its two socket paths answers.
// The directory must be this user's alone and the process at the other end
// this user's. NoDaemon reports whether the error means nothing serves the
// database.
func Dial(p Paths) (*net.UnixConn, error) {
	nc, err := dialSocket(p.Socket)
	if err == nil || !NoDaemon(err) {
		return nc, err
	}
	// Whatever is wrong at the other path, such as a directory in /tmp that
	// someone else made, only means there is no daemon of ours there.
	if other, oerr := dialSocket(p.OtherSocket); oerr == nil {
		return other, nil
	}
	return nil, err
}

// NoDaemon reports whether a Dial error means there is no socket, or a dead
// daemon's.
func NoDaemon(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)
}

func dialSocket(socket string) (*net.UnixConn, error) {
	// In /tmp the directory could be another user's, with their daemon in
	// it. Lstat first: EnsureDir would create a missing one.
	dir := filepath.Dir(socket)
	if _, err := os.Lstat(dir); err != nil {
		return nil, err
	}
	if err := EnsureDir(dir); err != nil {
		return nil, err
	}
	nc, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if uid, err := PeerUID(nc); err != nil || uid != os.Getuid() {
		nc.Close()
		return nil, fmt.Errorf("%s is served by another user (uid %d): %w", socket, uid, err)
	}
	return nc, nil
}
