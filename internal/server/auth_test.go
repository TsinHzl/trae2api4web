package server

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"trae2api-web/internal/pool"
	"trae2api-web/internal/upstream"
)

var testSessionKey = []byte("0123456789abcdef0123456789abcdef")

func newAuthHandler() *Handler {
	return NewHandler(Config{
		Pool:          pool.New(""),
		Upstream:      upstream.New(),
		AdminPassword: "s3cret",
		SessionKey:    testSessionKey,
		SessionTTL:    365 * 24 * time.Hour,
	})
}

// newAdminTestHandler 在给定配置上补齐会话凭据，供管理接口测试使用。
func newAdminTestHandler(cfg Config) *Handler {
	if cfg.AdminPassword == "" {
		cfg.AdminPassword = "s3cret"
	}
	if len(cfg.SessionKey) == 0 {
		cfg.SessionKey = testSessionKey
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = time.Hour
	}
	return NewHandler(cfg)
}

// withTestSession 给请求附加有效会话 Cookie。
func withTestSession(req *http.Request) *http.Request {
	tok, err := signSession(testSessionKey, sessionFingerprint(testSessionKey, "s3cret"), time.Hour, time.Now())
	if err != nil {
		panic(err)
	}
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	return req
}

func login(t *testing.T, h *Handler, pass string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"password": pass})
	req := httptest.NewRequest("POST", "/admin/api/auth/login", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestLoginSuccessSetsOneYearCookie(t *testing.T) {
	rec := login(t, newAuthHandler(), "s3cret")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies=%d want 1", len(cookies))
	}
	c := cookies[0]
	if c.Name != sessionCookieName {
		t.Errorf("name=%s", c.Name)
	}
	if c.MaxAge != 365*24*60*60 {
		t.Errorf("maxAge=%d want 31536000", c.MaxAge)
	}
	if !c.HttpOnly {
		t.Error("cookie should be HttpOnly")
	}
	if c.SameSite != http.SameSiteLaxMode {
		t.Errorf("sameSite=%v", c.SameSite)
	}
	if c.Path != "/" {
		t.Errorf("path=%s", c.Path)
	}
}

func TestLoginWrongCredentialsNoCookieAndGenericMessage(t *testing.T) {
	h := newAuthHandler()
	cases := []string{"wrong", ""}
	for _, c := range cases {
		rec := login(t, h, c)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%q: code=%d want 401", c, rec.Code)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Errorf("%q: unexpected Set-Cookie", c)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "密码错误") {
			t.Errorf("%q: body=%s", c, body)
		}
		// 不得回显输入的密码。
		if c != "" && strings.Contains(body, c) {
			t.Errorf("%q: password echoed: %s", c, body)
		}
	}
}

func TestAdminPageRedirectsWhenNotLoggedIn(t *testing.T) {
	rec := httptest.NewRecorder()
	newAuthHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/admin", nil))
	if rec.Code != http.StatusFound {
		t.Fatalf("code=%d want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Errorf("location=%s want /login", loc)
	}
}

func TestAdminAPIsRequireSession(t *testing.T) {
	h := newAuthHandler()
	for _, path := range []string{"/admin/api/credits", "/admin/api/models", "/admin/api/usage", "/admin/api/accounts"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: code=%d want 401", path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "login_required") {
			t.Errorf("%s: body=%s", path, rec.Body)
		}
	}
}

func TestLoginPagePublic(t *testing.T) {
	rec := httptest.NewRecorder()
	newAuthHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/login", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "密码") {
		t.Error("login page missing form")
	}
}

