package main

import (
	"os"
	"path/filepath"
	"testing"

	"trae2api-web/internal/auth"
)

// TestMigrateDeviceIDs 存量设备号迁移：hex32 → 16 位数字并落盘；
// 合法 id 原样保留；落盘失败不阻塞。
func TestMigrateDeviceIDs(t *testing.T) {
	dir := t.TempDir()
	hexAuth := &auth.Auth{
		UID: "u1", AccessToken: "at1",
		DeviceID: "0123456789abcdef0123456789abcdef", // hex32（触发 9074 的历史形态）
		FilePath: filepath.Join(dir, "trae-u1.json"),
	}
	goodAuth := &auth.Auth{
		UID: "u2", AccessToken: "at2",
		DeviceID: "1711320556112436", // 合法 16 位，不得换号
	}
	if err := hexAuth.SaveAtomic(); err != nil {
		t.Fatalf("seed hex32 auth: %v", err)
	}

	migrateDeviceIDs([]*auth.Auth{hexAuth, goodAuth})

	if !auth.IsRealDeviceID(hexAuth.DeviceID) {
		t.Errorf("hex32 not migrated: %q", hexAuth.DeviceID)
	}
	if goodAuth.DeviceID != "1711320556112436" {
		t.Errorf("valid id replaced: %q", goodAuth.DeviceID)
	}
	// 迁移结果已原子落盘
	raw, err := os.ReadFile(filepath.Join(dir, "trae-u1.json"))
	if err != nil {
		t.Fatalf("read migrated auth: %v", err)
	}
	saved, err := auth.Parse(raw)
	if err != nil {
		t.Fatalf("parse migrated auth: %v", err)
	}
	if !auth.IsRealDeviceID(saved.DeviceID) {
		t.Errorf("saved deviceId=%q not 16-digit form", saved.DeviceID)
	}

	// 幂等：再跑一遍不换号（新 id 已合法）
	before := hexAuth.DeviceID
	migrateDeviceIDs([]*auth.Auth{hexAuth})
	if hexAuth.DeviceID != before {
		t.Errorf("second migration changed id: %q → %q", before, hexAuth.DeviceID)
	}
}
