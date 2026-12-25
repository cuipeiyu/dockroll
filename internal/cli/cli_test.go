package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cuipeiyu/dockroll/internal/upgrader"
)

const fixtureServices = `{"services":[{
  "name":"api",
  "strategy":"singleton",
  "current_image":"app:2",
  "current_container":"cid-123",
  "current_port":30001,
  "endpoint":"127.0.0.1:30001",
  "running":true,
  "container_port":80,
  "health_path":"/healthz",
  "workdir":"/srv/api",
  "canary_seconds":120,
  "weight_new":9,
  "weight_old":1,
  "stop_timeout":15,
  "updated_at":"2026-12-24T00:00:00Z",
  "slot":"30001",
  "slot_dir":"/tmp/dockroll-slots/api-30001"
}]}`

func runCLI(t *testing.T, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	code = Run(args, "test", strings.NewReader(stdin), &out, &errb)
	return code, out.String(), errb.String()
}

func TestNewAPIClientFromConfig(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	body := "listen: 127.0.0.1:9123\ncontrol_socket: /nonexistent/control.sock\n"
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := newAPIClient(cfg, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if c.base != "http://127.0.0.1:9123" {
		t.Fatalf("base=%q", c.base)
	}
	c, err = newAPIClient(cfg, "127.0.0.1:7777/", "")
	if err != nil {
		t.Fatal(err)
	}
	if c.base != "http://127.0.0.1:7777" {
		t.Fatalf("override: base=%q", c.base)
	}
}

func TestNewAPIClientUsesControlSocketByDefault(t *testing.T) {
	// A short directory: unix socket paths have a tight length limit.
	dir, err := os.MkdirTemp("/tmp", "drsock-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	cfg := filepath.Join(dir, "config.yaml")
	body := "control_socket: " + sock + "\ndb_path: \"" + filepath.Join(dir, "dockroll.db") + "\"\n"
	if err := os.WriteFile(cfg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := newAPIClient(cfg, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if c.base != "http://dockroll.internal" {
		t.Fatalf("socket client: base=%q", c.base)
	}

	// An explicit --url also keeps using TCP.
	c, err = newAPIClient(cfg, "http://127.0.0.1:8888", "")
	if err != nil {
		t.Fatal(err)
	}
	if c.base != "http://127.0.0.1:8888" {
		t.Fatalf("explicit --url: base=%q", c.base)
	}

	// A non-loopback target is refused: remote daemons are reached via --host SSH.
	if _, err := newAPIClient(cfg, "http://10.0.0.5:7333", ""); err == nil || !strings.Contains(err.Error(), "SSH") {
		t.Fatalf("remote --url should be refused: %v", err)
	}
}

func TestServicesTableAndJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/services" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(fixtureServices))
	}))
	defer srv.Close()

	code, out, errb := runCLI(t, "", "services", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d stderr=%q", code, errb)
	}
	for _, want := range []string{"NAME", "STRATEGY", "api", "singleton", "app:2", "127.0.0.1:30001", "yes", "120s"} {
		if !strings.Contains(out, want) {
			t.Fatalf("table output missing %q:\n%s", want, out)
		}
	}

	code, out, errb = runCLI(t, "", "services", "--json", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("json: code=%d stderr=%q", code, errb)
	}
	if !strings.Contains(out, `"current_container": "cid-123"`) || !strings.Contains(out, `"slot_dir": "/tmp/dockroll-slots/api-30001"`) {
		t.Fatalf("json output:\n%s", out)
	}
}

func TestStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(fixtureServices))
	}))
	defer srv.Close()

	// positional first, flag after: flags are accepted anywhere.
	code, out, errb := runCLI(t, "", "status", "api", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d stderr=%q", code, errb)
	}
	for _, want := range []string{"name:", "api", "strategy:", "singleton", "slot:", "30001", "slot_dir:", "weight_new:", "9"} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output missing %q:\n%s", want, out)
		}
	}

	code, out, _ = runCLI(t, "", "status", "api", "--json", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || !strings.Contains(out, `"name": "api"`) {
		t.Fatalf("status --json: code=%d out=%s", code, out)
	}

	code, _, errb = runCLI(t, "", "status", "missing", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "not found") {
		t.Fatalf("missing status: code=%d stderr=%q", code, errb)
	}
}

