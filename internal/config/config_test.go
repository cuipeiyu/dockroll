package config

import "testing"

func TestParsePortPool(t *testing.T) {
	cases := []struct {
		spec string
		want []int
	}{
		{"81-83", []int{81, 82, 83}},
		{"81,83", []int{81, 83}},
		{"81-82,82-83", []int{81, 82, 83}},
	}
	for _, c := range cases {
		got, err := ParsePortPool(c.spec)
		if err != nil {
			t.Fatalf("ParsePortPool(%q): %v", c.spec, err)
		}
		if len(got) != len(c.want) {
			t.Fatalf("ParsePortPool(%q) = %v, want %v", c.spec, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Fatalf("ParsePortPool(%q) = %v, want %v", c.spec, got, c.want)
			}
		}
	}
	for _, bad := range []string{"", "abc", "83-81", "0", "70000", "1-2000"} {
		if _, err := ParsePortPool(bad); err == nil {
			t.Fatalf("ParsePortPool(%q) should fail", bad)
		}
	}
}

func TestZeroConfigDefaults(t *testing.T) {
	cfg, err := Load("/nonexistent/config.yaml", Overrides{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:9000" || cfg.Nginx.Mode != "auto" || cfg.PortPool != "81-89" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.Defaults.CanarySeconds != 120 || cfg.Defaults.WeightNew != 9 || cfg.Defaults.WeightOld != 1 {
		t.Fatalf("unexpected default weights/window: %+v", cfg.Defaults)
	}
}
