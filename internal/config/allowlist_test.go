package config

import "testing"

func TestAllowlistConfig(t *testing.T) {
	load := func(toml, enabled, ttl string) (*Config, error) {
		t.Helper()
		t.Setenv("WA_MCP_ALLOWLIST_ENABLED", enabled)
		t.Setenv("WA_MCP_ALLOWLIST_APPROVAL_TTL_HOURS", ttl)
		return Load(write(t, toml))
	}
	for _, c := range []struct {
		toml, enabled, ttl string
		on                 bool
		hours              int
	}{
		{"", "", "", false, 24},
		{"[allowlist]\nenabled = true\napproval_ttl_hours = 2\n", "", "", true, 2},
		{"[allowlist]\nenabled = true\napproval_ttl_hours = 2\n", "false", "168", false, 168},
		{"", "true", "1", true, 1},
	} {
		got, err := load(c.toml, c.enabled, c.ttl)
		if err != nil || got.Allowlist.Enabled != c.on || got.Allowlist.ApprovalTTLHours != c.hours {
			t.Errorf("%+v: %v %+v", c, err, got.Allowlist)
		}
	}
	// a protection must not disappear because of a typo
	for _, c := range [][3]string{{"", "yes please", ""}, {"", "true", "soon"}, {"", "", "0"}, {"", "", "169"}, {"[allowlist]\napproval_ttl_hours = 0\n", "", ""}} {
		if _, err := load(c[0], c[1], c[2]); err == nil {
			t.Errorf("%v accepted", c)
		}
	}
	if c, err := Load("../../config.example.toml"); err != nil || c.Allowlist.Enabled {
		t.Fatalf("config.example.toml must have it off: %v", err)
	}
}