func TestDeployWaitSuccess(t *testing.T) {
	old := pollInterval
	pollInterval = time.Millisecond
	defer func() { pollInterval = old }()

	var calls int32
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/deploy":
			_ = jsonDecodeBody(r, &gotBody)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"job_id":"j1","service":"api","image":"app:2","status":"queued"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/internal/jobs/j1":
			n := atomic.AddInt32(&calls, 1)
			if n == 1 {
				_, _ = w.Write([]byte(`{"job_id":"j1","service":"api","image":"app:2","status":"running","step":"compose up","created_at":"t0"}`))
				return
			}
			_, _ = w.Write([]byte(`{"job_id":"j1","service":"api","image":"app:2","status":"succeeded","step":"done","created_at":"t0","finished_at":"t1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	composeFile := filepath.Join(t.TempDir(), "docker-compose.yml")
	src := "services:\n  web:\n    image: app:1\n    ports: [\"8080:80\"]\n"
	if err := os.WriteFile(composeFile, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errb := runCLI(t, "", "deploy", "api", "--image", "app:2", "--compose", composeFile,
		"--workdir", "/srv/api", "--wait", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d stderr=%q stdout=%q", code, errb, out)
	}
	if !strings.Contains(out, "step: compose up") || !strings.Contains(out, "succeeded (done)") {
		t.Fatalf("wait output:\n%s", out)
	}
	if gotBody["name"] != "api" || gotBody["image"] != "app:2" || gotBody["workdir"] != "/srv/api" || gotBody["compose"] != src {
		t.Fatalf("request body = %#v", gotBody)
	}
}

func TestDeployComposeFromStdinAndNoWait(t *testing.T) {
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = jsonDecodeBody(r, &gotBody)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"job_id":"j2","service":"api","status":"queued"}`))
	}))
	defer srv.Close()

	src := "services:\n  web:\n    image: app:1\n"
	code, out, errb := runCLI(t, src, "deploy", "api", "--compose", "-", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d stderr=%q", code, errb)
	}
	if !strings.Contains(out, "job j2 accepted") {
		t.Fatalf("stdout=%q", out)
	}
	if gotBody["compose"] != src || gotBody["name"] != "api" {
		t.Fatalf("body=%#v", gotBody)
	}
}

func TestDeployWaitFailureAndTimeout(t *testing.T) {
	old := pollInterval
	pollInterval = time.Millisecond
	defer func() { pollInterval = old }()

	var mode atomic.Value
	mode.Store("fail")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"job_id":"j3","service":"api","status":"queued"}`))
			return
		}
		if mode.Load() == "fail" {
			_, _ = w.Write([]byte(`{"job_id":"j3","service":"api","status":"failed","step":"canary","error":"boom","created_at":"t0"}`))
			return
		}
		_, _ = w.Write([]byte(`{"job_id":"j3","service":"api","status":"running","step":"canary","created_at":"t0"}`))
	}))
	defer srv.Close()

	code, out, errb := runCLI(t, "", "deploy", "api", "--image", "app:3", "--wait", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "canary") || !strings.Contains(errb, "boom") {
		t.Fatalf("failed deploy: code=%d stderr=%q", code, errb)
	}
	if !strings.Contains(out, "step: canary") {
		t.Fatalf("stdout=%q", out)
	}

	mode.Store("run")
	code, _, errb = runCLI(t, "", "deploy", "api", "--image", "app:3", "--wait", "--wait-timeout", "0s", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "timed out") {
		t.Fatalf("timeout: code=%d stderr=%q", code, errb)
	}
}

func TestDeployArgumentErrors(t *testing.T) {
	code, _, errb := runCLI(t, "", "deploy", "api", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "either --image or --compose") {
		t.Fatalf("missing inputs: code=%d stderr=%q", code, errb)
	}
	code, _, errb = runCLI(t, "", "deploy", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "usage:") {
		t.Fatalf("missing name: code=%d stderr=%q", code, errb)
	}
}

func TestJob(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/jobs/j9" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"job_id":"j9","service":"api","image":"app:2","status":"failed","step":"wait healthy","error":"timeout","created_at":"t0","finished_at":"t1"}`))
	}))
	defer srv.Close()

	code, out, errb := runCLI(t, "", "job", "j9", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d stderr=%q", code, errb)
	}
	for _, want := range []string{"j9", "api", "failed", "wait healthy", "timeout"} {
		if !strings.Contains(out, want) {
			t.Fatalf("job output missing %q:\n%s", want, out)
		}
	}
	code, out, _ = runCLI(t, "", "job", "j9", "--json", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || !strings.Contains(out, `"job_id": "j9"`) {
		t.Fatalf("job --json: code=%d out=%s", code, out)
	}
}

