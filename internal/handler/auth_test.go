package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"upstream-balance/internal/store"
)

type fakeCaptcha struct{ ok bool }

func (f fakeCaptcha) Verify(_ context.Context, token, _ string) (bool, error) {
	return f.ok && token != "", nil
}

type authFixture struct {
	h      *AuthHandler
	engine *gin.Engine
	now    time.Time
}

func newAuthFixture(t *testing.T) *authFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	settings := store.NewSettingStore(db)
	if err := settings.Set("admin_username", "admin"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set("admin_password", "correct-horse"); err != nil {
		t.Fatal(err)
	}

	f := &authFixture{now: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)}
	f.h = NewAuthHandler(settings, "", "")
	f.h.now = func() time.Time { return f.now }

	e := gin.New()
	_ = e.SetTrustedProxies([]string{"127.0.0.1/32"})
	e.RemoteIPHeaders = []string{"X-Real-IP"}
	e.POST("/api/login", f.h.Login)
	e.GET("/api/sites", f.h.Middleware(), func(c *gin.Context) { c.Status(http.StatusOK) })
	f.engine = e
	return f
}

// login 从 remote（TCP 对端）发起登录；realIP 非空时带上 X-Real-IP。
func (f *authFixture) login(remote, realIP, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remote + ":12345"
	if realIP != "" {
		req.Header.Set("X-Real-IP", realIP)
	}
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, req)
	return w
}

const (
	badLogin  = `{"username":"admin","password":"wrong"}`
	goodLogin = `{"username":"admin","password":"correct-horse"}`
)

func TestLoginLocksIPAfterRepeatedFailures(t *testing.T) {
	f := newAuthFixture(t)
	for i := 0; i < loginMaxFails; i++ {
		if w := f.login("127.0.0.1", "1.2.3.4", badLogin); w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: got %d, want 401", i+1, w.Code)
		}
	}
	// 锁定后即使密码正确也拒绝
	if w := f.login("127.0.0.1", "1.2.3.4", goodLogin); w.Code != http.StatusTooManyRequests {
		t.Fatalf("locked IP with correct password: got %d, want 429", w.Code)
	}
	// 其他 IP 不受影响
	if w := f.login("127.0.0.1", "5.6.7.8", goodLogin); w.Code != http.StatusOK {
		t.Fatalf("other IP: got %d, want 200", w.Code)
	}
	// 锁定期过后恢复
	f.now = f.now.Add(loginLockDuration + time.Second)
	if w := f.login("127.0.0.1", "1.2.3.4", goodLogin); w.Code != http.StatusOK {
		t.Fatalf("after lock expiry: got %d, want 200", w.Code)
	}
}

func TestLoginSuccessResetsFailures(t *testing.T) {
	f := newAuthFixture(t)
	for i := 0; i < loginMaxFails-1; i++ {
		f.login("127.0.0.1", "1.2.3.4", badLogin)
	}
	if w := f.login("127.0.0.1", "1.2.3.4", goodLogin); w.Code != http.StatusOK {
		t.Fatalf("got %d, want 200", w.Code)
	}
	for i := 0; i < loginMaxFails-1; i++ {
		if w := f.login("127.0.0.1", "1.2.3.4", badLogin); w.Code != http.StatusUnauthorized {
			t.Fatalf("after reset attempt %d: got %d, want 401", i+1, w.Code)
		}
	}
}

func TestLoginIgnoresSpoofedIPHeadersFromUntrustedPeer(t *testing.T) {
	f := newAuthFixture(t)
	// 非可信对端每次换 X-Real-IP / X-Forwarded-For，仍按 TCP 对端地址计数
	for i := 0; i < loginMaxFails; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(badLogin))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "9.9.9.9:1"
		req.Header.Set("X-Real-IP", "10.0.0."+string(rune('1'+i)))
		req.Header.Set("X-Forwarded-For", "10.1.0."+string(rune('1'+i)))
		f.engine.ServeHTTP(httptest.NewRecorder(), req)
	}
	if w := f.login("9.9.9.9", "", goodLogin); w.Code != http.StatusTooManyRequests {
		t.Fatalf("got %d, want 429", w.Code)
	}
}

func TestLoginRequiresCaptchaWhenEnabled(t *testing.T) {
	f := newAuthFixture(t)
	f.h.captcha = fakeCaptcha{ok: true}
	f.h.captchaSiteKey = "site"

	if w := f.login("127.0.0.1", "1.2.3.4", goodLogin); w.Code != http.StatusForbidden {
		t.Fatalf("missing captcha token: got %d, want 403", w.Code)
	}
	body := `{"username":"admin","password":"correct-horse","turnstile_token":"tok"}`
	if w := f.login("127.0.0.1", "1.2.3.4", body); w.Code != http.StatusOK {
		t.Fatalf("with captcha token: got %d, want 200", w.Code)
	}

	f.h.captcha = fakeCaptcha{ok: false}
	for i := 0; i < loginMaxFails; i++ {
		f.login("127.0.0.1", "2.2.2.2", body)
	}
	if w := f.login("127.0.0.1", "2.2.2.2", body); w.Code != http.StatusTooManyRequests {
		t.Fatalf("captcha failures should count toward lock: got %d, want 429", w.Code)
	}
}

func TestTokenExpires(t *testing.T) {
	f := newAuthFixture(t)
	w := f.login("127.0.0.1", "1.2.3.4", goodLogin)
	if w.Code != http.StatusOK {
		t.Fatalf("login: got %d", w.Code)
	}
	tok := strings.Split(strings.Split(w.Body.String(), `"token":"`)[1], `"`)[0]

	get := func() int {
		req := httptest.NewRequest(http.MethodGet, "/api/sites", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		f.engine.ServeHTTP(rec, req)
		return rec.Code
	}
	if c := get(); c != http.StatusOK {
		t.Fatalf("fresh token: got %d, want 200", c)
	}
	f.now = f.now.Add(tokenTTL + time.Second)
	if c := get(); c != http.StatusUnauthorized {
		t.Fatalf("expired token: got %d, want 401", c)
	}
}
