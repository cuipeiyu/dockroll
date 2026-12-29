// Package nginxconf manages full nginx configuration trees pushed as upload
// bundles. Each accepted push gets a working directory under nginx.root_dir.
// In managed mode the active directory is mounted at /etc/nginx in the
// dockroll-managed container; in host mode its contents are synced over the
// host /etc/nginx directory and the host nginx is reloaded. There is no release
// history or rollback: the previous directory is deleted after a successful
// switch.
package nginxconf

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/cuipeiyu/dockroll/internal/bundle"
	"github.com/cuipeiyu/dockroll/internal/config"
	"github.com/cuipeiyu/dockroll/internal/nginx"
)

// HostConfDir is the host nginx configuration directory written in host mode.
const HostConfDir = "/etc/nginx"

var (
	serviceRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	referencedUpRe   = regexp.MustCompile(`dockroll_[a-z0-9_]+`)
	reservedTopLevel = map[string]bool{"secrets": true}
)

// LiveServersFn returns the currently routed servers of a service.
type LiveServersFn func(ctx context.Context, service string) ([]nginx.Server, bool)

// Result reports the outcome of an applied nginx config push.
type Result struct {
	ID       string   `json:"id"`
	ActiveID string   `json:"active_id"`
	Checks   []string `json:"checks,omitempty"`
}

type Options struct {
	DataDir      string
	RootDir      string
	UploadsDir   string
	SecretsDir   string
	Image        string
	Keepalive    int
	MaxFails     int
	FailTimeout  int
	Nginx        config.Nginx
	Log          *slog.Logger
	LiveServers  LiveServersFn
	ServiceNames func(ctx context.Context) []string
	// Hook points overridden by tests.
	ValidateDir func(ctx context.Context, dir string) error
	SwitchDir   func(ctx context.Context, dir string) error
	ReloadNginx func(ctx context.Context) error
	CheckClient *http.Client
	CheckRetry  time.Duration
	WaitUp      func(ctx context.Context) error
}

type Manager struct {
	dataDir    string
	rootDir    string
	uploadsDir string
	secretsDir string
	stateDir   string
	image      string
	keepalive  int
	maxFails   int
	failout    int
	nc         config.Nginx
	log        *slog.Logger

	hostMode     bool
	hostConfDir  string
	liveServers  LiveServersFn
	serviceNames func(ctx context.Context) []string

	validateDir func(ctx context.Context, dir string) error
	switchDir   func(ctx context.Context, dir string) error
	reloadNginx func(ctx context.Context) error
	waitUp      func(ctx context.Context) error
	checkClient *http.Client
	checkRetry  time.Duration
}

func New(opt Options) *Manager {
	log := opt.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	m := &Manager{
		dataDir:      opt.DataDir,
		rootDir:      opt.RootDir,
		uploadsDir:   opt.UploadsDir,
		secretsDir:   opt.SecretsDir,
		stateDir:     filepath.Join(opt.DataDir, "state"),
		image:        opt.Image,
		keepalive:    opt.Keepalive,
		maxFails:     opt.MaxFails,
		failout:      opt.FailTimeout,
		nc:           opt.Nginx,
		log:          log,
		hostMode:     strings.EqualFold(strings.TrimSpace(opt.Nginx.Mode), "host"),
		hostConfDir:  HostConfDir,
		liveServers:  opt.LiveServers,
		serviceNames: opt.ServiceNames,
		reloadNginx:  opt.ReloadNginx,
		checkClient:  opt.CheckClient,
		checkRetry:   opt.CheckRetry,
	}
	if m.checkClient == nil {
		m.checkClient = &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		}
	}
	if m.checkRetry <= 0 {
		m.checkRetry = 8 * time.Second
	}
	m.validateDir = opt.ValidateDir
	if m.validateDir == nil {
		m.validateDir = m.dockerValidate
	}
	m.switchDir = opt.SwitchDir
	if m.switchDir == nil {
		if m.hostMode {
			m.switchDir = m.switchHost
		} else {
			m.switchDir = func(ctx context.Context, dir string) error {
				return nginx.SwitchManaged(ctx, m.nc, m.dataDir, dir)
			}
		}
	}
	m.waitUp = opt.WaitUp
	if m.waitUp == nil {
		m.waitUp = nil // skip waiting when no docker client is wired (tests)
	}
	return m
}

func (m *Manager) SetLive(servers LiveServersFn, names func(ctx context.Context) []string) {
	m.liveServers = servers
	m.serviceNames = names
}

