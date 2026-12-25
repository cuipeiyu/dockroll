package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestZeroConfigDefaults(t *testing.T) {
	cfg, err := Load("/nonexistent/config.yaml", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != DefaultListen || cfg.Nginx.Mode != "auto" || cfg.PortPool != "30000-50000" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.Defaults.CanarySeconds != 120 || cfg.Defaults.WeightNew != 9 || cfg.Defaults.WeightOld != 1 {
		t.Fatalf("unexpected default weights/window: %+v", cfg.Defaults)
	}
}

func TestParsePortPool(t *testing.T) {
	got, err := ParsePortPool("30000-30002")
	if err != nil || len(got) != 3 || got[0] != 30000 || got[2] != 30002 {
		t.Fatalf("ParsePortPool range: %v %v", got, err)
	}
	got, err = ParsePortPool("81,8080-8081")
	if err != nil || len(got) != 3 || got[0] != 81 || got[1] != 8080 || got[2] != 8081 {
		t.Fatalf("ParsePortPool list: %v %v", got, err)
	}
	big, err := ParsePortPool("30000-50000")
	if err != nil || len(big) != 20001 {
		t.Fatalf("ParsePortPool big range: len=%d err=%v", len(big), err)
	}
	for _, bad := range []string{"", "abc", "83-81", "0", "70000"} {
		if _, err := ParsePortPool(bad); err == nil {
			t.Fatalf("ParsePortPool(%q) should fail", bad)
		}
	}
}

func TestLegacyControlURLIgnored(t *testing.T) {
	// Old configs may still carry control_url and the environment may still
	// set DOCKROLL_URL; both are gone from the CLI (remote access uses --host),
	// so they must be accepted without affecting anything.
	t.Setenv("DOCKROLL_URL", "http://127.0.0.1:8888")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("listen: 127.0.0.1:9123\ncontrol_url: http://127.0.0.1:7777\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:9123" {
		t.Fatalf("listen = %q", cfg.Listen)
	}
}

func TestValidateServer(t *testing.T) {
	cases := []struct {
		listen  string
		wantErr bool
	}{
		{"127.0.0.1:7333", false},
		{"[::1]:7333", false},
		{"localhost:7333", false},
		{"0.0.0.0:7333", true},
		{":7333", true},
		{"10.1.2.3:7333", true},
		{"not-an-addr", true},
	}
	for _, tc := range cases {
		c := &Config{Listen: tc.listen}
		err := c.ValidateServer()
		if (err != nil) != tc.wantErr {
			t.Fatalf("listen=%q err=%v wantErr=%v", tc.listen, err, tc.wantErr)
		}
	}
}

func TestValidateURL(t *testing.T) {
	cases := []struct {
		url     string
		wantErr bool
	}{
		{"http://127.0.0.1:7333", false},
		{"http://localhost:7333", false},
		{"http://[::1]:7333", false},
		{"http://10.0.0.5:7333", true},
		{"https://10.0.0.5:7333", true},
		{"https://deploy.example.com:7333", true},
		{"ftp://127.0.0.1:7333", true},
		{"not a url", true},
	}
	for _, tc := range cases {
		err := ValidateURL(tc.url)
		if (err != nil) != tc.wantErr {
			t.Fatalf("url=%q err=%v wantErr=%v", tc.url, err, tc.wantErr)
		}
	}
}
