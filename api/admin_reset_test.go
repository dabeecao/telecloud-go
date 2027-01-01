package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"telecloud/database"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

func initAdminResetTest(t *testing.T) (*gin.Engine, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	initSecurityTestDB(t)
	database.DB.Exec("DELETE FROM passkeys")
	t.Cleanup(func() { database.DB.Exec("DELETE FROM passkeys") })
	resetAttempts.Range(func(k, _ any) bool { resetAttempts.Delete(k); return true })
	t.Cleanup(func() {
		resetAttempts.Range(func(k, _ any) bool { resetAttempts.Delete(k); return true })
	})

	oldHash, _ := bcrypt.GenerateFromPassword([]byte("old-password"), bcrypt.MinCost)
	database.SetSetting("admin_username", "admin")
	database.SetSetting("admin_password_hash", string(oldHash))

	token, _, err := database.CreateAdminResetToken()
	if err != nil {
		t.Fatalf("CreateAdminResetToken: %v", err)
	}

	h := &Handler{}
	r := gin.New()
	r.GET("/reset-admin", h.handleGetResetAdmin)
	r.POST("/reset-admin", h.handlePostResetAdmin)
	return r, token
}

func postReset(r *gin.Engine, token, password string) (int, string) {
	form := url.Values{"token": {token}, "password": {password}}
	req := httptest.NewRequest(http.MethodPost, "/reset-admin", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = "192.0.2.10:4000"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var body struct {
		Error string `json:"error"`
	}
	json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body.Error
}

func TestAdminResetTokenStoredHashedOnly(t *testing.T) {
	_, token := initAdminResetTest(t)

	var values []string
	if err := database.RODB.Select(&values, "SELECT value FROM settings"); err != nil {
		t.Fatal(err)
	}
	for _, v := range values {
		if strings.Contains(v, token) {
			t.Fatalf("plaintext reset token found in settings table")
		}
	}
	if len(token) < 43 {
		t.Fatalf("token too short: %d chars", len(token))
	}
}

func TestAdminResetSuccessRevokesSessionsAndPasskeys(t *testing.T) {
	r, token := initAdminResetTest(t)

	if _, err := database.CreateSession("admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.DB.Exec(
		"INSERT INTO passkeys (username, credential_id, public_key) VALUES (?, ?, ?)",
		"admin", []byte("cred-1"), []byte("pk-1")); err != nil {
		t.Fatal(err)
	}

	if code, e := postReset(r, token, "new-password"); code != http.StatusOK {
		t.Fatalf("reset: got %d %q, want 200", code, e)
	}

	hash := database.GetSetting("admin_password_hash")
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte("new-password")) != nil {
		t.Fatalf("admin password was not updated")
	}
	var sessions, passkeys int
	database.RODB.Get(&sessions, "SELECT COUNT(*) FROM sessions WHERE username = ?", "admin")
	database.RODB.Get(&passkeys, "SELECT COUNT(*) FROM passkeys WHERE username = ?", "admin")
	if sessions != 0 || passkeys != 0 {
		t.Fatalf("admin sessions=%d passkeys=%d after reset, want 0/0", sessions, passkeys)
	}

	// Single use.
	if code, e := postReset(r, token, "another-password"); code != http.StatusForbidden || e != "invalid_token" {
		t.Fatalf("reuse: got %d %q, want 403 invalid_token", code, e)
	}
}

func TestAdminResetRejectsEmptyPasswordWithoutBurningToken(t *testing.T) {
	r, token := initAdminResetTest(t)

	if code, e := postReset(r, token, ""); code != http.StatusBadRequest || e != "password_required" {
		t.Fatalf("empty password: got %d %q, want 400 password_required", code, e)
	}
	if err := database.CheckAdminResetToken(token); err != nil {
		t.Fatalf("token consumed by rejected request: %v", err)
	}
	hash := database.GetSetting("admin_password_hash")
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte("old-password")) != nil {
		t.Fatalf("admin password changed by rejected request")
	}
}

