package nginx

import (
	"os"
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
		"upstream dockworker_api_gateway {\n",
		"    # dockworker:begin servers dockworker_api_gateway\n",
		"    server 127.0.0.1:81 weight=9 max_fails=2 fail_timeout=10s;",
		"    server 127.0.0.1:82 weight=1 max_fails=2 fail_timeout=10s;",
		"    # dockworker:end servers dockworker_api_gateway\n",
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

func TestWriteUpstreamRefusesForeignFile(t *testing.T) {
	m := &Manager{upstreamDir: t.TempDir()}
	path := m.UpstreamPath("api")
	user := "upstream something_else {\n    server 127.0.0.1:1234;\n}\n"
	if err := os.WriteFile(path, []byte(user), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, _, err := m.WriteUpstream("api", m.RenderUpstream("api", servers("127.0.0.1:30001"), 16))
	if err == nil {
		t.Fatal("expected error for file without markers")
	}
	if !strings.Contains(err.Error(), "no dockworker markers") {
		t.Fatalf("unexpected error: %v", err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != user {
		t.Fatalf("file must be left untouched, got:\n%s", got)
	}
}

func TestWriteUpstreamMigratesLegacyFile(t *testing.T) {
	m := &Manager{upstreamDir: t.TempDir()}
	path := m.UpstreamPath("api")
	legacy := "# managed by dockworker, do not edit\nupstream dockworker_api {\n    server 127.0.0.1:81;\n}\n"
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
	bad := "upstream dockworker_api {\n    # dockworker:begin servers dockworker_api\n}\n"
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
