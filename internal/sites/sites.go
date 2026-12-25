// Package sites manages versioned nginx business configuration: each site is
// a tree of conf/ and static/ files published as immutable releases with a
// `current` symlink. Activation runs under the nginx transaction lock:
// switch symlink -> nginx -t -> reload (only when conf changed) -> optional
// HTTP checks -> commit, rolling back on any failure.
package sites

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"log/slog"
)

var (
	siteNameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	secretSegRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	constKeep    = 3
	maxFiles     = 50000
	maxTotalSize = int64(4 << 30)
)

// NginxController is the subset of *nginx.Manager the site manager needs.
type NginxController interface {
	WithLock(func() error) error
	Validate(ctx context.Context) error
	Reload(ctx context.Context) error
}

type Manager struct {
	root        string // sites root; nginx must include <root>/*/current/conf/*.conf
	secretsDir  string
	keep        int
	ng          NginxController
	log         *slog.Logger
	checkClient *http.Client
	now         func() time.Time

	// settle is a short pause after reload: `nginx -s reload` returns before
	// new workers finish binding, so the first request can hit the gap.
	settle time.Duration
	// checkRetry is how long a failing HTTP check is retried (covers worker
	// startup and backends warming up). Zero means a single attempt.
	checkRetry time.Duration
}

func New(root, secretsDir string, ng NginxController, log *slog.Logger) *Manager {
	return &Manager{
		root:       root,
		secretsDir: secretsDir,
		keep:       constKeep,
		ng:         ng,
		log:        log,
		checkClient: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				// Health checks are reachability probes; self-signed
				// certificates on the entry nginx are common.
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			},
		},
		now:        time.Now,
		settle:     150 * time.Millisecond,
		checkRetry: 8 * time.Second,
	}
}

func (m *Manager) keepCount() int {
	if m.keep > 0 {
		return m.keep
	}
	return constKeep
}

type manifestFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	Mode   string `json:"mode"`
}

type manifest struct {
	ID         string         `json:"id"`
	CreatedAt  string         `json:"created_at"`
	ConfHash   string         `json:"conf_hash"`
	StaticHash string         `json:"static_hash"`
	Files      []manifestFile `json:"files"`
}

// Result reports the outcome of a push or rollback.
type Result struct {
	Site     string   `json:"site"`
	Release  string   `json:"release"`
	Previous string   `json:"previous,omitempty"`
	Changed  bool     `json:"changed"`
	Reloaded bool     `json:"reloaded"`
	Checks   []string `json:"checks,omitempty"`
}

// ReleaseInfo describes one stored release of a site.
type ReleaseInfo struct {
	ID         string `json:"id"`
	CreatedAt  string `json:"created_at"`
	ConfHash   string `json:"conf_hash"`
	StaticHash string `json:"static_hash"`
	Current    bool   `json:"current"`
}

// SiteStatus describes a site on disk.
type SiteStatus struct {
	Site     string        `json:"site"`
	Current  string        `json:"current"`
	Previous string        `json:"previous,omitempty"`
	Releases []ReleaseInfo `json:"releases"`
}

func validSite(site string) bool { return siteNameRe.MatchString(site) }

