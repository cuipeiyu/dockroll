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
	"syscall"
	"time"

	"github.com/cuipeiyu/dockroll/internal/config"
	"github.com/cuipeiyu/dockroll/internal/deployer"
	"github.com/cuipeiyu/dockroll/internal/docker"
	"github.com/cuipeiyu/dockroll/internal/nginx"
	"github.com/cuipeiyu/dockroll/internal/server"
	"github.com/cuipeiyu/dockroll/internal/store"
)

var version = "dev"

func main() {
	var (
		configPath  = flag.String("config", config.DefaultConfigPath, "config file path (optional; missing default file is ignored)")
		listen      = flag.String("listen", "", "HTTP listen address override")
		dbPath      = flag.String("db", "", "SQLite db path override")
		dockerHost  = flag.String("docker-host", "", "docker daemon host override")
		showVersion = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println("dockroll", version)
		return
	}
	configSet := false
	flag.Visit(func(f *flag.Flag) {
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

	dep, err := deployer.New(cfg, st, dk, ng, logger)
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

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		logger.Info("shutting down", "signal", sig.String())
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.Shutdown(sctx)
		cancel()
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
