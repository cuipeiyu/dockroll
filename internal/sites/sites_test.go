package sites

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type fakeNginx struct {
	mu          sync.Mutex
	validateErr error
	reloadErr   error
	validates   int
	reloads     int
	inLock      bool
}

func (f *fakeNginx) WithLock(fn func() error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inLock = true
	defer func() { f.inLock = false }()
	return fn()
}

func (f *fakeNginx) Validate(context.Context) error {
	if !f.inLock {
		return errors.New("validate must run under the lock")
	}
	f.validates++
	return f.validateErr
}

func (f *fakeNginx) Reload(context.Context) error {
	if !f.inLock {
		return errors.New("reload must run under the lock")
	}
	f.reloads++
	if f.validateErr != nil {
		return f.validateErr
	}
	return f.reloadErr
}

func tarOf(t *testing.T, files map[string]string, gz bool) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	var tw *tar.Writer
	if gz {
		gw := gzip.NewWriter(&buf)
		tw = tar.NewWriter(gw)
		defer func() { _ = tw.Close(); _ = gw.Close() }()
	} else {
		tw = tar.NewWriter(&buf)
		defer func() { _ = tw.Close() }()
	}
	for name, content := range files {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	return &buf
}

func TestPushNoopAndStaticOnlyNoReload(t *testing.T) {
	root := t.TempDir()
	fake := &fakeNginx{}
	m := New(root, filepath.Join(root, "secrets"), fake, nil)
	m.settle = 0
	m.checkRetry = 0
	ctx := context.Background()

	r1, err := m.Push(ctx, "api", tarOf(t, map[string]string{
		"conf/api.conf":     "server { listen 80; }",
		"static/index.html": "v1",
	}, false), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !r1.Changed || !r1.Reloaded || r1.Release == "" || fake.validates != 1 || fake.reloads != 1 {
		t.Fatalf("first push: res=%+v validates=%d reloads=%d", r1, fake.validates, fake.reloads)
	}
	fi, err := os.Stat(filepath.Join(root, "api", "releases", r1.Release))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("release dir mode = %v, want 0755 (nginx workers must traverse it)", fi.Mode().Perm())
	}
	cur, err := os.Readlink(filepath.Join(root, "api", "current"))
	if err != nil || cur != filepath.Join("releases", r1.Release) {
		t.Fatalf("current -> %q err=%v", cur, err)
	}

	// Same content again: no-op, no extra reload.
	r2, err := m.Push(ctx, "api", tarOf(t, map[string]string{
		"conf/api.conf":     "server { listen 80; }",
		"static/index.html": "v1",
	}, false), nil)
	if err != nil {
		t.Fatal(err)
	}
	if r2.Changed || r2.Release != r1.Release || fake.reloads != 1 {
		t.Fatalf("idempotent push: res=%+v reloads=%d", r2, fake.reloads)
	}

	// Static-only change: new release, symlink moved, no reload.
	r3, err := m.Push(ctx, "api", tarOf(t, map[string]string{
		"conf/api.conf":     "server { listen 80; }",
		"static/index.html": "v2",
	}, true), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !r3.Changed || r3.Reloaded || r3.Release == r1.Release || fake.reloads != 1 {
		t.Fatalf("static push: res=%+v reloads=%d", r3, fake.reloads)
	}
	if prev := readPrevious(filepath.Join(root, "api")); prev != r1.Release {
		t.Fatalf("previous = %q, want %q", prev, r1.Release)
	}
	cur, _ = currentRelease(filepath.Join(root, "api"))
	if cur != r3.Release {
		t.Fatalf("current = %q, want %q", cur, r3.Release)
	}
}

func TestPushValidateFailureRollsBack(t *testing.T) {
	root := t.TempDir()
	fake := &fakeNginx{}
	m := New(root, filepath.Join(root, "secrets"), fake, nil)
	m.settle = 0
	m.checkRetry = 0
	ctx := context.Background()
	r1, err := m.Push(ctx, "api", tarOf(t, map[string]string{"conf/a.conf": "ok"}, false), nil)
	if err != nil {
		t.Fatal(err)
	}
	fake.validateErr = errors.New("nginx -t: unexpected }")
	_, err = m.Push(ctx, "api", tarOf(t, map[string]string{"conf/a.conf": "broken"}, false), nil)
	if err == nil || !strings.Contains(err.Error(), "nginx -t rejected") {
		t.Fatalf("expected validation error, got %v", err)
	}
	cur, _ := currentRelease(filepath.Join(root, "api"))
	if cur != r1.Release {
		t.Fatalf("current = %q, want %q", cur, r1.Release)
	}
	if ents, _ := os.ReadDir(filepath.Join(root, "api", "releases")); len(ents) != 1 {
		t.Fatalf("rejected release must be removed from disk, entries=%d", len(ents))
	}
	if fake.reloads != 1 {
		t.Fatalf("reloads = %d, want 1 (failed push must not reload)", fake.reloads)
	}
}

func TestPushCheckFailureRollsBackAndReloadsOld(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad", http.StatusBadGateway)
	}))
	defer srv.Close()

	root := t.TempDir()
	fake := &fakeNginx{}
	m := New(root, filepath.Join(root, "secrets"), fake, nil)
	m.settle = 0
	m.checkRetry = 0
	ctx := context.Background()
	r1, err := m.Push(ctx, "api", tarOf(t, map[string]string{"conf/a.conf": "v1"}, false), nil)
	if err != nil {
		t.Fatal(err)
	}
	reloadsBefore := fake.reloads
	_, err = m.Push(ctx, "api", tarOf(t, map[string]string{"conf/a.conf": "v2"}, false), []string{srv.URL})
	if err == nil || !strings.Contains(err.Error(), "health check") {
		t.Fatalf("expected health check failure, got %v", err)
	}
	cur, _ := currentRelease(filepath.Join(root, "api"))
	if cur != r1.Release {
		t.Fatalf("current = %q, want rolled back %q", cur, r1.Release)
	}
	if fake.reloads != reloadsBefore+2 {
		t.Fatalf("expected new reload then rollback reload, got %d reloads (was %d)", fake.reloads, reloadsBefore)
	}
}

