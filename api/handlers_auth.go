package api

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"telecloud/database"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

func (h *Handler) handleGetLogin(c *gin.Context) {
	adminUser := database.GetSetting("admin_username")
	if adminUser == "" {
		c.Redirect(http.StatusFound, "/setup")
		return
	}

	token, _ := c.Cookie("session_token")
	sessionUsername := database.LookupSessionUser(token)
	if sessionUsername != "" {
		c.Redirect(http.StatusFound, "/")
		return
	}
	setCSRFCookie(c)
	c.HTML(http.StatusOK, "login.html", gin.H{
		"version": h.cfg.Version,
		"asset_v": h.AssetVersion(),
	})
}

// bumpAttempt records a failed authentication attempt against the given IP.
// Shared by /login and /setup so a determined attacker can't trivially burn
// attempts on one endpoint and switch to the other.
func bumpAttempt(ip string) {
	v, _ := loginAttempts.Load(ip)
	var att loginAttempt
	if v != nil {
		att = v.(loginAttempt)
	}
	att.count++
	att.last = time.Now()
	loginAttempts.Store(ip, att)
}

func (h *Handler) handlePostLogin(c *gin.Context) {
	ip := c.ClientIP()
	val, _ := loginAttempts.Load(ip)
	var att loginAttempt
	if val != nil {
		att = val.(loginAttempt)
		if att.count >= 5 && time.Since(att.last) < 15*time.Minute {
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "too_many_requests"})
			return
		}
	}

	username := c.PostForm("username")
	password := c.PostForm("password")

	dbUser := database.GetSetting("admin_username")
	dbHash := database.GetSetting("admin_password_hash")

	var authSuccess bool
	var forceChange bool
	if username == dbUser && bcrypt.CompareHashAndPassword([]byte(dbHash), []byte(password)) == nil {
		authSuccess = true
	} else {
		var child struct {
			Hash        string `db:"password_hash"`
			ForceChange bool   `db:"force_password_change"`
		}
		err := database.RODB.Get(&child, "SELECT password_hash, force_password_change FROM child_accounts WHERE username = ?", username)
		if err == nil && bcrypt.CompareHashAndPassword([]byte(child.Hash), []byte(password)) == nil {
			authSuccess = true
			forceChange = child.ForceChange
		}
	}

	if authSuccess {
		if forceChange {
			c.JSON(http.StatusOK, gin.H{"status": "force_password_change", "username": username})
			return
		}
		loginAttempts.Delete(ip) // Reset on success
		sessionToken, err := database.CreateSession(username)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create session"})
			return
		}
		c.SetCookie("session_token", sessionToken, int(database.SessionTTL.Seconds()), "/", "", isSecure(), true)
		database.LogAuditFromCtx(c, username, database.AuditActionLoginSuccess, "", database.AuditStatusOK)
		c.JSON(http.StatusOK, gin.H{"status": "success"})
		return
	}

	// On failure
	att.count++
	att.last = time.Now()
	loginAttempts.Store(ip, att)

	// Artificial delay to thwart fast scripts
	time.Sleep(1 * time.Second)

	database.LogAuditFromCtx(c, username, database.AuditActionLoginFail, "", database.AuditStatusDenied)
	if att.count >= 5 {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "ip_blocked"})
	} else {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
	}
}

func (h *Handler) handleLogout(c *gin.Context) {
	token, _ := c.Cookie("session_token")
	actor := database.LookupSessionUser(token)
	if token != "" {
		database.DB.Exec("DELETE FROM sessions WHERE token = ?", token)
	}
	c.SetCookie("session_token", "", -1, "/", "", isSecure(), true)
	c.SetCookie(csrfCookieName, "", -1, "/", "", isSecure(), false)
	if actor != "" {
		database.LogAuditFromCtx(c, actor, database.AuditActionLogout, "", database.AuditStatusOK)
	}
	c.JSON(http.StatusOK, gin.H{"status": "success"})
}

