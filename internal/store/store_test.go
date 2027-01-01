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

func TestApplyServiceConfigKeepsUpdatedAt(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "dockroll.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.CreateServiceIfMissing("api"); err != nil {
		t.Fatal(err)
	}
	const deployed = "2000-01-01T00:00:00Z"
	if _, err := st.db.Exec(`UPDATE services SET updated_at=? WHERE name='api'`, deployed); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyServiceConfig("api", ServiceConfig{}); err != nil {
		t.Fatal(err)
	}
	svc, err := st.GetService("api")
	if err != nil {
		t.Fatal(err)
	}
	if svc.UpdatedAt != deployed || svc.CanarySeconds != 0 {
		t.Fatalf("after no-op apply: %+v", svc)
	}
	if err := st.ApplyServiceConfig("api", ServiceConfig{CanarySeconds: 60, HealthPath: "/ready"}); err != nil {
		t.Fatal(err)
	}
	svc, err = st.GetService("api")
	if err != nil {
		t.Fatal(err)
	}
	if svc.UpdatedAt != deployed || svc.CanarySeconds != 60 || svc.HealthPath != "/ready" {
		t.Fatalf("after apply: %+v", svc)
	}
}

func TestServiceReleaseTaskCreationIsIdempotentAndTracksAttempt(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "dockroll.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	release, created, err := st.CreateServiceReleaseWithTask(
		"submission-1", "sha1:bundle", "api", "example/api:1",
		"release-1", "attempt-1", "task-1", `{"id":"sha1:bundle"}`,
	)
	if err != nil || !created {
		t.Fatalf("create release: created=%v err=%v", created, err)
	}
	if release.ID != "release-1" || release.TaskID != "task-1" || release.Attempt != 1 ||
		release.Status != "queued" || release.Image != "example/api:1" {
		t.Fatalf("initial release = %+v", release)
	}
	reused, created, err := st.CreateServiceReleaseWithTask(
		"submission-1", "sha1:bundle", "api", "example/api:1",
		"release-duplicate", "attempt-duplicate", "task-duplicate", "{}",
	)
	if err != nil || created || reused.ID != release.ID || reused.TaskID != release.TaskID {
		t.Fatalf("reuse release: release=%+v created=%v err=%v", reused, created, err)
	}
	if _, _, err := st.CreateServiceReleaseWithTask(
		"submission-1", "sha1:other", "api", "example/api:1",
		"release-other", "attempt-other", "task-other", "{}",
	); err == nil {
		t.Fatal("reusing a submission ID for different content should fail")
	}
	tasks, err := st.ActiveTasks()
	if err != nil || len(tasks) != 1 || tasks[0].ID != "task-1" {
		t.Fatalf("active tasks = %+v, err=%v", tasks, err)
	}
	if err := st.UpdateServiceReleaseAttempt(release.ID, "attempt-1", "running", "deploying", "", "job-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateServiceReleaseAttempt(release.ID, "attempt-1", "failed", "health check", "unhealthy", ""); err != nil {
		t.Fatal(err)
	}
	release, err = st.GetServiceRelease(release.ID)
	if err != nil || release.Status != "failed" || release.Step != "health check" ||
		release.Error != "unhealthy" || release.JobID != "job-1" || release.FinishedAt == "" {
		t.Fatalf("final release = %+v, err=%v", release, err)
	}
}

func TestMarkInterruptedServiceReleasesIncludesFailedQueuedTask(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "dockroll.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	release, _, err := st.CreateServiceReleaseWithTask(
		"submission-2", "bundle-2", "api", "example/api:2",
		"release-2", "attempt-2", "task-2", "{}",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FinishTask("task-2", "failed", "interrupted", "process exited"); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkInterruptedServiceReleases(); err != nil {
		t.Fatal(err)
	}
	release, err = st.GetServiceRelease(release.ID)
	if err != nil || release.Status != "interrupted" || release.Step != "interrupted" {
		t.Fatalf("interrupted release = %+v, err=%v", release, err)
	}
}

func TestRetryableReleaseInputsRemainUntilLaterSuccess(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "dockroll.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	failed, _, err := st.CreateServiceReleaseWithTask(
		"submission-failed", "failed-bundle", "api", "example/api:1",
		"release-failed", "attempt-failed", "task-failed", "{}",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateServiceReleaseAttempt(failed.ID, "attempt-failed", "failed", "health", "unhealthy", ""); err != nil {
		t.Fatal(err)
	}
	ids, err := st.RetryableReleaseBundleIDs()
	if err != nil || len(ids) != 1 || ids[0] != "failed-bundle" {
		t.Fatalf("retryable inputs = %v, err=%v", ids, err)
	}
	next, _, err := st.CreateServiceReleaseWithTask(
		"submission-next", "next-bundle", "api", "example/api:2",
		"release-next", "attempt-next", "task-next", "{}",
	)
	if err != nil {
		t.Fatal(err)
	}
	ids, err = st.RetryableReleaseBundleIDs()
	if err != nil || len(ids) != 2 || !containsString(ids, "failed-bundle") || !containsString(ids, "next-bundle") {
		t.Fatalf("input while next release is queued = %v, err=%v", ids, err)
	}
	if err := st.UpdateServiceReleaseAttempt(next.ID, "attempt-next", "succeeded", "done", "", "job-next"); err != nil {
		t.Fatal(err)
	}
	ids, err = st.RetryableReleaseBundleIDs()
	if err != nil || len(ids) != 0 {
		t.Fatalf("retryable inputs after success = %v, err=%v", ids, err)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
