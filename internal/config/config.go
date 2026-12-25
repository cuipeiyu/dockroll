// Package config loads dockroll configuration. The config file is optional:
// every field has a sensible default so the daemon can run with zero config.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen        string             `yaml:"listen"`
	ControlSocket string             `yaml:"control_socket"`
	ControlURL    string             `yaml:"control_url"`
	ControlURLSet bool               `yaml:"-"` // control_url came from the config file or DOCKROLL_URL
	DBPath        string             `yaml:"db_path"`
	DockerHost    string             `yaml:"docker_host"`
	PortPool      string             `yaml:"port_pool"`
	Defaults      Defaults           `yaml:"defaults"`
	Nginx         Nginx              `yaml:"nginx"`
	Services      map[string]Service `yaml:"services"`
}

type Defaults struct {
	HealthPath    string `yaml:"health_path"`
	ContainerPort int    `yaml:"container_port"`
	CanarySeconds int    `yaml:"canary_seconds"`
	WeightNew     int    `yaml:"weight_new"`
	WeightOld     int    `yaml:"weight_old"`
	StopTimeout   int    `yaml:"stop_timeout"`
	HealthTimeout int    `yaml:"health_timeout"`
	MaxFails      int    `yaml:"max_fails"`
	FailTimeout   int    `yaml:"fail_timeout"`
	Keepalive     int    `yaml:"keepalive"`
}

type Nginx struct {
	Mode            string `yaml:"mode"` // auto | host | docker | managed
	Container       string `yaml:"container"`
	Network         string `yaml:"network"`
	UpstreamDir     string `yaml:"upstream_dir"`
	ReloadCommand   string `yaml:"reload_command"`
	ValidateCommand string `yaml:"validate_command"`
	// Managed mode: container image, host directories mounted into the managed
	// nginx container, and published ports.
	Image        string `yaml:"image"`
	SitesDir     string `yaml:"sites_dir"`
	SecretsDir   string `yaml:"secrets_dir"`
	BootstrapDir string `yaml:"bootstrap_dir"`
	HTTPPort     int    `yaml:"http_port"`
	HTTPSPort    int    `yaml:"https_port"`
}

type Service struct {
	ContainerPort int    `yaml:"container_port"`
	HealthPath    string `yaml:"health_path"`
	CanarySeconds int    `yaml:"canary_seconds"`
	WeightNew     int    `yaml:"weight_new"`
	WeightOld     int    `yaml:"weight_old"`
	StopTimeout   int    `yaml:"stop_timeout"`
}

type Overrides struct {
	Listen     string
	DBPath     string
	DockerHost string
}

const DefaultConfigPath = "/etc/dockroll/config.yaml"

// DefaultControlSocket is the unix socket the daemon serves the API on for
// local CLI and SSH relay sessions.
const DefaultControlSocket = "/run/dockroll/control.sock"

func defaults() *Config {
	return &Config{
		Listen:        "127.0.0.1:9000",
		ControlSocket: DefaultControlSocket,
		DBPath:        "/var/lib/dockroll/dockroll.db",
		DockerHost:    "unix:///var/run/docker.sock",
		PortPool:      "30000-50000",
		Defaults: Defaults{
			HealthPath:    "/healthz",
			CanarySeconds: 120,
			WeightNew:     9,
			WeightOld:     1,
			StopTimeout:   15,
			HealthTimeout: 60,
			MaxFails:      2,
			FailTimeout:   10,
			Keepalive:     16,
		},
		Nginx: Nginx{
			Mode:         "auto",
			UpstreamDir:  "/etc/nginx/upstreams",
			Image:        "nginx:stable-alpine",
			SitesDir:     "/var/lib/dockroll/sites",
			SecretsDir:   "/var/lib/dockroll/secrets",
			BootstrapDir: "/var/lib/dockroll/nginx/bootstrap",
			HTTPPort:     80,
			HTTPSPort:    443,
		},
	}
}