func TestLogsTailAndFull(t *testing.T) {
	slotDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(slotDir, "deploy.log"), []byte("l1\nl2\nl3\nl4\nl5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slotDir, "dockroll.log"), []byte("full-op-1\nfull-op-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	svcJSON := strings.Replace(fixtureServices, "/tmp/dockroll-slots/api-30001", slotDir, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(svcJSON))
	}))
	defer srv.Close()

	code, out, errb := runCLI(t, "", "logs", "api", "-n", "2", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d stderr=%q", code, errb)
	}
	if out != "l4\nl5\n" {
		t.Fatalf("tail output = %q", out)
	}

	code, out, _ = runCLI(t, "", "logs", "api", "--full", "-n", "0", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || out != "full-op-1\nfull-op-2\n" {
		t.Fatalf("full output: code=%d out=%q", code, out)
	}

	code, _, errb = runCLI(t, "", "logs", "missing", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "not found") {
		t.Fatalf("missing service: code=%d stderr=%q", code, errb)
	}
}

func TestLogsRejectsHostFlag(t *testing.T) {
	code, _, errb := runCLI(t, "", "logs", "api", "--host", "dockroll@example.com", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "without --host") {
		t.Fatalf("logs --host: code=%d stderr=%q", code, errb)
	}
}

func TestUnknownCommandAndHelp(t *testing.T) {
	code, _, errb := runCLI(t, "", "bogus")
	if code != 2 || !strings.Contains(errb, "unknown command") {
		t.Fatalf("unknown: code=%d stderr=%q", code, errb)
	}
	code, out, errb := runCLI(t, "", "help")
	if code != 0 || errb != "" || !strings.Contains(out, "dockroll deploy <name>") {
		t.Fatalf("help: code=%d out=%q stderr=%q", code, out, errb)
	}
	code, out, _ = runCLI(t, "", "version")
	if code != 0 || !strings.Contains(out, "dockroll test") {
		t.Fatalf("version: code=%d out=%q", code, out)
	}
}

func jsonDecodeBody(r *http.Request, v any) error {
	return json.NewDecoder(r.Body).Decode(v)
}

// --- upgrade -----------------------------------------------------------------

// stubUpgradeHooks points the upgrade command at a temp binary dir and
// restores every hook after the test.
func stubUpgradeHooks(t *testing.T) {
	t.Helper()
	origPath := upgradeBinaryPath
	origRun := upgradeRun
	origActive := upgradeActive
	origActiveJobs := upgradeActiveJobs
	origPrompt := upgradePrompt
	origRestart := upgradeRestart
	origWait := upgradeWait
	upgradeBinaryPath = filepath.Join(t.TempDir(), "dockroll")
	upgradeActiveJobs = func(c *apiClient) ([]jobInfo, error) { return nil, nil }
	t.Cleanup(func() {
		upgradeBinaryPath = origPath
		upgradeRun = origRun
		upgradeActive = origActive
		upgradeActiveJobs = origActiveJobs
		upgradePrompt = origPrompt
		upgradeRestart = origRestart
		upgradeWait = origWait
	})
}

