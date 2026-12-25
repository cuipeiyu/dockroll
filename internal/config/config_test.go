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
	if cfg.Listen != "127.0.0.1:9000" || cfg.Nginx.Mode != "auto" || cfg.PortPool != "30000-50000" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.ControlURL != "http://127.0.0.1:9000" {
		t.Fatalf("control_url default = %q", cfg.ControlURL)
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

func TestControlURLDerivationAndEnv(t *testing.T) {
	cfg, err := Load("/nonexistent/config.yaml", Overrides{Listen: "0.0.0.0:9123"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlURL != "http://127.0.0.1:9123" {
		t.Fatalf("derived control_url = %q", cfg.ControlURL)
	}

	cfg, err = Load("/nonexistent/config.yaml", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlURL != "http://127.0.0.1:9000" {
		t.Fatalf("defaults: %q", cfg.ControlURL)
	}

	t.Setenv("DOCKROLL_URL", "https://deploy.example.com:9000")
	cfg, err = Load("/nonexistent/config.yaml", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlURL != "https://deploy.example.com:9000" {
		t.Fatalf("env control_url = %q", cfg.ControlURL)
	}
}

func TestControlURLExplicitFlag(t *testing.T) {
	cfg, err := Load("/nonexistent/config.yaml", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlURLSet {
		t.Fatal("default control_url must not count as explicit")
	}

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("control_url: http://127.0.0.1:7777\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(path, Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ControlURLSet || cfg.ControlURL != "http://127.0.0.1:7777" {
		t.Fatalf("file control_url: set=%v url=%q", cfg.ControlURLSet, cfg.ControlURL)
	}

	t.Setenv("DOCKROLL_URL", "http://127.0.0.1:8888")
	cfg, err = Load("/nonexistent/config.yaml", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.ControlURLSet || cfg.ControlURL != "http://127.0.0.1:8888" {
		t.Fatalf("env control_url: set=%v url=%q", cfg.ControlURLSet, cfg.ControlURL)
	}
}

func TestValidateServer(t *testing.T) {
	cases := []struct {
		listen  string
		wantErr bool
	}{
		{"127.0.0.1:9000", false},
		{"[::1]:9000", false},
		{"localhost:9000", false},
		{"0.0.0.0:9000", true},
		{":9000", true},
		{"10.1.2.3:9000", true},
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

func TestValidateControlURL(t *testing.T) {
	cases := []struct {
		url     string
		wantErr bool
	}{
		{"http://127.0.0.1:9000", false},
		{"http://localhost:9000", false},
		{"http://[::1]:9000", false},
		{"http://10.0.0.5:9000", true},
		{"https://10.0.0.5:9000", true},
		{"https://deploy.example.com:9000", true},
		{"ftp://127.0.0.1:9000", true},
		{"not a url", true},
	}
	for _, tc := range cases {
		err := ValidateControlURL(tc.url)
		if (err != nil) != tc.wantErr {
			t.Fatalf("url=%q err=%v wantErr=%v", tc.url, err, tc.wantErr)
		}
	}
}