// Load reads the yaml file when it exists, fills missing fields with defaults
// and applies explicit flag overrides on top.
func Load(path string, ov Overrides) (*Config, error) {
	cfg := defaults()
	if path != "" {
		data, err := os.ReadFile(path)
		switch {
		case err == nil:
			if err := yaml.Unmarshal(data, cfg); err != nil {
				return nil, fmt.Errorf("parse %s: %w", path, err)
			}
			var explicit struct {
				ControlURL *string `yaml:"control_url"`
			}
			if err := yaml.Unmarshal(data, &explicit); err == nil && explicit.ControlURL != nil && strings.TrimSpace(*explicit.ControlURL) != "" {
				cfg.ControlURLSet = true
			}
		case !os.IsNotExist(err):
			return nil, err
		}
	}

	// Environment conventions (flags > env > file > defaults).
	if v := os.Getenv("DOCKER_HOST"); v != "" && ov.DockerHost == "" {
		cfg.DockerHost = v
	}
	if v := os.Getenv("DOCKROLL_URL"); v != "" {
		cfg.ControlURL = v
		cfg.ControlURLSet = true
	}
	if ov.Listen != "" {
		cfg.Listen = ov.Listen
	}
	if ov.DBPath != "" {
		cfg.DBPath = ov.DBPath
	}
	if ov.DockerHost != "" {
		cfg.DockerHost = ov.DockerHost
	}

	cfg.normalize()
	return cfg, nil
}

func (c *Config) normalize() {
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = "127.0.0.1:9000"
	}
	if strings.TrimSpace(c.ControlSocket) == "" {
		c.ControlSocket = DefaultControlSocket
	} else {
		c.ControlSocket = strings.TrimSpace(c.ControlSocket)
	}
	c.ControlURL = strings.TrimSpace(c.ControlURL)
	if c.ControlURL == "" {
		// Default to the daemon's loopback address so a custom listen port
		// keeps working for local CLI use without also editing control_url.
		c.ControlURL = "http://" + LoopbackAddr(c.Listen)
	} else if !strings.Contains(c.ControlURL, "://") {
		c.ControlURL = "http://" + c.ControlURL
	}
	if strings.TrimSpace(c.DBPath) == "" {
		c.DBPath = "/var/lib/dockroll/dockroll.db"
	}
	if strings.TrimSpace(c.DockerHost) == "" {
		c.DockerHost = "unix:///var/run/docker.sock"
	}
	if strings.TrimSpace(c.PortPool) == "" {
		c.PortPool = "30000-50000"
	}
	if c.Defaults.HealthPath == "" {
		c.Defaults.HealthPath = "/healthz"
	}
	if c.Defaults.CanarySeconds < 0 {
		c.Defaults.CanarySeconds = 0
	}
	if c.Defaults.WeightNew <= 0 {
		c.Defaults.WeightNew = 9
	}
	if c.Defaults.WeightOld <= 0 {
		c.Defaults.WeightOld = 1
	}
	if c.Defaults.StopTimeout <= 0 {
		c.Defaults.StopTimeout = 15
	}
	if c.Defaults.HealthTimeout <= 0 {
		c.Defaults.HealthTimeout = 60
	}
	if c.Defaults.MaxFails <= 0 {
		c.Defaults.MaxFails = 2
	}
	if c.Defaults.FailTimeout <= 0 {
		c.Defaults.FailTimeout = 10
	}
	if c.Defaults.Keepalive < 0 {
		c.Defaults.Keepalive = 0
	}
	c.Nginx.Mode = strings.ToLower(strings.TrimSpace(c.Nginx.Mode))
	if c.Nginx.Mode == "" {
		c.Nginx.Mode = "auto"
	}
	if strings.TrimSpace(c.Nginx.UpstreamDir) == "" {
		c.Nginx.UpstreamDir = "/etc/nginx/upstreams"
	}
	if strings.TrimSpace(c.Nginx.Image) == "" {
		c.Nginx.Image = "nginx:stable-alpine"
	}
	if strings.TrimSpace(c.Nginx.SitesDir) == "" {
		c.Nginx.SitesDir = "/var/lib/dockroll/sites"
	}
	if strings.TrimSpace(c.Nginx.SecretsDir) == "" {
		c.Nginx.SecretsDir = "/var/lib/dockroll/secrets"
	}
	if strings.TrimSpace(c.Nginx.BootstrapDir) == "" {
		c.Nginx.BootstrapDir = "/var/lib/dockroll/nginx/bootstrap"
	}
	if c.Nginx.HTTPPort <= 0 {
		c.Nginx.HTTPPort = 80
	}
	if c.Nginx.HTTPSPort <= 0 {
		c.Nginx.HTTPSPort = 443
	}
}

