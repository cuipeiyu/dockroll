package agent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// shortTempDir returns a directory under /tmp: unix socket paths are limited
// to ~104 bytes, which t.TempDir() on macOS exceeds.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "dw-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestRelayEchoesThroughControlSocket(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "control.sock")
	ln, err := ListenControlSocket(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 32)
		n, _ := conn.Read(buf)
		_, _ = conn.Write(buf[:n])
	}()

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	go func() {
		if err := Relay(context.Background(), sock, stdinR, stdoutW); err != nil {
			_ = stdoutW.CloseWithError(err)
			return
		}
		_ = stdoutW.Close()
	}()
	if _, err := stdinW.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(stdoutR, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "ping" {
		t.Fatalf("echo = %q", buf)
	}
	_ = stdinW.Close()
}

func TestRelayConnectionRefused(t *testing.T) {
	if err := Relay(context.Background(), filepath.Join(shortTempDir(t), "missing.sock"), nil, io.Discard); err == nil {
		t.Fatal("expected error for missing socket")
	}
}

func TestListenControlSocketPermissionsAndErrors(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "control.sock")
	ln, err := ListenControlSocket(sock)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(sock)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o660 {
		t.Fatalf("socket mode = %v, want 0660", fi.Mode().Perm())
	}
	_ = ln.Close()
	// A leftover socket file is replaced on the next listen.
	ln2, err := ListenControlSocket(sock)
	if err != nil {
		t.Fatalf("re-listen on stale socket: %v", err)
	}
	_ = ln2.Close()

	// A regular file with the same name must not be removed.
	file := filepath.Join(dir, "plain")
	if err := os.WriteFile(file, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ListenControlSocket(file); err == nil {
		t.Fatal("expected error for non-socket path")
	}
	got, _ := os.ReadFile(file)
	if string(got) != "keep" {
		t.Fatal("non-socket file was modified")
	}
}
