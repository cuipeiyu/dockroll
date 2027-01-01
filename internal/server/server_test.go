package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/cuipeiyu/dockroll/internal/bundle"
	"github.com/cuipeiyu/dockroll/internal/deployer"
	"github.com/cuipeiyu/dockroll/internal/nginxconf"
	"github.com/cuipeiyu/dockroll/internal/store"
)

func TestLegacyDeployRouteIsGone(t *testing.T) {
	h := New(nil, nil, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), "v")
	req := httptest.NewRequest(http.MethodPost, "/internal/deploy?name=api", bytes.NewReader(nil))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d body=%s, want 404/405", rec.Code, rec.Body.String())
	}
}

func TestUploadsRejectedWhileDraining(t *testing.T) {
	dep := &deployer.Deployer{}
	dep.DrainIfIdle()
	s := &Server{
		dep: dep,
		nc:  nginxconf.New(nginxconf.Options{}),
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	req := httptest.NewRequest(http.MethodPost, "/internal/uploads", bytes.NewReader([]byte(`{}`)))
	rec := httptest.NewRecorder()
	s.handleUploadInit(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("init while draining: status=%d body=%s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodPut, "/internal/uploads/abc", bytes.NewReader(nil))
	rec = httptest.NewRecorder()
	s.handleUploadPut(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("put while draining: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestConcurrentUploadPutReturnsOwnTaskID(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "dockroll.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	root := t.TempDir()
	nc := nginxconf.New(nginxconf.Options{
		DataDir:    root,
		RootDir:    filepath.Join(root, "nginx"),
		UploadsDir: filepath.Join(root, "uploads"),
	})
	const uploadCount = 64
	type upload struct {
		id      string
		archive []byte
	}
	uploads := make([]upload, uploadCount)
	for i := range uploads {
		id := fmt.Sprintf("bundle-%02d", i)
		content := []byte("services:\n  app:\n    image: example/app\n")
		sum := sha256.Sum256(content)
		meta := bundle.Meta{
			ID:   id,
			Kind: "deploy",
			Files: []bundle.File{{
				Path:   "docker-compose.yml",
				Size:   int64(len(content)),
				SHA256: hex.EncodeToString(sum[:]),
			}},
		}
		stageDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(stageDir, "docker-compose.yml"), content, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := nc.SaveUploadMeta(meta); err != nil {
			t.Fatal(err)
		}
		var archive bytes.Buffer
		if err := bundle.WriteArchive(stageDir, meta, &archive); err != nil {
			t.Fatal(err)
		}
		uploads[i] = upload{id: id, archive: archive.Bytes()}
	}

	h := New(st, nil, nc, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), "v")
	type result struct {
		uploadID string
		status   int
		body     []byte
	}
	results := make(chan result, uploadCount)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, item := range uploads {
		item := item
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodPut, "/internal/uploads/"+item.id, bytes.NewReader(item.archive))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			results <- result{uploadID: item.id, status: rec.Code, body: rec.Body.Bytes()}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	for res := range results {
		if res.status != http.StatusAccepted {
			t.Fatalf("upload %s: status=%d body=%s", res.uploadID, res.status, res.body)
		}
		var response struct {
			ID     string `json:"id"`
			TaskID string `json:"task_id"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(res.body, &response); err != nil {
			t.Fatalf("upload %s: decode response: %v", res.uploadID, err)
		}
		if response.ID != res.uploadID || response.TaskID == "" || response.Status != "queued" {
			t.Fatalf("upload %s: unexpected response %+v", res.uploadID, response)
		}
		task, err := st.GetTask(response.TaskID)
		if err != nil {
			t.Fatalf("upload %s: task %s not found: %v", res.uploadID, response.TaskID, err)
		}
		var payload struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(task.Payload), &payload); err != nil {
			t.Fatalf("upload %s: decode task payload: %v", res.uploadID, err)
		}
		if payload.ID != res.uploadID {
			t.Errorf("upload %s returned task %s for bundle %s", res.uploadID, response.TaskID, payload.ID)
		}
	}
}

func TestDeploySubmissionRetryReturnsSameReleaseButNewSubmissionDoesNot(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "dockroll.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := t.TempDir()
	nc := nginxconf.New(nginxconf.Options{
		DataDir: root, RootDir: filepath.Join(root, "nginx"), UploadsDir: filepath.Join(root, "uploads"),
	})
	content := []byte("services:\n  api:\n    image: example/api:1\n")
	sum := sha256.Sum256(content)
	meta := bundle.Meta{
		ID: "same-content", SubmissionID: "0123456789abcdef0123456789abcdef", Kind: "deploy",
		Files: []bundle.File{{
			Path: "docker-compose.yml", Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:]),
		}},
	}
	stageDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stageDir, "docker-compose.yml"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := bundle.WriteArchive(stageDir, meta, &archive); err != nil {
		t.Fatal(err)
	}
	h := New(st, nil, nc, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), "v")
	post := func(m bundle.Meta) (int, map[string]any) {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/internal/uploads", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var response map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode POST response %q: %v", rec.Body.String(), err)
		}
		return rec.Code, response
	}

	if code, res := post(meta); code != http.StatusCreated || res["status"] != "pending-upload" {
		t.Fatalf("initial meta: status=%d response=%v", code, res)
	}
	putPath := "/internal/uploads/" + meta.ID + "?submission_id=" + meta.SubmissionID
	req := httptest.NewRequest(http.MethodPut, putPath, bytes.NewReader(archive.Bytes()))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("first upload: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var first map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	firstRelease, firstTask := first["release_id"], first["task_id"]
	if firstRelease == nil || firstTask == nil || first["service"] != "api" || first["image"] != "example/api:1" {
		t.Fatalf("first release response = %v", first)
	}
	if code, duplicate := post(meta); code != http.StatusAccepted ||
		duplicate["status"] != "already-present" || duplicate["release_id"] != firstRelease ||
		duplicate["task_id"] != firstTask {
		t.Fatalf("idempotent retry: status=%d response=%v", code, duplicate)
	}

	meta.SubmissionID = "fedcba9876543210fedcba9876543210"
	if code, second := post(meta); code != http.StatusAccepted ||
		second["status"] != "already-present" || second["release_id"] == firstRelease {
		t.Fatalf("new push of same content: status=%d response=%v", code, second)
	}
	tasks, err := st.ActiveTasks()
	if err != nil || len(tasks) != 2 {
		t.Fatalf("active tasks = %d (%+v), err=%v", len(tasks), tasks, err)
	}
}

func TestConcurrentSameBundleSubmissionsHaveIndependentMetadataAndReleases(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "dockroll.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	root := t.TempDir()
	nc := nginxconf.New(nginxconf.Options{
		DataDir: root, RootDir: filepath.Join(root, "nginx"), UploadsDir: filepath.Join(root, "uploads"),
	})
	content := []byte("services:\n  api:\n    image: example/api:1\n")
	sum := sha256.Sum256(content)
	base := bundle.Meta{
		ID: "concurrent-same-bundle", Kind: "deploy",
		Files: []bundle.File{{
			Path: "docker-compose.yml", Size: int64(len(content)), SHA256: hex.EncodeToString(sum[:]),
		}},
	}
	stageDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(stageDir, "docker-compose.yml"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := bundle.WriteArchive(stageDir, base, &archive); err != nil {
		t.Fatal(err)
	}
	h := New(st, nil, nc, nil, slog.New(slog.NewTextHandler(io.Discard, nil)), "v")
	submissions := []string{
		"0123456789abcdef0123456789abcdef",
		"fedcba9876543210fedcba9876543210",
	}
	for _, id := range submissions {
		meta := base
		meta.SubmissionID = id
		raw, _ := json.Marshal(meta)
		req := httptest.NewRequest(http.MethodPost, "/internal/uploads", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST submission %s: status=%d body=%s", id, rec.Code, rec.Body.String())
		}
	}
	type result struct {
		status int
		body   []byte
	}
	results := make(chan result, len(submissions))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, id := range submissions {
		id := id
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			path := "/internal/uploads/" + base.ID + "?submission_id=" + id
			req := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(archive.Bytes()))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			results <- result{status: rec.Code, body: rec.Body.Bytes()}
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	releases := map[string]bool{}
	tasks := map[string]bool{}
	for res := range results {
		if res.status != http.StatusAccepted {
			t.Fatalf("PUT: status=%d body=%s", res.status, res.body)
		}
		var response struct {
			ReleaseID string `json:"release_id"`
			TaskID    string `json:"task_id"`
		}
		if err := json.Unmarshal(res.body, &response); err != nil {
			t.Fatal(err)
		}
		if response.ReleaseID == "" || response.TaskID == "" ||
			releases[response.ReleaseID] || tasks[response.TaskID] {
			t.Fatalf("non-independent response: %+v", response)
		}
		releases[response.ReleaseID] = true
		tasks[response.TaskID] = true
	}
	if len(releases) != 2 || len(tasks) != 2 {
		t.Fatalf("releases=%v tasks=%v", releases, tasks)
	}
}
