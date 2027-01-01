package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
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

	"github.com/cuipeiyu/dockroll/internal/bundle"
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

// useServer points the CLI client factory at a local test server; the CLI
// itself only talks to the control socket or SSH.
func useServer(t *testing.T, srv *httptest.Server) {
	t.Helper()
	old := apiClientFactory
	apiClientFactory = func(string, string) (*apiClient, error) {
		return &apiClient{base: srv.URL, hc: &http.Client{Timeout: 5 * time.Second}}, nil
	}
	t.Cleanup(func() { apiClientFactory = old })
}

func runCLI(t *testing.T, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	t.Setenv("DOCKROLL_SSH_HOST", "")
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
	t.Setenv("DOCKROLL_SSH_HOST", "")
	// No control socket and no remote host: the CLI refuses instead of
	// falling back to a TCP endpoint.
	if _, err := newAPIClient(cfg, ""); err == nil || !strings.Contains(err.Error(), "control socket") {
		t.Fatalf("missing socket should be an error, got %v", err)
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
	t.Setenv("DOCKROLL_SSH_HOST", "")
	c, err := newAPIClient(cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.base != "http://dockroll.internal" {
		t.Fatalf("socket client: base=%q", c.base)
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
	useServer(t, srv)

	code, out, errb := runCLI(t, "", "services", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d stderr=%q", code, errb)
	}
	for _, want := range []string{"NAME", "STRATEGY", "api", "singleton", "app:2", "127.0.0.1:30001", "yes"} {
		if !strings.Contains(out, want) {
			t.Fatalf("table output missing %q:\n%s", want, out)
		}
	}

	code, out, errb = runCLI(t, "", "services", "--json", "--config", "/nonexistent/config.yaml")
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
	useServer(t, srv)

	// positional first, flag after: flags are accepted anywhere.
	code, out, errb := runCLI(t, "", "status", "api", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d stderr=%q", code, errb)
	}
	for _, want := range []string{"name:", "api", "strategy:", "singleton", "slot:", "30001", "slot_dir:", "weight_new:", "9"} {
		if !strings.Contains(out, want) {
			t.Fatalf("status output missing %q:\n%s", want, out)
		}
	}

	code, out, _ = runCLI(t, "", "status", "api", "--json", "--config", "/nonexistent/config.yaml")
	if code != 0 || !strings.Contains(out, `"name": "api"`) {
		t.Fatalf("status --json: code=%d out=%s", code, out)
	}

	code, _, errb = runCLI(t, "", "status", "missing", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "not found") {
		t.Fatalf("missing status: code=%d stderr=%q", code, errb)
	}
}

func TestDeployUnknownSubcommand(t *testing.T) {
	code, _, errb := runCLI(t, "", "deploy", "api", "--image", "app:1", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "unknown deploy subcommand") {
		t.Fatalf("legacy one-shot deploy: code=%d stderr=%q", code, errb)
	}
	code, _, errb = runCLI(t, "", "deploy", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "usage: dockroll deploy") {
		t.Fatalf("missing subcommand: code=%d stderr=%q", code, errb)
	}
}

func TestDeployPushRejectsPositionalArgsWithDetail(t *testing.T) {
	code, _, errb := runCLI(t, "", "deploy", "push", "api", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, `got "api"`) || !strings.Contains(errb, "takes no positional arguments") {
		t.Fatalf("expected detailed positional-arg error, got code=%d stderr=%q", code, errb)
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
	useServer(t, srv)

	code, out, errb := runCLI(t, "", "job", "j9", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d stderr=%q", code, errb)
	}
	for _, want := range []string{"j9", "api", "failed", "wait healthy", "timeout"} {
		if !strings.Contains(out, want) {
			t.Fatalf("job output missing %q:\n%s", want, out)
		}
	}
	code, out, _ = runCLI(t, "", "job", "j9", "--json", "--config", "/nonexistent/config.yaml")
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
	useServer(t, srv)

	code, out, errb := runCLI(t, "", "logs", "api", "-n", "2", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d stderr=%q", code, errb)
	}
	if out != "l4\nl5\n" {
		t.Fatalf("tail output = %q", out)
	}

	code, out, _ = runCLI(t, "", "logs", "api", "--full", "-n", "0", "--config", "/nonexistent/config.yaml")
	if code != 0 || out != "full-op-1\nfull-op-2\n" {
		t.Fatalf("full output: code=%d out=%q", code, out)
	}

	code, _, errb = runCLI(t, "", "logs", "missing", "--config", "/nonexistent/config.yaml")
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
	if code != 0 || errb != "" || !strings.Contains(out, "dockroll deploy add") {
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
	upgradeActiveJobs = func(c *apiClient) ([]jobInfo, []taskInfo, error) { return nil, nil, nil }
	origFactory := apiClientFactory
	apiClientFactory = func(string, string) (*apiClient, error) {
		return &apiClient{base: "http://127.0.0.1:7333", hc: &http.Client{Timeout: time.Second}}, nil
	}
	t.Cleanup(func() {
		apiClientFactory = origFactory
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
	useServer(t, srv)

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
	upgradeActiveJobs = func(c *apiClient) ([]jobInfo, []taskInfo, error) {
		return []jobInfo{{ID: "j7", Service: "api", Status: "running", Step: "canary"}}, nil, nil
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

	upgradeActiveJobs = func(c *apiClient) ([]jobInfo, []taskInfo, error) { return nil, nil, errors.New("connection refused") }
	code, _, errb := runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "cannot query active deployments: connection refused") {
		t.Fatalf("query error: code=%d stderr=%q", code, errb)
	}
	if upgrader.RestartPending(upgradeBinaryPath) {
		t.Fatal("marker must not be written when active jobs are unknown")
	}

	// An older daemon without /internal/active falls back to the prompt flow.
	upgradeActiveJobs = func(c *apiClient) ([]jobInfo, []taskInfo, error) { return nil, nil, errEndpointUnsupported }
	upgradePrompt = func(string) (bool, bool) { return false, true }
	upgradeRestart = func() error { t.Fatal("must not restart when declined"); return nil }
	code, out, errb := runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 0 || !strings.Contains(errb, "cannot defer restart") || !strings.Contains(out, "not restarted") {
		t.Fatalf("fallback: code=%d out=%q err=%q", code, out, errb)
	}
}

func TestNewAPIClientSSHHostFromEnv(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("listen: 127.0.0.1:9123\ncontrol_socket: /nonexistent/control.sock\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Without --host and without DOCKROLL_SSH_HOST the local control socket is
	// required.
	t.Setenv("DOCKROLL_SSH_HOST", "")
	if _, err := newAPIClient(cfg, ""); err == nil {
		t.Fatal("missing control socket should fail")
	}

	// DOCKROLL_SSH_HOST is the default for --host.
	t.Setenv("DOCKROLL_SSH_HOST", "deploy@prod")
	orig := sshDial
	defer func() { sshDial = orig }()
	var dialed []string
	sshDial = func(ctx context.Context, host string, stderr io.Writer) (net.Conn, error) {
		dialed = append(dialed, host)
		return nil, errors.New("stub ssh")
	}
	c, err := newAPIClient(cfg, "")
	if err != nil || c.base != "http://dockroll.internal" {
		t.Fatalf("env host: base=%q err=%v", c.base, err)
	}
	_, _, _ = c.do(http.MethodGet, "/healthz", nil, "")
	// An explicit --host wins over the environment.
	c, err = newAPIClient(cfg, "ops@other")
	if err != nil || c.base != "http://dockroll.internal" {
		t.Fatalf("flag host: base=%q err=%v", c.base, err)
	}
	_, _, _ = c.do(http.MethodGet, "/healthz", nil, "")
	if len(dialed) != 2 || dialed[0] != "deploy@prod" || dialed[1] != "ops@other" {
		t.Fatalf("ssh hosts dialed = %v", dialed)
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
	useServer(t, srv)

	code, out, errb := runCLI(t, "", "nginx", "reload", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, "validated and reloaded") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errb)
	}
	code, _, errb = runCLI(t, "", "nginx", "bogus")
	if code != 1 || !strings.Contains(errb, "unknown nginx subcommand") {
		t.Fatalf("code=%d err=%q", code, errb)
	}
}

func TestNginxAddPushStatus(t *testing.T) {
	var lastQuery string
	var lastMeta bundle.Meta
	var lastArchiveEntries map[string]bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/uploads":
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &lastMeta); err != nil {
				t.Errorf("decode meta: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"` + lastMeta.ID + `","kind":"nginx","status":"pending-upload"}`))
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/internal/uploads/"):
			lastQuery = r.URL.RawQuery
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Errorf("archive not gzip: %v", err)
			} else {
				tr := tar.NewReader(gz)
				lastArchiveEntries = map[string]bool{}
				for {
					hdr, herr := tr.Next()
					if herr == io.EOF {
						break
					}
					if herr != nil {
						t.Errorf("tar: %v", herr)
						break
					}
					lastArchiveEntries[hdr.Name] = true
				}
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"` + lastMeta.ID + `","kind":"nginx","status":"verified"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/internal/nginx/status":
			_, _ = w.Write([]byte(`{"active_id":"cfg1","active_dir":"/var/lib/dockroll/nginx/cfg1","tasks":[{"task_id":"task123","kind":"nginx-apply","status":"succeeded","step":"active cfg1"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	useServer(t, srv)

	tmp := t.TempDir()
	t.Setenv("DOCKROLL_BUNDLE_DIR", filepath.Join(tmp, "bundle"))
	t.Setenv("DOCKROLL_BUNDLE_META", filepath.Join(tmp, "bundle-meta"))
	confDir := filepath.Join(tmp, "src", "conf.d")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "api.conf"), []byte("server { listen 80; }"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out, errb := runCLI(t, "", "nginx", "add", confDir, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, "bundle ") {
		t.Fatalf("add: code=%d out=%q err=%q", code, out, errb)
	}
	code, out, errb = runCLI(t, "", "nginx", "push",
		"--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("push: code=%d out=%q err=%q", code, out, errb)
	}
	if strings.TrimSpace(out) != lastMeta.ID || !strings.HasPrefix(lastMeta.ID, "sha1:") {
		t.Fatalf("push output must be the bundle sha1 id: out=%q id=%q", out, lastMeta.ID)
	}
	if lastMeta.Kind != "nginx" || len(lastMeta.Files) != 1 || lastMeta.Files[0].Path != "conf.d/api.conf" {
		t.Fatalf("meta = %+v", lastMeta)
	}
	if !lastArchiveEntries["conf.d/api.conf"] {
		t.Fatalf("archive entries = %v", lastArchiveEntries)
	}
	if lastQuery != "" {
		t.Fatalf("nginx push must not send check params, query = %q", lastQuery)
	}

	code, out, errb = runCLI(t, "", "nginx", "status", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, "cfg1") || !strings.Contains(out, "task123") {
		t.Fatalf("status: code=%d out=%q err=%q", code, out, errb)
	}
}

func TestDeployAddPushUsesBundle(t *testing.T) {
	var lastMeta bundle.Meta
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/uploads":
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &lastMeta)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"` + lastMeta.ID + `","kind":"deploy","status":"pending-upload"}`))
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/internal/uploads/"):
			if got := r.URL.Query().Get("submission_id"); got != lastMeta.SubmissionID || got == "" {
				t.Errorf("submission id query = %q, want persisted id %q", got, lastMeta.SubmissionID)
			}
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"` + lastMeta.ID + `","task_id":"task999","release_id":"release999","service":"api","release_status":"queued","kind":"deploy","status":"queued"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	useServer(t, srv)

	tmp := t.TempDir()
	t.Setenv("DOCKROLL_BUNDLE_DIR", filepath.Join(tmp, "bundle"))
	t.Setenv("DOCKROLL_BUNDLE_META", filepath.Join(tmp, "bundle-meta"))
	compose := filepath.Join(tmp, "docker-compose.yml")
	if err := os.WriteFile(compose, []byte("services:\n  api:\n    image: app:1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(tmp, ".env")
	if err := os.WriteFile(envFile, []byte("A=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errb := runCLI(t, "", "deploy", "add", compose, envFile, "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, "bundle ") {
		t.Fatalf("add: code=%d out=%q err=%q", code, out, errb)
	}
	// Push only uploads and verifies; the image comes from the compose file.
	t.Setenv("DOCKROLL_SSH_HOST", "")
	code, out, errb = runCLI(t, "", "deploy", "push", "--json",
		"--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" || !strings.Contains(out, `"task_id": "task999"`) ||
		!strings.Contains(out, `"release_id": "release999"`) {
		t.Fatalf("push: code=%d out=%q err=%q", code, out, errb)
	}
	if len(lastMeta.Files) != 2 {
		t.Fatalf("files = %+v", lastMeta.Files)
	}
}

func TestUpgradeDefersRestartWhenTasksActive(t *testing.T) {
	stubUpgradeHooks(t)
	upgradeRun = func(ctx context.Context, opt upgrader.Options) (*upgrader.Result, error) {
		return &upgrader.Result{OldVersion: "v1", NewVersion: "v2", Updated: true, Path: opt.BinaryPath}, nil
	}
	upgradeActive = func() bool { return true }
	upgradeActiveJobs = func(c *apiClient) ([]jobInfo, []taskInfo, error) {
		return nil, []taskInfo{{ID: "t9", Kind: "nginx-apply", Status: "running", Step: "running"}}, nil
	}
	upgradePrompt = func(string) (bool, bool) {
		t.Fatal("prompt must not run when tasks are active")
		return false, false
	}
	upgradeRestart = func() error { t.Fatal("restart must not run when tasks are active"); return nil }

	code, out, errb := runCLI(t, "", "upgrade", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errb)
	}
	if !strings.Contains(out, "task t9 kind=nginx-apply status=running") {
		t.Fatalf("output missing task line:\n%s", out)
	}
	if !upgrader.RestartPending(upgradeBinaryPath) {
		t.Fatal("restart marker was not written")
	}
}

func TestDeployPushRequiresComposeFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	useServer(t, srv)

	tmp := t.TempDir()
	t.Setenv("DOCKROLL_BUNDLE_DIR", filepath.Join(tmp, "bundle"))
	t.Setenv("DOCKROLL_BUNDLE_META", filepath.Join(tmp, "bundle-meta"))
	readme := filepath.Join(tmp, "README.md")
	if err := os.WriteFile(readme, []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, errb := runCLI(t, "", "deploy", "add", readme, "--config", "/nonexistent/config.yaml"); code != 0 {
		t.Fatalf("add failed: %q", errb)
	}
	code, _, errb := runCLI(t, "", "deploy", "push", "--config", "/nonexistent/config.yaml")
	if code != 1 || !strings.Contains(errb, "must contain docker-compose.yml") {
		t.Fatalf("push without compose: code=%d stderr=%q", code, errb)
	}
}

func TestLogsRejectsSSHHostFromEnv(t *testing.T) {
	t.Setenv("DOCKROLL_SSH_HOST", "dockroll@example.com")
	var out, errb bytes.Buffer
	code := Run([]string{"logs", "api", "--config", "/nonexistent/config.yaml"}, "test", strings.NewReader(""), &out, &errb)
	if code != 1 || !strings.Contains(errb.String(), "without --host") {
		t.Fatalf("logs with DOCKROLL_SSH_HOST: code=%d stderr=%q", code, errb.String())
	}
}

// TestNginxStatusShowsJobID: the plain table shows the task RESULT (the
// deployment job id) so `dockroll job <job_id>` can be copied from it.
func TestNginxStatusShowsJobID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/nginx/status" {
			_, _ = w.Write([]byte(`{"active_id":"sha1:abc","active_dir":"/x","tasks":[{"task_id":"t1","kind":"deploy","status":"succeeded","step":"done","result":"job-42"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	useServer(t, srv)

	code, out, errb := runCLI(t, "", "nginx", "status", "--config", "/nonexistent/config.yaml")
	if code != 0 || errb != "" {
		t.Fatalf("nginx status: code=%d out=%q err=%q", code, out, errb)
	}
	if !strings.Contains(out, "RESULT") || !strings.Contains(out, "job-42") {
		t.Fatalf("nginx status table must show the job id in RESULT: %q", out)
	}
}
