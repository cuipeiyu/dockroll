package nginxconf

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/cuipeiyu/dockroll/internal/bundle"
	"github.com/cuipeiyu/dockroll/internal/config"
	"github.com/cuipeiyu/dockroll/internal/nginx"
)

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newTestManager(t *testing.T, extra func(o *Options)) (*Manager, *[]string) {
	t.Helper()
	tmp := t.TempDir()
	var switched []string
	opt := Options{
		DataDir:     tmp,
		RootDir:     filepath.Join(tmp, "nginx"),
		UploadsDir:  filepath.Join(tmp, "uploads"),
		Image:       "nginx:stable-alpine",
		Keepalive:   16,
		MaxFails:    2,
		FailTimeout: 10,
		ValidateDir: func(ctx context.Context, dir string) error { return nil },
		SwitchDir: func(ctx context.Context, dir string) error {
			switched = append(switched, filepath.Base(dir))
			return nil
		},
		LiveServers: func(ctx context.Context, svc string) ([]nginx.Server, bool) {
			if svc == "admin-server" {
				return []nginx.Server{{Addr: "10.0.0.5:80", MaxFails: 2, FailTimeout: 10}}, true
			}
			if svc == "client-server" {
				return []nginx.Server{{Addr: "10.0.0.6:80", MaxFails: 2, FailTimeout: 10}}, true
			}
			return nil, false
		},
		ServiceNames: func(ctx context.Context) []string { return []string{"admin-server"} },
	}
	if extra != nil {
		extra(&opt)
	}
	m := New(opt)
	if err := m.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m, &switched
}

