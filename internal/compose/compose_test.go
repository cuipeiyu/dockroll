package compose

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestParseSingleServicePortInference(t *testing.T) {
	src := []byte(`
services:
  web:
    image: nginx:alpine
    ports:
      - "8080:80"
    expose:
      - "9000"
`)
	p, err := Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	if p.Primary != "web" || p.TargetPort != 80 || p.Image != "nginx:alpine" {
		t.Fatalf("unexpected parse: %+v", p)
	}
}

func TestParsePortForms(t *testing.T) {
	cases := []struct {
		port string
		want int
		ok   bool
	}{
		{"80", 80, true},
		{"8080:80", 80, true},
		{"127.0.0.1:8080:80/tcp", 80, true},
		{"[::1]:8080:443/udp", 443, true},
		{"${PORT}:80", 0, false},
		{"8000-8005:80-85", 0, false},
		{"abc", 0, false},
	}
	for _, c := range cases {
		n, err := parseShortPort(c.port)
		if c.ok && (err != nil || n != c.want) {
			t.Fatalf("parseShortPort(%q) = %d, %v; want %d", c.port, n, err, c.want)
		}
		if !c.ok && err == nil {
			t.Fatalf("parseShortPort(%q) should fail", c.port)
		}
	}
}

func TestParseRequiresPrimaryForMultiService(t *testing.T) {
	src := []byte(`
services:
  web:
    image: nginx
    ports: ["8080:80"]
  cache:
    image: redis:7
`)
	if _, err := Parse(src); err == nil || !strings.Contains(err.Error(), "x-dockroll.service") {
		t.Fatalf("expected x-dockroll.service error, got %v", err)
	}
}

func TestParseRejectsNonPrimaryPortsAndBuildAndHostNetwork(t *testing.T) {
	multi := []byte(`
x-dockroll:
  service: web
  health_path: /ready
  canary_seconds: 30
  weight_new: 19
services:
  web:
    image: app:1
    ports: ["8080:80"]
  side:
    image: busybox
    ports: ["9000:9000"]
`)
	if _, err := Parse(multi); err == nil || !strings.Contains(err.Error(), "publishes host ports") {
		t.Fatalf("expected non-primary ports error, got %v", err)
	}

	noPortsSide := []byte(`
x-dockroll:
  service: web
  port: 80
services:
  web:
    image: app:1
  side:
    image: busybox
`)
	p, err := Parse(noPortsSide)
	if err != nil {
		t.Fatal(err)
	}
	if p.Primary != "web" || p.TargetPort != 0 || p.Dockroll.HealthPath != "" || p.Dockroll.Port == nil || *p.Dockroll.Port != 80 {
		t.Fatalf("unexpected parse: %+v", p)
	}

	build := []byte("services:\n  web:\n    build: .\n")
	if _, err := Parse(build); err == nil || !strings.Contains(err.Error(), "build") {
		t.Fatalf("expected build error, got %v", err)
	}
	hostNet := []byte("services:\n  web:\n    image: app\n    network_mode: host\n")
	if _, err := Parse(hostNet); err == nil || !strings.Contains(err.Error(), "network_mode") {
		t.Fatalf("expected network_mode error, got %v", err)
	}
}

func TestParseXDockrollFields(t *testing.T) {
	src := []byte(`
x-dockroll:
  service: api
  port: 8080
  health_path: /ready
  canary_seconds: 60
  weight_new: 19
  weight_old: 1
  stop_timeout: 30
services:
  api:
    image: app:1
`)
	p, err := Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	x := p.Dockroll
	if x.Service != "api" || x.Port == nil || *x.Port != 8080 || x.HealthPath != "/ready" ||
		x.CanarySeconds == nil || *x.CanarySeconds != 60 || x.WeightNew == nil || *x.WeightNew != 19 ||
		x.WeightOld == nil || *x.WeightOld != 1 || x.StopTimeout == nil || *x.StopTimeout != 30 {
		t.Fatalf("unexpected x-dockroll: %+v", x)
	}
}

