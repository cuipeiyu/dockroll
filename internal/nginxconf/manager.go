// Package nginxconf manages uploaded nginx configuration and deployment
// bundles. Each accepted push gets a working directory under nginx.root_dir.
// In managed mode the active directory is mounted at /etc/nginx in the
// dockroll-managed container; in host mode its contents are synced over the
// host /etc/nginx directory and the host nginx is reloaded.
//
// There is no release history and no rollback command: the previous directory
// is deleted after a successful switch, and failures restore the previous
// config in place.
//
// Development notes:
//   - Upstream files: only the server lines between the dockroll:begin/end
//     markers are owned by dockroll. Everything outside the markers (upstream
//     header, keepalive, user server lines) must be preserved byte for byte.
//   - A bundle id is the archive digest ("sha1:<40 hex>"); VerifyUpload checks
//     the archive against the digest selected by the id prefix. Legacy random
//     ids carry no digest and skip that check.
//   - The colon in a digest id never reaches an on-disk path: directory and
//     metadata names replace it with "-" (idDir / idFromDir), because a colon
//     breaks docker's "-v host:container" bind-mount parsing.
//   - Nginx bundles reuse the per-bundle metadata path and apply markers.
//     Deploy metadata is scoped by submission id because multiple intentional
//     releases can share the same content-addressed bundle directory.
//   - All top-level directories are copied verbatim except the top-level
//     upstreams/ seed directory, which is regenerated on every push.
package nginxconf

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/cuipeiyu/dockroll/internal/bundle"
	"github.com/cuipeiyu/dockroll/internal/config"
	"github.com/cuipeiyu/dockroll/internal/docker"
	"github.com/cuipeiyu/dockroll/internal/nginx"
)

// HostConfDir is the host nginx configuration directory written in host mode.
const HostConfDir = "/etc/nginx"

var (
	serviceRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	referencedUpRe = regexp.MustCompile(`dockroll_[a-z0-9_]+`)
)

// LiveServersFn returns the currently routed servers of a service.
type LiveServersFn func(ctx context.Context, service string) ([]nginx.Server, bool)

// Result reports the outcome of an applied nginx config push.
type Result struct {
	ID       string `json:"id"`
	ActiveID string `json:"active_id"`
}

type Options struct {
	DataDir     string
	RootDir     string
	UploadsDir  string
	Image       string
	Keepalive   int
	MaxFails    int
	FailTimeout int
	Nginx       config.Nginx
	// DockerHost is the Docker endpoint the daemon is configured to use; it
	// is exported to `docker run ... nginx -t` so the validation container
	// talks to the same daemon as the HTTP client.
	DockerHost   string
	Log          *slog.Logger
	LiveServers  LiveServersFn
	ServiceNames func(ctx context.Context) []string
	// Hook points overridden by tests.
	ValidateDir func(ctx context.Context, dir string) error
	SwitchDir   func(ctx context.Context, dir string) error
	ReloadNginx func(ctx context.Context) error
	WaitUp      func(ctx context.Context) error
}