// SetWaitUp wires the managed container readiness check.
func (m *Manager) SetWaitUp(fn func(ctx context.Context) error) { m.waitUp = fn }

// SetReloadNginx wires the host nginx reload used after syncing a tree into
// HostConfDir in host mode.
func (m *Manager) SetReloadNginx(fn func(ctx context.Context) error) { m.reloadNginx = fn }

func (m *Manager) SetSwitchDir(fn func(ctx context.Context, dir string) error) { m.switchDir = fn }

// Root returns the root directory holding per-push working directories.
func (m *Manager) Root() string       { return m.rootDir }
func (m *Manager) SecretsDir() string { return m.secretsDir }
func (m *Manager) UploadsDir() string { return m.uploadsDir }

func (m *Manager) statePath() string { return filepath.Join(m.stateDir, "nginx-active") }
func (m *Manager) metaDir() string   { return filepath.Join(m.uploadsDir, ".meta") }

// UploadDir returns the raw upload directory for a bundle id.
func (m *Manager) UploadDir(id string) string { return filepath.Join(m.uploadsDir, id) }

// MetaPath returns where the bundle-meta of an upload is stored (outside the
// raw upload directory).
func (m *Manager) MetaPath(id string) string { return filepath.Join(m.metaDir(), id+".json") }

func (m *Manager) verifiedPath(id string) string {
	return filepath.Join(m.metaDir(), id+".verified")
}

func (m *Manager) ActiveID() string {
	b, err := os.ReadFile(m.statePath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (m *Manager) ActiveDir() string {
	id := m.ActiveID()
	if id == "" {
		return ""
	}
	return filepath.Join(m.rootDir, id)
}

// ActiveUpstreamDir is the upstream directory of the active config tree. It is
// empty when no config is active yet (fresh host mode before the first push),
// so callers must not treat it as a relative path.
func (m *Manager) ActiveUpstreamDir() string {
	dir := m.ActiveDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "upstreams")
}

func (m *Manager) setActive(id string) error {
	if err := os.MkdirAll(m.stateDir, 0o755); err != nil {
		return err
	}
	tmp := m.statePath() + ".tmp"
	if err := os.WriteFile(tmp, []byte(id+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, m.statePath())
}

// Init prepares directories and ensures an active config directory exists. On
// a fresh install a minimal "initial" config tree (default nginx.conf and
// mime.types, empty upstreams) is created so the managed container can boot
// before the first push.
func (m *Manager) Init(ctx context.Context) error {
	for _, d := range []string{m.rootDir, m.uploadsDir, m.metaDir(), m.secretsDir, m.stateDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if err := os.Chmod(m.secretsDir, 0o700); err != nil {
		return err
	}
	if m.hostMode {
		// Host mode never writes /etc/nginx on daemon start; the first push
		// snapshots the current host config as its rollback source.
		return nil
	}
	if id := m.ActiveID(); id != "" {
		if _, err := os.Stat(filepath.Join(m.rootDir, id)); err == nil {
			return os.MkdirAll(filepath.Join(m.rootDir, id, "upstreams"), 0o755)
		}
	}
	const initial = "initial"
	dir := filepath.Join(m.rootDir, initial)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "upstreams"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "nginx.conf"), []byte(DefaultNginxConf), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "mime.types"), []byte(DefaultMimeTypes), 0o644); err != nil {
		return err
	}
	return m.setActive(initial)
}

// ValidateMeta checks nginx-specific constraints on a bundle before its upload
// content is accepted.
func (m *Manager) ValidateMeta(meta bundle.Meta) error {
	if _, err := os.Stat(m.verifiedPath(meta.ID)); err == nil {
		return fmt.Errorf("bundle %s was already verified; run add again to create a new bundle", meta.ID)
	}
	return m.validateMetaRules(meta)
}

