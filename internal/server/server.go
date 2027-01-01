// Package server exposes the dockroll HTTP API.
//
// Development notes:
//   - The TCP API has no authentication and must stay loopback-only; remote
//     access goes through the SSH relay (dockroll-agent relay) into the
//     control socket.
//   - Upload flow: POST /internal/uploads (bundle-meta) returns either
//     "pending-upload" (the archive must be PUT next) or "already-present"
//     (the daemon already holds that bundle id: the upload is skipped and the
//     state is reset for the next step). Deploy tasks get queued right there;
//     nginx bundles are claimed by the background scanner.
//   - A deploy task payload carries only the bundle id: the service name and
//     image come from the compose file of the uploaded bundle.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/cuipeiyu/dockroll/internal/bundle"
	"github.com/cuipeiyu/dockroll/internal/compose"
	"github.com/cuipeiyu/dockroll/internal/deployer"
	"github.com/cuipeiyu/dockroll/internal/nginxconf"
	"github.com/cuipeiyu/dockroll/internal/store"
)

type Server struct {
	st      *store.Store
	dep     *deployer.Deployer
	nc      *nginxconf.Manager
	notify  func()
	log     *slog.Logger
	version string
	locksMu sync.Mutex
	locks   map[string]*requestLock
}

type requestLock struct {
	mu   sync.Mutex
	refs int
}

func New(st *store.Store, dep *deployer.Deployer, nc *nginxconf.Manager, notify func(), log *slog.Logger, version string) http.Handler {
	if notify == nil {
		notify = func() {}
	}
	s := &Server{st: st, dep: dep, nc: nc, notify: notify, log: log, version: version, locks: make(map[string]*requestLock)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/jobs/{id}", s.handleJob)
	mux.HandleFunc("GET /internal/releases/{id}", s.handleRelease)
	mux.HandleFunc("GET /internal/services", s.handleServices)
	mux.HandleFunc("GET /internal/active", s.handleActive)
	mux.HandleFunc("POST /internal/uploads", s.handleUploadInit)
	mux.HandleFunc("PUT /internal/uploads/{id}", s.handleUploadPut)
	mux.HandleFunc("GET /internal/tasks/{id}", s.handleTask)
	mux.HandleFunc("GET /internal/tasks", s.handleTaskList)
	mux.HandleFunc("POST /internal/nginx/reload", s.handleNginxReload)
	mux.HandleFunc("GET /internal/nginx/status", s.handleNginxStatus)
	mux.HandleFunc("GET /internal/healthz", s.handleHealth)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) handleJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d, err := s.st.GetDeployment(id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "job not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) handleServices(w http.ResponseWriter, r *http.Request) {
	svcs, err := s.dep.ListServices(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": svcs})
}

func (s *Server) handleActive(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.dep.ListActiveDeployments()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	tasks, err := s.st.ActiveTasks()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"active": jobs, "tasks": tasks})
}

func (s *Server) handleUploadInit(w http.ResponseWriter, r *http.Request) {
	if s.nc == nil {
		writeErr(w, http.StatusServiceUnavailable, "nginx config manager is not configured")
		return
	}
	if s.dep != nil && s.dep.Draining() {
		writeErr(w, http.StatusServiceUnavailable, deployer.ErrDraining.Error())
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body: "+err.Error())
		return
	}
	var meta bundle.Meta
	if err := json.Unmarshal(raw, &meta); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid bundle-meta json: "+err.Error())
		return
	}
	if err := meta.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	unlock := s.lockUpload(meta)
	defer unlock()
	if meta.Kind == "deploy" && meta.SubmissionID != "" {
		release, err := s.st.GetServiceReleaseBySubmission(meta.SubmissionID)
		if err == nil {
			if release.BundleID != meta.ID {
				writeErr(w, http.StatusConflict, "submission id was already used for a different bundle")
				return
			}
			s.writeReleaseAccepted(w, http.StatusAccepted, meta.ID, release, true)
			return
		}
		if !errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	// The bundle id is the archive content hash: if the daemon already holds
	// the exact same archive, skip the upload and reset the bundle state so
	// the next step (deploy queue / nginx apply) runs again.
	if s.nc.BundlePresent(meta.ID) {
		if meta.Kind == "deploy" {
			if err := s.nc.ValidateMetaRules(meta); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			parsed, err := s.parseDeployBundle(meta.ID)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			release, created, err := s.createServiceRelease(meta, parsed)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			if created {
				s.notify()
			}
			s.writeReleaseAccepted(w, http.StatusAccepted, meta.ID, release, true)
			return
		}
		if err := s.nc.ReuseExisting(meta); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s.notify()
		writeJSON(w, http.StatusOK, map[string]any{"id": meta.ID, "kind": meta.Kind, "status": "already-present"})
		return
	}
	if err := s.nc.ValidateMeta(meta); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.nc.SaveUploadMeta(meta); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": meta.ID, "kind": meta.Kind, "status": "pending-upload"})
}

