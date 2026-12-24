package upgrader

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type releaseFixture struct {
	tag      string
	assets   map[string]string
	sumsLine string
	latest   int32
}

func newReleaseServer(t *testing.T, fx *releaseFixture) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&fx.latest, 1)
		http.Redirect(w, r, srv.URL+"/cuipeiyu/dockroll/releases/tag/"+fx.tag, http.StatusFound)
	})
	mux.HandleFunc("/releases/download/"+fx.tag+"/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/releases/download/"+fx.tag+"/")
		if name == "SHA256SUMS" {
			_, _ = w.Write([]byte(fx.sumsLine))
			return
		}
		if content, ok := fx.assets[name]; ok {
			_, _ = w.Write([]byte(content))
			return
		}
		http.NotFound(w, r)
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestLatestTag(t *testing.T) {
	fx := &releaseFixture{tag: "v0.1.4"}
	srv := newReleaseServer(t, fx)
	tag, err := LatestTag(context.Background(), srv.Client(), srv.URL+"/releases")
	if err != nil || tag != "v0.1.4" {
		t.Fatalf("LatestTag = %q, %v", tag, err)
	}
	if atomic.LoadInt32(&fx.latest) != 1 {
		t.Fatalf("latest hits = %d", fx.latest)
	}
}

func TestLatestTagRejectsNoRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	if _, err := LatestTag(context.Background(), srv.Client(), srv.URL+"/releases"); err == nil {
		t.Fatal("expected error when latest does not redirect")
	}
}