func TestPushRejectsBadArchives(t *testing.T) {
	root := t.TempDir()
	fake := &fakeNginx{}
	m := New(root, filepath.Join(root, "secrets"), fake, nil)
	m.settle = 0
	m.checkRetry = 0
	ctx := context.Background()

	// Path traversal.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := []byte("x")
	_ = tw.WriteHeader(&tar.Header{Name: "conf/../../etc/cron.d/x", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(body)
	_ = tw.Close()
	if _, err := m.Push(ctx, "api", &buf, nil); err == nil {
		t.Fatal("expected traversal rejection")
	}

	// Entry outside conf/ and static/.
	if _, err := m.Push(ctx, "api", tarOf(t, map[string]string{"other/x.conf": "x"}, false), nil); err == nil {
		t.Fatal("expected outside-tree rejection")
	}

	// Symlink entry.
	buf.Reset()
	tw = tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "conf/link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	_ = tw.Close()
	if _, err := m.Push(ctx, "api", &buf, nil); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}

	// Empty release.
	if _, err := m.Push(ctx, "api", tarOf(t, map[string]string{}, false), nil); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("expected empty rejection, got %v", err)
	}
	if fake.reloads != 0 || fake.validates != 0 {
		t.Fatalf("rejected pushes must not touch nginx: %+v", fake)
	}
}

