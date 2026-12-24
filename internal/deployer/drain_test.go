package deployer

import (
	"errors"
	"testing"
)

func TestDrainRejectsNewDeployments(t *testing.T) {
	d := &Deployer{}
	if !d.DrainIfIdle() {
		t.Fatal("fresh deployer should be idle")
	}
	_, _, err := d.Deploy("api", "app:1", "", "")
	if !errors.Is(err, ErrDraining) {
		t.Fatalf("expected ErrDraining, got %v", err)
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
	// Draining must already be latched so new jobs are rejected.
	if _, _, err := d.Deploy("api", "app:1", "", ""); !errors.Is(err, ErrDraining) {
		t.Fatalf("expected ErrDraining while waiting for active jobs, got %v", err)
	}

	d.activeMu.Lock()
	d.active--
	d.activeMu.Unlock()
	if !d.DrainIfIdle() {
		t.Fatal("must report idle once the active job finished")
	}
}