func (m *Manager) validateMetaRules(meta bundle.Meta) error {
	if meta.Kind == "deploy" {
		if meta.Deploy == nil || strings.TrimSpace(meta.Deploy.Service) == "" {
			return errors.New("deploy bundle requires service name")
		}
		for _, f := range meta.Files {
			if f.Path == "docker-compose.yml" || f.Path == "compose.yml" {
				return nil
			}
		}
		return errors.New("deploy bundle must contain docker-compose.yml")
	}
	if meta.Kind != "nginx" {
		return fmt.Errorf("bundle kind %q is not nginx", meta.Kind)
	}
	hasConf := false
	for _, f := range meta.Files {
		top := strings.SplitN(f.Path, "/", 2)[0]
		if reservedTopLevel[top] {
			return fmt.Errorf("bundle path %q is reserved (secrets are managed via dockroll nginx secret put)", f.Path)
		}
		if f.Path == "nginx.conf" {
			hasConf = true
		}
		if strings.HasPrefix(f.Path, "upstreams/") {
			rest := strings.TrimPrefix(f.Path, "upstreams/")
			if strings.Contains(rest, "/") || !strings.HasSuffix(rest, ".conf") ||
				!serviceRe.MatchString(strings.TrimSuffix(rest, ".conf")) {
				return fmt.Errorf("upstream seed %q must be upstreams/<service>.conf", f.Path)
			}
		}
	}
	if !hasConf {
		for _, f := range meta.Files {
			if !strings.Contains(f.Path, "/") && strings.HasSuffix(f.Path, ".conf") {
				return fmt.Errorf("bundle has %q but no nginx.conf: put server configs under conf.d/*.conf or provide your own nginx.conf", f.Path)
			}
		}
	}
	return nil
}

// SaveUploadMeta stores a validated bundle-meta outside the raw upload dir and
// prepares a fresh upload directory for the content upload.
func (m *Manager) SaveUploadMeta(meta bundle.Meta) error {
	if err := m.ValidateMeta(meta); err != nil {
		return err
	}
	dir := m.UploadDir(meta.ID)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(m.metaDir(), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(m.MetaPath(meta.ID), data, 0o644); err != nil {
		return err
	}
	_ = os.Remove(m.verifiedPath(meta.ID))
	return nil
}

func (m *Manager) loadUploadMeta(id string) (bundle.Meta, error) {
	var meta bundle.Meta
	if !bundle.ValidID(id) {
		return meta, fmt.Errorf("invalid bundle id %q", id)
	}
	data, err := os.ReadFile(m.MetaPath(id))
	if err != nil {
		return meta, fmt.Errorf("bundle %s meta not found (send bundle-meta first)", id)
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return meta, fmt.Errorf("parse bundle meta: %w", err)
	}
	return meta, nil
}

// VerifyUpload extracts the uploaded archive into uploads/<id> and verifies
// every file against the stored bundle-meta. The raw upload directory is never
// modified by the daemon afterwards.
func (m *Manager) VerifyUpload(id string, body io.Reader) (bundle.Meta, error) {
	meta, err := m.loadUploadMeta(id)
	if err != nil {
		return meta, err
	}
	dir := m.UploadDir(id)
	if err := os.RemoveAll(dir); err != nil {
		return meta, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return meta, err
	}
	if err := bundle.ExtractAndVerify(meta, body, dir); err != nil {
		_ = os.RemoveAll(dir)
		return meta, err
	}
	if err := os.WriteFile(m.verifiedPath(id), []byte("ok\n"), 0o644); err != nil {
		return meta, err
	}
	return meta, nil
}

func (m *Manager) MarkVerified(id string) error {
	return os.WriteFile(m.verifiedPath(id), []byte("ok\n"), 0o644)
}

// ApplyUpload runs the (async) apply task after the upload was verified.
func (m *Manager) ApplyUpload(ctx context.Context, id string, checks []string) (*Result, error) {
	if _, err := os.Stat(m.verifiedPath(id)); err != nil {
		return nil, fmt.Errorf("bundle %s is not verified", id)
	}
	meta, err := m.loadUploadMeta(id)
	if err != nil {
		return nil, err
	}
	if err := meta.Validate(); err != nil {
		return nil, err
	}
	if err := m.validateMetaRules(meta); err != nil {
		return nil, err
	}
	uploadDir := m.UploadDir(id)
	targetDir := filepath.Join(m.rootDir, id)
	if err := os.RemoveAll(targetDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return nil, err
	}
	cleanupTarget := true
	defer func() {
		if cleanupTarget {
			_ = os.RemoveAll(targetDir)
		}
	}()

	if err := copyConfigTree(uploadDir, targetDir); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(targetDir, "nginx.conf")); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(filepath.Join(targetDir, "nginx.conf"), []byte(m.defaultNginxConf()), 0o644); err != nil {
			return nil, err
		}
	}
	if _, err := os.Stat(filepath.Join(targetDir, "mime.types")); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(filepath.Join(targetDir, "mime.types"), []byte(DefaultMimeTypes), 0o644); err != nil {
			return nil, err
		}
	}
	if err := m.generateUpstreams(ctx, uploadDir, targetDir); err != nil {
		return nil, err
	}
	if err := m.validateDir(ctx, targetDir); err != nil {
		return nil, fmt.Errorf("nginx -t rejected config %s: %w", id, err)
	}
	oldID := m.ActiveID()
	oldDir := m.ActiveDir()
	if oldDir != "" {
		if _, serr := os.Stat(oldDir); serr != nil {
			oldID, oldDir = "", ""
		}
	}
	if m.hostMode && oldDir == "" {
		// First host push: snapshot the config currently in /etc/nginx so a
		// failed switch can restore it.
		snap := filepath.Join(m.rootDir, "initial")
		_ = os.RemoveAll(snap)
		if serr := copyTree(m.hostConfDir, snap); serr == nil {
			oldID, oldDir = "initial", snap
		}
	}
	// revert switches back to the previous config dir. When it fails the
	// container may still be mounted on the candidate dir, so callers must
	// keep targetDir on disk instead of deleting a live bind mount.
	revert := func() error {
		if oldDir == "" {
			return errors.New("no previous active config directory")
		}
		if rerr := m.switchDir(ctx, oldDir); rerr != nil {
			return rerr
		}
		if m.waitUp != nil {
			_ = m.waitUp(ctx)
		}
		return nil
	}
	if err := m.switchDir(ctx, targetDir); err != nil {
		if rerr := revert(); rerr != nil {
			cleanupTarget = false
			return nil, fmt.Errorf("switch config %s: %w; reverting to %q also failed (%v); candidate kept at %s",
				id, err, oldID, rerr, targetDir)
		}
		return nil, err
	}
	if m.waitUp != nil {
		if err := m.waitUp(ctx); err != nil {
			if rerr := revert(); rerr != nil {
				cleanupTarget = false
				return nil, fmt.Errorf("nginx container did not come up with config %s: %w; reverting to %q also failed (%v); candidate kept at %s",
					id, err, oldID, rerr, targetDir)
			}
			return nil, fmt.Errorf("nginx container did not come up with config %s: %w; reverted to %q", id, err, oldID)
		}
	}
	for _, u := range checks {
		if err := m.runCheckWithRetry(ctx, u); err != nil {
			if rerr := revert(); rerr != nil {
				cleanupTarget = false
				return nil, fmt.Errorf("health check %s failed: %w; reverting to %q also failed (%v); candidate kept at %s",
					u, err, oldID, rerr, targetDir)
			}
			return nil, fmt.Errorf("health check %s failed: %w; reverted to %q", u, err, oldID)
		}
	}
	if err := m.setActive(id); err != nil {
		return nil, err
	}
	cleanupTarget = false
	if oldID != "" && oldID != id {
		_ = os.RemoveAll(filepath.Join(m.rootDir, oldID))
	}
	_ = os.RemoveAll(uploadDir)
	_ = os.Remove(m.MetaPath(id))
	_ = os.Remove(m.verifiedPath(id))
	return &Result{ID: id, ActiveID: id, Checks: checks}, nil
}

