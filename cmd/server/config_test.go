package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// clearTW2AEnv 清空所有 TW2A_* 变量，避免开发/部署 shell 中的导出值污染用例。
func clearTW2AEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"TW2A_ADMIN_PASSWORD", "TW2A_SESSION_KEY_FILE",
		"TW2A_LISTEN", "TW2A_CALLBACK_PORT", "TW2A_AUTH_DIR", "TW2A_STATE_FILE",
		"TW2A_USAGE_FILE", "TW2A_DEFAULT_MODEL", "TW2A_PLAN_CREDIT", "TW2A_SOFT_RATE",
		"TW2A_ERR_THRESHOLD", "TW2A_ERR_COOLDOWN", "TW2A_CHECKIN_HOUR", "TW2A_TIMEOUT_SECONDS",
	} {
		t.Setenv(k, "")
	}
}

func TestDefault(t *testing.T) {
	c := Default()
	if c.Listen != ":7864" {
		t.Errorf("listen=%s", c.Listen)
	}
	if c.DefaultModel != "glm-5.2" {
		t.Errorf("default_model=%s", c.DefaultModel)
	}
	if c.SessionKeyFile != "./data/session.key" {
		t.Errorf("session_key_file=%s", c.SessionKeyFile)
	}
	if c.SessionTTL != 365*24*time.Hour {
		t.Errorf("session_ttl=%v", c.SessionTTL)
	}
	if c.UsageFile != "./data/usage.jsonl" {
		t.Errorf("usage_file=%s", c.UsageFile)
	}
	if err := c.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if c.PlanCreditDur.Hours() != 12 {
		t.Errorf("plan_credit=%v", c.PlanCreditDur)
	}
	if c.SoftRateDur.Seconds() != 60 {
		t.Errorf("soft_rate=%v", c.SoftRateDur)
	}
}

func TestLoadFile(t *testing.T) {
	clearTW2AEnv(t)
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	os.WriteFile(fp, []byte(`{"listen":":9999","default_model":"kimi-k2.7-code","schedule":{"checkin_hour":7}}`), 0o600)
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":9999" || c.DefaultModel != "kimi-k2.7-code" || c.Schedule.CheckinHour != 7 {
		t.Errorf("c=%+v", c)
	}
	// 登录密码不读 json
	if c.AdminPassword != "" {
		t.Errorf("admin password should not come from json, got %q", c.AdminPassword)
	}
}

func TestLoadMissingFileFallsBackToDefaults(t *testing.T) {
	clearTW2AEnv(t)
	c, err := Load("/nonexistent/config.json")
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":7864" {
		t.Errorf("listen=%s", c.Listen)
	}
}

func TestAdminPasswordOnlyFromEnv(t *testing.T) {
	clearTW2AEnv(t)
	t.Setenv("TW2A_ADMIN_PASSWORD", "s3cret")
	t.Setenv("TW2A_SESSION_KEY_FILE", "/tmp/custom-session.key")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminPassword != "s3cret" {
		t.Errorf("password=%q", c.AdminPassword)
	}
	if c.SessionKeyFile != "/tmp/custom-session.key" {
		t.Errorf("session_key_file=%q", c.SessionKeyFile)
	}
	if c.SessionTTL != 365*24*time.Hour {
		t.Errorf("session_ttl=%v", c.SessionTTL)
	}
}

func TestValidateCredentials(t *testing.T) {
	cases := []struct {
		name    string
		pass    string
		wantErr bool
	}{
		{"set", "s3cret", false},
		{"empty", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &Config{AdminPassword: c.pass}
			if err := cfg.validateCredentials(); (err != nil) != c.wantErr {
				t.Errorf("validateCredentials() err=%v wantErr=%v", err, c.wantErr)
			}
		})
	}
}

func TestEnvOverride(t *testing.T) {
	clearTW2AEnv(t)
	t.Setenv("TW2A_LISTEN", ":7777")
	t.Setenv("TW2A_DEFAULT_MODEL", "qwen-3.7-plus")
	t.Setenv("TW2A_SOFT_RATE", "30s")
	c, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":7777" || c.DefaultModel != "qwen-3.7-plus" {
		t.Errorf("c=%+v", c)
	}
	if c.SoftRateDur.Seconds() != 30 {
		t.Errorf("soft_rate=%v", c.SoftRateDur)
	}
}

func TestBadDuration(t *testing.T) {
	clearTW2AEnv(t)
	dir := t.TempDir()
	fp := filepath.Join(dir, "c.json")
	os.WriteFile(fp, []byte(`{"cooldown":{"plan_credit":"not-a-duration"}}`), 0o600)
	if _, err := Load(fp); err == nil {
		t.Fatal("want error for bad duration")
	}
}

// TestNormalizeFillsNewDefaults 覆盖 normalize 对新增配置项的空值回落。
func TestNormalizeFillsNewDefaults(t *testing.T) {
	c := Default()
	c.UsageFile = ""
	c.SessionKeyFile = ""
	c.SessionTTL = 0
	if err := c.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if c.UsageFile != "./data/usage.jsonl" {
		t.Errorf("usage_file=%q", c.UsageFile)
	}
	if c.SessionKeyFile != "./data/session.key" {
		t.Errorf("session_key_file=%q", c.SessionKeyFile)
	}
	if c.SessionTTL != 365*24*time.Hour {
		t.Errorf("session_ttl=%v", c.SessionTTL)
	}
}
