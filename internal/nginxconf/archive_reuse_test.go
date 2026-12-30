package nginxconf

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cuipeiyu/dockroll/internal/bundle"
)

func TestBundlePresentAndReuseExisting(t *testing.T) {
	m, _ := newTestManager(t, nil)
	meta := stageUpload(t, m, map[string]string{"conf.d/a.conf": "server { listen 80; }"})
	if !m.BundlePresent(meta.ID) {
		t.Fatal("bundle should be present after stageUpload")
	}
	if m.BundlePresent("sha1:0000000000000000000000000000000000000000") {
		t.Fatal("unknown id must not be present")
	}
	// Simulate the apply consuming the upload: directory is kept? stageUpload
	// wrote the upload dir; ApplyUpload would delete it. Instead simulate
	// markers from a previous round.
	if err := os.WriteFile(m.verifiedPath(meta.ID), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.queuedPath(meta.ID), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.ReuseExisting(meta); err != nil {
		t.Fatal(err)
	}
	if !m.BundlePresent(meta.ID) {
		t.Fatal("ReuseExisting must keep the uploaded content")
	}
	if _, err := os.Stat(m.verifiedPath(meta.ID)); err != nil {
		t.Fatalf("nginx bundle must be marked verified again: %v", err)
	}
	if _, err := os.Stat(m.queuedPath(meta.ID)); !os.IsNotExist(err) {
		t.Fatalf("queued marker must be cleared: %v", err)
	}
	// The scanner can claim it again.
	claimed := m.ClaimVerifiedUploads()
	found := false
	for _, c := range claimed {
		if c.ID == meta.ID {
			found = true
		}
	}
	if !found {
		t.Fatalf("claimed = %+v, want %s", claimed, meta.ID)
	}
}

// TestDigestIDPathsAreMountSafe guards against digest bundle ids
// ("sha1:<hex>") leaking their colon into on-disk paths: a colon breaks
// docker's "-v host:container" bind-mount parsing and is illegal on some
// filesystems, so every path keyed by a bundle id must be colon-free.
func TestDigestIDPathsAreMountSafe(t *testing.T) {
	m, _ := newTestManager(t, nil)
	meta := stageUpload(t, m, map[string]string{"conf.d/a.conf": "server { listen 80; }"})
	// stageUpload mints a random id; re-key the same meta to a digest id so
	// the colon-prefixed path is what gets exercised.
	meta.ID = "sha1:" + strings.Repeat("a", 40)
	if err := m.SaveUploadMeta(meta); err != nil {
		t.Fatal(err)
	}
	dir := m.UploadDir(meta.ID)
	if err := os.MkdirAll(filepath.Join(dir, "conf.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "conf.d", "a.conf"), []byte("server { listen 80; }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkVerified(meta.ID); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{m.UploadDir(meta.ID), m.MetaPath(meta.ID), m.verifiedPath(meta.ID), m.queuedPath(meta.ID)} {
		if strings.Contains(p, ":") {
			t.Errorf("path %q contains a colon", p)
		}
	}
	if got, ok := idFromDir(idDir(meta.ID)); !ok || got != meta.ID {
		t.Fatalf("idFromDir(idDir(%q)) = %q, %v", meta.ID, got, ok)
	}
	res, err := m.ApplyUpload(context.Background(), meta.ID)
	if err != nil {
		t.Fatalf("apply digest bundle: %v", err)
	}
	if strings.Contains(m.ActiveDir(), ":") {
		t.Fatalf("active dir %q contains a colon", m.ActiveDir())
	}
	if res.ActiveID != meta.ID {
		t.Fatalf("active id = %q, want %q", res.ActiveID, meta.ID)
	}
}

func TestReuseExistingDeployKeepsWorkdir(t *testing.T) {
	m, _ := newTestManager(t, nil)
	meta := bundle.Meta{ID: bundle.ContentID([]byte("x")), Kind: "deploy",
		Files: []bundle.File{{Path: "docker-compose.yml", Size: 1, SHA256: "0000000000000000000000000000000000000000000000000000000000000000"}}}
	dir := m.UploadDir(meta.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/docker-compose.yml", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !m.BundlePresent(meta.ID) {
		t.Fatal("deploy workdir should count as present")
	}
	if err := m.ReuseExisting(meta); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir + "/docker-compose.yml"); err != nil {
		t.Fatalf("deploy bundle content must stay untouched: %v", err)
	}
	if _, err := os.Stat(m.verifiedPath(meta.ID)); !os.IsNotExist(err) {
		t.Fatalf("deploy bundle must not be marked verified: %v", err)
	}
}
