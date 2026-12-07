package handler

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"upstream-balance/internal/store"
)

const (
	// 登录失败限流：同一 IP 在 loginFailWindow 内失败 loginMaxFails 次，锁 loginLockDuration。
	loginMaxFails     = 5
	loginFailWindow   = 15 * time.Minute
	loginLockDuration = 15 * time.Minute
	// 登录 token 有效期，过期需重新登录。
	tokenTTL = 7 * 24 * time.Hour

	turnstileVerifyURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
)

// CaptchaVerifier 校验人机验证 token；返回 false 表示未通过。
type CaptchaVerifier interface {
	Verify(ctx context.Context, token, remoteIP string) (bool, error)
}

type AuthHandler struct {
	settings *store.SettingStore
	tokens   sync.Map // token -> expiry time.Time

	captcha        CaptchaVerifier // nil 表示未启用人机验证
	captchaSiteKey string

	limiter *loginLimiter
	now     func() time.Time
}

// NewAuthHandler 创建登录处理器。turnstileSiteKey 与 turnstileSecret 都非空时启用 Cloudflare Turnstile。
func NewAuthHandler(settings *store.SettingStore, turnstileSiteKey, turnstileSecret string) *AuthHandler {
	h := &AuthHandler{settings: settings, now: time.Now}
	h.limiter = newLoginLimiter(h.nowFunc)
	siteKey := strings.TrimSpace(turnstileSiteKey)
	secret := strings.TrimSpace(turnstileSecret)
	if siteKey != "" && secret != "" {
		h.captcha = &turnstileVerifier{secret: secret, client: &http.Client{Timeout: 10 * time.Second}}
		h.captchaSiteKey = siteKey
	} else if siteKey != "" || secret != "" {
		log.Printf("[auth] turnstile site key 和 secret key 需同时配置，当前未启用人机验证")
	}
	return h
}

func (h *AuthHandler) nowFunc() time.Time { return h.now() }

// AuthConfig 供登录页读取是否需要人机验证（公开接口，只返回 site key）。
func (h *AuthHandler) AuthConfig(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"turnstile_site_key": h.captchaSiteKey})
}

