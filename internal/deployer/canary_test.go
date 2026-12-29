package deployer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/cuipeiyu/dockroll/internal/store"
)

func newCanaryTestDeployer(t *testing.T) (*Deployer, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "dockroll.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &Deployer{st: st}, st
}

func TestWaitDeploymentDetachedAtCanaryStart(t *testing.T) {
	d, st := newCanaryTestDeployer(t)
	if err := st.CreateServiceIfMissing("api"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDeployment("j1", "api", "app:1"); err != nil {
		t.Fatal(err)
	}
	d.registerCanary("j1")
	defer d.releaseCanary("j1")
	if err := st.UpdateDeployment("j1", "running", "canary", ""); err != nil {
		t.Fatal(err)
	}

	type result struct {
		status, step, errMsg string
		detached             bool
		err                  error
	}
	done := make(chan result, 1)
	go func() {
		s, step, em, det, err := d.WaitDeploymentDetached(context.Background(), "j1")
		done <- result{s, step, em, det, err}
	}()
	d.markCanaryStarted("j1")
	select {
	case r := <-done:
		if r.err != nil || !r.detached || r.status != "running" || r.step != "canary" {
			t.Fatalf("got status=%q step=%q detached=%v err=%v", r.status, r.step, r.detached, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitDeploymentDetached did not return after canary start")
	}
}

func TestWaitDeploymentDetachedReturnsTerminal(t *testing.T) {
	d, st := newCanaryTestDeployer(t)
	if err := st.CreateServiceIfMissing("api"); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateDeployment("j2", "api", "app:1"); err != nil {
		t.Fatal(err)
	}
	d.registerCanary("j2")
	defer d.releaseCanary("j2")
	if err := st.FinishDeployment("j2", "succeeded", "done", ""); err != nil {
		t.Fatal(err)
	}
	s, step, _, detached, err := d.WaitDeploymentDetached(context.Background(), "j2")
	if err != nil || detached || s != "succeeded" || step != "done" {
		t.Fatalf("got status=%q step=%q detached=%v err=%v", s, step, detached, err)
	}
}
