// Package server exposes the dockroll HTTP API.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/cuipeiyu/dockroll/internal/bundle"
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
}

func New(st *store.Store, dep *deployer.Deployer, nc *nginxconf.Manager, notify func(), log *slog.Logger, version string) http.Handler {
	if notify == nil {
		notify = func() {}
	}
	s := &Server{st: st, dep: dep, nc: nc, notify: notify, log: log, version: version}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/jobs/{id}", s.handleJob)
	mux.HandleFunc("GET /internal/services", s.handleServices)
	mux.HandleFunc("GET /internal/active", s.handleActive)
	mux.HandleFunc("POST /internal/uploads", s.handleUploadInit)
	mux.HandleFunc("PUT /internal/uploads/{id}", s.handleUploadPut)
	mux.HandleFunc("GET /internal/tasks/{id}", s.handleTask)
	mux.HandleFunc("GET /internal/tasks", s.handleTaskList)
	mux.HandleFunc("POST /internal/nginx/reload", s.handleNginxReload)
	mux.HandleFunc("GET /internal/nginx/status", s.handleNginxStatus)
	mux.HandleFunc("PUT /internal/secrets/{name...}", s.handleSecretPut)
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
	r.Body = http.MaxBytesReader(w, r.Body, 4<<30)
	meta, err := s.nc.VerifyUpload(id, r.Body)
	if err != nil {
		s.log.Warn("upload rejected", "id", id, "err", err)
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	taskID := bundle.NewID()
	var kind string
	var payload []byte
	switch meta.Kind {
	case "nginx":
		kind = "nginx-apply"
		payload, _ = json.Marshal(map[string]any{"id": id, "checks": r.URL.Query()["check"]})
	case "deploy":
		kind = "deploy"
		payload, _ = json.Marshal(map[string]any{
			"id":      id,
			"service": meta.Deploy.Service,
			"image":   meta.Deploy.Image,
		})
	default:
		writeErr(w, http.StatusBadRequest, "unsupported bundle kind")
		return
	}
	if err := s.st.CreateTask(taskID, kind, string(payload)); err != nil {
		s.nc.DiscardUpload(id)
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notify()
	writeJSON(w, http.StatusAccepted, map[string]any{
		"id":      id,
		"task_id": taskID,
		"kind":    kind,
		"status":  "queued",
	})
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

func (s *Server) handleSecretPut(w http.ResponseWriter, r *http.Request) {
	if s.nc == nil {
		writeErr(w, http.StatusServiceUnavailable, "nginx config manager is not configured")
		return
	}
	name := r.PathValue("name")
	r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
	n, err := s.nc.PutSecret(name, r.Body)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Only the name and size are logged, never the content.
	s.log.Info("secret stored", "name", name, "bytes", n)
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "bytes": n})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "version": s.version})
}
