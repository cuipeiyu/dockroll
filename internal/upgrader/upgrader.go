// Package upgrader replaces the dockroll binary with a release asset from
// GitHub. It downloads the asset for the current platform, verifies its
// SHA-256 against the release's SHA256SUMS and swaps the binary atomically.
package upgrader

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// DefaultBinaryPath is the CLI install location written by install.sh.
	DefaultBinaryPath = "/usr/local/bin/dockroll"
	// DefaultAgentPath is the daemon install location written by install.sh.
	DefaultAgentPath = "/usr/local/bin/dockroll-agent"
	// DefaultReleasesBase is the GitHub releases URL of the project.
	DefaultReleasesBase = "https://github.com/cuipeiyu/dockroll/releases"
)

// Options configures an upgrade run.
type Options struct {
	CurrentVersion string       // version reported by the running binary
	Tag            string       // explicit release tag; empty means latest
	BinaryPath     string       // CLI binary to replace; default DefaultBinaryPath
	AgentPath      string       // agent binary to replace; default next to BinaryPath
	ReleasesBase   string       // override for tests; default DefaultReleasesBase
	GOOS, GOARCH   string       // platform override for tests; default runtime
	HTTPClient     *http.Client // optional client for downloads
}

// Result reports what Run did.
type Result struct {
	OldVersion string
	NewVersion string
	Updated    bool
	Path       string
	AgentPath  string
}

// AssetName returns the CLI release asset name for a platform.
func AssetName(goos, goarch string) (string, error) {
	return assetName("dockroll", goos, goarch)
}

// AgentAssetName returns the agent release asset name for a platform.
func AgentAssetName(goos, goarch string) (string, error) {
	return assetName("dockroll-agent", goos, goarch)
}

func assetName(prefix, goos, goarch string) (string, error) {
	switch goos {
	case "linux", "darwin":
	default:
		return "", fmt.Errorf("unsupported OS %q (releases cover linux and darwin)", goos)
	}
	switch goarch {
	case "amd64", "arm64":
	default:
		return "", fmt.Errorf("unsupported architecture %q (releases cover amd64 and arm64)", goarch)
	}
	return prefix + "-" + goos + "-" + goarch, nil
}

// RestartMarkerPath returns the path of the zero-byte restart marker written
// next to the binary. Its presence tells the running daemon that a newer
// binary is installed and that it should exit once active deployments finish.
func RestartMarkerPath(binaryPath string) string {
	if binaryPath == "" {
		binaryPath = DefaultBinaryPath
	}
	return binaryPath + ".prev"
}

// MarkRestartPending creates the restart marker after a binary swap.
func MarkRestartPending(binaryPath string) error {
	marker := RestartMarkerPath(binaryPath)
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return err
	}
	return os.WriteFile(marker, nil, 0o644)
}

// RestartPending reports whether the restart marker exists.
func RestartPending(binaryPath string) bool {
	fi, err := os.Stat(RestartMarkerPath(binaryPath))
	return err == nil && !fi.IsDir()
}

// RemoveStalePrev deletes the restart marker. The running daemon calls it on
// startup: after a restart it has picked up the new binary and the marker is
// no longer needed. Upgrades never keep a previous binary.
func RemoveStalePrev(binaryPath string) {
	_ = os.Remove(RestartMarkerPath(binaryPath))
}

// LatestTag resolves the newest release tag by following the redirect of
// <releasesBase>/latest (no GitHub API call, so no rate limit).
func LatestTag(ctx context.Context, hc *http.Client, releasesBase string) (string, error) {
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	client := *hc
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	u := strings.TrimRight(releasesBase, "/") + "/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("resolve latest release: %w", err)
	}
	defer resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode < 300 || resp.StatusCode >= 400 || loc == "" {
		return "", fmt.Errorf("resolve latest release: %s returned HTTP %d without a redirect", u, resp.StatusCode)
	}
	parsed, err := url.Parse(loc)
	if err != nil {
		return "", fmt.Errorf("resolve latest release: invalid redirect %q", loc)
	}
	tag := path.Base(strings.TrimRight(parsed.Path, "/"))
	if tag == "" || tag == "." || tag == "/" || tag == "latest" {
		return "", fmt.Errorf("resolve latest release: cannot read tag from %q", loc)
	}
	return tag, nil
}

