package config

import (
	"strings"
	"testing"
)

func TestLoadAccessPasswordValidation(t *testing.T) {
	setCleanConfigEnv(t)
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{name: "disabled", value: ""},
		{name: "strong", value: "correct-horse-battery"},
		{name: "too short", value: "short", wantErr: true},
		{name: "whitespace", value: "            ", wantErr: true},
		{name: "too long", value: strings.Repeat("x", 1025), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ACCESS_PASSWORD", tt.value)
			cfg, err := Load()
			if (err != nil) != tt.wantErr {
				t.Fatalf("Load() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && cfg.AccessPassword != tt.value {
				t.Fatal("Load() did not preserve the configured password")
			}
		})
	}
}

func TestLoadTrustedProxyHTTPS(t *testing.T) {
	setCleanConfigEnv(t)
	t.Setenv("ACCESS_PASSWORD", "long-test-password")
	t.Setenv("AUTH_TRUST_PROXY_HTTPS", "true")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AuthTrustProxyHTTPS {
		t.Fatal("Load() did not enable trusted proxy HTTPS")
	}

	t.Setenv("AUTH_TRUST_PROXY_HTTPS", "not-a-bool")
	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted an invalid proxy trust setting")
	}
}

func setCleanConfigEnv(t *testing.T) {
	t.Helper()
	for key, value := range map[string]string{
		"ADDR":                   "",
		"DB_PATH":                "",
		"ACCESS_PASSWORD":        "",
		"AUTH_TRUST_PROXY_HTTPS": "false",
		"LLM_API_KEY":            "",
		"LLM_MODEL":              "",
		"LLM_BASE_URL":           "",
		"TASK_TIMEOUT":           "",
		"MOCK_DELAY":             "",
		"MAX_CONCURRENCY":        "",
		"LLM_MAX_TOKENS":         "",
	} {
		t.Setenv(key, value)
	}
}
