package server

import (
	"bytes"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"
)

func TestHandleDeployRejectsOversizedBody(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	req := httptest.NewRequest("POST", "/internal/deploy?name=api", bytes.NewReader(make([]byte, 3<<20)))
	rec := httptest.NewRecorder()
	s.handleDeploy(rec, req)
	if rec.Code != 413 {
		t.Fatalf("status = %d body=%s, want 413", rec.Code, rec.Body.String())
	}
}
