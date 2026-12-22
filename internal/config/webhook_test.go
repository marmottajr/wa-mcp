package config

import "testing"

func TestWebhookStripeSignatureConfig(t *testing.T) {
	const on = "[webhook]\nstripe_signature = true\n"
	for _, c := range []struct {
		toml, env string
		want      bool
	}{
		{"", "", false},
		{on, "", true}, // empty env = unset
		{on, "false", false},
		{"", "true", true},
	} {
		t.Setenv("WA_MCP_WEBHOOK_STRIPE_SIGNATURE", c.env)
		got, err := Load(write(t, c.toml))
		if err != nil || got.Webhook.StripeSignature != c.want {
			t.Errorf("%+v: %v %v", c, err, got.Webhook.StripeSignature)
		}
	}
	t.Setenv("WA_MCP_WEBHOOK_STRIPE_SIGNATURE", "yes please")
	if _, err := Load(write(t, "")); err == nil {
		t.Error("invalid value accepted")
	}
	t.Setenv("WA_MCP_WEBHOOK_STRIPE_SIGNATURE", "")
	if c, err := Load("../../config.example.toml"); err != nil || c.Webhook.StripeSignature {
		t.Fatalf("config.example.toml must have it off: %v", err)
	}
}