func stageUpload(t *testing.T, m *Manager, files map[string]string) bundle.Meta {
	t.Helper()
	tmp := t.TempDir()
	bundleDir := filepath.Join(tmp, "bundle")
	metaPath := filepath.Join(tmp, "bundle-meta")
	var srcs []string
	for rel, content := range files {
		p := filepath.Join(tmp, "src", filepath.FromSlash(rel))
		writeFile(t, p, content)
		srcs = append(srcs, p)
	}
	// Flatten-check: AddTo stores by basename, so stage through a synthetic
	// source tree with bundle paths rebuilt via a folder if needed.
	_ = srcs
	meta := bundle.Meta{ID: bundle.NewID(), Kind: "nginx", CreatedAt: time.Now().UTC().Format(time.RFC3339)}
	var filesList []bundle.File
	for rel, content := range files {
		dst := filepath.Join(bundleDir, filepath.FromSlash(rel))
		writeFile(t, dst, content)
		meta.Files = append(meta.Files, bundle.File{Path: rel, Size: int64(len(content)), SHA256: sha256Hex(content)})
		_ = metaPath
	}
	filesList = meta.Files
	_ = filesList
	var archive bytes.Buffer
	if err := bundle.WriteArchive(bundleDir, meta, &archive); err != nil {
		t.Fatal(err)
	}
	if err := m.SaveUploadMeta(meta); err != nil {
		t.Fatal(err)
	}
	if _, err := m.VerifyUpload(meta.ID, bytes.NewReader(archive.Bytes())); err != nil {
		t.Fatal(err)
	}
	return meta
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestInitCreatesInitialActiveDir(t *testing.T) {
	m, _ := newTestManager(t, nil)
	if m.ActiveID() != "initial" {
		t.Fatalf("active id = %q", m.ActiveID())
	}
	data, err := os.ReadFile(filepath.Join(m.ActiveDir(), "nginx.conf"))
	if err != nil || !strings.Contains(string(data), "conf.d/*.conf") {
		t.Fatalf("initial nginx.conf = %q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(m.ActiveDir(), "upstreams")); err != nil {
		t.Fatal(err)
	}
}

func TestApplyUploadGeneratesTreeAndUpstreams(t *testing.T) {
	m, switched := newTestManager(t, nil)
	oldDir := m.ActiveDir()
	seed := "# seed\nupstream dockroll_client_server {\n    # dockroll:begin servers dockroll_client_server\n    # dockroll:end servers dockroll_client_server\n    server 127.0.0.1:9999 backup;\n    keepalive 32;\n}\n"
	meta := stageUpload(t, m, map[string]string{
		"conf.d/site.conf":             "server { listen 80; proxy_pass http://dockroll_geoip_server; }",
		"upstreams/client-server.conf": seed,
		"static/hi.txt":                "hi",
	})
	res, err := m.ApplyUpload(context.Background(), meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if res.ActiveID != meta.ID || m.ActiveID() != meta.ID {
		t.Fatalf("active = %q", m.ActiveID())
	}
	dir := m.ActiveDir()
	// Defaults injected.
	if _, err := os.Stat(filepath.Join(dir, "nginx.conf")); err != nil {
		t.Fatalf("default nginx.conf missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "mime.types")); err != nil {
		t.Fatalf("default mime.types missing: %v", err)
	}
	// Live service upstream generated.
	admin, _ := os.ReadFile(filepath.Join(dir, "upstreams", "admin-server.conf"))
	if !strings.Contains(string(admin), "server 10.0.0.5:80") {
		t.Fatalf("admin-server upstream = %q", admin)
	}
	// Seed outer content kept, body filled with live servers.
	cs, _ := os.ReadFile(filepath.Join(dir, "upstreams", "client-server.conf"))
	if !strings.Contains(string(cs), "server 127.0.0.1:9999 backup;") || !strings.Contains(string(cs), "keepalive 32;") {
		t.Fatalf("client-server seed outer lost: %q", cs)
	}
	if !strings.Contains(string(cs), "server 10.0.0.6:80") {
		t.Fatalf("client-server body not filled: %q", cs)
	}
	// Referenced but undeployed upstream got a disabled placeholder server so
	// nginx -t keeps accepting an upstream without live backends.
	stub, _ := os.ReadFile(filepath.Join(dir, "upstreams", "geoip-server.conf"))
	if !strings.Contains(string(stub), "upstream dockroll_geoip_server {") || !strings.Contains(string(stub), "dockroll:end servers dockroll_geoip_server") {
		t.Fatalf("geoip stub = %q", stub)
	}
	if !strings.Contains(string(stub), "server 127.0.0.1:1 down;") {
		t.Fatalf("stub must carry the disabled placeholder: %q", stub)
	}
	// Old working dir and uploads cleaned up after success.
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("old dir should be removed: %v", err)
	}
	if _, err := os.Stat(m.UploadDir(meta.ID)); !os.IsNotExist(err) {
		t.Fatalf("upload dir should be removed: %v", err)
	}
	if len(*switched) != 1 || (*switched)[0] != meta.ID {
		t.Fatalf("switched = %v", *switched)
	}
}

func TestApplyUploadFailureKeepsActiveConfig(t *testing.T) {
	m, switched := newTestManager(t, func(o *Options) {
		o.ValidateDir = func(ctx context.Context, dir string) error { return errors.New("nginx -t failed") }
	})
	oldID := m.ActiveID()
	meta := stageUpload(t, m, map[string]string{"conf.d/a.conf": "server {}"})
	if _, err := m.ApplyUpload(context.Background(), meta.ID); err == nil || !strings.Contains(err.Error(), "nginx -t failed") {
		t.Fatalf("expected validation error, got %v", err)
	}
	if m.ActiveID() != oldID {
		t.Fatalf("active changed to %q", m.ActiveID())
	}
	if _, err := os.Stat(filepath.Join(m.Root(), meta.ID)); !os.IsNotExist(err) {
		t.Fatalf("failed target dir should be removed: %v", err)
	}
	if len(*switched) != 0 {
		t.Fatalf("switch must not run on validation failure: %v", *switched)
	}
}

func TestValidateMetaRules(t *testing.T) {
	m, _ := newTestManager(t, nil)
	mk := func(paths ...string) bundle.Meta {
		meta := bundle.Meta{ID: bundle.NewID(), Kind: "nginx"}
		for _, p := range paths {
			meta.Files = append(meta.Files, bundle.File{Path: p, Size: 1, SHA256: strings.Repeat("a", 64)})
		}
		return meta
	}
	if err := m.ValidateMeta(mk("conf.d/a.conf", "nginx.conf")); err != nil {
		t.Fatalf("valid meta rejected: %v", err)
	}
	if err := m.ValidateMeta(mk("conf.d/a.conf")); err != nil {
		t.Fatalf("default-nginx.conf meta rejected: %v", err)
	}
	if err := m.ValidateMeta(mk("stray.conf")); err == nil || !strings.Contains(err.Error(), "no nginx.conf") {
		t.Fatalf("expected stray conf rejection, got %v", err)
	}
	// Any top-level directory (including "secrets") is allowed in a bundle.
	if err := m.ValidateMeta(mk("secrets/a.key", "nginx.conf")); err != nil {
		t.Fatalf("bundle with secrets/ dir rejected: %v", err)
	}
	if err := m.ValidateMeta(mk("upstreams/not-a-seed.txt", "nginx.conf")); err == nil {
		t.Fatal("expected invalid seed path rejection")
	}
}

func TestApplyUploadKeepsCandidateWhenRevertFails(t *testing.T) {
	calls := 0
	m, _ := newTestManager(t, func(o *Options) {
		o.WaitUp = func(ctx context.Context) error { return errors.New("nginx not up") }
		o.SwitchDir = func(ctx context.Context, dir string) error {
			calls++
			if calls == 1 {
				return nil // switching to the candidate works
			}
			return errors.New("docker compose up failed")
		}
	})
	oldID := m.ActiveID()
	meta := stageUpload(t, m, map[string]string{"conf.d/a.conf": "server {}"})
	_, err := m.ApplyUpload(context.Background(), meta.ID)
	if err == nil || !strings.Contains(err.Error(), "reverting") {
		t.Fatalf("expected revert failure, got %v", err)
	}
	if m.ActiveID() != oldID {
		t.Fatalf("active changed to %q", m.ActiveID())
	}
	if _, statErr := os.Stat(filepath.Join(m.Root(), meta.ID)); statErr != nil {
		t.Fatalf("candidate dir must be kept when revert fails: %v", statErr)
	}
}

func TestPruneUploadsKeepsReferencedAndPending(t *testing.T) {
	m, _ := newTestManager(t, nil)
	// pending upload (meta present, not yet applied)
	pending := stageUpload(t, m, map[string]string{"conf.d/a.conf": "server {}"})
	// referenced upload (no meta, used as a service workdir)
	referencedID := bundle.NewID()
	referenced := m.UploadDir(referencedID)
	if err := os.MkdirAll(referenced, 0o755); err != nil {
		t.Fatal(err)
	}
	// stale upload (no meta, not referenced)
	staleID := bundle.NewID()
	stale := m.UploadDir(staleID)
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	m.PruneUploads(map[string]bool{referenced: true})
	for _, dir := range []string{m.UploadDir(pending.ID), referenced} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("upload %s must be kept: %v", dir, err)
		}
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale upload should be removed: %v", err)
	}
	// ForgetUpload drops the metadata of a finished deploy bundle but keeps
	// the directory itself (it stays the project workdir).
	if err := os.WriteFile(m.MetaPath(referencedID), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.ForgetUpload(referencedID)
	if _, err := os.Stat(m.MetaPath(referencedID)); !os.IsNotExist(err) {
		t.Fatalf("meta should be gone after ForgetUpload: %v", err)
	}
	if _, err := os.Stat(referenced); err != nil {
		t.Fatalf("workdir must be kept by ForgetUpload: %v", err)
	}
}

// TestHostModeValidateDirUsesHostNginx guards that a host-mode manager does
// not fall back to the docker-run validator: a host deployment must be checked
// with the host nginx binary, not by pulling a container image.
func TestHostModeValidateDirUsesHostNginx(t *testing.T) {
	m := New(Options{
		DataDir:    t.TempDir(),
		RootDir:    t.TempDir(),
		UploadsDir: t.TempDir(),
		Image:      "nginx:stable-alpine",
		Nginx:      config.Nginx{Mode: "host"},
	})
	if m.validateDir == nil {
		t.Fatal("validateDir must be set")
	}
	name := runtime.FuncForPC(reflect.ValueOf(m.validateDir).Pointer()).Name()
	if !strings.Contains(name, "hostValidate") {
		t.Fatalf("host mode validateDir = %s, want hostValidate (docker run must not be used)", name)
	}
	managed := New(Options{
		DataDir:    t.TempDir(),
		RootDir:    t.TempDir(),
		UploadsDir: t.TempDir(),
		Image:      "nginx:stable-alpine",
		Nginx:      config.Nginx{Mode: "managed"},
	})
	mname := runtime.FuncForPC(reflect.ValueOf(managed.validateDir).Pointer()).Name()
	if !strings.Contains(mname, "dockerValidate") {
		t.Fatalf("managed mode validateDir = %s, want dockerValidate", mname)
	}
}

func TestPrepareHostValidationTreeUsesCandidateForEtcNginxPaths(t *testing.T) {
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "nginx.conf"),
		"include /etc/nginx/conf.d/*.conf;\ninclude /etc/nginx/upstreams/*.conf;\n")
	writeFile(t, filepath.Join(source, "conf.d", "site.conf"),
		"ssl_certificate /etc/nginx/tls/site.crt;\nssl_certificate_key /etc/ssl/private/site.key;\n")

	validationDir, err := prepareHostValidationTree(source)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(validationDir)

	config, err := os.ReadFile(filepath.Join(validationDir, "nginx.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(config); !strings.Contains(got, validationDir+"/conf.d/*.conf") ||
		!strings.Contains(got, validationDir+"/upstreams/*.conf") {
		t.Fatalf("candidate include paths were not redirected: %s", got)
	}

	site, err := os.ReadFile(filepath.Join(validationDir, "conf.d", "site.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(site); !strings.Contains(got, validationDir+"/tls/site.crt") ||
		!strings.Contains(got, "/etc/ssl/private/site.key") {
		t.Fatalf("unexpected candidate path rewrite: %s", got)
	}
	original, err := os.ReadFile(filepath.Join(source, "nginx.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(original), "/etc/nginx/conf.d/*.conf") {
		t.Fatalf("source config was modified: %s", original)
	}
}

func newHostTestManager(t *testing.T, reload func(ctx context.Context) error) (*Manager, string, string) {
	t.Helper()
	tmp := t.TempDir()
	hostDir := filepath.Join(tmp, "host-nginx")
	writeFile(t, filepath.Join(hostDir, "nginx.conf"), "old-config\n")
	writeFile(t, filepath.Join(hostDir, "conf.d", "old.conf"), "old\n")
	opt := Options{
		DataDir:     tmp,
		RootDir:     filepath.Join(tmp, "nginx"),
		UploadsDir:  filepath.Join(tmp, "uploads"),
		Image:       "nginx:stable-alpine",
		Nginx:       config.Nginx{Mode: "host"},
		ValidateDir: func(ctx context.Context, dir string) error { return nil },
	}
	m := New(opt)
	m.hostConfDir = hostDir
	m.SetReloadNginx(reload)
	if err := m.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return m, hostDir, tmp
}

func TestHostModeApplySyncsAndReverts(t *testing.T) {
	reloads := 0
	m, hostDir, _ := newHostTestManager(t, func(ctx context.Context) error {
		reloads++
		return nil
	})
	// Init must not touch the host config directory.
	if b, err := os.ReadFile(filepath.Join(hostDir, "nginx.conf")); err != nil || string(b) != "old-config\n" {
		t.Fatalf("init mutated host config: %q err=%v", b, err)
	}
	meta := stageUpload(t, m, map[string]string{"nginx.conf": "new-config\n", "conf.d/app.conf": "server {}\n"})
	res, err := m.ApplyUpload(context.Background(), meta.ID)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if res.ActiveID != meta.ID || m.ActiveID() != meta.ID {
		t.Fatalf("active = %q want %q", res.ActiveID, meta.ID)
	}
	if b, err := os.ReadFile(filepath.Join(hostDir, "nginx.conf")); err != nil || string(b) != "new-config\n" {
		t.Fatalf("host nginx.conf = %q err=%v", b, err)
	}
	if _, err := os.Stat(filepath.Join(hostDir, "conf.d", "old.conf")); !os.IsNotExist(err) {
		t.Fatalf("old host file should be removed by the sync: %v", err)
	}
	if _, err := os.Stat(filepath.Join(hostDir, "upstreams")); err != nil {
		t.Fatalf("upstreams dir missing after sync: %v", err)
	}
	if reloads != 1 {
		t.Fatalf("reloads = %d, want 1", reloads)
	}

	// A second push whose reload fails must restore the previous host config.
	failing := true
	m.SetReloadNginx(func(ctx context.Context) error {
		if failing {
			failing = false
			return errors.New("reload failed")
		}
		return nil
	})
	meta2 := stageUpload(t, m, map[string]string{"nginx.conf": "bad-config\n"})
	if _, err := m.ApplyUpload(context.Background(), meta2.ID); err == nil || !strings.Contains(err.Error(), "reload failed") {
		t.Fatalf("expected reload failure, got %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(hostDir, "nginx.conf")); err != nil || string(b) != "new-config\n" {
		t.Fatalf("host config not restored after failure: %q err=%v", b, err)
	}
	if m.ActiveID() != meta.ID {
		t.Fatalf("active changed after failed push: %q", m.ActiveID())
	}
	if _, err := os.Stat(filepath.Join(m.Root(), meta2.ID)); !os.IsNotExist(err) {
		t.Fatalf("rejected candidate dir should be removed: %v", err)
	}
}

func TestDiscardUploadRemovesBundleData(t *testing.T) {
	m, _ := newTestManager(t, nil)
	meta := stageUpload(t, m, map[string]string{"nginx.conf": "x\n"})
	m.DiscardUpload(meta.ID)
	if _, err := os.Stat(m.UploadDir(meta.ID)); !os.IsNotExist(err) {
		t.Fatalf("upload dir should be removed: %v", err)
	}
	if _, err := os.Stat(m.MetaPath(meta.ID)); !os.IsNotExist(err) {
		t.Fatalf("meta should be removed: %v", err)
	}
	if _, err := os.Stat(m.verifiedPath(meta.ID)); !os.IsNotExist(err) {
		t.Fatalf("verified marker should be removed: %v", err)
	}
}

func TestHostModeInjectsHostDefaultNginxConf(t *testing.T) {
	m, hostDir, _ := newHostTestManager(t, func(ctx context.Context) error { return nil })
	meta := stageUpload(t, m, map[string]string{"conf.d/a.conf": "server {}\n"})
	if _, err := m.ApplyUpload(context.Background(), meta.ID); err != nil {
		t.Fatalf("apply: %v", err)
	}
	hostConf, err := os.ReadFile(filepath.Join(hostDir, "nginx.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hostConf), "pid /run/nginx.pid;") || !strings.Contains(string(hostConf), "/var/log/nginx/error.log") {
		t.Fatalf("host default nginx.conf must use host paths: %q", hostConf)
	}
	if strings.Contains(string(hostConf), "/dev/stderr") || strings.Contains(string(hostConf), "/dev/stdout") {
		t.Fatalf("host default nginx.conf must not use container stdio paths: %q", hostConf)
	}
}

func TestActiveUpstreamDirEmptyWithoutActiveConfig(t *testing.T) {
	m, _, _ := newHostTestManager(t, func(ctx context.Context) error { return nil })
	if got := m.ActiveUpstreamDir(); got != "" {
		t.Fatalf("ActiveUpstreamDir before first push = %q, want empty", got)
	}
	if got := m.ActiveUpstreamDir(); filepath.IsAbs(got) || strings.HasPrefix(got, "upstreams") {
		t.Fatalf("ActiveUpstreamDir must not be a relative path: %q", got)
	}
}

func TestReconcileUploadsDropsStaleAndKeepsPendingAndWorkdir(t *testing.T) {
	m, _ := newTestManager(t, nil)
	pending := stageUpload(t, m, map[string]string{"conf.d/p.conf": "server {}\n"})
	stale := stageUpload(t, m, map[string]string{"conf.d/s.conf": "server {}\n"})
	workdirID := bundle.NewID()
	workdir := m.UploadDir(workdirID)
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(m.metaDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.MetaPath(workdirID), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.verifiedPath(workdirID), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m.ReconcileUploads(map[string]bool{pending.ID: true}, map[string]bool{workdir: true})

	if _, err := os.Stat(m.UploadDir(pending.ID)); err != nil {
		t.Fatalf("pending upload dir must be kept: %v", err)
	}
	if _, err := os.Stat(m.MetaPath(pending.ID)); err != nil {
		t.Fatalf("pending upload meta must be kept: %v", err)
	}
	if _, err := os.Stat(m.UploadDir(stale.ID)); !os.IsNotExist(err) {
		t.Fatalf("stale upload dir should be removed: %v", err)
	}
	if _, err := os.Stat(m.MetaPath(stale.ID)); !os.IsNotExist(err) {
		t.Fatalf("stale upload meta should be removed: %v", err)
	}
	if _, err := os.Stat(workdir); err != nil {
		t.Fatalf("workdir must be kept: %v", err)
	}
	if _, err := os.Stat(m.MetaPath(workdirID)); !os.IsNotExist(err) {
		t.Fatalf("workdir metadata should be dropped: %v", err)
	}
}

func TestHostModeSnapshotPreservesSymlinks(t *testing.T) {
	m, hostDir, _ := newHostTestManager(t, nil)
	writeFile(t, filepath.Join(hostDir, "sites-available", "default"), "server {}\n")
	if err := os.MkdirAll(filepath.Join(hostDir, "sites-enabled"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../sites-available/default", filepath.Join(hostDir, "sites-enabled", "default")); err != nil {
		t.Fatal(err)
	}
	reloads := 0
	m.SetReloadNginx(func(ctx context.Context) error {
		reloads++
		if reloads == 1 {
			return errors.New("reload failed")
		}
		return nil
	})
	meta := stageUpload(t, m, map[string]string{"nginx.conf": "new\n"})
	if _, err := m.ApplyUpload(context.Background(), meta.ID); err == nil {
		t.Fatal("expected first reload to fail")
	}
	link := filepath.Join(hostDir, "sites-enabled", "default")
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("symlink not restored after revert: %v", err)
	}
	if target != "../sites-available/default" {
		t.Fatalf("symlink target = %q", target)
	}
}
