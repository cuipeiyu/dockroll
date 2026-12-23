package nginx

import (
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
		"upstream dockworker_api_gateway {",
		"server 127.0.0.1:81 weight=9 max_fails=2 fail_timeout=10s;",
		"server 127.0.0.1:82 weight=1 max_fails=2 fail_timeout=10s;",
		"keepalive 16;",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("rendered upstream missing %q:\n%s", want, out)
		}
	}
}

func TestWriteUpstreamAtomicRoundTrip(t *testing.T) {
	dir := t.TempDir()
	m := &Manager{upstreamDir: dir}
	prev, existed, changed, err := m.WriteUpstream("api", []byte("a\n"))
	if err != nil || existed || !changed || prev != nil {
		t.Fatalf("first write: prev=%q existed=%v changed=%v err=%v", prev, existed, changed, err)
	}
	prev, existed, changed, err = m.WriteUpstream("api", []byte("b\n"))
	if err != nil || !existed || !changed || string(prev) != "a\n" {
		t.Fatalf("second write: prev=%q existed=%v changed=%v err=%v", prev, existed, changed, err)
	}
	_, _, changed, _ = m.WriteUpstream("api", []byte("b\n"))
	if changed {
		t.Fatal("identical content should not be reported as changed")
	}
	if err := m.RestoreUpstream("api", prev, existed); err != nil {
		t.Fatal(err)
	}
}
