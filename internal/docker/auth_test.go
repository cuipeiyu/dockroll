package docker

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func writeDockerConfig(t *testing.T, content string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dir)
}

func decodeAuthHeader(t *testing.T, header string) authEntry {
	t.Helper()
	raw, err := base64.URLEncoding.DecodeString(header)
	if err != nil {
		t.Fatalf("decode X-Registry-Auth: %v", err)
	}
	var got authEntry
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal X-Registry-Auth: %v", err)
	}
	return got
}

func TestRegistryAuthHeaderFromAuths(t *testing.T) {
	auth := base64.StdEncoding.EncodeToString([]byte("cnb-user:cnb-pass"))
	writeDockerConfig(t, `{"auths":{"https://docker.cnb.cool":{"auth":"`+auth+`"}}}`)

	header := registryAuthHeader("docker.cnb.cool/chengmandian/qxb/admin-web:0.1.1")
	if header == "" {
		t.Fatal("expected X-Registry-Auth header")
	}
	got := decodeAuthHeader(t, header)
	if got.Username != "cnb-user" || got.Password != "cnb-pass" || got.ServerAddress != "docker.cnb.cool" {
		t.Fatalf("auth = %+v", got)
	}
}

func TestRegistryAuthHeaderAbsentForPublicImage(t *testing.T) {
	writeDockerConfig(t, `{"auths":{"https://docker.cnb.cool":{"auth":"dXNlcjpwYXNz"}}}`)
	if got := registryAuthHeader("nginx:stable-alpine"); got != "" {
		t.Fatalf("expected no auth header, got %q", got)
	}
}

func TestImagePullSendsRegistryAuth(t *testing.T) {
	auth := base64.StdEncoding.EncodeToString([]byte("cnb-user:cnb-pass"))
	writeDockerConfig(t, `{"auths":{"docker.cnb.cool":{"auth":"`+auth+`"}}}`)

	var header string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/images/create" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.String())
		}
		header = r.Header.Get("X-Registry-Auth")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}\n"))
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ImagePull(t.Context(), "docker.cnb.cool/chengmandian/qxb/admin-web:0.1.1"); err != nil {
		t.Fatal(err)
	}
	got := decodeAuthHeader(t, header)
	if got.Username != "cnb-user" || got.Password != "cnb-pass" {
		t.Fatalf("auth = %+v", got)
	}
}

func TestRegistryAuthHeaderCredHelper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell-based credential helper fixture")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nread server\nif [ \"$server\" = \"docker.cnb.cool\" ]; then\n  printf '{\"Username\":\"helper-user\",\"Secret\":\"helper-pass\"}'\nelse\n  exit 1\nfi\n"
	if err := os.WriteFile(filepath.Join(dir, "docker-credential-fixture"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	writeDockerConfig(t, `{"credHelpers":{"docker.cnb.cool":"fixture"}}`)

	header := registryAuthHeader("docker.cnb.cool/foo/bar:v1")
	if header == "" {
		t.Fatal("expected X-Registry-Auth header from credential helper")
	}
	got := decodeAuthHeader(t, header)
	if got.Username != "helper-user" || got.Password != "helper-pass" || got.ServerAddress != "docker.cnb.cool" {
		t.Fatalf("auth = %+v", got)
	}
}
