package nginx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderUpstream(t *testing.T) {
	m := &Manager{upstreamDir: t.TempDir()}
	out := string(m.RenderUpstream("api-gateway", []Server{
		{Addr: "127.0.0.1:81", Weight: 9, MaxFails: 2, FailTimeout: 10},
		{Addr: "127.0.0.1:82", Weight: 1, MaxFails: 2, FailTimeout: 10},
	}, 16))
	for _, want := range []string{
		"upstream dockroll_api_gateway {\n",
		"    # dockroll:begin servers dockroll_api_gateway\n",
		"    server 127.0.0.1:81 weight=9 max_fails=2 fail_timeout=10s;",
		"    server 127.0.0.1:82 weight=1 max_fails=2 fail_timeout=10s;",
		"    # dockroll:end servers dockroll_api_gateway\n",
		"    keepalive 16;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("rendered upstream missing %q:\n%s", want, out)
		}
	}
}

func servers(addr string) []Server {
	return []Server{{Addr: addr, Weight: 9, MaxFails: 2, FailTimeout: 10}}
}

func TestWriteUpstreamCreateThenMinimalEdit(t *testing.T) {
	m := &Manager{upstreamDir: t.TempDir()}
	path := m.UpstreamPath("api")

	r1 := m.RenderUpstream("api", servers("127.0.0.1:30001"), 16)
	prev, existed, changed, err := m.WriteUpstream("api", r1)
	if err != nil || existed || !changed || prev != nil {
		t.Fatalf("create: prev=%q existed=%v changed=%v err=%v", prev, existed, changed, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), string(r1)) {
		t.Fatalf("created file does not contain rendered block:\n%s", data)
	}

	// User content before/after the markers, plus an edited directive outside
	// the markers (keepalive), must survive edits.
	user := "# my own header\n" + strings.Replace(string(data), "keepalive 16;", "keepalive 32;\n    keepalive_timeout 60s;", 1) +
		"\nupstream extra {\n    server 127.0.0.1:9999;\n}\n"
	if err := os.WriteFile(path, []byte(user), 0o644); err != nil {
		t.Fatal(err)
	}

	r2 := m.RenderUpstream("api", servers("127.0.0.1:30002"), 16)
	prev, existed, changed, err = m.WriteUpstream("api", r2)
	if err != nil || !existed || !changed || string(prev) != user {
		t.Fatalf("edit: existed=%v changed=%v err=%v", existed, changed, err)
	}
	got, _ := os.ReadFile(path)
	s := string(got)
	if !strings.HasPrefix(s, "# my own header\n") {
		t.Fatalf("prefix lost:\n%s", s)
	}
	if !strings.Contains(s, "127.0.0.1:30002") || strings.Contains(s, "127.0.0.1:30001") {
		t.Fatalf("managed block not replaced:\n%s", s)
	}
	if !strings.Contains(s, "upstream extra {\n    server 127.0.0.1:9999;\n}\n") {
		t.Fatalf("user suffix lost:\n%s", s)
	}
	if !strings.Contains(s, "keepalive 32;\n    keepalive_timeout 60s;") || strings.Contains(s, "keepalive 16;") {
		t.Fatalf("directive outside markers was rewritten:\n%s", s)
	}

	// Identical content: no change reported.
	if _, _, changed, err = m.WriteUpstream("api", r2); err != nil || changed {
		t.Fatalf("idempotent write: changed=%v err=%v", changed, err)
	}

	// Restore brings the exact previous bytes back.
	if err := m.RestoreUpstream("api", prev, true); err != nil {
		t.Fatal(err)
	}
	back, _ := os.ReadFile(path)
	if string(back) != user {
		t.Fatalf("restore mismatch:\n%s", back)
	}
}

func TestWriteUpstreamAppendsMissingUpstreamBlock(t *testing.T) {
	m := &Manager{upstreamDir: t.TempDir()}
	path := m.UpstreamPath("api")
	user := "upstream something_else {\n    server 127.0.0.1:1234;\n}\n"
	if err := os.WriteFile(path, []byte(user), 0o644); err != nil {
		t.Fatal(err)
	}
	_, existed, changed, err := m.WriteUpstream("api", m.RenderUpstream("api", servers("127.0.0.1:30001"), 16))
	if err != nil || !existed || !changed {
		t.Fatalf("write: existed=%v changed=%v err=%v", existed, changed, err)
	}
	got, _ := os.ReadFile(path)
	s := string(got)
	if !strings.HasPrefix(s, user) {
		t.Fatalf("existing content was not preserved verbatim:\n%s", s)
	}
	if !strings.Contains(s, "upstream dockroll_api {") || !strings.Contains(s, "server 127.0.0.1:30001") {
		t.Fatalf("missing generated upstream block:\n%s", s)
	}
	if !strings.Contains(s, "# dockroll:begin servers dockroll_api") {
		t.Fatalf("missing generated markers:\n%s", s)
	}
}