func TestUpgradeRestartFlow(t *testing.T) {
	stubUpgradeHooks(t)
	var restarted, waited bool
	upgradeRun = func(ctx context.Context, opt upgrader.Options) (*upgrader.Result, error) {
		if opt.CurrentVersion != "test" || opt.BinaryPath != upgradeBinaryPath || opt.Tag != "" ||
			opt.AgentPath != filepath.Join(filepath.Dir(upgradeBinaryPath), "dockroll-agent") {
			t.Errorf("unexpected options: %+v", opt)
		}
		return &upgrader.Result{OldVersion: "test", NewVersion: "v9.9.9", Updated: true, Path: opt.BinaryPath}, nil
	}
	upgradeActive = func() bool { return true }
	upgradePrompt = func(q string) (bool, bool) {
		if !strings.Contains(q, "Restart dockroll now?") {
			t.Errorf("unexpected prompt %q", q)
		}
		return true, true
	}
	upgradeRestart = func() error { restarted = true; return nil }
	upgradeWait = func(ctx context.Context, c *apiClient, want string, timeout time.Duration) error {
		waited = true
		if c.base != "http://127.0.0.1:7333" || want != "v9.9.9" {
			t.Errorf("wait base=%q want=%q", c.base, want)
		}
		return nil
	}
	code, out, errb := runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d stderr=%q", code, errb)
	}
	if !restarted || !waited {
		t.Fatalf("restarted=%v waited=%v", restarted, waited)
	}
	for _, want := range []string{"upgraded test -> v9.9.9", "service restarted; running v9.9.9"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

func TestUpgradeAlreadyUpToDate(t *testing.T) {
	stubUpgradeHooks(t)
	upgradeRun = func(ctx context.Context, opt upgrader.Options) (*upgrader.Result, error) {
		return &upgrader.Result{OldVersion: "v1.0.0", NewVersion: "v1.0.0", Updated: false}, nil
	}
	upgradeActive = func() bool { t.Fatal("active check must not run when nothing changed"); return false }
	code, out, errb := runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, "already up to date (v1.0.0)") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errb)
	}
}

func TestUpgradeRestartDeclinedAndNoTTY(t *testing.T) {
	stubUpgradeHooks(t)
	upgradeRun = func(ctx context.Context, opt upgrader.Options) (*upgrader.Result, error) {
		return &upgrader.Result{OldVersion: "v1", NewVersion: "v2", Updated: true, Path: opt.BinaryPath}, nil
	}
	upgradeActive = func() bool { return true }
	upgradeRestart = func() error { t.Fatal("restart must not run when declined"); return nil }

	upgradePrompt = func(string) (bool, bool) { return false, true }
	code, out, errb := runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, "not restarted; apply the upgrade with: systemctl restart dockroll") {
		t.Fatalf("declined: code=%d out=%q err=%q", code, out, errb)
	}

	upgradePrompt = func(string) (bool, bool) { return false, false }
	code, out, errb = runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, "no terminal for confirmation; restart manually: systemctl restart dockroll") {
		t.Fatalf("no tty: code=%d out=%q err=%q", code, out, errb)
	}
}

func TestUpgradeServiceInactive(t *testing.T) {
	stubUpgradeHooks(t)
	upgradeRun = func(ctx context.Context, opt upgrader.Options) (*upgrader.Result, error) {
		return &upgrader.Result{OldVersion: "v1", NewVersion: "v2", Updated: true, Path: opt.BinaryPath}, nil
	}
	upgradeActive = func() bool { return false }
	upgradePrompt = func(string) (bool, bool) {
		t.Fatal("prompt must not run when service is inactive")
		return false, false
	}
	code, out, errb := runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errb)
	}
	if !strings.Contains(out, "upgraded v1 -> v2") ||
		(!strings.Contains(out, "service is not active") && !strings.Contains(out, "no systemd here")) {
		t.Fatalf("output:\n%s", out)
	}
}

func TestUpgradeErrors(t *testing.T) {
	stubUpgradeHooks(t)
	upgradeActive = func() bool { return true }
	upgradePrompt = func(string) (bool, bool) { return true, true }

	upgradeRun = func(ctx context.Context, opt upgrader.Options) (*upgrader.Result, error) {
		return nil, errors.New("checksum mismatch")
	}
	code, _, errb := runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "upgrade failed: checksum mismatch") {
		t.Fatalf("run error: code=%d stderr=%q", code, errb)
	}

	upgradeRun = func(ctx context.Context, opt upgrader.Options) (*upgrader.Result, error) {
		return &upgrader.Result{OldVersion: "v1", NewVersion: "v2", Updated: true, Path: opt.BinaryPath}, nil
	}
	upgradeRestart = func() error { return errors.New("boom") }
	code, _, errb = runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "restarting dockroll failed: boom") {
		t.Fatalf("restart error: code=%d stderr=%q", code, errb)
	}

	upgradeRestart = func() error { return nil }
	upgradeWait = func(ctx context.Context, c *apiClient, want string, timeout time.Duration) error {
		return errors.New("health check did not report version v2")
	}
	code, _, errb = runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "service restarted, but health check did not report version v2") {
		t.Fatalf("wait error: code=%d stderr=%q", code, errb)
	}
}

