package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadSessionKeyGeneratesAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "session.key")
	key1, err := LoadSessionKey(path)
	if err != nil {
		t.Fatalf("first load: %v", err)
	}
	if len(key1) != sessionKeyBytes {
		t.Fatalf("key len=%d want %d", len(key1), sessionKeyBytes)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("perm=%o want 600", perm)
	}
	key2, err := LoadSessionKey(path)
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	if string(key1) != string(key2) {
		t.Error("key not stable across loads")
	}
}

func TestLoadSessionKeyEmptyPath(t *testing.T) {
	if _, err := LoadSessionKey(""); err == nil {
		t.Fatal("want error for empty path")
	}
}

// TestLoadSessionKeyTightensPerm 备份恢复带入 0644 时应自动收紧为 0600。
func TestLoadSessionKeyTightensPerm(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.key")
	raw := []byte("0123456789abcdef0123456789abcdef")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSessionKey(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("perm=%o want 600", perm)
	}
}

// TestLoadSessionKeyTightensPermOnRegenerate 长度非法（<32）的 0644 文件被重写时也应收紧为 0600。
func TestLoadSessionKeyTightensPermOnRegenerate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.key")
	if err := os.WriteFile(path, []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSessionKey(path); err != nil {
		t.Fatalf("load: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("perm=%o want 600", perm)
	}
}

func TestSignAndVerifySession(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	now := time.Unix(1_700_000_000, 0)
	tok, err := signSession(key, "fp", time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifySession(key, tok, "fp", now); err != nil {
		t.Errorf("valid token rejected: %v", err)
	}
}

func TestVerifySessionRejections(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	now := time.Unix(1_700_000_000, 0)
	tok, err := signSession(key, "fp", time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		key  []byte
		tok  string
		fp   string
		now  time.Time
	}{
		{"wrong key", []byte("ffffffffffffffffffffffffffffffff"), tok, "fp", now},
		{"wrong password fingerprint", key, tok, "other-fp", now},
		{"expired", key, tok, "fp", now.Add(2 * time.Hour)},
		{"malformed", key, "garbage", "fp", now},
		{"empty", key, "", "fp", now},
		{"tampered payload", key, "YWJj." + tok[len(tok)-43:], "fp", now},
	}
	for _, c := range cases {
		if err := verifySession(c.key, c.tok, c.fp, c.now); err == nil {
			t.Errorf("%s: want rejection", c.name)
		}
	}
}
