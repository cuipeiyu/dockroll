package nginx

import (
	"strings"
	"testing"

	"github.com/cuipeiyu/dockroll/internal/config"
)

func TestManagedComposeMountsActiveDir(t *testing.T) {
	nc := config.Nginx{
		Image:      "nginx:stable-alpine",
		RootDir:    "/var/lib/dockroll/nginx",
		SecretsDir: "/var/lib/dockroll/secrets",
		HTTPPort:   80,
		HTTPSPort:  443,
	}
	compose := string(managedComposeYAML(nc, "/var/lib/dockroll/nginx/cfg1"))
	for _, want := range []string{
		"name: dockroll-nginx",
		`image: "nginx:stable-alpine"`,
		"container_name: dockroll-nginx",
		`- "80:80"`,
		`- "443:443"`,
		`"/var/lib/dockroll/nginx/cfg1:/etc/nginx:ro"`,
		`"/var/lib/dockroll/secrets:/etc/nginx-secrets:ro"`,
		"name: dockroll",
	} {
		if !strings.Contains(compose, want) {
			t.Fatalf("managed compose missing %q:\n%s", want, compose)
		}
	}
	if strings.Contains(compose, "bootstrap") || strings.Contains(compose, "conf.d:ro") {
		t.Fatalf("managed compose must not mount bootstrap/conf.d:\n%s", compose)
	}

	nc.Container = "edge-nginx"
	nc.Network = "edge"
	nc.HTTPPort = 8080
	nc.HTTPSPort = 8443
	compose = string(managedComposeYAML(nc, "/tmp/cfg"))
	for _, want := range []string{"container_name: edge-nginx", `"8080:80"`, `"8443:443"`, "name: edge", `"/tmp/cfg:/etc/nginx:ro"`} {
		if !strings.Contains(compose, want) {
			t.Fatalf("custom managed compose missing %q:\n%s", want, compose)
		}
	}
}