func TestWriteUpstreamInsertsMarkersIntoExistingBlock(t *testing.T) {
	m := &Manager{upstreamDir: t.TempDir()}
	path := m.UpstreamPath("api")
	user := "upstream dockroll_api {\n    keepalive 32;\n}\n"
	if err := os.WriteFile(path, []byte(user), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.WriteUpstream("api", m.RenderUpstream("api", servers("127.0.0.1:30001"), 16)); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(path)
	s := string(got)
	if !strings.Contains(s, "keepalive 32;") {
		t.Fatalf("user directive outside markers lost:\n%s", s)
	}
	if !strings.Contains(s, "server 127.0.0.1:30001") || !strings.Contains(s, "dockroll:begin servers dockroll_api") {
		t.Fatalf("servers/markers missing:\n%s", s)
	}
}

func TestApplySeedKeepsOuterContentAndFillsServers(t *testing.T) {
	seed := []byte("# seed header\nupstream dockroll_client_server {\n" +
		"    # dockroll:begin servers dockroll_client_server\n" +
		"    server 1.2.3.4:1 weight=5;\n" +
		"    # dockroll:end servers dockroll_client_server\n" +
		"    server 127.0.0.1:9999 backup;\n    keepalive 32;\n}\n")
	out, err := ApplySeed("client-server", seed, servers("10.0.0.5:80"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, "# seed header") || !strings.Contains(s, "server 127.0.0.1:9999 backup;") || !strings.Contains(s, "keepalive 32;") {
		t.Fatalf("seed outer content lost:\n%s", s)
	}
	if strings.Contains(s, "1.2.3.4") || !strings.Contains(s, "server 10.0.0.5:80") {
		t.Fatalf("marker body must be replaced by real servers:\n%s", s)
	}
}

func TestApplySeedCreatesMissingStructure(t *testing.T) {
	out, err := ApplySeed("api", []byte("# only comment\n"), []Server{{Addr: "127.0.0.1:81", MaxFails: 2, FailTimeout: 10}})
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{"# only comment", "upstream dockroll_api {", "# dockroll:begin servers dockroll_api", "server 127.0.0.1:81", "# dockroll:end servers dockroll_api"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q:\n%s", want, s)
		}
	}
	if _, err := ApplySeed("api", []byte("upstream dockroll_api {\n # dockroll:begin servers dockroll_api\n}\n"), nil); err == nil {
		t.Fatal("expected malformed marker error")
	}
}

func TestApplySeedRejectsDuplicateBlocks(t *testing.T) {
	seed := "upstream dockroll_api {\n}\nupstream dockroll_api {\n}\n"
	if _, err := ApplySeed("api", []byte(seed), nil); err == nil || !strings.Contains(err.Error(), "multiple upstream blocks") {
		t.Fatalf("expected multiple block error, got %v", err)
	}
}

func TestApplySeedCompactEmptyBlock(t *testing.T) {
	out, err := ApplySeed("api", []byte("upstream dockroll_api {}\n"), []Server{{Addr: "127.0.0.1:81"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "server 127.0.0.1:81") || !strings.Contains(string(out), "dockroll:end servers dockroll_api") {
		t.Fatalf("compact block not normalized:\n%s", out)
	}
}

func TestWriteUpstreamMigratesLegacyFile(t *testing.T) {
	m := &Manager{upstreamDir: t.TempDir()}
	path := m.UpstreamPath("api")
	legacy := "# managed by dockroll, do not edit\nupstream dockroll_api {\n    server 127.0.0.1:81;\n}\n"
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	r := m.RenderUpstream("api", servers("127.0.0.1:30001"), 16)
	_, existed, changed, err := m.WriteUpstream("api", r)
	if err != nil || !existed || !changed {
		t.Fatalf("migrate: existed=%v changed=%v err=%v", existed, changed, err)
	}
	got, _ := os.ReadFile(path)
	if !strings.Contains(string(got), string(r)) || strings.Contains(string(got), legacyHeader) {
		t.Fatalf("not migrated:\n%s", got)
	}
}

func TestWriteUpstreamMalformedMarkers(t *testing.T) {
	m := &Manager{upstreamDir: t.TempDir()}
	path := m.UpstreamPath("api")
	bad := "upstream dockroll_api {\n    # dockroll:begin servers dockroll_api\n}\n"
	if err := os.WriteFile(path, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, _, err := m.WriteUpstream("api", m.RenderUpstream("api", servers("127.0.0.1:30001"), 16))
	if err == nil || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("expected malformed marker error, got %v", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != bad {
		t.Fatal("malformed file must stay untouched")
	}
}

func TestRenderServerLinesEmptyUsesDisabledPlaceholder(t *testing.T) {
	out := string(RenderServerLines(nil))
	if !strings.Contains(out, "127.0.0.1:1 down;") {
		t.Fatalf("empty server set must render a disabled placeholder, got %q", out)
	}
	full := string(RenderUpstreamFile("api", nil, 16))
	if !strings.Contains(full, "127.0.0.1:1 down;") || !strings.Contains(full, "keepalive 16;") {
		t.Fatalf("empty upstream file = %q", full)
	}
	// The in-place renderer (used by spliceManaged for existing files) must
	// emit the same placeholder, otherwise clearing the last server would
	// write an upstream block nginx -t rejects.
	inPlace := string((&Manager{}).RenderUpstream("api", nil, 16))
	if !strings.Contains(inPlace, "127.0.0.1:1 down;") {
		t.Fatalf("empty in-place render must keep a disabled placeholder, got %q", inPlace)
	}
}

func TestWriteUpstreamMirrorsToSecondDir(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{upstreamDir: filepath.Join(dir, "live"), container: "nginx"}
	mirror := filepath.Join(dir, "active")
	m.SetUpstreamMirrorDirFunc(func() string { return mirror })
	servers := []Server{{Addr: "127.0.0.1:30001", MaxFails: 2, FailTimeout: 10}}
	if _, _, changed, err := m.WriteUpstream("api", m.RenderUpstream("api", servers, 16)); err != nil || !changed {
		t.Fatalf("write: changed=%v err=%v", changed, err)
	}
	live, err := os.ReadFile(filepath.Join(dir, "live", "api.conf"))
	if err != nil {
		t.Fatal(err)
	}
	mirrored, err := os.ReadFile(filepath.Join(mirror, "api.conf"))
	if err != nil {
		t.Fatalf("mirror file missing: %v", err)
	}
	if string(live) != string(mirrored) {
		t.Fatalf("mirror differs:\nlive=%q\nmirror=%q", live, mirrored)
	}
	// A second write with new servers updates both copies.
	servers[0].Addr = "127.0.0.1:30002"
	if _, _, changed, err := m.WriteUpstream("api", m.RenderUpstream("api", servers, 16)); err != nil || !changed {
		t.Fatalf("rewrite: changed=%v err=%v", changed, err)
	}
	mirrored, _ = os.ReadFile(filepath.Join(mirror, "api.conf"))
	if !strings.Contains(string(mirrored), "127.0.0.1:30002") {
		t.Fatalf("mirror not updated: %q", mirrored)
	}
}

func TestRestoreUpstreamUpdatesMirror(t *testing.T) {
	tmp := t.TempDir()
	upDir := filepath.Join(tmp, "upstreams")
	mirrorDir := filepath.Join(tmp, "active", "upstreams")
	m := &Manager{upstreamDir: upDir, mirrorDirFn: func() string { return mirrorDir }}
	path := filepath.Join(upDir, "api.conf")
	if err := os.MkdirAll(upDir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := []byte("old\n")
	if err := os.WriteFile(path, old, 0o644); err != nil {
		t.Fatal(err)
	}
	newContent := RenderUpstreamFile("api", []Server{{Addr: "127.0.0.1:1", MaxFails: 1, FailTimeout: 1}}, 0)
	prev, existed, changed, err := m.WriteUpstream("api", newContent)
	if err != nil || !existed || !changed {
		t.Fatalf("write: existed=%v changed=%v err=%v", existed, changed, err)
	}
	if b, err := os.ReadFile(filepath.Join(mirrorDir, "api.conf")); err != nil || len(b) == 0 {
		t.Fatalf("mirror not written: %q err=%v", b, err)
	}
	if err := m.RestoreUpstream("api", prev, existed); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(old) {
		t.Fatalf("restored = %q err=%v", got, err)
	}
	gotMirror, err := os.ReadFile(filepath.Join(mirrorDir, "api.conf"))
	if err != nil || string(gotMirror) != string(old) {
		t.Fatalf("mirror after restore = %q err=%v", gotMirror, err)
	}
	// Restoring a file that did not exist removes both copies.
	other := RenderUpstreamFile("other", nil, 0)
	prev, existed, _, err = m.WriteUpstream("other", other)
	if err != nil || existed {
		t.Fatalf("write new: existed=%v err=%v", existed, err)
	}
	if err := m.RestoreUpstream("other", prev, existed); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(upDir, "other.conf")); !os.IsNotExist(err) {
		t.Fatalf("upstream should be removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(mirrorDir, "other.conf")); !os.IsNotExist(err) {
		t.Fatalf("mirror should be removed: %v", err)
	}
}