func TestRenderRewritesPortsAndKeepsExpose(t *testing.T) {
	src := []byte(`
services:
  web:
    image: app:1
    container_name: myweb
    ports:
      - "8080:80"
      - "81:81"
    expose:
      - "9000"
    labels:
      team: core
    volumes:
      - ./data:/data
`)
	out, err := Render(src, RenderInput{
		SlotPort:   32510,
		SlotID:     "32510",
		Service:    "api",
		Image:      "app:2",
		TargetPort: 80,
		SpecHash:   "abc123",
	})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			Image         string            `yaml:"image"`
			ContainerName string            `yaml:"container_name"`
			Ports         []string          `yaml:"ports"`
			Expose        []string          `yaml:"expose"`
			Labels        map[string]string `yaml:"labels"`
			Volumes       []string          `yaml:"volumes"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	web := doc.Services["web"]
	if web.Image != "app:2" {
		t.Fatalf("image = %q", web.Image)
	}
	if web.ContainerName != "" {
		t.Fatalf("container_name should be removed, got %q", web.ContainerName)
	}
	if len(web.Ports) != 1 || web.Ports[0] != "127.0.0.1:32510:80" {
		t.Fatalf("ports = %v", web.Ports)
	}
	exp := strings.Join(web.Expose, ",")
	if !strings.Contains(exp, "80") || !strings.Contains(exp, "81") || !strings.Contains(exp, "9000") {
		t.Fatalf("expose = %v", web.Expose)
	}
	for k, want := range map[string]string{
		"team":                   "core",
		"dockroll.service":       "api",
		"dockroll.slot":          "32510",
		"dockroll.primary":       "true",
		"dockroll.containerport": "80",
		"dockroll.port":          "32510",
		"dockroll.spechash":      "abc123",
	} {
		if web.Labels[k] != want {
			t.Fatalf("label %s = %q, want %q (all: %v)", k, web.Labels[k], want, web.Labels)
		}
	}
	if len(web.Volumes) != 1 || web.Volumes[0] != "./data:/data" {
		t.Fatalf("volumes lost: %v", web.Volumes)
	}
}

func TestRenderLabelListAndNetworkInjection(t *testing.T) {
	src := []byte(`
x-dockroll:
  service: web
services:
  web:
    image: app:1
    labels:
      - "role=front"
    networks:
      - backend
  side:
    image: redis:7
    labels:
      - "role=cache"
`)
	out, err := Render(src, RenderInput{
		SlotID:     "abcd",
		Service:    "api",
		TargetPort: 80,
		Network:    "nginx_net",
		ProjectDir: "/srv/api",
	})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			Ports    []string          `yaml:"ports"`
			Labels   map[string]string `yaml:"labels"`
			Networks map[string]any    `yaml:"networks"`
		} `yaml:"services"`
		Networks map[string]any `yaml:"networks"`
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	web := doc.Services["web"]
	if web.Labels["role"] != "front" || web.Labels["dockroll.primary"] != "true" || web.Labels["dockroll.projectdir"] != "/srv/api" {
		t.Fatalf("web labels = %v", web.Labels)
	}
	if _, ok := web.Networks["backend"]; !ok {
		t.Fatalf("original network lost: %v", web.Networks)
	}
	if _, ok := web.Networks["nginx_net"]; !ok {
		t.Fatalf("nginx network not attached: %v", web.Networks)
	}
	if _, ok := doc.Networks["nginx_net"]; !ok {
		t.Fatalf("top-level network not declared: %v", doc.Networks)
	}
	if len(web.Ports) != 0 {
		t.Fatalf("no slot port must mean no published port, got %v", web.Ports)
	}
	side := doc.Services["side"]
	if side.Labels["dockroll.service"] != "api" || side.Labels["dockroll.slot"] != "abcd" || side.Labels["dockroll.primary"] != "" {
		t.Fatalf("side labels = %v", side.Labels)
	}
}

func TestRenderRejectsMissingTargetPort(t *testing.T) {
	src := []byte("services:\n  web:\n    image: app\n")
	if _, err := Render(src, RenderInput{SlotID: "1", Service: "api", TargetPort: 0}); err == nil {
		t.Fatal("expected error for missing target port")
	}
}

func TestRenderWritesProjectNameAndHeader(t *testing.T) {
	src := []byte("services:\n  web:\n    image: app:1\n    ports: [\"8080:80\"]\n")
	out, err := Render(src, RenderInput{
		SlotPort:    30001,
		SlotID:      "30001",
		Service:     "api",
		Image:       "app:2",
		TargetPort:  80,
		ProjectDir:  "/srv/api",
		ProjectName: "dockroll_api_30001",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	var doc struct {
		Name string `yaml:"name"`
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Name != "dockroll_api_30001" {
		t.Fatalf("name = %q", doc.Name)
	}
	for _, want := range []string{
		"# Generated by dockroll for service api (slot 30001)",
		"# Compose project: dockroll_api_30001",
		"# Project directory (relative paths, .env): /srv/api",
		"--project-directory /srv/api",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("rendered compose missing %q:\n%s", want, text)
		}
	}
}

func TestParseAndRenderSingleton(t *testing.T) {
	src := []byte(`services:
  nginx:
    image: nginx:1.27
    container_name: my-nginx
    ports: ["80:80", "443:443"]
    volumes: ["./conf:/etc/nginx/conf.d:ro"]
x-dockroll:
  strategy: singleton
  validate: "nginx -t"
`)
	p, err := Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	if p.Strategy != "singleton" || p.Primary != "nginx" {
		t.Fatalf("parsed = %+v", p)
	}
	out, err := Render(src, RenderInput{
		SlotID:      "singleton",
		Service:     "gateway",
		Image:       "nginx:1.27.3",
		ProjectDir:  "/srv/gateway",
		ProjectName: "dockroll_gateway",
	})
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	var doc struct {
		Services map[string]struct {
			Image         string            `yaml:"image"`
			ContainerName string            `yaml:"container_name"`
			Ports         []string          `yaml:"ports"`
			Expose        []string          `yaml:"expose"`
			Labels        map[string]string `yaml:"labels"`
		} `yaml:"services"`
		Name string `yaml:"name"`
	}
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	svc := doc.Services["nginx"]
	if svc.Image != "nginx:1.27.3" {
		t.Fatalf("image = %q", svc.Image)
	}
	if svc.ContainerName != "my-nginx" {
		t.Fatalf("container_name = %q, want preserved", svc.ContainerName)
	}
	if len(svc.Ports) != 2 || svc.Ports[0] != "80:80" || svc.Ports[1] != "443:443" {
		t.Fatalf("ports = %v, want untouched", svc.Ports)
	}
	if len(svc.Expose) != 0 {
		t.Fatalf("expose = %v, want none", svc.Expose)
	}
	if doc.Name != "dockroll_gateway" {
		t.Fatalf("name = %q", doc.Name)
	}
	if svc.Labels["dockroll.slot"] != "singleton" || svc.Labels["dockroll.strategy"] != "singleton" ||
		svc.Labels["dockroll.primary"] != "true" || svc.Labels["dockroll.service"] != "gateway" {
		t.Fatalf("labels = %v", svc.Labels)
	}
	if _, hasPort := svc.Labels["dockroll.port"]; hasPort {
		t.Fatalf("singleton must not carry a slot port label: %v", svc.Labels)
	}
	if !strings.Contains(text, "nginx -t") || strings.Contains(text, "8080:80") {
		t.Fatalf("unexpected render:\n%s", text)
	}
}

func TestParseRejectsUnknownStrategy(t *testing.T) {
	src := []byte("services:\n  web:\n    image: app:1\nx-dockroll:\n  strategy: rolling\n")
	if _, err := Parse(src); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("expected strategy error, got %v", err)
	}
}
