package store

import (
	"path/filepath"
	"testing"
)

func TestListActiveDeployments(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "dockroll.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	for _, id := range []string{"j1", "j2", "j3"} {
		if err := st.CreateDeployment(id, "api", "app:1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpdateDeployment("j1", "running", "compose up", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateDeployment("j2", "running", "canary", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishDeployment("j3", "succeeded", "done", ""); err != nil {
		t.Fatal(err)
	}

	active, err := st.ListActiveDeployments()
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 2 {
		t.Fatalf("active = %d (%+v), want 2", len(active), active)
	}
	got := map[string]string{}
	for _, d := range active {
		got[d.ID] = d.Step
	}
	if got["j1"] != "compose up" || got["j2"] != "canary" {
		t.Fatalf("active jobs = %+v", got)
	}

	if err := st.FinishDeployment("j1", "succeeded", "done", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishDeployment("j2", "failed", "canary", "boom"); err != nil {
		t.Fatal(err)
	}
	active, err = st.ListActiveDeployments()
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 0 {
		t.Fatalf("active after finish = %+v", active)
	}
}