// Push extracts the tar (or tar.gz) stream into a candidate release, then
// activates it. Identical content maps to the same release id and is a no-op
// when already current.
func (m *Manager) Push(ctx context.Context, site string, body io.Reader, checks []string) (*Result, error) {
	if !validSite(site) {
		return nil, fmt.Errorf("invalid site name %q (must match ^[a-z0-9][a-z0-9_-]{0,31}$)", site)
	}
	siteDir := filepath.Join(m.root, site)
	releasesDir := filepath.Join(siteDir, "releases")
	if err := os.MkdirAll(releasesDir, 0o755); err != nil {
		return nil, err
	}
	staging, err := os.MkdirTemp(releasesDir, ".staging-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)

	files, err := extractTar(body, staging)
	if err != nil {
		return nil, err
	}
	mf := buildManifest(files, m.now())
	manifestBytes, err := json.MarshalIndent(mf, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(staging, "manifest.json"), manifestBytes, 0o644); err != nil {
		return nil, err
	}
	target := filepath.Join(releasesDir, mf.ID)
	preExisting := false
	if _, statErr := os.Stat(target); statErr == nil {
		// Same content already stored: drop the staging copy.
		_ = os.RemoveAll(staging)
		preExisting = true
	} else if err := os.Rename(staging, target); err != nil {
		return nil, fmt.Errorf("store release %s: %w", mf.ID, err)
	}
	// os.MkdirTemp creates the staging directory 0700; nginx workers run as an
	// unprivileged user and must be able to traverse the release tree.
	if err := os.Chmod(target, 0o755); err != nil {
		if !preExisting {
			_ = os.RemoveAll(target)
		}
		return nil, err
	}

	var res *Result
	aerr := m.ng.WithLock(func() error {
		old, _ := currentRelease(siteDir)
		if old == mf.ID {
			res = &Result{Site: site, Release: mf.ID, Previous: readPrevious(siteDir), Changed: false}
			return nil
		}
		if err := setCurrent(siteDir, mf.ID); err != nil {
			return err
		}
		if err := m.ng.Validate(ctx); err != nil {
			_ = restoreCurrent(siteDir, old)
			return fmt.Errorf("nginx -t rejected release %s: %w", mf.ID, err)
		}
		needReload := old == ""
		if !needReload {
			if oldMf := readManifest(filepath.Join(releasesDir, old)); oldMf == nil || oldMf.ConfHash != mf.ConfHash {
				needReload = true
			}
		}
		if needReload {
			if err := m.ng.Reload(ctx); err != nil {
				_ = restoreCurrent(siteDir, old)
				return fmt.Errorf("nginx reload failed for release %s: %w", mf.ID, err)
			}
			m.waitSettle(ctx)
		}
		for _, u := range checks {
			if err := m.runCheckWithRetry(ctx, u); err != nil {
				_ = restoreCurrent(siteDir, old)
				_ = m.ng.Reload(ctx)
				m.waitSettle(ctx)
				return fmt.Errorf("health check %s failed: %w; rolled back to %q", u, err, old)
			}
		}
		_ = writePrevious(siteDir, old)
		m.prune(releasesDir, mf.ID, old)
		res = &Result{Site: site, Release: mf.ID, Previous: old, Changed: true, Reloaded: needReload, Checks: checks}
		return nil
	})
	if aerr != nil {
		// A rejected candidate must not stay behind as a dangling release
		// directory; it would pollute status counts and retention slots.
		if !preExisting {
			_ = os.RemoveAll(target)
		}
		return nil, aerr
	}
	return res, nil
}

// Rollback switches current back to the previous release, validating and
// reloading nginx. Repeating it toggles between the two most recent releases.
func (m *Manager) Rollback(ctx context.Context, site string) (*Result, error) {
	if !validSite(site) {
		return nil, fmt.Errorf("invalid site name %q", site)
	}
	siteDir := filepath.Join(m.root, site)
	releasesDir := filepath.Join(siteDir, "releases")
	var res *Result
	err := m.ng.WithLock(func() error {
		cur, _ := currentRelease(siteDir)
		prev := readPrevious(siteDir)
		if prev == "" {
			return errors.New("no previous release recorded for this site")
		}
		if _, err := os.Stat(filepath.Join(releasesDir, prev)); err != nil {
			return fmt.Errorf("previous release %q is missing on disk", prev)
		}
		if cur == prev {
			return fmt.Errorf("previous release %q is already current", prev)
		}
		if err := setCurrent(siteDir, prev); err != nil {
			return err
		}
		if err := m.ng.Validate(ctx); err != nil {
			_ = restoreCurrent(siteDir, cur)
			return fmt.Errorf("nginx -t rejected release %s: %w", prev, err)
		}
		if err := m.ng.Reload(ctx); err != nil {
			_ = restoreCurrent(siteDir, cur)
			return fmt.Errorf("nginx reload failed: %w", err)
		}
		m.waitSettle(ctx)
		_ = writePrevious(siteDir, cur)
		res = &Result{Site: site, Release: prev, Previous: cur, Changed: true, Reloaded: true}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// List returns status for every site under the sites root.
func (m *Manager) List() ([]SiteStatus, error) {
	entries, err := os.ReadDir(m.root)
	if err != nil {
		if os.IsNotExist(err) {
			return []SiteStatus{}, nil
		}
		return nil, err
	}
	out := []SiteStatus{}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		siteDir := filepath.Join(m.root, e.Name())
		if _, err := os.Stat(filepath.Join(siteDir, "releases")); err != nil {
			continue
		}
		cur, _ := currentRelease(siteDir)
		st := SiteStatus{Site: e.Name(), Current: cur, Previous: readPrevious(siteDir), Releases: []ReleaseInfo{}}
		rels, _ := os.ReadDir(filepath.Join(siteDir, "releases"))
		for _, r := range rels {
			if !r.IsDir() || strings.HasPrefix(r.Name(), ".") {
				continue
			}
			mf := readManifest(filepath.Join(siteDir, "releases", r.Name()))
			if mf == nil {
				continue // incomplete directory, not a stored release
			}
			st.Releases = append(st.Releases, ReleaseInfo{
				ID:         r.Name(),
				CreatedAt:  mf.CreatedAt,
				ConfHash:   mf.ConfHash,
				StaticHash: mf.StaticHash,
				Current:    r.Name() == cur,
			})
		}
		sort.Slice(st.Releases, func(i, j int) bool { return st.Releases[i].CreatedAt > st.Releases[j].CreatedAt })
		out = append(out, st)
	}
	return out, nil
}

// PutSecret writes a secret file (certificate key, htpasswd, ...) under the
// secrets directory with mode 0600. Content is never logged or stored in SQLite.
func (m *Manager) PutSecret(name string, r io.Reader) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
		return 0, fmt.Errorf("invalid secret name %q", name)
	}
	segs := strings.Split(name, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || !secretSegRe.MatchString(seg) {
			return 0, fmt.Errorf("invalid secret name %q (segments must match [A-Za-z0-9][A-Za-z0-9._-]*)", name)
		}
	}
	dest := filepath.Join(append([]string{m.secretsDir}, segs...)...)
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return 0, err
	}
	tmp := dest + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(f, io.LimitReader(r, 64<<20))
	closeErr := f.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return 0, err
	}
	return n, nil
}