func TestUpgradeUsageAndUnwritableDir(t *testing.T) {
	code, _, errb := runCLI(t, "", "upgrade", "extra")
	if code != 1 || !strings.Contains(errb, "usage: dockroll upgrade") {
		t.Fatalf("extra arg: code=%d stderr=%q", code, errb)
	}
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := probeWritableDir(filepath.Join(file, "sub")); err == nil {
		t.Fatal("expected error when parent is a regular file")
	}
}

func TestWaitServiceVersion(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		if atomic.AddInt32(&calls, 1) == 1 {
			_, _ = w.Write([]byte(`{"status":"ok","version":"v1"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","version":"v2"}`))
	}))
	defer srv.Close()

	c := &apiClient{base: srv.URL, hc: &http.Client{}}
	if err := waitServiceVersion(context.Background(), c, "v2", 3*time.Second); err != nil {
		t.Fatalf("expected version match, got %v", err)
	}
	if err := waitServiceVersion(context.Background(), c, "v3", 50*time.Millisecond); err == nil || !strings.Contains(err.Error(), "v3") {
		t.Fatalf("expected timeout mentioning target version, got %v", err)
	}
}

func TestWaitServiceVersionOverControlSocket(t *testing.T) {
	// The default on-host CLI client talks over the Unix control socket and
	// uses a placeholder base URL; the health check after an upgrade restart
	// must reuse that transport instead of resolving the placeholder host.
	dir, err := os.MkdirTemp("/tmp", "drwait-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "c.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","version":"v9"}`))
	})}
	go srv.Serve(ln)
	defer srv.Close()

	c := &apiClient{base: "http://dockroll.internal", hc: newUnixHTTPClient(sock)}
	if err := waitServiceVersion(context.Background(), c, "v9", 2*time.Second); err != nil {
		t.Fatalf("socket health check failed: %v", err)
	}
}

func TestUpgradeDefersRestartWhenDeploymentsActive(t *testing.T) {
	stubUpgradeHooks(t)
	upgradeRun = func(ctx context.Context, opt upgrader.Options) (*upgrader.Result, error) {
		return &upgrader.Result{OldVersion: "v1", NewVersion: "v2", Updated: true, Path: opt.BinaryPath}, nil
	}
	upgradeActive = func() bool { return true }
	upgradeActiveJobs = func(c *apiClient) ([]jobInfo, error) {
		return []jobInfo{{ID: "j7", Service: "api", Status: "running", Step: "canary"}}, nil
	}
	upgradePrompt = func(string) (bool, bool) {
		t.Fatal("prompt must not run when deployments are active")
		return false, false
	}
	upgradeRestart = func() error { t.Fatal("restart must not run when deployments are active"); return nil }

	code, out, errb := runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errb)
	}
	for _, want := range []string{
		"upgraded v1 -> v2",
		"job j7 service=api step=canary",
		"restart after they finish and run the new binary",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
	if !upgrader.RestartPending(upgradeBinaryPath) {
		t.Fatalf("restart marker %s was not written", upgrader.RestartMarkerPath(upgradeBinaryPath))
	}
}

func TestUpgradeActiveQueryFailureDoesNotRestart(t *testing.T) {
	stubUpgradeHooks(t)
	upgradeRun = func(ctx context.Context, opt upgrader.Options) (*upgrader.Result, error) {
		return &upgrader.Result{OldVersion: "v1", NewVersion: "v2", Updated: true, Path: opt.BinaryPath}, nil
	}
	upgradeActive = func() bool { return true }
	upgradeRestart = func() error { t.Fatal("restart must not run when active jobs are unknown"); return nil }
	upgradePrompt = func(string) (bool, bool) {
		t.Fatal("prompt must not run when active jobs are unknown")
		return false, false
	}

	upgradeActiveJobs = func(c *apiClient) ([]jobInfo, error) { return nil, errors.New("connection refused") }
	code, _, errb := runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "cannot query active deployments: connection refused") {
		t.Fatalf("query error: code=%d stderr=%q", code, errb)
	}
	if upgrader.RestartPending(upgradeBinaryPath) {
		t.Fatal("marker must not be written when active jobs are unknown")
	}

	// An older daemon without /internal/active falls back to the prompt flow.
	upgradeActiveJobs = func(c *apiClient) ([]jobInfo, error) { return nil, errEndpointUnsupported }
	upgradePrompt = func(string) (bool, bool) { return false, true }
	upgradeRestart = func() error { t.Fatal("must not restart when declined"); return nil }
	code, out, errb := runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 0 || !strings.Contains(errb, "cannot defer restart") || !strings.Contains(out, "not restarted") {
		t.Fatalf("fallback: code=%d out=%q err=%q", code, out, errb)
	}
}

