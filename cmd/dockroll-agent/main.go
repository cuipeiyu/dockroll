// Command dockroll-agent is the server side of dockroll: the daemon that
// drives docker/docker-compose and nginx, owns the SQLite state, and serves
// the HTTP API on loopback plus a unix control socket.
//
// Subcommands:
//
//	dockroll-agent serve [flags]   run the daemon (default when flags are given)
//	dockroll-agent relay [flags]   bridge stdin/stdout to the control socket (SSH forced command)
//	dockroll-agent version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/cuipeiyu/dockroll/internal/agent"
	"github.com/cuipeiyu/dockroll/internal/config"
	"github.com/cuipeiyu/dockroll/internal/deployer"
	"github.com/cuipeiyu/dockroll/internal/docker"
	"github.com/cuipeiyu/dockroll/internal/nginx"
	"github.com/cuipeiyu/dockroll/internal/server"
	"github.com/cuipeiyu/dockroll/internal/sites"
	"github.com/cuipeiyu/dockroll/internal/store"
	"github.com/cuipeiyu/dockroll/internal/upgrader"
)

var version = "dev"

func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "serve":
			runServe(args[1:])
			return
		case "relay":
			runRelay(args[1:])
			return
		case "version", "--version", "-version":
			fmt.Println("dockroll-agent", version)
			return
		case "help", "-h", "--help", "-help":
			usage(os.Stdout)
			return
		default:
			if !strings.HasPrefix(args[0], "-") {
				fmt.Fprintf(os.Stderr, "dockroll-agent: unknown command %q\n\n", args[0])
				usage(os.Stderr)
				os.Exit(2)
			}
		}
	}
	runServe(args)
}

func usage(w *os.File) {
	fmt.Fprintln(w, `Usage:
  dockroll-agent [serve] [flags]   run the daemon
  dockroll-agent relay [--socket <path>]
                                   pipe stdin/stdout to the control socket (SSH forced command)
  dockroll-agent version           print the version

Serve flags:
  --config <path>      config file (default /etc/dockroll/config.yaml)
  --listen <addr>      HTTP listen address override
  --db <path>          SQLite db path override
  --docker-host <url>  docker daemon host override
  --version            print version and exit`)
}