func TestSessionCookieGrantsAccessAndLogoutClears(t *testing.T) {
	h := newAuthHandler()
	rec := login(t, h, "s3cret")
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies=%d", len(cookies))
	}
	tok := cookies[0].Value

	// 带会话可访问页面。
	req := httptest.NewRequest("GET", "/admin", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	page := httptest.NewRecorder()
	h.ServeHTTP(page, req)
	if page.Code != http.StatusOK {
		t.Fatalf("admin with session: code=%d", page.Code)
	}

	// 带会话可访问管理接口。
	req = httptest.NewRequest("GET", "/admin/api/accounts", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	api := httptest.NewRecorder()
	h.ServeHTTP(api, req)
	if api.Code != http.StatusOK {
		t.Fatalf("api with session: code=%d body=%s", api.Code, api.Body)
	}

	// 登出返回清除 Cookie。
	req = httptest.NewRequest("POST", "/admin/api/auth/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	out := httptest.NewRecorder()
	h.ServeHTTP(out, req)
	if out.Code != http.StatusOK {
		t.Fatalf("logout: code=%d", out.Code)
	}
	cleared := out.Result().Cookies()
	if len(cleared) != 1 || cleared[0].MaxAge >= 0 {
		t.Fatalf("logout cookie=%+v", cleared)
	}

	// 伪造 Cookie 拒绝。
	req = httptest.NewRequest("GET", "/admin", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "forged.value"})
	bad := httptest.NewRecorder()
	h.ServeHTTP(bad, req)
	if bad.Code != http.StatusFound {
		t.Errorf("forged cookie: code=%d want 302", bad.Code)
	}
}

func TestSessionSurvivesRestartWithSameKey(t *testing.T) {
	now := time.Now()
	tok, err := signSession(testSessionKey, sessionFingerprint(testSessionKey, "s3cret"), 365*24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	// 用同一密钥新建 handler，模拟服务重启。
	h := newAuthHandler()
	req := httptest.NewRequest("GET", "/admin", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d want 200", rec.Code)
	}
}

// TestLoginSuccessResponseHasNoUsername 登录成功后不应回传用户名字段。
func TestLoginSuccessResponseHasNoUsername(t *testing.T) {
	rec := login(t, newAuthHandler(), "s3cret")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "username") {
		t.Errorf("body should not contain username: %s", rec.Body)
	}
}

// TestLegacyCookieWithUserFieldStillValid 旧会话载荷中的 u 字段应被忽略，Cookie 继续有效。
func TestLegacyCookieWithUserFieldStillValid(t *testing.T) {
	now := time.Now()
	raw, err := json.Marshal(map[string]any{
		"u":   "admin",
		"exp": now.Add(time.Hour).Unix(),
		"pw":  sessionFingerprint(testSessionKey, "s3cret"),
	})
	if err != nil {
		t.Fatal(err)
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	tok := body + "." + signPayload(testSessionKey, []byte(body))

	req := httptest.NewRequest("GET", "/admin", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: tok})
	rec := httptest.NewRecorder()
	newAuthHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy cookie: code=%d want 200", rec.Code)
	}
}

// TestLoginLimiter 连续失败达阈值后锁定，窗口过后恢复，成功登录清零。
func TestLoginLimiter(t *testing.T) {
	l := newLoginLimiter()
	now := time.Unix(1_700_000_000, 0)
	src := "192.0.2.1"
	for i := 0; i < loginMaxFailures; i++ {
		if !l.allowed(src, now) {
			t.Fatalf("locked before threshold at attempt %d", i)
		}
		l.fail(src, now)
	}
	if l.allowed(src, now) {
		t.Fatal("should be locked after threshold")
	}
	if l.allowed(src, now.Add(loginLockWindow-time.Second)) {
		t.Fatal("should stay locked within window")
	}
	if !l.allowed(src, now.Add(loginLockWindow)) {
		t.Fatal("should unlock after window")
	}
	l.fail(src, now)
	l.reset(src)
	if !l.allowed(src, now) {
		t.Fatal("reset should clear state")
	}
}

// TestLoginRateLimitedOverHTTP 连续失败超过阈值后返回 429。
func TestLoginRateLimitedOverHTTP(t *testing.T) {
	h := newAuthHandler()
	for i := 0; i < loginMaxFailures; i++ {
		if rec := login(t, h, "wrong"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: code=%d want 401", i, rec.Code)
		}
	}
	rec := login(t, h, "s3cret")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("code=%d want 429", rec.Code)
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Error("rate-limited response must not set cookie")
	}
}

func TestLoginNotConfigured(t *testing.T) {
	h := NewHandler(Config{Pool: pool.New(""), Upstream: upstream.New()})
	rec := login(t, h, "s3cret")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d want 503", rec.Code)
	}
}

// TestAdminWriteRejectsCrossOrigin 写接口必须拒绝跨站来源，放行同源与非浏览器客户端。
// 会话走 Cookie，SameSite=Lax 挡不住同站子域与旧浏览器，这里补同源校验。
func TestAdminWriteRejectsCrossOrigin(t *testing.T) {
	h := newAdminTestHandler(Config{Pool: pool.New(""), Upstream: upstream.New()})
	cases := []struct {
		name   string
		header map[string]string
		want   int
	}{
		{"同源 fetch", map[string]string{"Sec-Fetch-Site": "same-origin"}, http.StatusOK},
		{"直接访问", map[string]string{"Sec-Fetch-Site": "none"}, http.StatusOK},
		{"非浏览器", nil, http.StatusOK},
		{"跨站 fetch", map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"同站子域", map[string]string{"Sec-Fetch-Site": "same-site"}, http.StatusForbidden},
		{"Origin 跨站", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"Origin 同源", map[string]string{"Origin": "http://example.com"}, http.StatusOK},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := withTestSession(httptest.NewRequest("POST", "/admin/api/login/cancel", nil))
			for k, v := range c.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Errorf("code=%d want %d body=%s", rec.Code, c.want, rec.Body)
			}
		})
	}
}

func TestAPIsOpenWithoutAuth(t *testing.T) {
	h := NewHandler(Config{Pool: pool.New(""), Upstream: upstream.New()})
	// /v1/models 与 /status 不再鉴权；/v1/messages 无 key 也进入业务逻辑（空账号池 → 503/400）。
	for _, path := range []string{"/v1/models", "/status"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: code=%d want 200", path, rec.Code)
		}
	}
}
