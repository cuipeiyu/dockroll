package cli

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"sync"
	"time"
)

// sshArgs builds the ssh command line for a remote daemon session. The remote
// command is the relay subcommand of dockroll-agent; with a forced command in
// authorized_keys the remote side runs the same relay regardless.
func sshArgs(host string) []string {
	return []string{"-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=15",
		"-o", "StrictHostKeyChecking=accept-new", host, "dockroll-agent", "relay"}
}

// sshDial is a variable so tests can replace the ssh process with an in-process
// pipe.
var sshDial = dialSSH

// dialSSH starts one ssh session and returns a net.Conn over its stdio. The
// bytes on that stream are plain HTTP: the remote relay pipes them into the
// daemon's control socket, so the standard http.Client can be used unchanged.
func dialSSH(ctx context.Context, host string, stderr io.Writer) (net.Conn, error) {
	if stderr == nil {
		stderr = io.Discard
	}
	cmd := exec.CommandContext(ctx, "ssh", sshArgs(host)...)
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start ssh %s: %w", host, err)
	}
	return &sshConn{cmd: cmd, stdin: stdin, stdout: stdout}, nil
}

func newSSHHTTPClient(host string, stderr io.Writer) *http.Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return sshDial(ctx, host, stderr)
		},
		DisableCompression: true,
		MaxIdleConns:       1,
		IdleConnTimeout:    30 * time.Second,
	}
	return &http.Client{Transport: tr, Timeout: 30 * time.Second}
}

// sshConn adapts an ssh child process's stdio into a net.Conn.
type sshConn struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	closeOnce sync.Once
}

func (c *sshConn) Read(p []byte) (int, error)  { return c.stdout.Read(p) }
func (c *sshConn) Write(p []byte) (int, error) { return c.stdin.Write(p) }

func (c *sshConn) Close() error {
	c.closeOnce.Do(func() {
		_ = c.stdin.Close()
		_ = c.stdout.Close()
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		_ = c.cmd.Wait()
	})
	return nil
}

func (c *sshConn) LocalAddr() net.Addr                { return sshAddr{} }
func (c *sshConn) RemoteAddr() net.Addr               { return sshAddr{} }
func (c *sshConn) SetDeadline(t time.Time) error      { return nil }
func (c *sshConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *sshConn) SetWriteDeadline(t time.Time) error { return nil }

type sshAddr struct{}

func (sshAddr) Network() string { return "ssh" }
func (sshAddr) String() string  { return "ssh" }