func TestRunDownloadsVerifiesAndReplacesBothBinaries(t *testing.T) {
	cliContent := "new-cli-bytes"
	agentContent := "new-agent-bytes"
	fx := &releaseFixture{
		tag: "v0.1.4",
		assets: map[string]string{
			"dockroll-linux-amd64":       cliContent,
			"dockroll-agent-linux-amd64": agentContent,
		},
		sumsLine: fmt.Sprintf("%s  dockroll-linux-amd64\n%s  dockroll-agent-linux-amd64\n%s  dockroll-darwin-arm64\n",
			sha256Hex(cliContent), sha256Hex(agentContent), strings.Repeat("0", 64)),
	}
	srv := newReleaseServer(t, fx)

	dir := t.TempDir()
	dest := filepath.Join(dir, "dockroll")
	agentDest := filepath.Join(dir, "dockroll-agent")
	for _, p := range []string{dest, agentDest} {
		if err := os.WriteFile(p, []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Run(context.Background(), Options{
		CurrentVersion: "v0.1.3",
		BinaryPath:     dest,
		ReleasesBase:   srv.URL + "/releases",
		GOOS:           "linux",
		GOARCH:         "amd64",
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Updated || res.OldVersion != "v0.1.3" || res.NewVersion != "v0.1.4" || res.Path != dest || res.AgentPath != agentDest {
		t.Fatalf("result = %+v", res)
	}
	for p, want := range map[string]string{dest: cliContent, agentDest: agentContent} {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("%s content = %q, want %q", p, got, want)
		}
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o755 {
			t.Fatalf("%s mode = %v, want 0755", p, fi.Mode().Perm())
		}
		for _, leftover := range []string{p + ".tmp", p + ".prev"} {
			if _, err := os.Stat(leftover); err == nil {
				t.Fatalf("unexpected leftover %s", leftover)
			}
		}
	}
	if atomic.LoadInt32(&fx.latest) != 1 {
		t.Fatalf("latest hits = %d", fx.latest)
	}
}

func TestRunChecksumMismatchLeavesBothBinaries(t *testing.T) {
	fx := &releaseFixture{
		tag: "v0.1.4",
		assets: map[string]string{
			"dockroll-linux-amd64":       "new-cli",
			"dockroll-agent-linux-amd64": "new-agent",
		},
		sumsLine: fmt.Sprintf("%s  dockroll-linux-amd64\n%s  dockroll-agent-linux-amd64\n",
			sha256Hex("new-cli"), strings.Repeat("a", 64)),
	}
	srv := newReleaseServer(t, fx)
	dir := t.TempDir()
	dest := filepath.Join(dir, "dockroll")
	agentDest := filepath.Join(dir, "dockroll-agent")
	for _, p := range []string{dest, agentDest} {
		if err := os.WriteFile(p, []byte("old"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_, err := Run(context.Background(), Options{
		CurrentVersion: "v0.1.3",
		BinaryPath:     dest,
		ReleasesBase:   srv.URL + "/releases",
		GOOS:           "linux",
		GOARCH:         "amd64",
		HTTPClient:     srv.Client(),
	})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") || !strings.Contains(err.Error(), "dockroll-agent-linux-amd64") {
		t.Fatalf("expected agent checksum mismatch, got %v", err)
	}
	for _, p := range []string{dest, agentDest} {
		got, _ := os.ReadFile(p)
		if string(got) != "old" {
			t.Fatalf("%s must be untouched, got %q", p, got)
		}
	}
}

func TestRunAlreadyUpToDate(t *testing.T) {
	res, err := Run(context.Background(), Options{
		CurrentVersion: "v0.1.4",
		Tag:            "v0.1.4",
		BinaryPath:     filepath.Join(t.TempDir(), "dockroll"),
		ReleasesBase:   "http://127.0.0.1:1",
		GOOS:           "linux",
		GOARCH:         "amd64",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Updated || res.NewVersion != "v0.1.4" {
		t.Fatalf("result = %+v", res)
	}
}

func TestRunExplicitTagSkipsLatest(t *testing.T) {
	fx := &releaseFixture{
		tag: "v2.0.0",
		assets: map[string]string{
			"dockroll-darwin-arm64":       "pinned-cli",
			"dockroll-agent-darwin-arm64": "pinned-agent",
		},
		sumsLine: fmt.Sprintf("%s  dockroll-darwin-arm64\n%s  dockroll-agent-darwin-arm64\n",
			sha256Hex("pinned-cli"), sha256Hex("pinned-agent")),
	}
	srv := newReleaseServer(t, fx)
	dest := filepath.Join(t.TempDir(), "dockroll")
	res, err := Run(context.Background(), Options{
		CurrentVersion: "v0.1.3",
		Tag:            "v2.0.0",
		BinaryPath:     dest,
		ReleasesBase:   srv.URL + "/releases",
		GOOS:           "darwin",
		GOARCH:         "arm64",
		HTTPClient:     srv.Client(),
	})
	if err != nil || !res.Updated {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if atomic.LoadInt32(&fx.latest) != 0 {
		t.Fatalf("latest endpoint must not be called for an explicit tag, hits=%d", fx.latest)
	}
	got, _ := os.ReadFile(dest)
	if string(got) != "pinned-cli" {
		t.Fatalf("content = %q", got)
	}
	gotAgent, _ := os.ReadFile(res.AgentPath)
	if string(gotAgent) != "pinned-agent" {
		t.Fatalf("agent content = %q", gotAgent)
	}
}

func TestRunUnsupportedPlatform(t *testing.T) {
	if _, err := Run(context.Background(), Options{GOOS: "windows", GOARCH: "amd64"}); err == nil || !strings.Contains(err.Error(), "unsupported OS") {
		t.Fatalf("expected unsupported OS error, got %v", err)
	}
	if _, err := AssetName("linux", "armv7"); err == nil {
		t.Fatal("expected unsupported arch error")
	}
	if _, err := AgentAssetName("linux", "armv7"); err == nil {
		t.Fatal("expected unsupported arch error for agent")
	}
}

func TestRemoveStalePrev(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dockroll")
	prev := dest + ".prev"
	if err := os.WriteFile(prev, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	RemoveStalePrev(dest)
	if _, err := os.Stat(prev); !os.IsNotExist(err) {
		t.Fatalf("prev should be removed, stat err=%v", err)
	}
	RemoveStalePrev(dest) // missing file is fine
}

func TestRestartMarkerLifecycle(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "dockroll")
	if RestartPending(dest) {
		t.Fatal("marker should not exist initially")
	}
	if err := MarkRestartPending(dest); err != nil {
		t.Fatal(err)
	}
	if !RestartPending(dest) {
		t.Fatal("marker should exist after MarkRestartPending")
	}
	if _, err := os.Stat(dest + ".prev"); err != nil {
		t.Fatalf("marker path mismatch: %v", err)
	}
	RemoveStalePrev(dest)
	if RestartPending(dest) {
		t.Fatal("marker should be removed by RemoveStalePrev")
	}
}