func TestNewAPIClientURLGuards(t *testing.T) {
	dir := t.TempDir()
	cfgWith := func(body string) string {
		p := filepath.Join(dir, "c.yaml")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := cfgWith("listen: 127.0.0.1:9123\n")

	// --url overrides listen and defaults to http:// when the scheme is omitted.
	c, err := newAPIClient(cfg, "127.0.0.1:9555/", "")
	if err != nil || c.base != "http://127.0.0.1:9555" {
		t.Fatalf("--url: base=%q err=%v", c.base, err)
	}

	// Direct TCP is loopback-only: remote targets must use --host over SSH.
	if _, err := newAPIClient(cfg, "http://10.0.0.5:7333", ""); err == nil || !strings.Contains(err.Error(), "SSH") {
		t.Fatalf("remote --url should be refused: %v", err)
	}
	if _, err := newAPIClient(cfg, "ftp://127.0.0.1:7333", ""); err == nil {
		t.Fatal("unsupported scheme should be refused")
	}

	// A legacy control_url key in the config is ignored: the CLI derives the
	// loopback TCP endpoint from listen.
	c, err = newAPIClient(cfgWith("listen: 127.0.0.1:9123\ncontrol_url: http://127.0.0.1:9555\n"), "", "")
	if err != nil || c.base != "http://127.0.0.1:9123" {
		t.Fatalf("legacy control_url: base=%q err=%v", c.base, err)
	}
}

// --- SSH transport and agent dispatch ----------------------------------------

func TestSSHArgsAndRemoteClient(t *testing.T) {
	args := sshArgs("deploy@prod")
	for _, want := range []string{"-T", "BatchMode=yes", "deploy@prod", "dockroll-agent", "relay"} {
		found := false
		for _, a := range args {
			if a == want || strings.Contains(a, want) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("ssh args missing %q: %v", want, args)
		}
	}

	// Replace ssh with an in-process pipe connected to a real HTTP handler.
	orig := sshDial
	defer func() { sshDial = orig }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/services" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(fixtureServices))
	}))
	defer srv.Close()

	sshDial = func(ctx context.Context, host string, stderr io.Writer) (net.Conn, error) {
		client, server := net.Pipe()
		// Bridges the pipe to the httptest server over TCP.
		go func() {
			up, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
			if err != nil {
				_ = server.Close()
				return
			}
			defer up.Close()
			defer server.Close()
			done := make(chan struct{})
			go func() { _, _ = io.Copy(up, server); close(done) }()
			_, _ = io.Copy(server, up)
			<-done
		}()
		return client, nil
	}

	code, out, errb := runCLI(t, "", "services", "--host", "deploy@prod", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, "api") {
		t.Fatalf("remote services: code=%d out=%q err=%q", code, out, errb)
	}
}

func TestRunAgentDispatch(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "dockroll-agent")
	body := "#!/bin/sh\necho \"agent args: $*\"\nexit 7\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKROLL_AGENT", script)

	var out, errb bytes.Buffer
	code := RunAgent([]string{"serve", "--config", "/x.yaml"}, strings.NewReader(""), &out, &errb)
	if code != 7 || errb.String() != "" {
		t.Fatalf("code=%d stderr=%q", code, errb.String())
	}
	if strings.TrimSpace(out.String()) != "agent args: serve --config /x.yaml" {
		t.Fatalf("out=%q", out.String())
	}

	// `dockroll serve ...` and `dockroll agent ...` both dispatch to the binary.
	out.Reset()
	code = Run([]string{"serve", "--version"}, "test", strings.NewReader(""), &out, &errb)
	if code != 7 || !strings.Contains(out.String(), "agent args: serve --version") {
		t.Fatalf("serve dispatch: code=%d out=%q", code, out.String())
	}
	out.Reset()
	code = Run([]string{"agent", "relay"}, "test", strings.NewReader(""), &out, &errb)
	if code != 7 || !strings.Contains(out.String(), "agent args: relay") {
		t.Fatalf("agent dispatch: code=%d out=%q", code, out.String())
	}
	t.Setenv("DOCKROLL_AGENT", filepath.Join(dir, "missing"))
	if code := RunAgent([]string{"version"}, strings.NewReader(""), &out, &errb); code != 1 {
		// A missing binary still reports a non-zero exit code.
		t.Fatalf("expected failure for missing binary, got %d", code)
	}
}

