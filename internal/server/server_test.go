package server

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cuipeiyu/dockroll/internal/deployer"
	"github.com/cuipeiyu/dockroll/internal/nginxconf"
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
