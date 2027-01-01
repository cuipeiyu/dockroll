package deployer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cuipeiyu/dockroll/internal/nginx"
)

func TestDeploymentSpecHashIncludesAddressPlan(t *testing.T) {
	src := []byte("services:\n  web:\n    image: example/app:v1\n")
	host := deploymentSpecHash(src, "example/app:v1", "bundle", nginx.AddressHostPort, "")
	managed := deploymentSpecHash(src, "example/app:v1", "bundle", nginx.AddressNetwork, "dockroll")
	if host == managed {
		t.Fatal("address plan change was ignored by deployment spec hash")
	}
	if again := deploymentSpecHash(src, "example/app:v1", "bundle", nginx.AddressNetwork, "dockroll"); again != managed {
		t.Fatalf("address plan hash is not stable: %q vs %q", again, managed)
	}
	if otherNetwork := deploymentSpecHash(src, "example/app:v1", "bundle", nginx.AddressNetwork, "other"); otherNetwork == managed {
		t.Fatal("managed network change was ignored by deployment spec hash")
	}
}

func TestWorkdirDigestTracksExtraFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("docker-compose.yml", "services: {}\n")
	write("html/index.html", "<h1>v1</h1>\n")
	first, err := workdirDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	same, err := workdirDigest(dir)
	if err != nil || same != first {
		t.Fatalf("digest not stable: %q vs %q (err=%v)", first, same, err)
	}
	write("html/index.html", "<h1>v2</h1>\n")
	changed, err := workdirDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if changed == first {
		t.Fatal("digest ignored changed file content")
	}
	write("extra.txt", "new\n")
	added, err := workdirDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	if added == changed || added == first {
		t.Fatal("digest ignored an added file")
	}
}
