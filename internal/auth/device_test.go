package auth

import (
	"regexp"
	"testing"
)

func TestIsRealDeviceID(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"1711320556112436", true},                  // 16 位真实形态（抓包实测值）
		{"735560808123456", true},                   // 15 位
		{"", false},                                 // 空
		{"0123456789abcdef0123456789abcdef", false}, // hex32（历史遗留，触发 9074）
		{"12345", false},                            // 太短
		{"12345678901234567", false},                // 17 位超长
		{"17113205561124a6", false},                 // 含非数字
		{"0123456789abcdef", false},                 // 含字母
	}
	for _, c := range cases {
		if got := IsRealDeviceID(c.in); got != c.want {
			t.Errorf("IsRealDeviceID(%q)=%v want %v", c.in, got, c.want)
		}
	}
}

func TestNewDeviceID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		id := NewDeviceID()
		if !IsRealDeviceID(id) {
			t.Fatalf("NewDeviceID()=%q not real form", id)
		}
		if len(id) != 16 {
			t.Fatalf("NewDeviceID()=%q len=%d want 16", id, len(id))
		}
		if seen[id] {
			t.Fatalf("NewDeviceID() duplicate: %s", id)
		}
		seen[id] = true
	}
	// 首位不得为 0（否则实际是 15 位）；高位分布应出现非 1 值（均匀性粗检）。
	firstDigits := map[byte]bool{}
	for id := range seen {
		firstDigits[id[0]] = true
	}
	if len(firstDigits) < 4 {
		t.Errorf("first digit distribution too narrow: %v", firstDigits)
	}
}

func TestNormalizeDeviceID(t *testing.T) {
	// 合法 → 原样保留
	good := "1711320556112436"
	if got, changed := NormalizeDeviceID(good); got != good || changed {
		t.Errorf("NormalizeDeviceID(good)=%q,%v want %q,false", got, changed, good)
	}
	// hex32 → 换新（16 位数字且与输入不同）
	hex32 := "0123456789abcdef0123456789abcdef"
	got, changed := NormalizeDeviceID(hex32)
	if !changed {
		t.Error("hex32 should be replaced")
	}
	if got == hex32 || !IsRealDeviceID(got) {
		t.Errorf("NormalizeDeviceID(hex32)=%q want new 16-digit id", got)
	}
	if !regexp.MustCompile(`^\d{16}$`).MatchString(got) {
		t.Errorf("NormalizeDeviceID(hex32)=%q not ^\\d{16}$", got)
	}
	// 空 → 换新
	if got, changed := NormalizeDeviceID(""); !changed || !IsRealDeviceID(got) {
		t.Errorf("NormalizeDeviceID(\"\")=%q,%v want new id,true", got, changed)
	}
}
