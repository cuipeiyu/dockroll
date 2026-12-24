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
	asset    string
	content  string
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
	mux.HandleFunc("/releases/download/"+fx.tag+"/"+fx.asset, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(fx.content))
	})
	mux.HandleFunc("/releases/download/"+fx.tag+"/SHA256SUMS", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(fx.sumsLine))
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestLatestTag(t *testing.T) {
	fx := &releaseFixture{tag: "v0.1.4", asset: "dockroll-linux-amd64", content: "x", sumsLine: ""}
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

func TestRunDownloadsVerifiesAndReplaces(t *testing.T) {
	newContent := "new-binary-bytes"
	fx := &releaseFixture{
		tag:      "v0.1.4",
		asset:    "dockroll-linux-amd64",
		content:  newContent,
		sumsLine: fmt.Sprintf("%s  dockroll-linux-amd64\n%s  dockroll-darwin-arm64\n", sha256Hex(newContent), strings.Repeat("0", 64)),
	}
	srv := newReleaseServer(t, fx)

	dir := t.TempDir()
	dest := filepath.Join(dir, "dockroll")
	if err := os.WriteFile(dest, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A stale .prev next to the binary is unrelated to Run; Run must not create one.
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
	if !res.Updated || res.OldVersion != "v0.1.3" || res.NewVersion != "v0.1.4" || res.Path != dest {
		t.Fatalf("result = %+v", res)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != newContent {
		t.Fatalf("binary content = %q", got)
	}
	fi, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v, want 0755", fi.Mode().Perm())
	}
	for _, leftover := range []string{dest + ".tmp", dest + ".prev"} {
		if _, err := os.Stat(leftover); err == nil {
			t.Fatalf("unexpected leftover %s", leftover)
		}
	}
	if atomic.LoadInt32(&fx.latest) != 1 {
		t.Fatalf("latest hits = %d", fx.latest)
	}
}

func TestRunChecksumMismatchLeavesBinary(t *testing.T) {
	fx := &releaseFixture{
		tag:      "v0.1.4",
		asset:    "dockroll-linux-amd64",
		content:  "new-binary-bytes",
		sumsLine: fmt.Sprintf("%s  dockroll-linux-amd64\n", strings.Repeat("a", 64)),
	}
	srv := newReleaseServer(t, fx)
	dest := filepath.Join(t.TempDir(), "dockroll")
	if err := os.WriteFile(dest, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Run(context.Background(), Options{
		CurrentVersion: "v0.1.3",
		BinaryPath:     dest,
		ReleasesBase:   srv.URL + "/releases",
		GOOS:           "linux",
		GOARCH:         "amd64",
		HTTPClient:     srv.Client(),
	})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
	got, _ := os.ReadFile(dest)
	if string(got) != "old-binary" {
		t.Fatalf("binary must be untouched, got %q", got)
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
	content := "pinned-binary"
	fx := &releaseFixture{
		tag:      "v2.0.0",
		asset:    "dockroll-darwin-arm64",
		content:  content,
		sumsLine: fmt.Sprintf("%s  dockroll-darwin-arm64\n", sha256Hex(content)),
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
	if string(got) != content {
		t.Fatalf("content = %q", got)
	}
}

func TestRunUnsupportedPlatform(t *testing.T) {
	if _, err := Run(context.Background(), Options{GOOS: "windows", GOARCH: "amd64"}); err == nil || !strings.Contains(err.Error(), "unsupported OS") {
		t.Fatalf("expected unsupported OS error, got %v", err)
	}
	if _, err := AssetName("linux", "armv7"); err == nil {
		t.Fatal("expected unsupported arch error")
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