func TestAdminResetRejectsWrongAndExpiredToken(t *testing.T) {
	r, token := initAdminResetTest(t)

	if code, e := postReset(r, token+"x", "new-password"); code != http.StatusForbidden || e != "invalid_token" {
		t.Fatalf("wrong token: got %d %q", code, e)
	}
	if code, e := postReset(r, "", "new-password"); code != http.StatusForbidden || e != "invalid_token" {
		t.Fatalf("empty token: got %d %q", code, e)
	}

	database.SetSetting("admin_reset_expiry", strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10))
	if code, e := postReset(r, token, "new-password"); code != http.StatusForbidden || e != "token_expired" {
		t.Fatalf("expired token: got %d %q", code, e)
	}
}

func TestAdminResetIgnoresLegacyPlaintextToken(t *testing.T) {
	r, _ := initAdminResetTest(t)
	database.SetSetting("admin_reset_token", "legacy-token")
	if code, _ := postReset(r, "legacy-token", "new-password"); code != http.StatusForbidden {
		t.Fatalf("legacy plaintext token accepted: %d", code)
	}
}

func TestAdminResetRateLimitsBadTokens(t *testing.T) {
	r, token := initAdminResetTest(t)
	database.DB.Exec("DELETE FROM audit_log")
	t.Cleanup(func() { database.DB.Exec("DELETE FROM audit_log") })

	countDenied := func() int {
		var n int
		database.RODB.Get(&n, "SELECT COUNT(*) FROM audit_log WHERE action = ? AND status = ?",
			database.AuditActionAdminReset, database.AuditStatusDenied)
		return n
	}

	for i := 0; i < resetMaxAttempts; i++ {
		if code, e := postReset(r, "wrong", "new-password"); code != http.StatusForbidden || e != "invalid_token" {
			t.Fatalf("bad token #%d: got %d %q, want 403 invalid_token", i+1, code, e)
		}
	}
	if got := countDenied(); got != resetMaxAttempts {
		t.Fatalf("denied audit rows = %d, want %d", got, resetMaxAttempts)
	}

	// Once limited, further bad tokens get 429 and are not audited again.
	for i := 0; i < 3; i++ {
		if code, e := postReset(r, "wrong", "new-password"); code != http.StatusTooManyRequests || e != "too_many_requests" {
			t.Fatalf("limited bad token: got %d %q, want 429", code, e)
		}
	}
	if got := countDenied(); got != resetMaxAttempts {
		t.Fatalf("audit grew while rate-limited: %d rows, want %d", got, resetMaxAttempts)
	}

	// A valid token still works from the limited IP, so nobody sharing that
	// IP can lock the admin out of recovery.
	if code, e := postReset(r, token, "new-password"); code != http.StatusOK {
		t.Fatalf("valid token from limited IP: got %d %q, want 200", code, e)
	}
	if _, ok := resetAttempts.Load("192.0.2.10"); ok {
		t.Fatalf("rate-limit entry not cleared after successful reset")
	}
	// Reset failures must not touch the login limiter.
	if _, ok := loginAttempts.Load("192.0.2.10"); ok {
		t.Fatalf("reset failures leaked into loginAttempts")
	}
}

func TestAdminResetGetValidatesQueryToken(t *testing.T) {
	r, _ := initAdminResetTest(t)

	req := httptest.NewRequest(http.MethodGet, "/reset-admin?token=wrong", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("GET bad token: got %d, want 403", w.Code)
	}
}

func TestCompleteAdminResetIsSingleUseUnderConcurrency(t *testing.T) {
	_, token := initAdminResetTest(t)
	hash, _ := bcrypt.GenerateFromPassword([]byte("p"), bcrypt.MinCost)

	const n = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok := 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := database.CompleteAdminReset(token, string(hash)); err == nil {
				mu.Lock()
				ok++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if ok != 1 {
		t.Fatalf("%d concurrent resets succeeded with one token, want 1", ok)
	}
}