func (h *AuthHandler) Login(c *gin.Context) {
	ip := c.ClientIP()
	if wait := h.limiter.lockedFor(ip); wait > 0 {
		c.Header("Retry-After", retryAfterSeconds(wait))
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "登录失败次数过多，请 " + humanMinutes(wait) + " 后再试"})
		return
	}

	var req struct {
		Username       string `json:"username"`
		Password       string `json:"password" binding:"required"`
		TurnstileToken string `json:"turnstile_token"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "password required"})
		return
	}

	if h.captcha != nil {
		ok, err := h.captcha.Verify(c.Request.Context(), strings.TrimSpace(req.TurnstileToken), ip)
		if err != nil {
			log.Printf("[auth] turnstile verify error: %v", err)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "人机验证服务暂时不可用，请稍后再试"})
			return
		}
		if !ok {
			h.limiter.fail(ip)
			c.JSON(http.StatusForbidden, gin.H{"error": "人机验证未通过，请重新验证"})
			return
		}
	}

	adminUser, _ := h.settings.Get("admin_username")
	adminPwd, _ := h.settings.Get("admin_password")

	// 首尾空白不参与比对：粘贴凭据常带尾随空格或换行。
	// 存储侧一并 trim，避免 config.yaml 里误带空格把自己锁在门外。
	adminUser = strings.TrimSpace(adminUser)
	adminPwd = strings.TrimSpace(adminPwd)
	reqUser := strings.TrimSpace(req.Username)
	reqPwd := strings.TrimSpace(req.Password)

	if adminPwd == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "未配置管理员密码"})
		return
	}
	userOK := adminUser == "" || constantTimeEqual(reqUser, adminUser)
	pwdOK := constantTimeEqual(reqPwd, adminPwd)
	if !userOK || !pwdOK {
		h.limiter.fail(ip)
		log.Printf("[auth] login failed ip=%s", ip)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "用户名或密码错误"})
		return
	}

	h.limiter.reset(ip)
	h.pruneTokens()
	token := generateToken()
	h.tokens.Store(token, h.now().Add(tokenTTL))
	log.Printf("[auth] login ok ip=%s", ip)
	c.JSON(http.StatusOK, gin.H{"token": token})
}

func (h *AuthHandler) Logout(c *gin.Context) {
	auth := c.GetHeader("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		h.tokens.Delete(strings.TrimPrefix(auth, "Bearer "))
	}
	c.JSON(http.StatusOK, gin.H{"message": "ok"})
}

func (h *AuthHandler) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		adminPwd, _ := h.settings.Get("admin_password")
		if adminPwd == "" {
			c.Next()
			return
		}

		auth := c.GetHeader("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}

		token := strings.TrimPrefix(auth, "Bearer ")
		v, ok := h.tokens.Load(token)
		if !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		if exp, _ := v.(time.Time); !h.now().Before(exp) {
			h.tokens.Delete(token)
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}

		c.Next()
	}
}

// pruneTokens 清掉已过期的 token，登录时顺手做，避免长期运行后 map 只增不减。
func (h *AuthHandler) pruneTokens() {
	now := h.now()
	h.tokens.Range(func(k, v any) bool {
		if exp, _ := v.(time.Time); !now.Before(exp) {
			h.tokens.Delete(k)
		}
		return true
	})
}

func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func retryAfterSeconds(d time.Duration) string {
	s := int(d.Seconds())
	if s < 1 {
		s = 1
	}
	return strconv.Itoa(s)
}

func humanMinutes(d time.Duration) string {
	m := int((d + time.Minute - 1) / time.Minute)
	if m < 1 {
		m = 1
	}
	return strconv.Itoa(m) + " 分钟"
}

func generateToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- 登录失败限流 ----

type loginAttempt struct {
	fails       int
	windowStart time.Time
	lockedUntil time.Time
}

type loginLimiter struct {
	mu   sync.Mutex
	m    map[string]*loginAttempt
	now  func() time.Time
	seen int
}

func newLoginLimiter(now func() time.Time) *loginLimiter {
	return &loginLimiter{m: make(map[string]*loginAttempt), now: now}
}

// lockedFor 返回该 IP 剩余锁定时长；0 表示未锁定。
func (l *loginLimiter) lockedFor(ip string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.m[ip]
	if !ok {
		return 0
	}
	if d := a.lockedUntil.Sub(l.now()); d > 0 {
		return d
	}
	return 0
}

func (l *loginLimiter) fail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.seen++
	if l.seen%256 == 0 {
		l.pruneLocked(now)
	}
	a, ok := l.m[ip]
	if !ok || now.Sub(a.windowStart) > loginFailWindow {
		a = &loginAttempt{windowStart: now}
		l.m[ip] = a
	}
	a.fails++
	if a.fails >= loginMaxFails {
		a.lockedUntil = now.Add(loginLockDuration)
		a.fails = 0
		a.windowStart = now
		log.Printf("[auth] ip=%s locked for %s after %d failed logins", ip, loginLockDuration, loginMaxFails)
	}
}

func (l *loginLimiter) reset(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.m, ip)
}

func (l *loginLimiter) pruneLocked(now time.Time) {
	for ip, a := range l.m {
		if now.Sub(a.windowStart) > loginFailWindow && !now.Before(a.lockedUntil) {
			delete(l.m, ip)
		}
	}
}

// ---- Cloudflare Turnstile ----

type turnstileVerifier struct {
	secret string
	client *http.Client
}

func (t *turnstileVerifier) Verify(ctx context.Context, token, remoteIP string) (bool, error) {
	if token == "" {
		return false, nil
	}
	form := url.Values{}
	form.Set("secret", t.secret)
	form.Set("response", token)
	if remoteIP != "" {
		form.Set("remoteip", remoteIP)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, turnstileVerifyURL, strings.NewReader(form.Encode()))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := t.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var out struct {
		Success    bool     `json:"success"`
		ErrorCodes []string `json:"error-codes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false, err
	}
	if !out.Success && len(out.ErrorCodes) > 0 {
		log.Printf("[auth] turnstile rejected: %v", out.ErrorCodes)
	}
	return out.Success, nil
}