// SecretsDir returns the configured secrets directory (for logs/status).
func (m *Manager) SecretsDir() string { return m.secretsDir }

// Root returns the sites root directory.
func (m *Manager) Root() string { return m.root }

func (m *Manager) waitSettle(ctx context.Context) {
	if m.settle <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(m.settle):
	}
}

// runCheckWithRetry retries a failing probe until checkRetry elapses: reloads
// are asynchronous and backends may need a moment to come up.
func (m *Manager) runCheckWithRetry(ctx context.Context, url string) error {
	deadline := time.Now().Add(m.checkRetry)
	var last error
	for {
		last = m.runCheck(ctx, url)
		if last == nil {
			return nil
		}
		if !time.Now().Before(deadline) || ctx.Err() != nil {
			return last
		}
		select {
		case <-ctx.Done():
			return last
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (m *Manager) runCheck(ctx context.Context, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := m.checkClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// --- release storage helpers ------------------------------------------------

func currentRelease(siteDir string) (string, error) {
	target, err := os.Readlink(filepath.Join(siteDir, "current"))
	if err != nil {
		return "", err
	}
	return filepath.Base(target), nil
}

func readPrevious(siteDir string) string {
	b, err := os.ReadFile(filepath.Join(siteDir, ".previous"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func writePrevious(siteDir, id string) error {
	tmp := filepath.Join(siteDir, ".previous.tmp")
	if err := os.WriteFile(tmp, []byte(id+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(siteDir, ".previous"))
}

// setCurrent atomically points <siteDir>/current at releases/<id>.
func setCurrent(siteDir, id string) error {
	tmp := filepath.Join(siteDir, ".current.tmp")
	_ = os.Remove(tmp)
	if err := os.Symlink(filepath.Join("releases", id), tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(siteDir, "current")); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func restoreCurrent(siteDir, old string) error {
	if old == "" {
		err := os.Remove(filepath.Join(siteDir, "current"))
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return setCurrent(siteDir, old)
}

func readManifest(releaseDir string) *manifest {
	b, err := os.ReadFile(filepath.Join(releaseDir, "manifest.json"))
	if err != nil {
		return nil
	}
	var mf manifest
	if json.Unmarshal(b, &mf) != nil {
		return nil
	}
	return &mf
}

func (m *Manager) prune(releasesDir, cur, prev string) {
	rels, err := os.ReadDir(releasesDir)
	if err != nil {
		return
	}
	type rel struct{ id, created string }
	var list []rel
	for _, r := range rels {
		if !r.IsDir() || strings.HasPrefix(r.Name(), ".") {
			continue
		}
		mf := readManifest(filepath.Join(releasesDir, r.Name()))
		if mf == nil {
			// Not a complete release (leftover from an interrupted push):
			// drop it instead of letting it consume a retention slot.
			_ = os.RemoveAll(filepath.Join(releasesDir, r.Name()))
			continue
		}
		list = append(list, rel{r.Name(), mf.CreatedAt})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].created > list[j].created })
	limit := m.keepCount()
	keep := map[string]bool{}
	if cur != "" {
		keep[cur] = true
	}
	if prev != "" {
		keep[prev] = true
	}
	for _, r := range list {
		if keep[r.id] {
			continue
		}
		if len(keep) < limit {
			keep[r.id] = true
			continue
		}
		_ = os.RemoveAll(filepath.Join(releasesDir, r.id))
	}
}

// --- extraction and hashing -------------------------------------------------

// extractTar unpacks a tar/tar.gz stream into dest. Only regular files under
// conf/ and static/ are accepted; absolute paths, `..`, links and devices are
// rejected.
func extractTar(r io.Reader, dest string) ([]manifestFile, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var tr *tar.Reader
	magic, _ := br.Peek(2)
	if len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("read gzip stream: %w", err)
		}
		defer gz.Close()
		tr = tar.NewReader(gz)
	} else {
		tr = tar.NewReader(br)
	}
	var files []manifestFile
	var total int64
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar: %w", err)
		}
		name := strings.TrimPrefix(hdr.Name, "./")
		name = path.Clean(name)
		if name == "." || name == "conf" || name == "static" {
			if hdr.Typeflag == tar.TypeDir {
				continue
			}
			return nil, fmt.Errorf("entry %q must be inside conf/ or static/", hdr.Name)
		}
		if name == ".." || strings.HasPrefix(name, "../") || strings.HasPrefix(name, "/") {
			return nil, fmt.Errorf("entry %q escapes the release directory", hdr.Name)
		}
		if !strings.HasPrefix(name, "conf/") && !strings.HasPrefix(name, "static/") {
			return nil, fmt.Errorf("entry %q is outside conf/ and static/ (only those trees are allowed)", hdr.Name)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("entry %q is not a regular file (type %d); links and specials are rejected", hdr.Name, hdr.Typeflag)
		}
		if len(files) >= maxFiles {
			return nil, fmt.Errorf("too many files in release (limit %d)", maxFiles)
		}
		total += hdr.Size
		if total > maxTotalSize {
			return nil, fmt.Errorf("release too large (limit %d bytes)", maxTotalSize)
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(f, h), tr)
		closeErr := f.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			return nil, err
		}
		if n != hdr.Size {
			return nil, fmt.Errorf("entry %q truncated", hdr.Name)
		}
		files = append(files, manifestFile{
			Path:   name,
			SHA256: hex.EncodeToString(h.Sum(nil)),
			Size:   n,
			Mode:   "0644",
		})
	}
	if len(files) == 0 {
		return nil, errors.New("release is empty: add files under conf/ or static/")
	}
	return files, nil
}

func buildManifest(files []manifestFile, now time.Time) manifest {
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	all := sha256.New()
	conf := sha256.New()
	st := sha256.New()
	hasConf, hasStatic := false, false
	for _, f := range files {
		line := f.Path + "\x00" + f.SHA256 + "\x00" + f.Mode + "\n"
		all.Write([]byte(line))
		if strings.HasPrefix(f.Path, "conf/") {
			conf.Write([]byte(line))
			hasConf = true
		} else {
			st.Write([]byte(line))
			hasStatic = true
		}
	}
	mf := manifest{
		ID:        hex.EncodeToString(all.Sum(nil))[:12],
		CreatedAt: now.UTC().Format(time.RFC3339Nano),
		Files:     files,
	}
	if hasConf {
		mf.ConfHash = hex.EncodeToString(conf.Sum(nil))[:16]
	}
	if hasStatic {
		mf.StaticHash = hex.EncodeToString(st.Sum(nil))[:16]
	}
	return mf
}
