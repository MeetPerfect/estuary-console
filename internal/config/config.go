package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type Config struct {
	Addr                string
	DBPath              string
	AccessPassword      string
	AuthTrustProxyHTTPS bool
	LLMBaseURL          string
	LLMAPIKey           string
	LLMModel            string
	TaskTimeout         time.Duration
	MaxConcurrency      int
	MockDelay           time.Duration
	MaxTokens           int
}

func Load() (Config, error) {
	cfg := Config{
		Addr:                env("ADDR", ":8080"),
		DBPath:              env("DB_PATH", "data/estuary.db"),
		AccessPassword:      os.Getenv("ACCESS_PASSWORD"),
		AuthTrustProxyHTTPS: false,
		LLMBaseURL:          env("LLM_BASE_URL", "https://api.openai.com/v1"),
		LLMAPIKey:           os.Getenv("LLM_API_KEY"),
		LLMModel:            os.Getenv("LLM_MODEL"),
		TaskTimeout:         120 * time.Second,
		MaxConcurrency:      3,
		MockDelay:           900 * time.Millisecond,
		MaxTokens:           1200,
	}
	var err error
	if v := os.Getenv("AUTH_TRUST_PROXY_HTTPS"); v != "" {
		if v != "true" && v != "false" {
			return cfg, fmt.Errorf("AUTH_TRUST_PROXY_HTTPS must be true or false")
		}
		cfg.AuthTrustProxyHTTPS = v == "true"
	}
	if cfg.AccessPassword != "" {
		if len(cfg.AccessPassword) > 1024 || utf8.RuneCountInString(cfg.AccessPassword) < 12 ||
			strings.TrimSpace(cfg.AccessPassword) == "" {
			return cfg, fmt.Errorf("ACCESS_PASSWORD must be 12 or more characters and at most 1024 bytes")
		}
	}
	if v := os.Getenv("TASK_TIMEOUT"); v != "" {
		if cfg.TaskTimeout, err = time.ParseDuration(v); err != nil {
			return cfg, fmt.Errorf("TASK_TIMEOUT: %w", err)
		}
	}
	if v := os.Getenv("MOCK_DELAY"); v != "" {
		if cfg.MockDelay, err = time.ParseDuration(v); err != nil {
			return cfg, fmt.Errorf("MOCK_DELAY: %w", err)
		}
	}
	if v := os.Getenv("MAX_CONCURRENCY"); v != "" {
		if cfg.MaxConcurrency, err = strconv.Atoi(v); err != nil || cfg.MaxConcurrency < 1 {
			return cfg, fmt.Errorf("MAX_CONCURRENCY must be a positive integer")
		}
	}
	if v := os.Getenv("LLM_MAX_TOKENS"); v != "" {
		if cfg.MaxTokens, err = strconv.Atoi(v); err != nil || cfg.MaxTokens < 1 {
			return cfg, fmt.Errorf("LLM_MAX_TOKENS must be a positive integer")
		}
	}
	return cfg, nil
}

func (c Config) UseLLM() bool { return c.LLMAPIKey != "" && c.LLMModel != "" }

func (c Config) Mode() string {
	if c.UseLLM() {
		return "LLM · " + c.LLMModel
	}
	return "Mock Agent（未配置 LLM_API_KEY / LLM_MODEL）"
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
