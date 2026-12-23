// Package config loads dockworker configuration. The config file is optional:
// every field has a sensible default so the daemon can run with zero config.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen     string             `yaml:"listen"`
	DBPath     string             `yaml:"db_path"`
	AuthToken  string             `yaml:"auth_token"`
	DockerHost string             `yaml:"docker_host"`
	PortPool   string             `yaml:"port_pool"`
	Defaults   Defaults           `yaml:"defaults"`
	Nginx      Nginx              `yaml:"nginx"`
	Services   map[string]Service `yaml:"services"`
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
	Mode            string `yaml:"mode"` // auto | host | docker
	Container       string `yaml:"container"`
	Network         string `yaml:"network"`
	UpstreamDir     string `yaml:"upstream_dir"`
	ReloadCommand   string `yaml:"reload_command"`
	ValidateCommand string `yaml:"validate_command"`
}

type Service struct {
	ContainerPort int               `yaml:"container_port"`
	HealthPath    string            `yaml:"health_path"`
	Env           map[string]string `yaml:"env"`
	Volumes       []string          `yaml:"volumes"`
	CanarySeconds int               `yaml:"canary_seconds"`
	WeightNew     int               `yaml:"weight_new"`
	WeightOld     int               `yaml:"weight_old"`
	StopTimeout   int               `yaml:"stop_timeout"`
}

type Overrides struct {
	Listen     string
	DBPath     string
	DockerHost string
}

const DefaultConfigPath = "/etc/dockworker/config.yaml"

func defaults() *Config {
	return &Config{
		Listen:     "127.0.0.1:9000",
		DBPath:     "/var/lib/dockworker/dockworker.db",
		DockerHost: "unix:///var/run/docker.sock",
		PortPool:   "81-89",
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
			Mode:        "auto",
			UpstreamDir: "/etc/nginx/upstreams",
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
		case !os.IsNotExist(err):
			return nil, err
		}
	}

	// Environment conventions (flags > env > file > defaults).
	if v := os.Getenv("DOCKER_HOST"); v != "" && ov.DockerHost == "" {
		cfg.DockerHost = v
	}
	if v := os.Getenv("DOCKWORKER_TOKEN"); v != "" {
		cfg.AuthToken = v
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
	if strings.TrimSpace(c.DBPath) == "" {
		c.DBPath = "/var/lib/dockworker/dockworker.db"
	}
	if strings.TrimSpace(c.DockerHost) == "" {
		c.DockerHost = "unix:///var/run/docker.sock"
	}
	if strings.TrimSpace(c.PortPool) == "" {
		c.PortPool = "81-89"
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
}

// ParsePortPool accepts ranges and comma separated lists: "81-89", "8080,8081,9000-9002".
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
		if hi-lo > 1023 {
			return nil, fmt.Errorf("port range %q too large", part)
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
