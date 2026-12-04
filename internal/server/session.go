// session.go 控制台登录会话：加载/生成 HMAC 密钥，签发与校验签名 Cookie。
package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	sessionCookieName = "tw2a_session"
	sessionKeyBytes   = 32
	defaultSessionTTL = 365 * 24 * time.Hour
)

// sessionClaims 会话载荷。
type sessionClaims struct {
	Exp int64  `json:"exp"`
	Pw  string `json:"pw"` // 密码指纹：改密后旧会话自动失效
}

// LoadSessionKey 读取密钥文件；不存在或长度非法时生成新密钥并落盘（0600）。
// 已存在的文件权限若对其他用户可读，会收紧为 0600。
func LoadSessionKey(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("session key path is empty")
	}
	raw, err := os.ReadFile(path)
	if err == nil && len(raw) >= sessionKeyBytes {
		if err := tightenKeyPerm(path); err != nil {
			return nil, err
		}
		return raw[:sessionKeyBytes], nil
	}
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read session key: %w", err)
	}
	key := make([]byte, sessionKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate session key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create session key dir: %w", err)
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		return nil, fmt.Errorf("write session key: %w", err)
	}
	// os.WriteFile 的 0600 只对新建文件生效；已存在但长度非法的 0644 文件需显式收紧。
	if err := tightenKeyPerm(path); err != nil {
		return nil, err
	}
	return key, nil
}

// tightenKeyPerm 确保密钥文件仅属主可读写（防止备份恢复带入 0644）。
func tightenKeyPerm(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat session key: %w", err)
	}
	if info.Mode().Perm()&0o077 == 0 {
		return nil
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("chmod session key %s to 0600: %w (mount the key with mode 0400/0600, or fix host permissions)", path, err)
	}
	return nil
}

// sessionFingerprint 用服务端密钥派生密码指纹；改密后旧 Cookie 立即失效。
// 使用 HMAC 而非裸 SHA-256：Cookie 载荷对客户端可见，裸哈希可被离线字典攻击。
func sessionFingerprint(key []byte, password string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("tw2a-session-pw:" + password))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:12])
}

// signPayload 计算 base64url(HMAC-SHA256(payload))。
func signPayload(key, payload []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write(payload)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// signSession 生成 "base64url(payload).base64url(sig)"。
func signSession(key []byte, passwordFingerprint string, ttl time.Duration, now time.Time) (string, error) {
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	raw, err := json.Marshal(sessionClaims{Exp: now.Add(ttl).Unix(), Pw: passwordFingerprint})
	if err != nil {
		return "", fmt.Errorf("marshal session claims: %w", err)
	}
	body := base64.RawURLEncoding.EncodeToString(raw)
	return body + "." + signPayload(key, []byte(body)), nil
}

// verifySession 校验签名、过期时间与密码指纹。
func verifySession(key []byte, value, wantPasswordFingerprint string, now time.Time) error {
	var body, sig string
	for i := len(value) - 1; i >= 0; i-- {
		if value[i] == '.' {
			body, sig = value[:i], value[i+1:]
			break
		}
	}
	if body == "" || sig == "" {
		return errors.New("malformed session token")
	}
	if !hmac.Equal([]byte(sig), []byte(signPayload(key, []byte(body)))) {
		return errors.New("invalid session signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return fmt.Errorf("decode session payload: %w", err)
	}
	var claims sessionClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return fmt.Errorf("parse session claims: %w", err)
	}
	if claims.Pw != wantPasswordFingerprint {
		return errors.New("session credentials changed")
	}
	if now.Unix() >= claims.Exp {
		return errors.New("session expired")
	}
	return nil
}
