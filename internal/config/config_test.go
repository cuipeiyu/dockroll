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