// Run downloads, verifies and installs the target release binary.
func Run(ctx context.Context, opt Options) (*Result, error) {
	if opt.BinaryPath == "" {
		opt.BinaryPath = DefaultBinaryPath
	}
	if opt.AgentPath == "" {
		opt.AgentPath = filepath.Join(filepath.Dir(opt.BinaryPath), "dockroll-agent")
	}
	if opt.ReleasesBase == "" {
		opt.ReleasesBase = DefaultReleasesBase
	}
	if opt.GOOS == "" {
		opt.GOOS = runtime.GOOS
	}
	if opt.GOARCH == "" {
		opt.GOARCH = runtime.GOARCH
	}
	if opt.HTTPClient == nil {
		opt.HTTPClient = &http.Client{Timeout: 5 * time.Minute}
	}
	asset, err := AssetName(opt.GOOS, opt.GOARCH)
	if err != nil {
		return nil, err
	}
	agentAsset, err := AgentAssetName(opt.GOOS, opt.GOARCH)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(opt.ReleasesBase, "/")

	tag := strings.TrimSpace(opt.Tag)
	if tag == "" {
		ltx, cancel := context.WithTimeout(ctx, 30*time.Second)
		tag, err = LatestTag(ltx, opt.HTTPClient, base)
		cancel()
		if err != nil {
			return nil, err
		}
	}

	res := &Result{OldVersion: opt.CurrentVersion, NewVersion: tag, Path: opt.BinaryPath, AgentPath: opt.AgentPath}
	if opt.CurrentVersion == tag {
		return res, nil
	}

	tmpDir, err := os.MkdirTemp("", "dockroll-upgrade-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	downloadBase := base + "/download/" + url.PathEscape(tag)
	sumsURL := downloadBase + "/SHA256SUMS"

	sumsBody, err := fetchSmall(ctx, opt.HTTPClient, sumsURL)
	if err != nil {
		return nil, fmt.Errorf("download SHA256SUMS: %w", err)
	}
	sums := parseSums(sumsBody)
	targets := []struct {
		asset string
		dest  string
	}{
		{asset, opt.BinaryPath},
		{agentAsset, opt.AgentPath},
	}
	locals := make([]string, len(targets))
	for i, t := range targets {
		want := sums[t.asset]
		if want == "" {
			return nil, fmt.Errorf("SHA256SUMS has no entry for %s", t.asset)
		}
		local := filepath.Join(tmpDir, t.asset)
		if err := downloadFile(ctx, opt.HTTPClient, downloadBase+"/"+t.asset, local); err != nil {
			return nil, fmt.Errorf("download %s: %w", t.asset, err)
		}
		got, err := fileSHA256(local)
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(got, want) {
			return nil, fmt.Errorf("checksum mismatch for %s: got %s, want %s", t.asset, got, want)
		}
		locals[i] = local
	}
	// Both artifacts are downloaded and verified before either is replaced.
	for i, t := range targets {
		if err := replaceBinary(locals[i], t.dest); err != nil {
			return nil, fmt.Errorf("replace %s: %w", t.dest, err)
		}
	}
	res.Updated = true
	return res, nil
}

func fetchSmall(ctx context.Context, hc *http.Client, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", rawURL, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	return data, nil
}

func downloadFile(ctx context.Context, hc *http.Client, rawURL, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", rawURL, resp.StatusCode)
	}
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, resp.Body); err != nil {
		_ = f.Close()
		_ = os.Remove(dest)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(dest)
		return err
	}
	return nil
}

// parseSums parses sha256sum output lines ("<hex>  <name>").
func parseSums(data []byte) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || len(fields[0]) != 64 {
			continue
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		out[path.Base(name)] = strings.ToLower(fields[0])
	}
	return out
}

func fileSHA256(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// replaceBinary copies src next to dest and renames it over dest, so the swap
// is atomic and works even while the old binary is executing.
func replaceBinary(src, dest string) error {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := dest + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	syncErr := out.Sync()
	closeErr := out.Close()
	if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
