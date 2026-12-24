package nginx

import (
	"strings"
	"testing"

	"github.com/cuipeiyu/dockroll/internal/config"
)

func TestManagedComposeAndBootstrap(t *testing.T) {
	nc := config.Nginx{
		Image:        "nginx:stable-alpine",
		UpstreamDir:  "/etc/nginx/upstreams/",
		SitesDir:     "/var/lib/dockroll/sites",
		SecretsDir:   "/var/lib/dockroll/secrets",
		BootstrapDir: "/var/lib/dockroll/nginx/bootstrap",
		HTTPPort:     80,
		HTTPSPort:    443,
	}
	compose := string(managedComposeYAML(nc))
	for _, want := range []string{
		"name: dockroll-nginx",
		`image: "nginx:stable-alpine"`,
		"container_name: dockroll-nginx",
		`- "80:80"`,
		`- "443:443"`,
		`"/etc/nginx/upstreams:/etc/nginx/upstreams"`,
		`"/var/lib/dockroll/sites:/etc/nginx/dockroll/sites"`,
		`"/var/lib/dockroll/secrets:/etc/nginx/dockroll/secrets:ro"`,
		`"/var/lib/dockroll/nginx/bootstrap:/etc/nginx/conf.d:ro"`,
		"name: dockroll",
	} {
		if !strings.Contains(compose, want) {
			t.Fatalf("managed compose missing %q:\n%s", want, compose)
		}
	}

	nc.Container = "edge-nginx"
	nc.Network = "edge"
	nc.HTTPPort = 8080
	nc.HTTPSPort = 8443
	compose = string(managedComposeYAML(nc))
	for _, want := range []string{"container_name: edge-nginx", `"8080:80"`, `"8443:443"`, "name: edge"} {
		if !strings.Contains(compose, want) {
			t.Fatalf("custom managed compose missing %q:\n%s", want, compose)
		}
	}

	boot := string(managedBootstrap(nc))
	for _, want := range []string{
		"include /etc/nginx/upstreams/*.conf;",
		"include /etc/nginx/dockroll/sites/*/current/conf/*.conf;",
	} {
		if !strings.Contains(boot, want) {
			t.Fatalf("bootstrap missing %q:\n%s", want, boot)
		}
	}
}
