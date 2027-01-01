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
	"encoding/json"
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
	"github.com/cuipeiyu/dockroll/internal/bundle"
	"github.com/cuipeiyu/dockroll/internal/compose"
	"github.com/cuipeiyu/dockroll/internal/config"
	"github.com/cuipeiyu/dockroll/internal/deployer"
	"github.com/cuipeiyu/dockroll/internal/docker"
	"github.com/cuipeiyu/dockroll/internal/nginx"
	"github.com/cuipeiyu/dockroll/internal/nginxconf"
	"github.com/cuipeiyu/dockroll/internal/server"
	"github.com/cuipeiyu/dockroll/internal/store"
	"github.com/cuipeiyu/dockroll/internal/upgrader"
	"github.com/cuipeiyu/dockroll/internal/worker"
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

	if err := deployer.CheckCompose(ctx, dk.WithHost()); err != nil {
		fatalf("%v", err)
	}

	dataDir := filepath.Dir(cfg.DBPath)
	managed := strings.EqualFold(strings.TrimSpace(cfg.Nginx.Mode), "managed")
	// Resolve the nginx mode before building the config manager: in "auto"
	// mode nginx.New decides host vs container, and the config manager must
	// use the resolved mode for its own host/managed behaviour (validation,
	// switch, Init). Building it with the raw "auto" string made a host nginx
	// get the managed container switch path.
	if !managed {
		probe, nerr := nginx.New(ctx, cfg.Nginx, dk)
		if nerr != nil {
			fatalf("detect nginx: %v", nerr)
		}
		if !strings.EqualFold(probe.Mode(), "host") {
			fatalf("detect nginx: resolved mode %q is not supported", probe.Mode())
		}
		cfg.Nginx.Mode = probe.Mode()
	}
	ncMgr := nginxconf.New(nginxconf.Options{
		DataDir:     dataDir,
		RootDir:     cfg.Nginx.RootDir,
		UploadsDir:  filepath.Join(dataDir, "uploads"),
		Image:       cfg.Nginx.Image,
		Keepalive:   cfg.Defaults.Keepalive,
		MaxFails:    cfg.Defaults.MaxFails,
		FailTimeout: cfg.Defaults.FailTimeout,
		Nginx:       cfg.Nginx,
		DockerHost:  cfg.DockerHost,
		Log:         logger,
	})
	if err := ncMgr.Init(ctx); err != nil {
		fatalf("init nginx config manager: %v", err)
	}
	if managed {
		mnc, merr := nginx.EnsureManaged(ctx, cfg.Nginx, dataDir, ncMgr.ActiveDir(), cfg.DockerHost, logger)
		if merr != nil {
			fatalf("managed nginx: %v", merr)
		}
		cfg.Nginx = mnc
		logger.Info("managed nginx ready",
			"container", cfg.Nginx.Container,
			"network", cfg.Nginx.Network,
			"image", cfg.Nginx.Image,
			"root_dir", cfg.Nginx.RootDir,
			"active_dir", ncMgr.ActiveDir())
	}

	ng, err := nginx.New(ctx, cfg.Nginx, dk)
	if err != nil {
		fatalf("detect nginx: %v", err)
	}
	if managed {
		ng.SetUpstreamDirFunc(func() string { return ncMgr.ActiveUpstreamDir() })
	} else {
		// Host mode writes live upstreams to /etc/nginx/upstreams; mirror them
		// into the active working directory so config reverts stay current.
		ng.SetUpstreamMirrorDirFunc(func() string { return ncMgr.ActiveUpstreamDir() })
	}
	ncMgr.SetReloadNginx(func(rctx context.Context) error { return ng.Reload(rctx) })
	logger.Info("nginx detected",
		"mode", ng.Mode(),
		"address_plan", string(ng.Kind()),
		"network", ng.Network(),
		"upstream_dir", ng.UpstreamDir(),
	)

	dep, err := deployer.New(cfg, st, dk, ng, logger, version)
	if err != nil {
		fatalf("init deployer: %v", err)
	}
	dep.Reconcile(ctx)
	ncMgr.SetLive(dep.LiveServers, dep.ServiceNames)
	// keepUploads lists the upload directories still in use: the service's
	// project directory and the project directory of any running container
	// (a failed deploy restores the previous recorded workdir, but the old
	// container is the ultimate authority for what is still mounted).
	keepUploads := func() map[string]bool {
		keep := map[string]bool{}
		stateUnavailable := false
		svcs, lerr := st.ListServices()
		if lerr != nil {
			logger.Warn("list services before pruning uploads", "err", lerr)
			stateUnavailable = true
		} else {
			for i := range svcs {
				if svcs[i].Workdir != "" {
					keep[svcs[i].Workdir] = true
				}
			}
		}
		if cs, cerr := dk.ContainerList(ctx, true, []string{deployer.LabelProjectDir}); cerr == nil {
			for i := range cs {
				if dir := cs[i].Labels[deployer.LabelProjectDir]; dir != "" {
					keep[dir] = true
				}
			}
		} else {
			logger.Warn("list containers before pruning uploads", "err", cerr)
			stateUnavailable = true
		}
		if ids, rerr := st.RetryableReleaseBundleIDs(); rerr == nil {
			for _, id := range ids {
				keep[ncMgr.UploadDir(id)] = true
			}
		} else {
			logger.Warn("list failed release inputs before pruning uploads", "err", rerr)
			stateUnavailable = true
		}
		if stateUnavailable {
			if entries, err := os.ReadDir(ncMgr.UploadsDir()); err == nil {
				for _, entry := range entries {
					if entry.IsDir() && entry.Name() != ".meta" {
						keep[filepath.Join(ncMgr.UploadsDir(), entry.Name())] = true
					}
				}
			}
		}
		return keep
	}
	// Bluegreen canary windows continue after the worker task has ended, so
	// prune again once the background deployment job reaches its end state.
	dep.SetOnDeployDone(func() { ncMgr.PruneUploads(keepUploads()) })
	if managed {
		containerName := cfg.Nginx.Container
		ncMgr.SetWaitUp(func(cctx context.Context) error {
			deadline := time.Now().Add(20 * time.Second)
			for {
				list, lerr := dk.ContainerList(cctx, false, nil)
				if lerr == nil {
					for _, c := range list {
						for _, n := range c.Names {
							if strings.TrimPrefix(n, "/") == containerName && c.State == "running" {
								return nil
							}
						}
					}
				}
				if time.Now().After(deadline) {
					if lerr != nil {
						return lerr
					}
					return fmt.Errorf("managed nginx container %s is not running", containerName)
				}
				select {
				case <-cctx.Done():
					return cctx.Err()
				case <-time.After(300 * time.Millisecond):
				}
			}
		})
	}

	if err := st.FailRunningTasks(); err != nil {
		logger.Warn("mark interrupted tasks", "err", err)
	}
	if err := st.MarkInterruptedServiceReleases(); err != nil {
		logger.Warn("mark interrupted releases", "err", err)
	}
	// Uploads referenced by still-queued tasks survive a restart; anything
	// else with leftover metadata (interrupted apply, failed deploy) is stale.
	queuedUploadIDs := func() map[string]bool {
		pending := map[string]bool{}
		if queued, qerr := st.QueuedTasks(); qerr == nil {
			for i := range queued {
				var p struct {
					ID string `json:"id"`
				}
				if json.Unmarshal([]byte(queued[i].Payload), &p) == nil && p.ID != "" {
					pending[p.ID] = true
				}
			}
		}
		return pending
	}
	w := worker.New(st, map[string]worker.Handler{
		"nginx-apply": func(tctx context.Context, task *store.Task) (string, error) {
			var p struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal([]byte(task.Payload), &p); err != nil {
				return "parse payload", err
			}
			res, err := ncMgr.ApplyUpload(tctx, p.ID)
			if err != nil {
				ncMgr.DiscardUpload(p.ID)
				return "apply nginx config", err
			}
			return "active " + res.ActiveID, nil
		},
		"deploy": func(tctx context.Context, task *store.Task) (string, error) {
			var p struct {
				ID                 string `json:"id"`
				ReleaseID          string `json:"release_id"`
				AttemptID          string `json:"attempt_id"`
				SubmissionID       string `json:"submission_id"`
				UploadSubmissionID string `json:"upload_submission_id"`
			}
			if err := json.Unmarshal([]byte(task.Payload), &p); err != nil {
				return "parse payload", err
			}
			if p.ReleaseID != "" {
				if err := st.UpdateServiceReleaseAttempt(p.ReleaseID, p.AttemptID, "running", "starting", "", ""); err != nil {
					return "start release", err
				}
			}
			run := func() (string, bool, error) {
				workdir := ncMgr.UploadDir(p.ID)
				var src []byte
				var rerr error
				for _, name := range []string{"docker-compose.yml", "compose.yml"} {
					src, rerr = os.ReadFile(filepath.Join(workdir, name))
					if rerr == nil {
						break
					}
				}
				if rerr != nil {
					return "load compose", false, fmt.Errorf("compose file not found in deploy bundle %s: %w", p.ID, rerr)
				}
				// The primary service name and image always come from the compose
				// file; the deploy payload carries no overrides.
				parsed, perr := compose.Parse(src)
				if perr != nil {
					return "parse compose", false, perr
				}
				jobID, busy, derr := dep.Deploy(parsed.Primary, "", string(src), workdir)
				if derr != nil {
					return "enqueue deploy", false, derr
				}
				if busy {
					return "enqueue deploy", false, fmt.Errorf("a deployment is already in progress for service %s", parsed.Primary)
				}
				_ = st.SetTaskResult(task.ID, jobID)
				if p.ReleaseID != "" {
					if err := st.UpdateServiceReleaseAttempt(p.ReleaseID, p.AttemptID, "running", "deploying", "", jobID); err != nil {
						return "record deployment", false, err
					}
				}
				status, step, errMsg, detached, werr := dep.WaitDeploymentDetached(tctx, jobID)
				if werr != nil {
					return "wait deploy", false, werr
				}
				if detached {
					// The canary window keeps running in the background; the serial
					// task queue is released for the next task.
					if p.ReleaseID != "" {
						if err := st.UpdateServiceReleaseAttempt(p.ReleaseID, p.AttemptID, "running", step, "", jobID); err != nil {
							return "record canary", false, err
						}
						go func() {
							status, step, errMsg, err := dep.WaitDeployment(ctx, jobID)
							if err != nil {
								status, step, errMsg = "interrupted", "interrupted", err.Error()
							}
							if err := st.UpdateServiceReleaseAttempt(p.ReleaseID, p.AttemptID, status, step, errMsg, jobID); err != nil {
								logger.Error("update canary release", "release", p.ReleaseID, "job", jobID, "err", err)
							}
						}()
					}
					return fmt.Sprintf("canary running (job %s)", jobID), true, nil
				}
				if status != "succeeded" {
					return step, false, fmt.Errorf("deployment %s %s: %s", jobID, status, errMsg)
				}
				return step, false, nil
			}
			step, detached, err := run()
			if p.ReleaseID != "" && !detached {
				status := "succeeded"
				errMsg := ""
				if err != nil {
					status = "failed"
					errMsg = err.Error()
				}
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					status = "interrupted"
				}
				if updateErr := st.UpdateServiceReleaseAttempt(p.ReleaseID, p.AttemptID, status, step, errMsg, ""); updateErr != nil {
					err = errors.Join(err, fmt.Errorf("record release result: %w", updateErr))
				}
			}
			if p.UploadSubmissionID != "" {
				ncMgr.ForgetSubmissionUpload(p.ID, p.UploadSubmissionID)
			} else {
				ncMgr.ForgetUpload(p.ID)
			}
			ncMgr.PruneUploads(keepUploads())
			return step, err
		},
	}, logger)
	scanWake := make(chan struct{}, 1)
	// A verified nginx upload is applied by the async worker. The upload
	// request only verifies and stores the bundle; this scan is what turns a
	// verified bundle into a queued nginx-apply task.
	enqueueVerified := func() {
		for _, meta := range ncMgr.ClaimVerifiedUploads() {
			payload, _ := json.Marshal(map[string]any{"id": meta.ID})
			if err := st.CreateTask(bundle.NewID(), "nginx-apply", string(payload)); err != nil {
				logger.Warn("enqueue verified nginx upload", "bundle", meta.ID, "err", err)
				ncMgr.UnclaimUpload(meta.ID)
				continue
			}
			w.Notify()
		}
	}
	enqueueVerified()
	ncMgr.ReconcileUploads(queuedUploadIDs(), keepUploads())
	go w.Run(ctx)
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-scanWake:
			case <-ticker.C:
			}
			enqueueVerified()
		}
	}()
	notify := func() {
		w.Notify()
		select {
		case scanWake <- struct{}{}:
		default:
		}
	}

	handler := server.New(st, dep, ncMgr, notify, logger, version)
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
	go watchRestartMarker(ctx, dep, st, logger, func() {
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
// work was still running. It stops accepting new deployments and uploads
// (draining) and triggers shutdown once active deployments and queued/running
// tasks have all finished, so systemd starts the new binaries. The marker is
// removed by RemoveStalePrev when the new process boots.
func watchRestartMarker(ctx context.Context, dep *deployer.Deployer, st *store.Store, log *slog.Logger, trigger func()) {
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
		idle := dep.DrainIfIdle()
		tasks, terr := st.ActiveTaskCount()
		if idle && terr == nil && tasks == 0 {
			log.Info("restart marker found and no work is active; shutting down for upgrade")
			trigger()
			return
		}
		if !notified {
			log.Info("restart marker found; waiting for active deployments and tasks to finish before shutting down",
				"deployments_active", !idle, "tasks", tasks)
			notified = true
		}
	}
}
