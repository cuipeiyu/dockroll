package deployer

import "testing"

func TestDrainLatchesDrainingFlag(t *testing.T) {
	d := &Deployer{}
	if d.Draining() {
		t.Fatal("fresh deployer must not be draining")
	}
	if !d.DrainIfIdle() {
		t.Fatal("fresh deployer should be idle")
	}
	if !d.Draining() {
		t.Fatal("draining flag must latch")
	}
}

func TestDrainIfIdleWaitsForActiveJobs(t *testing.T) {
	d := &Deployer{}
	d.activeMu.Lock()
	d.active = 1
	d.activeMu.Unlock()

	if d.DrainIfIdle() {
		t.Fatal("must not report idle while a deployment is active")
	}
	if !d.Draining() {
		t.Fatal("draining must already be latched while waiting for active jobs")
	}

	d.activeMu.Lock()
	d.active--
	d.activeMu.Unlock()
	if !d.DrainIfIdle() {
		t.Fatal("must report idle once the active job finished")
	}
}