// ParsePortPool parses a port pool spec: ranges and comma separated lists,
// e.g. "30000-50000", "81-89", "8080,8081,9000-9002".
func ParsePortPool(spec string) ([]int, error) {
	var ports []int
	seen := map[int]bool{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		lo, hi := 0, 0
		if i := strings.Index(part, "-"); i >= 0 {
			a, err1 := strconv.Atoi(strings.TrimSpace(part[:i]))
			b, err2 := strconv.Atoi(strings.TrimSpace(part[i+1:]))
			if err1 != nil || err2 != nil || a <= 0 || b <= 0 || b < a {
				return nil, fmt.Errorf("invalid port range %q", part)
			}
			lo, hi = a, b
		} else {
			p, err := strconv.Atoi(part)
			if err != nil || p <= 0 {
				return nil, fmt.Errorf("invalid port %q", part)
			}
			lo, hi = p, p
		}
		if lo > 65535 || hi > 65535 {
			return nil, fmt.Errorf("port out of range in %q", part)
		}
		for p := lo; p <= hi; p++ {
			if !seen[p] {
				seen[p] = true
				ports = append(ports, p)
			}
		}
	}
	if len(ports) == 0 {
		return nil, fmt.Errorf("empty port pool %q", spec)
	}
	return ports, nil
}

// LoopbackAddr rewrites a listen address into one reachable from this host.
func LoopbackAddr(listen string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(listen))
	if err != nil {
		return strings.TrimSpace(listen)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// IsLoopbackHost reports whether host is a local address (loopback IP or
// localhost). An empty host means "all interfaces", which is not loopback.
func IsLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.Trim(h, "[]")
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// ListenIsLoopback reports whether the daemon listen address only accepts
// local connections.
func (c *Config) ListenIsLoopback() bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(c.Listen))
	if err != nil {
		return false
	}
	return IsLoopbackHost(host)
}

// ValidateServer enforces the daemon-side rule: the HTTP API has no
// authentication of its own, so it may only bind a loopback address. Remote
// access goes through SSH (dockroll --host user@host), which pipes the same
// API into the 0660 root:dockroll control socket.
func (c *Config) ValidateServer() error {
	if _, _, err := net.SplitHostPort(strings.TrimSpace(c.Listen)); err != nil {
		return fmt.Errorf("invalid listen address %q: %v", c.Listen, err)
	}
	if !c.ListenIsLoopback() {
		return fmt.Errorf("listen %s must be a loopback address; the TCP API has no authentication, use --host user@host over SSH for remote access", c.Listen)
	}
	return nil
}

// ValidateControlURL checks an explicit TCP control endpoint. Direct TCP is
// loopback-only: the API is unauthenticated, so remote targets must go through
// SSH (dockroll --host user@host).
func ValidateControlURL(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid control URL %q: need http://host:port", base)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("invalid control URL %q: unsupported scheme %q (need http)", base, u.Scheme)
	}
	if !IsLoopbackHost(u.Hostname()) {
		return fmt.Errorf("non-loopback control URL %s is not supported (the TCP API has no authentication); "+
			"use --host user@host over SSH instead", base)
	}
	return nil
}
