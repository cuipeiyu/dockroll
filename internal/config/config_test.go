package config

import "testing"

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
	if cfg.ControlURL != "http://127.0.0.1:9000" || cfg.AllowInsecure {
		t.Fatalf("defaults: %q insecure=%v", cfg.ControlURL, cfg.AllowInsecure)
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

func TestValidateServer(t *testing.T) {
	cases := []struct {
		listen, token string
		wantErr       bool
	}{
		{"127.0.0.1:9000", "", false},
		{"[::1]:9000", "", false},
		{"localhost:9000", "", false},
		{"0.0.0.0:9000", "", true},
		{":9000", "", true},
		{"10.1.2.3:9000", "", true},
		{"0.0.0.0:9000", "secret", false},
		{"not-an-addr", "secret", true},
	}
	for _, tc := range cases {
		c := &Config{Listen: tc.listen, AuthToken: tc.token}
		err := c.ValidateServer()
		if (err != nil) != tc.wantErr {
			t.Fatalf("listen=%q token=%q err=%v wantErr=%v", tc.listen, tc.token, err, tc.wantErr)
		}
	}
}

func TestValidateControlURL(t *testing.T) {
	cases := []struct {
		url, token    string
		allowInsecure bool
		wantErr       bool
	}{
		{"http://127.0.0.1:9000", "", false, false},
		{"http://localhost:9000", "", false, false},
		{"http://[::1]:9000", "", false, false},
		{"https://10.0.0.5:9000", "tok", false, false},
		{"https://10.0.0.5:9000", "", false, true},
		{"http://10.0.0.5:9000", "tok", false, true},
		{"http://10.0.0.5:9000", "tok", true, false},
		{"http://10.0.0.5:9000", "", true, true},
		{"ftp://10.0.0.5:9000", "tok", true, true},
		{"not a url", "tok", true, true},
	}
	for _, tc := range cases {
		err := ValidateControlURL(tc.url, tc.token, tc.allowInsecure)
		if (err != nil) != tc.wantErr {
			t.Fatalf("url=%q token=%q insecure=%v err=%v wantErr=%v", tc.url, tc.token, tc.allowInsecure, err, tc.wantErr)
		}
	}
}
