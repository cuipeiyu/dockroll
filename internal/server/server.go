// Package server exposes the dockroll HTTP API.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/cuipeiyu/dockroll/internal/config"
	"github.com/cuipeiyu/dockroll/internal/deployer"
	"github.com/cuipeiyu/dockroll/internal/sites"
	"github.com/cuipeiyu/dockroll/internal/store"
)

type Server struct {
	cfg     *config.Config
	st      *store.Store
	dep     *deployer.Deployer
	sites   *sites.Manager
	log     *slog.Logger
	version string
}

func New(cfg *config.Config, st *store.Store, dep *deployer.Deployer, siteMgr *sites.Manager, log *slog.Logger, version string) http.Handler {
	s := &Server{cfg: cfg, st: st, dep: dep, sites: siteMgr, log: log, version: version}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /internal/deploy", s.handleDeploy)
	mux.HandleFunc("GET /internal/jobs/{id}", s.handleJob)
	mux.HandleFunc("GET /internal/services", s.handleServices)
	mux.HandleFunc("GET /internal/active", s.handleActive)
	mux.HandleFunc("POST /internal/nginx/reload", s.handleNginxReload)
	mux.HandleFunc("POST /internal/sites/{site}/push", s.handleSitePush)
	mux.HandleFunc("POST /internal/sites/{site}/rollback", s.handleSiteRollback)
	mux.HandleFunc("GET /internal/sites", s.handleSites)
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

func (s *Server) authorized(r *http.Request) bool {
	want := s.cfg.AuthToken
	if want == "" {
		return true
	}
	got := r.Header.Get("X-Dockroll-Token")
	if got == "" {
		if a := r.Header.Get("Authorization"); len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
			got = strings.TrimSpace(a[7:])
		}
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	raw, _ := io.ReadAll(r.Body)

	var body struct {
		Name    string `json:"name"`
		Image   string `json:"image"`
		Compose string `json:"compose"`
		Workdir string `json:"workdir"`
	}
	name := r.URL.Query().Get("name")
	image := r.URL.Query().Get("image")
	workdir := r.URL.Query().Get("workdir")
	composeYAML := ""
	trimmed := strings.TrimSpace(string(raw))
	isJSON := strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "json") || strings.HasPrefix(trimmed, "{")
	if len(trimmed) > 0 && isJSON {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid json body: "+err.Error())
			return
		}
		if body.Name != "" {
			name = body.Name
		}
		if body.Image != "" {
			image = body.Image
		}
		if body.Workdir != "" {
			workdir = body.Workdir
		}
		composeYAML = body.Compose
	}
	name = strings.TrimSpace(name)
	image = strings.TrimSpace(image)
	workdir = strings.TrimSpace(workdir)
	if name == "" {
		writeErr(w, http.StatusBadRequest, "name is required (JSON body or query string)")
		return
	}
	if !deployer.ValidServiceName(name) {
		writeErr(w, http.StatusBadRequest, "invalid service name: must match ^[a-z0-9][a-z0-9_-]{0,31}$")
		return
	}
	if image != "" && !deployer.ValidImageRef(image) {
		writeErr(w, http.StatusBadRequest, "invalid image reference")
		return
	}
	jobID, busy, err := s.dep.Deploy(name, image, composeYAML, workdir)
	if err != nil {
		if errors.Is(err, deployer.ErrDraining) {
			writeErr(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		s.log.Warn("enqueue deploy rejected", "service", name, "err", err)
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if busy {
		writeErr(w, http.StatusConflict, "a deployment is already in progress for service "+name)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"job_id":  jobID,
		"service": name,
		"image":   image,
		"status":  "queued",
	})
}

func (s *Server) handleJob(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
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
	if !s.authorized(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	svcs, err := s.dep.ListServices(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"services": svcs})
}

func (s *Server) handleActive(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	jobs, err := s.dep.ListActiveDeployments()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"active": jobs})
}

func (s *Server) handleNginxReload(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := s.dep.ReloadNginx(ctx); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "reloaded"})
}

func (s *Server) handleSitePush(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if s.sites == nil {
		writeErr(w, http.StatusServiceUnavailable, "site manager is not configured")
		return
	}
	site := r.PathValue("site")
	r.Body = http.MaxBytesReader(w, r.Body, 4<<30)
	res, err := s.sites.Push(r.Context(), site, r.Body, r.URL.Query()["check"])
	if err != nil {
		s.log.Warn("site push rejected", "site", site, "err", err)
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSiteRollback(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if s.sites == nil {
		writeErr(w, http.StatusServiceUnavailable, "site manager is not configured")
		return
	}
	site := r.PathValue("site")
	ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
	defer cancel()
	res, err := s.sites.Rollback(ctx, site)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSites(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if s.sites == nil {
		writeErr(w, http.StatusServiceUnavailable, "site manager is not configured")
		return
	}
	list, err := s.sites.List()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sites": list})
}

func (s *Server) handleSecretPut(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if s.sites == nil {
		writeErr(w, http.StatusServiceUnavailable, "site manager is not configured")
		return
	}
	name := r.PathValue("name")
	r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
	n, err := s.sites.PutSecret(name, r.Body)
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