type Manager struct {
	dataDir    string
	rootDir    string
	uploadsDir string
	stateDir   string
	image      string
	keepalive  int
	maxFails   int
	failout    int
	nc         config.Nginx
	dockerHost string
	log        *slog.Logger

	hostMode     bool
	hostConfDir  string
	liveServers  LiveServersFn
	serviceNames func(ctx context.Context) []string

	validateDir func(ctx context.Context, dir string) error
	switchDir   func(ctx context.Context, dir string) error
	reloadNginx func(ctx context.Context) error
	waitUp      func(ctx context.Context) error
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
		stateDir:     filepath.Join(opt.DataDir, "state"),
		image:        opt.Image,
		keepalive:    opt.Keepalive,
		maxFails:     opt.MaxFails,
		failout:      opt.FailTimeout,
		nc:           opt.Nginx,
		dockerHost:   opt.DockerHost,
		log:          log,
		hostMode:     strings.EqualFold(strings.TrimSpace(opt.Nginx.Mode), "host"),
		hostConfDir:  HostConfDir,
		liveServers:  opt.LiveServers,
		serviceNames: opt.ServiceNames,
		reloadNginx:  opt.ReloadNginx,
	}
	m.validateDir = opt.ValidateDir
	if m.validateDir == nil {
		if m.hostMode {
			m.validateDir = m.hostValidate
		} else {
			m.validateDir = m.dockerValidate
		}
	}
	m.switchDir = opt.SwitchDir
	if m.switchDir == nil {
		if m.hostMode {
			m.switchDir = m.switchHost
		} else {
			m.switchDir = func(ctx context.Context, dir string) error {
				return nginx.SwitchManaged(ctx, m.nc, m.dataDir, dir, m.dockerHost)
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
func (m *Manager) UploadsDir() string { return m.uploadsDir }

func (m *Manager) statePath() string { return filepath.Join(m.stateDir, "nginx-active") }
func (m *Manager) metaDir() string   { return filepath.Join(m.uploadsDir, ".meta") }

// idDir is the filesystem-safe directory name of a bundle id. Digest ids
// carry an algorithm prefix ("sha1:<hex>"); a colon in a path is both illegal
// on some filesystems and breaks docker's "-v host:container" bind-mount
// parsing, so the colon is replaced with "-" for on-disk names. The id itself
// (the API/CLI identity) keeps the colon.
func idDir(id string) string {
	return strings.ReplaceAll(id, ":", "-")
}

// idFromDir reverses idDir: it returns the bundle id an on-disk name belongs
// to. Legacy ids without a digest prefix are returned unchanged; names that
// are not valid bundle ids are rejected.
func idFromDir(name string) (string, bool) {
	if i := strings.Index(name, "-"); i > 0 {
		switch name[:i] {
		case "sha1", "sha256":
			// On-disk names of digest ids carry a dash where the id has its
			// colon; undo that before validating. Anything else is a legacy
			// id and must not be remapped.
			id := name[:i] + ":" + name[i+1:]
			if bundle.ValidID(id) {
				return id, true
			}
		}
	}
	if bundle.ValidID(name) {
		return name, true
	}
	return "", false
}

// UploadDir returns the raw upload directory for a bundle id.
func (m *Manager) UploadDir(id string) string { return filepath.Join(m.uploadsDir, idDir(id)) }

// MetaPath returns where the bundle-meta of an upload is stored (outside the
// raw upload directory).
func (m *Manager) MetaPath(id string) string { return filepath.Join(m.metaDir(), idDir(id)+".json") }

func (m *Manager) uploadMetaPath(id, submissionID string) string {
	if submissionID == "" {
		return m.MetaPath(id)
	}
	return filepath.Join(m.metaDir(), idDir(id)+".submission-"+submissionID+".json")
}

func (m *Manager) hasUploadMeta(id string) bool {
	if _, err := os.Stat(m.MetaPath(id)); err == nil {
		return true
	}
	matches, err := filepath.Glob(filepath.Join(m.metaDir(), idDir(id)+".submission-*.json"))
	return err == nil && len(matches) > 0
}

func (m *Manager) verifiedPath(id string) string {
	return filepath.Join(m.metaDir(), idDir(id)+".verified")
}

func (m *Manager) queuedPath(id string) string {
	return filepath.Join(m.metaDir(), idDir(id)+".queued")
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
	return filepath.Join(m.rootDir, idDir(id))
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
	for _, d := range []string{m.rootDir, m.uploadsDir, m.metaDir(), m.stateDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if m.hostMode {
		// Host mode never writes /etc/nginx on daemon start; the first push
		// snapshots the current host config as its rollback source.
		return nil
	}
	if id := m.ActiveID(); id != "" {
		if _, err := os.Stat(filepath.Join(m.rootDir, idDir(id))); err == nil {
			return os.MkdirAll(filepath.Join(m.rootDir, idDir(id), "upstreams"), 0o755)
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

// ValidateMeta checks bundle constraints and rejects content already marked
// verified before accepting another upload.
func (m *Manager) ValidateMeta(meta bundle.Meta) error {
	if _, err := os.Stat(m.verifiedPath(meta.ID)); err == nil {
		return fmt.Errorf("bundle %s was already verified; run add again to create a new bundle", meta.ID)
	}
	return m.ValidateMetaRules(meta)
}

// ValidateMetaRules checks kind-specific bundle requirements without
// considering whether this content id has already been verified.
func (m *Manager) ValidateMetaRules(meta bundle.Meta) error {
	if err := meta.Validate(); err != nil {
		return err
	}
	return m.validateMetaRules(meta)
}

func (m *Manager) validateMetaRules(meta bundle.Meta) error {
	if meta.Kind == "deploy" {
		// The service name is derived from the compose file on the daemon
		// side (single service, or x-dockroll.service when several); a deploy
		// bundle only has to carry a compose file.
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

// BundlePresent reports whether the daemon already holds the uploaded
// content for this bundle id (i.e. the same archive was uploaded before).
// The upload directory must exist and be non-empty; the metadata file may be
// absent (deploy bundles drop their meta after the deploy finishes while the
// directory remains the service workdir).
func (m *Manager) BundlePresent(id string) bool {
	if !bundle.ValidID(id) {
		return false
	}
	dir := m.UploadDir(id)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return false
	}
	if _, err := os.Stat(m.verifiedPath(id)); err == nil {
		return true
	}
	if m.hasUploadMeta(id) {
		return false
	}
	return true
}

// ReuseExisting resets a bundle that is already present on disk so it can be
// processed again without re-uploading: it stores the incoming meta (without
// touching the uploaded content) and clears the per-bundle apply markers.
// For nginx bundles the bundle is marked verified so the background scanner
// queues a fresh nginx-apply task; deploy bundles are queued by the server.
func (m *Manager) ReuseExisting(meta bundle.Meta) error {
	if err := m.validateMetaRules(meta); err != nil {
		return err
	}
	if err := os.MkdirAll(m.metaDir(), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	submissionID := meta.SubmissionID
	if meta.Kind != "deploy" {
		submissionID = ""
	}
	if err := os.WriteFile(m.uploadMetaPath(meta.ID, submissionID), data, 0o644); err != nil {
		return err
	}
	_ = os.Remove(m.queuedPath(meta.ID))
	_ = os.Remove(m.verifiedPath(meta.ID))
	if meta.Kind == "nginx" {
		if err := m.MarkVerified(meta.ID); err != nil {
			return err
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
	if meta.Kind == "nginx" {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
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
	submissionID := meta.SubmissionID
	if meta.Kind != "deploy" {
		submissionID = ""
	}
	if err := os.WriteFile(m.uploadMetaPath(meta.ID, submissionID), data, 0o644); err != nil {
		return err
	}
	_ = os.Remove(m.verifiedPath(meta.ID))
	return nil
}

func (m *Manager) loadUploadMeta(id string) (bundle.Meta, error) {
	return m.loadUploadMetaFor(id, "")
}

func (m *Manager) loadUploadMetaFor(id, submissionID string) (bundle.Meta, error) {
	var meta bundle.Meta
	if !bundle.ValidID(id) {
		return meta, fmt.Errorf("invalid bundle id %q", id)
	}
	data, err := os.ReadFile(m.uploadMetaPath(id, submissionID))
	if err != nil {
		return meta, fmt.Errorf("bundle %s meta not found (send bundle-meta first)", id)
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return meta, fmt.Errorf("parse bundle meta: %w", err)
	}
	return meta, nil
}

// VerifyUpload extracts the uploaded archive into uploads/<id> and verifies
// every file against the stored bundle-meta. When the id carries an algorithm
// prefix (sha1:<hex>, sha256:<hex>) the archive bytes are also verified with
// that digest (see bundle.VerifyArchiveDigest). The raw upload directory is
// never modified by the daemon afterwards.
func (m *Manager) VerifyUpload(id string, body io.Reader) (bundle.Meta, error) {
	return m.VerifyUploadFor(id, "", body)
}

// VerifyUploadFor verifies an upload using metadata scoped to one submission.
// Deploy submissions share content-addressed bundle directories, so their
// metadata must not be overwritten by a concurrent intentional push.
func (m *Manager) VerifyUploadFor(id, submissionID string, body io.Reader) (bundle.Meta, error) {
	meta, err := m.loadUploadMetaFor(id, submissionID)
	if err != nil {
		return meta, err
	}
	scheme, want, derr := bundle.DigestScheme(id)
	if derr != nil {
		return meta, derr
	}
	var h hash.Hash
	switch scheme {
	case "sha1":
		h = sha1.New()
	case "sha256":
		h = sha256.New()
	}
	var stream io.Reader = body
	if h != nil {
		stream = io.TeeReader(body, h)
	}
	dir := m.UploadDir(id)
	if err := os.RemoveAll(dir); err != nil {
		return meta, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return meta, err
	}
	if err := bundle.ExtractAndVerify(meta, stream, dir); err != nil {
		_ = os.RemoveAll(dir)
		return meta, err
	}
	if h != nil {
		// Drain any trailing bytes (gzip trailer/padding) so the digest covers
		// the whole archive, not only what the tar reader consumed.
		_, _ = io.Copy(io.Discard, stream)
		if got := hex.EncodeToString(h.Sum(nil)); got != want {
			_ = os.RemoveAll(dir)
			return meta, fmt.Errorf("archive %s digest mismatch: id says %s, archive is %s", scheme, want, got)
		}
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
func (m *Manager) ApplyUpload(ctx context.Context, id string) (*Result, error) {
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
	targetDir := filepath.Join(m.rootDir, idDir(id))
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
	if err := m.setActive(id); err != nil {
		return nil, err
	}
	cleanupTarget = false
	if oldID != "" && oldID != id {
		_ = os.RemoveAll(filepath.Join(m.rootDir, idDir(oldID)))
	}
	_ = os.RemoveAll(uploadDir)
	_ = os.Remove(m.MetaPath(id))
	_ = os.Remove(m.verifiedPath(id))
	_ = os.Remove(m.queuedPath(id))
	return &Result{ID: id, ActiveID: id}, nil
}

// copyConfigTree copies uploaded regular files into the working directory,
// skipping the top-level upstreams seeds directory (generated fresh).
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
		if top == "upstreams" {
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
// Used in managed mode only; host mode validates with the host nginx binary
// (see hostValidate) so a host deployment does not depend on pulling a
// container image just to syntax-check its config.
func (m *Manager) dockerValidate(ctx context.Context, dir string) error {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	args := []string{"run", "--rm",
		"--entrypoint", "nginx",
		"-v", dir + ":/etc/nginx:ro",
		m.image, "-t"}
	cmd := exec.CommandContext(cctx, "docker", args...)
	cmd.Env = docker.EnvWithHost(m.dockerHost)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("nginx -t: %v: %s", err, truncate(strings.TrimSpace(string(out)), 800))
	}
	return nil
}

// hostValidate syntax-checks a candidate tree with the host nginx binary,
// pointing it at the candidate nginx.conf and prefix so it does not touch the
// live /etc/nginx config. The host binary must exist in host mode; the
// daemon refuses to start in host mode without it.
func (m *Manager) hostValidate(ctx context.Context, dir string) error {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	validationDir, err := prepareHostValidationTree(dir)
	if err != nil {
		return fmt.Errorf("prepare nginx config for validation: %w", err)
	}
	defer os.RemoveAll(validationDir)
	cmd := exec.CommandContext(cctx, "nginx", "-t", "-p", validationDir+"/", "-c", validationDir+"/nginx.conf")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("nginx -t: %v: %s", err, truncate(strings.TrimSpace(string(out)), 800))
	}
	return nil
}

func prepareHostValidationTree(dir string) (string, error) {
	validationDir, err := os.MkdirTemp("", "dockroll-nginx-validate-")
	if err != nil {
		return "", err
	}
	if err := copyTree(dir, validationDir); err != nil {
		_ = os.RemoveAll(validationDir)
		return "", err
	}
	err = filepath.WalkDir(validationDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !entry.Type().IsRegular() {
			return nil
		}
		if entry.Name() != "nginx.conf" && !strings.HasSuffix(entry.Name(), ".conf") {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		content = bytes.ReplaceAll(content, []byte(HostConfDir+"/"), []byte(validationDir+"/"))
		return os.WriteFile(path, content, 0o644)
	})
	if err != nil {
		_ = os.RemoveAll(validationDir)
		return "", err
	}
	return validationDir, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// ForgetUpload removes the upload metadata of a finished deploy bundle while
// keeping its content directory, which stays the service's project directory.
func (m *Manager) ForgetUpload(id string) {
	if !bundle.ValidID(id) {
		return
	}
	m.removeUploadMetas(id)
	_ = os.Remove(m.verifiedPath(id))
	_ = os.Remove(m.queuedPath(id))
}

// ForgetSubmissionUpload removes one deployment submission's metadata while
// preserving its content directory for a running service or retry record.
func (m *Manager) ForgetSubmissionUpload(id, submissionID string) {
	if !bundle.ValidID(id) {
		return
	}
	_ = os.Remove(m.uploadMetaPath(id, submissionID))
}

// DiscardUpload removes a bundle's upload content and metadata, used when an
// apply task failed so rejected uploads do not pile up on disk.
func (m *Manager) DiscardUpload(id string) {
	if !bundle.ValidID(id) {
		return
	}
	_ = os.RemoveAll(m.UploadDir(id))
	m.removeUploadMetas(id)
	_ = os.Remove(m.verifiedPath(id))
	_ = os.Remove(m.queuedPath(id))
}

func (m *Manager) removeUploadMetas(id string) {
	_ = os.Remove(m.MetaPath(id))
	matches, err := filepath.Glob(filepath.Join(m.metaDir(), idDir(id)+".submission-*.json"))
	if err != nil {
		return
	}
	for _, path := range matches {
		_ = os.Remove(path)
	}
}

// ClaimVerifiedUploads claims verified nginx uploads that have not been
// enqueued yet and returns their metadata. Claiming writes a .queued marker
// so concurrent scans never enqueue the same bundle twice. Deploy bundles are
// skipped: their task is created by the upload handler.
func (m *Manager) ClaimVerifiedUploads() []bundle.Meta {
	entries, err := os.ReadDir(m.metaDir())
	if err != nil {
		return nil
	}
	var out []bundle.Meta
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".verified") {
			continue
		}
		id := strings.TrimSuffix(name, ".verified")
		if !bundle.ValidID(id) {
			continue
		}
		if _, err := os.Stat(m.queuedPath(id)); err == nil {
			continue
		}
		meta, err := m.loadUploadMeta(id)
		if err != nil || meta.Kind != "nginx" {
			continue
		}
		if err := meta.Validate(); err != nil {
			continue
		}
		if err := m.validateMetaRules(meta); err != nil {
			continue
		}
		f, err := os.OpenFile(m.queuedPath(id), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			continue
		}
		_ = f.Close()
		out = append(out, meta)
	}
	return out
}

// UnclaimUpload removes the queued marker after enqueueing failed so the next
// scan can retry.
func (m *Manager) UnclaimUpload(id string) {
	if bundle.ValidID(id) {
		_ = os.Remove(m.queuedPath(id))
	}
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
		if !e.IsDir() || name == ".meta" {
			continue
		}
		id, ok := idFromDir(name)
		if !ok {
			continue
		}
		if m.hasUploadMeta(id) {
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
			base = strings.TrimSuffix(base, ".queued")
			base = strings.TrimSuffix(base, ".json")
			if i := strings.LastIndex(base, ".submission-"); i >= 0 &&
				bundle.ValidSubmissionID(base[i+len(".submission-"):]) {
				base = base[:i]
			}
			id, ok := idFromDir(base)
			if !ok || pending[id] {
				continue
			}
			if keepDirs[m.UploadDir(id)] {
				m.ForgetUpload(id)
			} else {
				m.DiscardUpload(id)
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
