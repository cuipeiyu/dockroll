package cli

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// findAgentBinary locates the server-side binary. The CLI only dispatches to
// it (the same way `docker compose` invokes the compose plugin); it contains
// no daemon logic itself.
func findAgentBinary() (string, error) {
	if v := strings.TrimSpace(os.Getenv("DOCKROLL_AGENT")); v != "" {
		return v, nil
	}
	if p, err := exec.LookPath("dockroll-agent"); err == nil {
		return p, nil
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "dockroll-agent"))
	}
	candidates = append(candidates, "/usr/local/bin/dockroll-agent")
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("dockroll-agent not found in PATH or next to dockroll; install it (install.sh installs both) or set DOCKROLL_AGENT")
}

// RunAgent executes the dockroll-agent binary with the given arguments and
// inherited stdio, returning its exit code.
func RunAgent(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	bin, err := findAgentBinary()
	if err != nil {
		fmt.Fprintf(stderr, "dockroll: %v\n", err)
		return 1
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return ee.ExitCode()
		}
		fmt.Fprintf(stderr, "dockroll: run %s: %v\n", bin, err)
		return 1
	}
	return 0
}
