package deployer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestJobLogBuffersThenBinds(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "api-30001")
	jl := newJobLog()
	jl.step("job started")
	jl.op("early operation")
	jl.block("output", "line one\nline two")

	if err := jl.bind(dir); err != nil {
		t.Fatal(err)
	}
	jl.step("step: compose up")
	jl.op("$ docker compose up -d")
	jl.close()

	dep, err := os.ReadFile(filepath.Join(dir, deployLogName))
	if err != nil {
		t.Fatal(err)
	}
	op, err := os.ReadFile(filepath.Join(dir, opLogName))
	if err != nil {
		t.Fatal(err)
	}
	ds, osr := string(dep), string(op)

	for _, want := range []string{"job started", "step: compose up"} {
		if !strings.Contains(ds, want) {
			t.Fatalf("deploy.log missing %q:\n%s", want, ds)
		}
	}
	if strings.Contains(ds, "early operation") || strings.Contains(ds, "docker compose") {
		t.Fatalf("deploy.log must not contain full-operation entries:\n%s", ds)
	}
	for _, want := range []string{"job started", "early operation", "    line one", "    line two", "step: compose up", "$ docker compose up -d"} {
		if !strings.Contains(osr, want) {
			t.Fatalf("dockroll.log missing %q:\n%s", want, osr)
		}
	}
}

func TestJobLogRebindTruncatesPreviousRun(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "api-30002")
	first := newJobLog()
	first.step("old run")
	if err := first.bind(dir); err != nil {
		t.Fatal(err)
	}
	first.close()

	second := newJobLog()
	second.step("new run")
	if err := second.bind(dir); err != nil {
		t.Fatal(err)
	}
	second.close()

	dep, err := os.ReadFile(filepath.Join(dir, deployLogName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(dep), "old run") || !strings.Contains(string(dep), "new run") {
		t.Fatalf("stale content in deploy.log:\n%s", dep)
	}
}

func TestJobLogNilSafe(t *testing.T) {
	var jl *jobLog
	jl.step("ignored")
	jl.op("ignored")
	jl.block("ignored", "ignored")
	jl.close()
	if jobLogFrom(nil) != nil || jobLogFrom(context.Background()) != nil {
		t.Fatal("expected nil job log")
	}
	opLog(context.Background(), "no-op")
}