func (s *Server) handleUploadPut(w http.ResponseWriter, r *http.Request) {
	if s.nc == nil {
		writeErr(w, http.StatusServiceUnavailable, "nginx config manager is not configured")
		return
	}
	if s.dep != nil && s.dep.Draining() {
		writeErr(w, http.StatusServiceUnavailable, deployer.ErrDraining.Error())
		return
	}
	id := r.PathValue("id")
	submissionID := r.URL.Query().Get("submission_id")
	if !bundle.ValidID(id) || (submissionID != "" && !bundle.ValidSubmissionID(submissionID)) {
		writeErr(w, http.StatusBadRequest, "invalid bundle or submission id")
		return
	}
	unlock := s.lockUpload(bundle.Meta{ID: id, SubmissionID: submissionID, Kind: "deploy"})
	defer unlock()
	r.Body = http.MaxBytesReader(w, r.Body, 4<<30)
	meta, err := s.nc.VerifyUploadFor(id, submissionID, r.Body)
	if err != nil {
		s.log.Warn("upload rejected", "id", id, "err", err)
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// An nginx push ends here: the bundle is verified on disk and the request
	// returns. A background scanner picks verified uploads and queues the
	// async apply task; push itself does not create or wait for a task.
	if meta.Kind == "nginx" {
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "kind": "nginx", "status": "verified"})
		s.notify()
		return
	}
	if meta.Kind != "deploy" {
		writeErr(w, http.StatusBadRequest, "unsupported bundle kind")
		return
	}
	parsed, err := s.parseDeployBundle(id)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	release, _, err := s.createServiceRelease(meta, parsed)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notify()
	s.writeReleaseAccepted(w, http.StatusAccepted, id, release, false)
}

func (s *Server) createServiceRelease(meta bundle.Meta, parsed *compose.Parsed) (*store.ServiceRelease, bool, error) {
	submissionID := meta.SubmissionID
	if submissionID == "" {
		submissionID = bundle.NewSubmissionID()
		if submissionID == "" {
			return nil, false, errors.New("generate submission id: secure random source unavailable")
		}
	}
	releaseID, attemptID, taskID := "rel-"+bundle.NewID(), "attempt-"+bundle.NewID(), bundle.NewID()
	payload, err := json.Marshal(map[string]any{
		"id":                   meta.ID,
		"release_id":           releaseID,
		"attempt_id":           attemptID,
		"submission_id":        submissionID,
		"upload_submission_id": meta.SubmissionID,
	})
	if err != nil {
		return nil, false, err
	}
	return s.st.CreateServiceReleaseWithTask(
		submissionID, meta.ID, parsed.Primary, parsed.Image, releaseID, attemptID, taskID, string(payload),
	)
}

func (s *Server) writeReleaseAccepted(w http.ResponseWriter, status int, bundleID string, release *store.ServiceRelease, alreadyPresent bool) {
	state := release.Status
	if alreadyPresent {
		state = "already-present"
	}
	writeJSON(w, status, map[string]any{
		"id": bundleID, "kind": "deploy", "status": state, "release_id": release.ID,
		"service": release.Service, "image": release.Image, "release_status": release.Status,
		"task_id": release.TaskID, "job_id": release.JobID,
	})
}

func (s *Server) parseDeployBundle(id string) (*compose.Parsed, error) {
	workdir := s.nc.UploadDir(id)
	var src []byte
	var err error
	for _, name := range []string{"docker-compose.yml", "compose.yml"} {
		src, err = os.ReadFile(filepath.Join(workdir, name))
		if err == nil {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("compose file not found in deploy bundle %s: %w", id, err)
	}
	parsed, err := compose.Parse(src)
	if err != nil {
		return nil, err
	}
	return parsed, nil
}

func (s *Server) lockUpload(meta bundle.Meta) func() {
	keys := []string{"bundle:" + meta.ID}
	if meta.SubmissionID != "" {
		keys = append(keys, "submission:"+meta.SubmissionID)
	}
	sort.Strings(keys)
	locks := make([]*requestLock, 0, len(keys))
	s.locksMu.Lock()
	for _, key := range keys {
		lock := s.locks[key]
		if lock == nil {
			lock = &requestLock{}
			s.locks[key] = lock
		}
		lock.refs++
		locks = append(locks, lock)
	}
	s.locksMu.Unlock()
	for _, lock := range locks {
		lock.mu.Lock()
	}
	return func() {
		for i := len(locks) - 1; i >= 0; i-- {
			locks[i].mu.Unlock()
		}
		s.locksMu.Lock()
		for i, key := range keys {
			locks[i].refs--
			if locks[i].refs == 0 {
				delete(s.locks, key)
			}
		}
		s.locksMu.Unlock()
	}
}

func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request) {
	release, err := s.st.GetServiceRelease(r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "release not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, release)
}

func (s *Server) handleTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	t, err := s.st.GetTask(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if t == nil {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handleTaskList(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.ListTasks(20)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": list})
}

func (s *Server) handleNginxReload(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := s.dep.ReloadNginx(ctx); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "reloaded"})
}

func (s *Server) handleNginxStatus(w http.ResponseWriter, r *http.Request) {
	if s.nc == nil {
		writeErr(w, http.StatusServiceUnavailable, "nginx config manager is not configured")
		return
	}
	st := s.nc.Status()
	tasks, _ := s.st.ListTasks(10)
	writeJSON(w, http.StatusOK, map[string]any{"active_id": st.ActiveID, "active_dir": st.ActiveDir, "tasks": tasks})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": s.version})
}