func TestNginxReload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/nginx/reload" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"status":"reloaded"}`))
	}))
	defer srv.Close()

	code, out, errb := runCLI(t, "", "nginx", "reload", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, "validated and reloaded") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errb)
	}
	code, _, errb = runCLI(t, "", "nginx", "bogus")
	if code != 1 || !strings.Contains(errb, "unknown nginx subcommand") {
		t.Fatalf("code=%d err=%q", code, errb)
	}
}

func TestNginxPushRollbackStatusSecret(t *testing.T) {
	var lastBody []byte
	var lastQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/sites/api/push":
			lastBody, _ = io.ReadAll(r.Body)
			lastQuery = r.URL.RawQuery
			_, _ = w.Write([]byte(`{"site":"api","release":"abc123def456","previous":"old1","changed":true,"reloaded":true}`))
		case r.Method == http.MethodPost && r.URL.Path == "/internal/sites/api/rollback":
			_, _ = w.Write([]byte(`{"site":"api","release":"old1","previous":"abc123def456","changed":true,"reloaded":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/internal/sites":
			_, _ = w.Write([]byte(`{"sites":[{"site":"api","current":"abc123def456","previous":"old1","releases":[{"id":"abc123def456","created_at":"2026-12-24T00:00:00Z","current":true}]}]}`))
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/internal/secrets/"):
			b, _ := io.ReadAll(r.Body)
			_, _ = w.Write([]byte(`{"name":"tls/api.key","bytes":` + fmt.Sprintf("%d", len(b)) + `}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	siteDir := filepath.Join(t.TempDir(), "api")
	if err := os.MkdirAll(filepath.Join(siteDir, "conf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(siteDir, "static"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "conf", "api.conf"), []byte("server { listen 80; }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siteDir, "static", "index.html"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out, errb := runCLI(t, "", "nginx", "push", "api", siteDir,
		"--check", "http://127.0.0.1:7333/healthz",
		"--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("push: code=%d out=%q err=%q", code, out, errb)
	}
	if !strings.Contains(out, "release abc123def456") || !strings.Contains(out, "reloaded=yes") {
		t.Fatalf("push out=%q", out)
	}
	if !strings.Contains(lastQuery, "check=http%3A%2F%2F127.0.0.1%3A7333%2Fhealthz") {
		t.Fatalf("check query = %q", lastQuery)
	}
	// The archive is gzip'ed tar containing conf/api.conf and static/index.html.
	gz, err := gzip.NewReader(bytes.NewReader(lastBody))
	if err != nil {
		t.Fatalf("archive not gzip: %v", err)
	}
	tr := tar.NewReader(gz)
	names := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names[hdr.Name] = true
	}
	if !names["conf/api.conf"] || !names["static/index.html"] {
		t.Fatalf("archive entries = %v", names)
	}

	code, out, errb = runCLI(t, "", "nginx", "rollback", "api", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, "release old1") {
		t.Fatalf("rollback: code=%d out=%q err=%q", code, out, errb)
	}

	code, out, errb = runCLI(t, "", "nginx", "status", "--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, "abc123def456") || !strings.Contains(out, "old1") {
		t.Fatalf("status: code=%d out=%q err=%q", code, out, errb)
	}

	code, out, errb = runCLI(t, "PRIVATE KEY", "nginx", "secret", "put", "tls/api.key",
		"--url", srv.URL, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, "secret tls/api.key stored (11 bytes)") {
		t.Fatalf("secret: code=%d out=%q err=%q", code, out, errb)
	}
}

func TestBuildSiteArchiveRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "conf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "conf")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "conf"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "conf", "leak.conf")); err != nil {
		t.Fatal(err)
	}
	if _, err := buildSiteArchive(dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}
}
