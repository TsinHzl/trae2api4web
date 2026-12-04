// auth.go 控制台登录：会话 Cookie 中间件、登录/登出处理器。
package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

//go:embed login.html
var loginPageHTML []byte

// 登录限速：同一来源连续失败达到阈值后锁定一段时间，防止在线暴力破解。
const (
	loginMaxFailures = 5
	loginLockWindow  = 5 * time.Minute
)

// loginLimiter 按来源 IP 记录连续失败次数与锁定截止时间。
type loginLimiter struct {
	mu    sync.Mutex
	state map[string]*loginAttempt
}

type loginAttempt struct {
	failures int
	lockedAt time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{state: map[string]*loginAttempt{}}
}

// allowed 报告该来源当前是否允许尝试登录。
func (l *loginLimiter) allowed(source string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.state[source]
	if !ok {
		return true
	}
	if a.lockedAt.IsZero() {
		return true
	}
	if now.Sub(a.lockedAt) < loginLockWindow {
		return false
	}
	delete(l.state, source)
	return true
}

// fail 记录一次失败；达到阈值时进入锁定并复位计数。
func (l *loginLimiter) fail(source string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.state[source]
	if !ok {
		a = &loginAttempt{}
		l.state[source] = a
	}
	a.failures++
	if a.failures >= loginMaxFailures {
		a.failures = 0
		a.lockedAt = now
	}
}

// reset 在成功登录后清除该来源的失败记录。
func (l *loginLimiter) reset(source string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.state, source)
}

// loginSource 取来源 IP（不信任 X-Forwarded-For，避免伪造绕过限速）。
func loginSource(r *http.Request) string {
	addrPort, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return addrPort.Addr().String()
}

// 密码比较先做 HMAC 再比对摘要，使比较长度恒定，避免泄漏真实密码长度。
var loginCompareKey = []byte("tw2a-login-compare")

func passwordDigest(password string) []byte {
	mac := hmac.New(sha256.New, loginCompareKey)
	mac.Write([]byte(password))
	return mac.Sum(nil)
}

// sessionConfigured 凭据与密钥是否齐备。
func (h *Handler) sessionConfigured() bool {
	return h.cfg.AdminPassword != "" && len(h.cfg.SessionKey) > 0
}

// withSessionAuth 校验签名 Cookie；未登录返回 401（JSON 信封）。
func (h *Handler) withSessionAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.sessionConfigured() {
			writeOpenAIError(w, http.StatusServiceUnavailable, "login_not_configured", "login is not configured")
			return
		}
		if !h.validSession(r) {
			writeOpenAIError(w, http.StatusUnauthorized, "login_required", "login required")
			return
		}
		next(w, r)
	}
}

// sameOrigin 判定写请求是否同源（CSRF 纵深防御）。
// 会话走 Cookie 鉴权，SameSite=Lax 已挡住跨站 POST，但同站子域与旧浏览器仍可绕过，
// 因此对状态变更接口再校验一次来源。
// 非浏览器客户端（curl/脚本）不带 Origin 与 Sec-Fetch-Site，放行。
func sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "same-origin" || site == "none"
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		// 非浏览器客户端（curl/脚本）不带这两个头，只能靠会话 Cookie 兜底；
		// 记一条日志，便于发现「反代剥离 Origin」导致的防御降级。
		log.Printf("admin write without Sec-Fetch-Site/Origin from %s", r.RemoteAddr)
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	// 只比主机名：Origin 常省略默认端口，而 r.Host 可能带反代写入的端口；
	// 字面量比较会在反代/网关场景把全部写接口误判为跨站。
	reqHost := r.Host
	if h, _, err := net.SplitHostPort(reqHost); err == nil {
		reqHost = h
	}
	return strings.EqualFold(u.Hostname(), reqHost)
}

// withAdminWrite 在会话校验之外加同源校验，用于所有会产生副作用的管理接口。
func (h *Handler) withAdminWrite(next http.HandlerFunc) http.HandlerFunc {
	return h.withSessionAuth(func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			writeOpenAIError(w, http.StatusForbidden, "cross_origin_forbidden", "cross-origin request rejected")
			return
		}
		next(w, r)
	})
}

// withSessionPage 页面级校验：未登录 302 到 /login。
func (h *Handler) withSessionPage(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.sessionConfigured() {
			http.Error(w, "login is not configured", http.StatusServiceUnavailable)
			return
		}
		if !h.validSession(r) {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		next(w, r)
	}
}

// validSession 校验 Cookie。
func (h *Handler) validSession(r *http.Request) bool {
	c, err := r.Cookie(sessionCookieName)
	if err != nil {
		return false
	}
	return verifySession(h.cfg.SessionKey, c.Value, sessionFingerprint(h.cfg.SessionKey, h.cfg.AdminPassword), time.Now()) == nil
}

// loginPage 渲染登录页。
func (h *Handler) loginPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if h.validSession(r) {
		http.Redirect(w, r, "/admin", http.StatusFound)
		return
	}
	_, _ = w.Write(loginPageHTML)
}

// adminLogin 校验密码并下发会话 Cookie。
func (h *Handler) adminLogin(w http.ResponseWriter, r *http.Request) {
	if !h.sessionConfigured() {
		writeOpenAIError(w, http.StatusServiceUnavailable, "login_not_configured", "login is not configured")
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid request body")
		return
	}
	now := time.Now()
	source := loginSource(r)
	if !h.loginLimiter.allowed(source, now) {
		writeOpenAIError(w, http.StatusTooManyRequests, "too_many_attempts", "尝试次数过多，请稍后再试")
		return
	}
	if subtle.ConstantTimeCompare(passwordDigest(req.Password), passwordDigest(h.cfg.AdminPassword)) != 1 {
		h.loginLimiter.fail(source, now)
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_credentials", "密码错误")
		return
	}
	h.loginLimiter.reset(source)
	token, err := signSession(h.cfg.SessionKey, sessionFingerprint(h.cfg.SessionKey, h.cfg.AdminPassword), h.cfg.SessionTTL, time.Now())
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "login_failed", "login failed")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(h.cfg.SessionTTL.Seconds()),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// adminLogout 清除会话 Cookie。
func (h *Handler) adminLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
