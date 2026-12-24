// Package agent contains the SSH relay used by dockroll-agent: a stateless
// byte pipe between the SSH session's stdio and the daemon's control socket.
package agent

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
)

// Relay copies bytes between stdin/stdout and the daemon's unix control
// socket. It carries the same HTTP API the local CLI uses; there is no shell,
// no argument parsing and no business logic here.
func Relay(ctx context.Context, socketPath string, stdin io.Reader, stdout io.Writer) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return fmt.Errorf("connect control socket %s: %w", socketPath, err)
	}
	defer conn.Close()

	go func() {
		_, _ = io.Copy(conn, stdin)
		if uc, ok := conn.(*net.UnixConn); ok {
			_ = uc.CloseWrite()
		}
	}()
	_, _ = io.Copy(stdout, conn)
	return nil
}

// ListenControlSocket creates the unix control socket the daemon serves the
// API on. A stale socket file is replaced, but anything that is not a socket
// is left alone. Permissions are 0660 owned by root:dockroll when that group
// exists, so the SSH relay account can connect.
func ListenControlSocket(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(path, 0o660)
	if grp, gerr := user.LookupGroup("dockroll"); gerr == nil {
		if gid, cerr := strconv.Atoi(grp.Gid); cerr == nil {
			_ = os.Chown(path, 0, gid)
		}
	}
	return ln, nil
}
