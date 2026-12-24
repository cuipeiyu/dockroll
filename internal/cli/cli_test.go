package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fixtureServices = `{"services":[{
  "name":"api",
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

func TestDialAddr(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1:9000": "127.0.0.1:9000",
		"0.0.0.0:9000":   "127.0.0.1:9000",
		":9000":          "127.0.0.1:9000",
		"[::]:9000":      "127.0.0.1:9000",
		"localhost:9001": "localhost:9001",
	}
	for in, want := range cases {
		if got := dialAddr(in); got != want {
			t.Fatalf("dialAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNewAPIClientFromConfig(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("listen: 0.0.0.0:9123\nauth_token: secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := newAPIClient(cfg, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if c.base != "http://127.0.0.1:9123" || c.token != "secret" {
		t.Fatalf("base=%q token=%q", c.base, c.token)
	}
	c, err = newAPIClient(cfg, "127.0.0.1:7777/", "override")
	if err != nil {
		t.Fatal(err)
	}
	if c.base != "http://127.0.0.1:7777" || c.token != "override" {
		t.Fatalf("override: base=%q token=%q", c.base, c.token)
	}
}

func TestServicesTableAndJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/services" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(fixtureServices))
	}))
	defer srv.Close()

	code, out, errb := runCLI(t, "", "services", "--url", srv.URL, "--config", "/nonexistent/config.yaml", "--token", "tok")
	if code != 0 || errb != "" {
		t.Fatalf("code=%d stderr=%q", code, errb)
	}
	for _, want := range []string{"NAME", "api", "app:2", "127.0.0.1:30001", "yes", "120s"} {
		if !strings.Contains(out, want) {
			t.Fatalf("table output missing %q:\n%s", want, out)
		}
	}

	code, out, errb = runCLI(t, "", "services", "--json", "--url", srv.URL, "--config", "/nonexistent/config.yaml", "--token", "tok")
	if code != 0 || errb != "" {
		t.Fatalf("json: code=%d stderr=%q", code, errb)
	}
	if !strings.Contains(out, `"current_container": "cid-123"`) || !strings.Contains(out, `"slot_dir": "/tmp/dockroll-slots/api-30001"`) {
		t.Fatalf("json output:\n%s", out)
	}

	code, _, errb = runCLI(t, "", "services", "--url", srv.URL, "--config", "/nonexistent/config.yaml", "--token", "wrong")
	if code != 1 || !strings.Contains(errb, "unauthorized") {
		t.Fatalf("expected 401 failure, code=%d stderr=%q", code, errb)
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
	for _, want := range []string{"name:", "api", "slot:", "30001", "slot_dir:", "weight_new:", "9"} {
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
			if r.Header.Get("Authorization") != "Bearer tok" {
				http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
				return
			}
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
		"--workdir", "/srv/api", "--wait", "--url", srv.URL, "--config", "/nonexistent/config.yaml", "--token", "tok")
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
