package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/cuipeiyu/dockroll/internal/cli"
	"github.com/cuipeiyu/dockroll/internal/config"
	"github.com/cuipeiyu/dockroll/internal/deployer"
	"github.com/cuipeiyu/dockroll/internal/docker"
	"github.com/cuipeiyu/dockroll/internal/nginx"
	"github.com/cuipeiyu/dockroll/internal/server"
	"github.com/cuipeiyu/dockroll/internal/store"
	"github.com/cuipeiyu/dockroll/internal/upgrader"
)

var version = "dev"

func main() {
	// Upgrades replace the binary in place and keep no previous copy; clear
	// a leftover backup if one exists.
	upgrader.RemoveStalePrev(upgrader.DefaultBinaryPath)

	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "serve":
			runServe(args[1:])
			return
		case "deploy", "services", "status", "job", "logs", "upgrade", "version", "help", "-h", "--help", "-help":
			os.Exit(cli.Run(args, version, os.Stdin, os.Stdout, os.Stderr))
		default:
			if !strings.HasPrefix(args[0], "-") {
				fmt.Fprintf(os.Stderr, "dockroll: unknown command %q\n\n", args[0])
				cli.Usage(os.Stderr)
				os.Exit(2)
			}
		}
	}
	runServe(args)
}

// runServe starts the daemon. Running the binary with only flags keeps the
// original behaviour; "dockroll serve [flags]" is the explicit form.
func runServe(args []string) {
	fs := flag.NewFlagSet("dockroll", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: dockroll [serve] [flags]")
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
		fatalf("unexpected argument %q (run \"dockroll help\" for usage)", fs.Arg(0))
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

	if err := deployer.CheckCompose(ctx); err != nil {
		fatalf("%v", err)
	}

	dep, err := deployer.New(cfg, st, dk, ng, logger, version)
	if err != nil {
		fatalf("init deployer: %v", err)
	}
	dep.Reconcile(ctx)

	handler := server.New(cfg, st, dep, logger, version)
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("dockroll listening", "addr", cfg.Listen, "version", version, "db", cfg.DBPath)
		errCh <- srv.ListenAndServe()
	}()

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
			fatalf("http server: %v", err)
		}
	}
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "dockroll: "+format+"\n", args...)
	os.Exit(1)
}

// watchRestartMarker waits for the marker written by `dockroll upgrade` when
// deployments were still running. It stops accepting new deployments (draining)
// and triggers shutdown once the active ones finish, so systemd starts the new
// binary. The marker is removed by RemoveStalePrev when the new process boots.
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