// resetAttempts counts bad reset tokens per IP. A 256-bit token cannot be
// guessed, so the limit exists only to keep token spam out of the audit log:
// a valid token is always accepted, even from a rate-limited IP. Otherwise
// anyone sharing the admin's apparent IP (e.g. every client behind an
// untrusted reverse proxy) could lock the admin out of recovery. It is kept
// apart from loginAttempts for the same reason.
var resetAttempts sync.Map

const (
	resetMaxAttempts = 5
	resetLockout     = 15 * time.Minute
)

func resetRateLimited(ip string) bool {
	v, ok := resetAttempts.Load(ip)
	if !ok {
		return false
	}
	att := v.(loginAttempt)
	if time.Since(att.last) >= resetLockout {
		resetAttempts.Delete(ip)
		return false
	}
	return att.count >= resetMaxAttempts
}

func bumpResetAttempt(ip string) {
	var att loginAttempt
	if v, ok := resetAttempts.Load(ip); ok {
		att = v.(loginAttempt)
	}
	att.count++
	att.last = time.Now()
	resetAttempts.Store(ip, att)
}

// rejectResetToken handles a failed token check and returns the HTTP status
// and error code for the client. Rate-limited IPs get 429 without being
// counted or audited again, so a flood costs one audit row per lockout window.
func rejectResetToken(c *gin.Context, err error) (int, string) {
	ip := c.ClientIP()
	if resetRateLimited(ip) {
		return http.StatusTooManyRequests, "too_many_requests"
	}
	bumpResetAttempt(ip)
	database.LogAuditFromCtx(c, database.GetSetting("admin_username"), database.AuditActionAdminReset, "", database.AuditStatusDenied)
	if errors.Is(err, database.ErrAdminResetExpired) {
		return http.StatusForbidden, "token_expired"
	}
	return http.StatusForbidden, "invalid_token"
}

// handleGetResetAdmin serves the reset form. `telecloud -resetpass` puts the
// token in the URL fragment (#token=...), which browsers never send, so it
// stays out of reverse-proxy access logs; the page reads it client-side and
// POSTs it in the body. A ?token= query (links printed by older builds) is
// still validated here so the operator gets an immediate error.
func (h *Handler) handleGetResetAdmin(c *gin.Context) {
	if token := strings.TrimSpace(c.Query("token")); token != "" {
		if err := database.CheckAdminResetToken(token); err != nil {
			status, code := rejectResetToken(c, err)
			msg := map[string]string{
				"too_many_requests": "Too many requests",
				"token_expired":     "Token expired",
			}[code]
			if msg == "" {
				msg = "Invalid token"
			}
			c.String(status, msg)
			return
		}
	}

	setCSRFCookie(c)
	c.Header("Cache-Control", "no-store")
	c.HTML(http.StatusOK, "reset-admin.html", gin.H{
		"version": h.cfg.Version,
		"asset_v": h.AssetVersion(),
	})
}

func (h *Handler) handlePostResetAdmin(c *gin.Context) {
	token := strings.TrimSpace(c.PostForm("token"))
	password := c.PostForm("password")

	if err := database.CheckAdminResetToken(token); err != nil {
		status, code := rejectResetToken(c, err)
		c.JSON(status, gin.H{"error": code})
		return
	}
	if password == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "password_required"})
		return
	}

	// Hash before consuming the token so a rejected password does not burn it.
	hashedPassword, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if errors.Is(err, bcrypt.ErrPasswordTooLong) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "password_too_long"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed_to_hash_password"})
		return
	}

	adminUser, err := database.CompleteAdminReset(token, string(hashedPassword))
	if errors.Is(err, database.ErrAdminResetInvalid) || errors.Is(err, database.ErrAdminResetExpired) {
		status, code := rejectResetToken(c, err)
		c.JSON(status, gin.H{"error": code})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "reset_failed"})
		return
	}

	resetAttempts.Delete(c.ClientIP())
	database.LogAuditFromCtx(c, adminUser, database.AuditActionAdminReset, "", database.AuditStatusOK)
	c.JSON(http.StatusOK, gin.H{"status": "success"})
}
