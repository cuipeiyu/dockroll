// Command dockroll is the CLI and local tool. It talks to the daemon
// (dockroll-agent) over HTTP locally, over the control socket, or through an
// SSH relay session when --host is given.
package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/cuipeiyu/dockroll/internal/cli"
)

var version = "dev"

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		cli.Usage(os.Stderr)
		os.Exit(2)
	}
	// Backward compatibility: `dockroll --config ...` (the old systemd unit)
	// and explicit `dockroll serve` start the agent binary as a child process.
	if strings.HasPrefix(args[0], "-") && args[0] != "-h" && args[0] != "--help" &&
		args[0] != "-help" && args[0] != "--version" && args[0] != "-version" {
		os.Exit(cli.RunAgent(append([]string{"serve"}, args...), os.Stdin, os.Stdout, os.Stderr))
	}
	if args[0] == "-version" {
		fmt.Println("dockroll", version)
		return
	}
	os.Exit(cli.Run(args, version, os.Stdin, os.Stdout, os.Stderr))
}
