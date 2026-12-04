package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"trae2api-web/internal/auth"
	"trae2api-web/internal/pool"
	"trae2api-web/internal/upstream"
)

// fakeImportUpstream 挡掉 ExchangeToken / GetUserInfo 的真实外呼，让
// 回调导入路径在测试内闭环（RefreshToken 轮换 + 用户信息补全）。
func fakeImportUpstream() *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := `{}`
			switch {
			case strings.HasSuffix(r.URL.Path, "/ExchangeToken"):
				body = `{"Result":{"Token":"at","RefreshToken":"rt2","TokenExpireAt":1893456000}}`
			case strings.HasSuffix(r.URL.Path, "/GetUserInfo"):
				body = `{"Result":{"UserID":"u1","ScreenName":"n","EnterpriseID":"e"}}`
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
		AgentHost: "https://fake.example",
		UgHost:    "https://fake.example",
		OAuthHost: "https://fake.example",
		ClientID:  upstream.ClientID,
	}
}

// TestImportNormalizesHex32DeviceID 粘贴回调链接导入时，缺省的 deviceID
// 必须兜底成 16 位纯数字（hex32/空值会让签到接口拒为 9074/9004）。
func TestImportNormalizesHex32DeviceID(t *testing.T) {
	dir := t.TempDir()
	h := newAdminTestHandler(Config{Pool: pool.New(""), AuthDir: dir, Upstream: fakeImportUpstream()})
	rec := httptest.NewRecorder()
	body := `{"callback_url":"http://127.0.0.1:18080/authorize?refreshToken=rt&userInfo=%7B%22UserID%22%3A%22u1%22%7D"}`
	h.ServeHTTP(rec, withTestSession(httptest.NewRequest("POST", "/admin/api/accounts/import", strings.NewReader(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "trae-u1.json"))
	if err != nil {
		t.Fatalf("read saved auth: %v", err)
	}
	a, err := auth.Parse(raw)
	if err != nil {
		t.Fatalf("parse saved auth: %v", err)
	}
	if !auth.IsRealDeviceID(a.DeviceID) {
		t.Errorf("imported deviceId=%q not 16-digit form", a.DeviceID)
	}
}

// TestImportJSONReplacesHex32DeviceID 扁平 JSON 导入带 hex32 deviceId 时
// 必须替换（存量 hex32 是触发 9074 的错误形态）。
func TestImportJSONReplacesHex32DeviceID(t *testing.T) {
	dir := t.TempDir()
	h := newAdminTestHandler(Config{Pool: pool.New(""), AuthDir: dir})
	rec := httptest.NewRecorder()
	body := `{"json":"{\"accessToken\":\"at\",\"refreshToken\":\"rt\",\"uid\":\"u2\",\"deviceId\":\"0123456789abcdef0123456789abcdef\"}"}`
	h.ServeHTTP(rec, withTestSession(httptest.NewRequest("POST", "/admin/api/accounts/import", strings.NewReader(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "trae-u2.json"))
	if err != nil {
		t.Fatalf("read saved auth: %v", err)
	}
	a, err := auth.Parse(raw)
	if err != nil {
		t.Fatalf("parse saved auth: %v", err)
	}
	if !auth.IsRealDeviceID(a.DeviceID) {
		t.Errorf("imported deviceId=%q want 16-digit replacement", a.DeviceID)
	}
}

// TestImportJSONKeepsRealDeviceID 合法 16 位 deviceId 原样保留（稳定指纹，
// 不应每次导入都换号）。
func TestImportJSONKeepsRealDeviceID(t *testing.T) {
	dir := t.TempDir()
	h := newAdminTestHandler(Config{Pool: pool.New(""), AuthDir: dir})
	rec := httptest.NewRecorder()
	body := `{"json":"{\"accessToken\":\"at\",\"refreshToken\":\"rt\",\"uid\":\"u3\",\"deviceId\":\"1711320556112436\"}"}`
	h.ServeHTTP(rec, withTestSession(httptest.NewRequest("POST", "/admin/api/accounts/import", strings.NewReader(body))))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "trae-u3.json"))
	if err != nil {
		t.Fatalf("read saved auth: %v", err)
	}
	a, err := auth.Parse(raw)
	if err != nil {
		t.Fatalf("parse saved auth: %v", err)
	}
	if a.DeviceID != "1711320556112436" {
		t.Errorf("deviceId=%q want kept as-is", a.DeviceID)
	}
}