// copyConfigTree copies uploaded regular files into the working directory,
// skipping the top-level upstreams seeds directory (generated fresh) and any
// reserved directories.
func copyConfigTree(src, dst string) error {
	return filepath.WalkDir(src, func(cur string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, err := filepath.Rel(src, cur)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		top := strings.Split(filepath.ToSlash(rel), "/")[0]
		if top == "upstreams" || reservedTopLevel[top] {
			if d.IsDir() && rel == top {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", cur)
		}
		in, err := os.Open(cur)
		if err != nil {
			return err
		}
		defer in.Close()
		target := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		out, err := os.Create(target)
		if err != nil {
			return err
		}
		_, cerr := io.Copy(out, in)
		closeErr := out.Close()
		return errors.Join(cerr, closeErr)
	})
}

func (m *Manager) readSeeds(uploadDir string) (map[string][]byte, error) {
	seeds := map[string][]byte{}
	dir := filepath.Join(uploadDir, "upstreams")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return seeds, nil
		}
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".conf") {
			continue
		}
		svc := strings.TrimSuffix(e.Name(), ".conf")
		if !serviceRe.MatchString(svc) {
			return nil, fmt.Errorf("invalid upstream seed name %q", e.Name())
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		seeds[svc] = data
	}
	return seeds, nil
}