func TestRollbackSwitchesBetweenReleases(t *testing.T) {
	root := t.TempDir()
	fake := &fakeNginx{}
	m := New(root, filepath.Join(root, "secrets"), fake, nil)
	m.settle = 0
	m.checkRetry = 0
	ctx := context.Background()
	r1, err := m.Push(ctx, "api", tarOf(t, map[string]string{"conf/a.conf": "v1"}, false), nil)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := m.Push(ctx, "api", tarOf(t, map[string]string{"conf/a.conf": "v2"}, false), nil)
	if err != nil {
		t.Fatal(err)
	}
	rb, err := m.Rollback(ctx, "api")
	if err != nil {
		t.Fatal(err)
	}
	if rb.Release != r1.Release || rb.Previous != r2.Release {
		t.Fatalf("rollback = %+v", rb)
	}
	cur, _ := currentRelease(filepath.Join(root, "api"))
	if cur != r1.Release {
		t.Fatalf("current = %q", cur)
	}
	// Rolling back again toggles to r2.
	rb2, err := m.Rollback(ctx, "api")
	if err != nil || rb2.Release != r2.Release {
		t.Fatalf("second rollback = %+v err=%v", rb2, err)
	}
	if _, err := m.Rollback(ctx, "nonexistent"); err == nil {
		t.Fatal("expected error for unknown site")
	}
}

func TestListAndPutSecret(t *testing.T) {
	root := t.TempDir()
	secrets := filepath.Join(root, "secrets")
	fake := &fakeNginx{}
	m := New(root, secrets, fake, nil)
	m.settle = 0
	m.checkRetry = 0
	if _, err := m.Push(context.Background(), "api", tarOf(t, map[string]string{"conf/a.conf": "v1"}, false), nil); err != nil {
		t.Fatal(err)
	}
	list, err := m.List()
	if err != nil || len(list) != 1 || list[0].Site != "api" || list[0].Current == "" {
		t.Fatalf("list = %+v err=%v", list, err)
	}

	n, err := m.PutSecret("tls/api.key", strings.NewReader("PRIVATE"))
	if err != nil || n != 7 {
		t.Fatalf("secret: n=%d err=%v", n, err)
	}
	fi, err := os.Stat(filepath.Join(secrets, "tls", "api.key"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("secret mode = %v, want 0600", fi.Mode().Perm())
	}
	for _, bad := range []string{"", "/abs", "../x", "tls/../../x", "a//b", "bad name"} {
		if _, err := m.PutSecret(bad, strings.NewReader("x")); err == nil {
			t.Fatalf("secret name %q should be rejected", bad)
		}
	}
}

func TestPruneRetainsLimitAndDropsIncompleteDirs(t *testing.T) {
	root := t.TempDir()
	fake := &fakeNginx{}
	m := New(root, filepath.Join(root, "secrets"), fake, nil)
	m.settle = 0
	m.checkRetry = 0
	ctx := context.Background()
	// Seed an incomplete release directory as left behind by an interrupted push.
	incomplete := filepath.Join(root, "api", "releases", "incomplete")
	if err := os.MkdirAll(incomplete, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := m.Push(ctx, "api", tarOf(t, map[string]string{
			"conf/a.conf":  "ok",
			"static/d.txt": fmt.Sprintf("v%d", i),
		}, false), nil); err != nil {
			t.Fatal(err)
		}
	}
	ents, err := os.ReadDir(filepath.Join(root, "api", "releases"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 3 {
		t.Fatalf("releases on disk = %d, want 3", len(ents))
	}
	if _, err := os.Stat(incomplete); !os.IsNotExist(err) {
		t.Fatalf("incomplete dir should be removed: %v", err)
	}
	st, err := m.List()
	if err != nil || len(st) != 1 || len(st[0].Releases) != 3 {
		t.Fatalf("status: %+v err=%v", st, err)
	}
	cur, _ := currentRelease(filepath.Join(root, "api"))
	prev := readPrevious(filepath.Join(root, "api"))
	if cur == "" || prev == "" {
		t.Fatalf("cur=%q prev=%q", cur, prev)
	}
}
