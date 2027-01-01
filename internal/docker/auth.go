package docker

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Registry credentials live in the Docker client config (~/.docker/config.json,
// or $DOCKER_CONFIG/config.json). The daemon does not read that file on behalf
// of API callers, so ImagePull has to resolve the auth and send X-Registry-Auth
// itself, exactly like the docker CLI does.

type dockerConfigFile struct {
	Auths       map[string]authEntry `json:"auths"`
	CredsStore  string               `json:"credsStore"`
	CredHelpers map[string]string    `json:"credHelpers"`
}

type authEntry struct {
	Auth          string `json:"auth"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	IdentityToken string `json:"identitytoken"`
	ServerAddress string `json:"serveraddress,omitempty"`
}

// registryAuthHeader returns the X-Registry-Auth value for ref, or "" when no
// credentials are configured for that registry (public images).
func registryAuthHeader(ref string) string {
	host := registryHost(ref)
	cfg := loadDockerConfig()
	auth := resolveAuth(cfg, host)
	if auth == (authEntry{}) {
		return ""
	}
	if auth.ServerAddress == "" {
		auth.ServerAddress = host
	}
	raw, err := json.Marshal(auth)
	if err != nil {
		return ""
	}
	return base64.URLEncoding.EncodeToString(raw)
}

// registryHost extracts the registry authority from an image reference.
// Bare names without a domain (nginx, library/nginx) refer to Docker Hub.
func registryHost(ref string) string {
	first, _, _ := strings.Cut(ref, "/")
	if !strings.ContainsAny(first, ".:") && first != "localhost" {
		return "docker.io"
	}
	return first
}

func loadDockerConfig() dockerConfigFile {
	var cfg dockerConfigFile
	path := dockerConfigPath()
	if path == "" {
		return cfg
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}
	_ = json.Unmarshal(data, &cfg)
	return cfg
}

func dockerConfigPath() string {
	if dir := strings.TrimSpace(os.Getenv("DOCKER_CONFIG")); dir != "" {
		return filepath.Join(dir, "config.json")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".docker", "config.json")
}

func resolveAuth(cfg dockerConfigFile, host string) authEntry {
	server := serverAddressForHelper(host)
	helper := cfg.CredHelpers[host]
	if helper == "" {
		helper = cfg.CredsStore
	}
	if helper != "" {
		if entry, err := credentialHelperGet(helper, server); err == nil && entry != (authEntry{}) {
			return entry
		}
	}
	for key, entry := range cfg.Auths {
		if configKeyHost(key) != host {
			continue
		}
		if entry.IdentityToken != "" {
			return authEntry{IdentityToken: entry.IdentityToken, ServerAddress: host}
		}
		if entry.Auth != "" {
			decoded, err := base64.StdEncoding.DecodeString(entry.Auth)
			if err != nil {
				continue
			}
			user, pass, ok := strings.Cut(string(decoded), ":")
			if ok {
				return authEntry{Username: user, Password: pass, ServerAddress: host}
			}
		}
		if entry.Username != "" || entry.Password != "" {
			entry.ServerAddress = host
			return entry
		}
	}
	return authEntry{}
}

// serverAddressForHelper matches the key docker login writes for Docker Hub.
func serverAddressForHelper(host string) string {
	if host == "docker.io" {
		return "https://index.docker.io/v1/"
	}
	return host
}

func configKeyHost(key string) string {
	s := key
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	s, _, _ = strings.Cut(s, "/")
	if s == "index.docker.io" || s == "registry-1.docker.io" {
		return "docker.io"
	}
	return s
}

func credentialHelperGet(helper, server string) (authEntry, error) {
	cmd := exec.Command("docker-credential-"+helper, "get")
	cmd.Stdin = strings.NewReader(server)
	out, err := cmd.Output()
	if err != nil {
		return authEntry{}, err
	}
	var res struct {
		Username string `json:"Username"`
		Secret   string `json:"Secret"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return authEntry{}, err
	}
	if res.Secret == "<token>" {
		return authEntry{IdentityToken: res.Username}, nil
	}
	if res.Username == "" && res.Secret == "" {
		return authEntry{}, nil
	}
	return authEntry{Username: res.Username, Password: res.Secret}, nil
}