func (m *Manager) generateUpstreams(ctx context.Context, uploadDir, targetDir string) error {
	seeds, err := m.readSeeds(uploadDir)
	if err != nil {
		return err
	}
	upDir := filepath.Join(targetDir, "upstreams")
	if err := os.RemoveAll(upDir); err != nil {
		return err
	}
	if err := os.MkdirAll(upDir, 0o755); err != nil {
		return err
	}
	known := map[string]bool{}
	if m.serviceNames != nil {
		for _, s := range m.serviceNames(ctx) {
			if serviceRe.MatchString(s) {
				known[s] = true
			}
		}
	}
	all := map[string]bool{}
	for s := range seeds {
		all[s] = true
	}
	for s := range known {
		all[s] = true
	}
	services := make([]string, 0, len(all))
	for s := range all {
		services = append(services, s)
	}
	sort.Strings(services)
	var servers map[string][]nginx.Server
	if m.liveServers != nil {
		servers = map[string][]nginx.Server{}
		for _, svc := range services {
			if list, ok := m.liveServers(ctx, svc); ok && len(list) > 0 {
				servers[svc] = list
			}
		}
	}
	generatedUpstreamNames := map[string]bool{}
	for _, svc := range services {
		var content []byte
		if seed, ok := seeds[svc]; ok {
			content, err = nginx.ApplySeed(svc, seed, servers[svc])
			if err != nil {
				return err
			}
		} else {
			content = nginx.RenderUpstreamFile(svc, servers[svc], m.keepalive)
		}
		if err := os.WriteFile(filepath.Join(upDir, svc+".conf"), content, 0o644); err != nil {
			return err
		}
		generatedUpstreamNames[nginx.UpstreamName(svc)] = true
	}
	// Stub upstreams referenced by the config but never deployed: generate an
	// empty standard upstream so nginx -t passes (requests get 502 until the
	// service is deployed). The service name is derived heuristically from the
	// upstream suffix (underscores -> hyphens).
	refs := map[string]bool{}
	err = filepath.WalkDir(targetDir, func(cur string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			if cur == upDir {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".conf") {
			return nil
		}
		data, rerr := os.ReadFile(cur)
		if rerr != nil {
			return rerr
		}
		for _, name := range referencedUpRe.FindAllString(string(data), -1) {
			refs[name] = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	names := make([]string, 0, len(refs))
	for n := range refs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, up := range names {
		if generatedUpstreamNames[up] {
			continue
		}
		svc := strings.ReplaceAll(strings.TrimPrefix(up, "dockroll_"), "_", "-")
		if !serviceRe.MatchString(svc) {
			continue
		}
		if _, err := os.Stat(filepath.Join(upDir, svc+".conf")); err == nil {
			continue
		}
		content := nginx.RenderUpstreamFile(svc, nil, m.keepalive)
		if err := os.WriteFile(filepath.Join(upDir, svc+".conf"), content, 0o644); err != nil {
			return err
		}
		generatedUpstreamNames[up] = true
	}
	return nil
}

// switchHost syncs the candidate tree over the host nginx config directory and
// reloads host nginx.
func (m *Manager) switchHost(ctx context.Context, dir string) error {
	// The default host nginx.conf logs to /var/log/nginx; make sure the directory
	// exists even when the bundle ships its own nginx.conf.
	_ = os.MkdirAll("/var/log/nginx", 0o755)
	if err := replaceDir(dir, m.hostConfDir); err != nil {
		return fmt.Errorf("sync host nginx config: %w", err)
	}
	if m.reloadNginx == nil {
		return errors.New("host nginx reload is not wired")
	}
	if err := m.reloadNginx(ctx); err != nil {
		return fmt.Errorf("reload host nginx: %w", err)
	}
	return nil
}

// copyTree copies src recursively into dst (created if missing).
func copyTree(src, dst string) error {
	if err := filepath.WalkDir(src, func(cur string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, err := filepath.Rel(src, cur)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.Type()&os.ModeSymlink != 0 {
			link, lerr := os.Readlink(cur)
			if lerr != nil {
				return lerr
			}
			if lerr := os.MkdirAll(filepath.Dir(target), 0o755); lerr != nil {
				return lerr
			}
			_ = os.Remove(target)
			return os.Symlink(link, target)
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", cur)
		}
		in, err := os.Open(cur)
		if err != nil {
			return err
		}
		out, err := os.Create(target)
		if err != nil {
			in.Close()
			return err
		}
		_, cerr := io.Copy(out, in)
		closeErr := out.Close()
		in.Close()
		return errors.Join(cerr, closeErr)
	}); err != nil {
		return err
	}
	return os.Chmod(dst, 0o755)
}

// replaceDir swaps dst to hold a copy of src, keeping the old contents on disk
// only until the swap succeeded.
func replaceDir(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	newDir := dst + ".dockroll-new"
	oldDir := dst + ".dockroll-old"
	_ = os.RemoveAll(newDir)
	if err := copyTree(src, newDir); err != nil {
		_ = os.RemoveAll(newDir)
		return err
	}
	hadOld := false
	if _, err := os.Stat(dst); err == nil {
		_ = os.RemoveAll(oldDir)
		if err := os.Rename(dst, oldDir); err != nil {
			_ = os.RemoveAll(newDir)
			return err
		}
		hadOld = true
	}
	if err := os.Rename(newDir, dst); err != nil {
		if hadOld {
			_ = os.Rename(oldDir, dst)
		}
		_ = os.RemoveAll(newDir)
		return err
	}
	if hadOld {
		_ = os.RemoveAll(oldDir)
	}
	return nil
}

// dockerValidate runs `docker run --rm ... nginx -t` against a candidate tree.
func (m *Manager) dockerValidate(ctx context.Context, dir string) error {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	args := []string{"run", "--rm",
		"--entrypoint", "nginx",
		"-v", dir + ":/etc/nginx:ro",
		"-v", m.secretsDir + ":/etc/nginx-secrets:ro",
		m.image, "-t"}
	out, err := exec.CommandContext(cctx, "docker", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("nginx -t: %v: %s", err, truncate(strings.TrimSpace(string(out)), 800))
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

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
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// PutSecret writes a secret file (certificate key, htpasswd, ...) under the
// secrets directory with mode 0600. Content is never logged or stored in SQLite.
func (m *Manager) PutSecret(name string, r io.Reader) (int64, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.HasPrefix(name, "/") || strings.HasPrefix(name, "\\") {
		return 0, fmt.Errorf("invalid secret name %q", name)
	}
	segs := strings.Split(name, "/")
	segRe := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || !segRe.MatchString(seg) {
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

// ForgetUpload removes the upload metadata of a finished deploy bundle while
// keeping its content directory, which stays the service's project directory.
func (m *Manager) ForgetUpload(id string) {
	if !bundle.ValidID(id) {
		return
	}
	_ = os.Remove(m.MetaPath(id))
	_ = os.Remove(m.verifiedPath(id))
}

// DiscardUpload removes a bundle's upload content and metadata, used when an
// apply task failed so rejected uploads do not pile up on disk.
func (m *Manager) DiscardUpload(id string) {
	if !bundle.ValidID(id) {
		return
	}
	_ = os.RemoveAll(m.UploadDir(id))
	_ = os.Remove(m.MetaPath(id))
	_ = os.Remove(m.verifiedPath(id))
}

// PruneUploads deletes uploaded content directories that are no longer
// referenced by keepDirs (absolute paths) and have no pending upload metadata,
// e.g. deploy bundles from earlier deployments.
func (m *Manager) PruneUploads(keepDirs map[string]bool) {
	entries, err := os.ReadDir(m.uploadsDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() || name == ".meta" || !bundle.ValidID(name) {
			continue
		}
		if _, merr := os.Stat(m.MetaPath(name)); merr == nil {
			continue // upload not applied/queued yet
		}
		dir := filepath.Join(m.uploadsDir, name)
		if keepDirs[dir] {
			continue
		}
		_ = os.RemoveAll(dir)
	}
}

// ReconcileUploads drops upload metadata left behind by aborted uploads or
// interrupted tasks while keeping bundles that are still queued (pending) or
// in use as a project directory (keepDirs). Any metadata not referenced by a
// pending task is stale: the directory is kept only when it is a live workdir.
func (m *Manager) ReconcileUploads(pending, keepDirs map[string]bool) {
	entries, err := os.ReadDir(m.metaDir())
	if err == nil {
		for _, e := range entries {
			name := e.Name()
			base := strings.TrimSuffix(name, ".verified")
			base = strings.TrimSuffix(base, ".json")
			if !bundle.ValidID(base) || pending[base] {
				continue
			}
			if keepDirs[m.UploadDir(base)] {
				m.ForgetUpload(base)
			} else {
				m.DiscardUpload(base)
			}
		}
	}
	m.PruneUploads(keepDirs)
}

// Status summarises the active nginx config directory.
type Status struct {
	ActiveID  string `json:"active_id"`
	ActiveDir string `json:"active_dir"`
}

func (m *Manager) Status() Status {
	return Status{ActiveID: m.ActiveID(), ActiveDir: m.ActiveDir()}
}