// runServe starts the daemon.
func runServe(args []string) {
	// Upgrades replace the binaries in place and keep no previous copy; clear
	// a leftover restart marker if one exists.
	upgrader.RemoveStalePrev(upgrader.DefaultBinaryPath)

	fs := flag.NewFlagSet("dockroll-agent", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: dockroll-agent [serve] [flags]")
		fmt.Fprintln(fs.Output())
		fmt.Fprintln(fs.Output(), "Flags:")
		fs.PrintDefaults()
	}
	configPath := fs.String("config", config.DefaultConfigPath, "config file path (optional; missing default file is ignored)")
	listen := fs.String("listen", "", "HTTP listen address override")
	dbPath := fs.String("db", "", "SQLite db path override")
	dockerHost := fs.String("docker-host", "", "docker daemon host override")
	showVersion := fs.Bool("version", false, "print version and exit")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		os.Exit(2)
	}
	if *showVersion {
		fmt.Println("dockroll", version)
		return
	}
	if fs.NArg() > 0 {
		fatalf("unexpected argument %q (run \"dockroll-agent help\" for usage)", fs.Arg(0))
	}
	configSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			configSet = true
		}
	})
	if configSet {
		if _, err := os.Stat(*configPath); err != nil {
			fatalf("config file %s: %v", *configPath, err)
		}
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.Load(*configPath, config.Overrides{
		Listen:     *listen,
		DBPath:     *dbPath,
		DockerHost: *dockerHost,
	})
	if err != nil {
		fatalf("load config: %v", err)
	}
	if err := cfg.ValidateServer(); err != nil {
		fatalf("%v", err)
	}
	if !cfg.ListenIsLoopback() {
		logger.Warn("listening on a non-loopback address over plain HTTP; terminate TLS in front of it or use an SSH tunnel",
			"listen", cfg.Listen)
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		fatalf("open store: %v", err)
	}
	defer st.Close()

	dk, err := docker.New(cfg.DockerHost)
	if err != nil {
		fatalf("docker: %v", err)
	}

	// Docker may still be starting when systemd launches us: retry briefly.
	ctx := context.Background()
	{
		deadline := time.Now().Add(15 * time.Second)
		for {
			pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			perr := dk.Ping(pctx)
			cancel()
			if perr == nil {
				break
			}
			if time.Now().After(deadline) {
				fatalf("cannot reach docker at %s: %v", cfg.DockerHost, perr)
			}
			time.Sleep(time.Second)
		}
	}

	if err := deployer.CheckCompose(ctx); err != nil {
		fatalf("%v", err)
	}

	if strings.EqualFold(strings.TrimSpace(cfg.Nginx.Mode), "managed") {
		mnc, merr := nginx.EnsureManaged(ctx, cfg.Nginx, filepath.Dir(cfg.DBPath), logger)
		if merr != nil {
			fatalf("managed nginx: %v", merr)
		}
		cfg.Nginx = mnc
		logger.Info("managed nginx ready",
			"container", cfg.Nginx.Container,
			"network", cfg.Nginx.Network,
			"image", cfg.Nginx.Image,
			"sites_dir", cfg.Nginx.SitesDir)
	}

	ng, err := nginx.New(ctx, cfg.Nginx, dk)
	if err != nil {
		fatalf("detect nginx: %v", err)
	}
	logger.Info("nginx detected",
		"mode", ng.Mode(),
		"address_plan", string(ng.Kind()),
		"network", ng.Network(),
		"upstream_dir", ng.UpstreamDir(),
	)
	if ok, ierr := ng.HasUpstreamInclude(ctx); ierr == nil && !ok {
		logger.Warn("nginx config does not include the upstream directory; add it inside http {}",
			"expected", fmt.Sprintf("include %s/*.conf;", ng.UpstreamDir()))
	}

	dep, err := deployer.New(cfg, st, dk, ng, logger, version)
	if err != nil {
		fatalf("init deployer: %v", err)
	}
	dep.Reconcile(ctx)

	siteMgr := sites.New(cfg.Nginx.SitesDir, cfg.Nginx.SecretsDir, ng, logger)
	handler := server.New(cfg, st, dep, siteMgr, logger, version)
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	tcpLn, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		fatalf("listen %s: %v", cfg.Listen, err)
	}
	errCh := make(chan error, 2)
	go func() {
		logger.Info("dockroll listening", "addr", cfg.Listen, "version", version, "db", cfg.DBPath)
		errCh <- srv.Serve(tcpLn)
	}()

	// The control socket is where local CLI and SSH relay sessions connect;
	// it is optional so the daemon still runs where /run is not writable.
	socketPath := strings.TrimSpace(cfg.ControlSocket)
	var controlLn net.Listener
	switch strings.ToLower(socketPath) {
	case "", "none", "off":
		socketPath = ""
	default:
		ln, serr := agent.ListenControlSocket(socketPath)
		if serr != nil {
			logger.Warn("control socket unavailable; SSH relay and local socket CLI disabled", "path", socketPath, "err", serr)
		} else {
			controlLn = ln
			logger.Info("control socket listening", "path", socketPath)
			go func() {
				if e := srv.Serve(ln); e != nil && !errors.Is(e, http.ErrServerClosed) {
					logger.Error("control socket server stopped", "err", e)
				}
			}()
		}
	}

	restartCh := make(chan struct{}, 1)
	go watchRestartMarker(ctx, dep, logger, func() {
		select {
		case restartCh <- struct{}{}:
		default:
		}
	})

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	shutdown := func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.Shutdown(sctx)
		cancel()
		if controlLn != nil {
			_ = controlLn.Close()
		}
		if socketPath != "" {
			_ = os.Remove(socketPath)
		}
	}
	select {
	case sig := <-sigCh:
		logger.Info("shutting down", "signal", sig.String())
		shutdown()
	case <-restartCh:
		logger.Info("shutting down to apply upgrade")
		shutdown()
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			shutdown()
			fatalf("http server: %v", err)
		}
	}
}

// runRelay bridges stdin/stdout to the daemon's control socket. It is what the
// SSH authorized_keys forced command runs; it accepts only the socket path.
func runRelay(args []string) {
	fs := flag.NewFlagSet("dockroll-agent relay", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	socketFlag := fs.String("socket", "", "control socket path")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		os.Exit(2)
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "dockroll-agent relay: unexpected argument %q\n", fs.Arg(0))
		os.Exit(2)
	}
	socketPath := strings.TrimSpace(*socketFlag)
	if socketPath == "" {
		socketPath = strings.TrimSpace(os.Getenv("DOCKROLL_CONTROL_SOCKET"))
	}
	if socketPath == "" {
		socketPath = config.DefaultControlSocket
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	if err := agent.Relay(ctx, socketPath, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "dockroll-agent relay: %v\n", err)
		os.Exit(1)
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "dockroll: "+format+"\n", args...)
	os.Exit(1)
}

// watchRestartMarker waits for the marker written by `dockroll upgrade` when
// deployments were still running. It stops accepting new deployments (draining)
// and triggers shutdown once the active ones finish, so systemd starts the new
// binaries. The marker is removed by RemoveStalePrev when the new process boots.
func watchRestartMarker(ctx context.Context, dep *deployer.Deployer, log *slog.Logger, trigger func()) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	notified := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !upgrader.RestartPending(upgrader.DefaultBinaryPath) {
			continue
		}
		if dep.DrainIfIdle() {
			log.Info("restart marker found and no deployment is active; shutting down for upgrade")
			trigger()
			return
		}
		if !notified {
			log.Info("restart marker found; waiting for active deployments to finish before shutting down")
			notified = true
		}
	}
}
