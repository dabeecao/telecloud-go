package api

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"telecloud/database"
	"telecloud/tgclient"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

type chunkState struct {
	sync.Mutex
	initOnce sync.Once
	initErr  error

	owner       string
	filename    string
	totalSize   int64
	chunkSize   int64
	totalChunks int

	received      map[int]bool
	uploadStarted bool // guards against double-trigger in concurrent chunk finalization
	dbCreated     bool // guards against duplicate DB inserts for upload_tasks
	cancelled     bool

	// Async upload_tasks/upload_chunks writes of one task run in submission
	// order. Unordered fire-and-forget goroutines could run an INSERT after the
	// final DELETE, leaving orphan rows that a later upload of the same file
	// (the task_id is deterministic) would trust as already-received chunks.
	// The worker exits when the queue is empty, so abandoned uploads do not
	// pin a goroutine.
	dbPending []func()
	dbWorker  bool
	dbClosed  bool
	dbDrained chan struct{}
}

// enqueueDBLocked runs op asynchronously, in submission order. Caller holds s.Mutex.
func (s *chunkState) enqueueDBLocked(op func()) {
	if s.dbClosed {
		return
	}
	s.dbPending = append(s.dbPending, op)
	if !s.dbWorker {
		s.dbWorker = true
		go s.runDBQueue()
	}
}

func (s *chunkState) runDBQueue() {
	for {
		s.Lock()
		if len(s.dbPending) == 0 {
			s.dbWorker = false
			if s.dbDrained != nil {
				close(s.dbDrained)
				s.dbDrained = nil
			}
			s.Unlock()
			return
		}
		op := s.dbPending[0]
		s.dbPending[0] = nil
		s.dbPending = s.dbPending[1:]
		s.Unlock()
		op()
	}
}

// closeDBLocked stops accepting writes and returns a channel closed once every
// queued write has run, or nil if none is pending. Caller holds s.Mutex and
// must wait on the channel only after releasing it.
func (s *chunkState) closeDBLocked() <-chan struct{} {
	s.dbClosed = true
	if !s.dbWorker {
		return nil
	}
	if s.dbDrained == nil {
		s.dbDrained = make(chan struct{})
	}
	return s.dbDrained
}

// purgeAfter deletes the task's resume rows once drained (if non-nil) has
// closed, so no queued INSERT can land after the DELETE.
func purgeAfter(drained <-chan struct{}, taskID string) {
	if drained != nil {
		<-drained
	}
	purgeUploadTaskRows(taskID)
}

func purgeUploadTaskRows(taskID string) {
	database.DB.Exec("DELETE FROM upload_chunks WHERE task_id = ?", taskID)
	database.DB.Exec("DELETE FROM upload_tasks WHERE id = ?", taskID)
}

// closedTask remembers a legacy upload that was handed to Telegram or
// cancelled. Without it a retried final chunk (its response lost) or a late
// chunk after cancel silently started a brand-new task with its own temp file
// and resume rows. The marker is dropped when the client starts a new run of
// the same task_id (the web UI always calls /api/upload/check first) or after
// closedTaskTTL.
type closedTask struct {
	owner     string
	cancelled bool
}

const closedTaskTTL = time.Hour

func markTaskClosed(taskID string, ct *closedTask) {
	closedTasks.Store(taskID, ct)
	time.AfterFunc(closedTaskTTL, func() { closedTasks.CompareAndDelete(taskID, ct) })
}

var (
	closedTasks      sync.Map // map[string]*closedTask
	chunkTrackerSync sync.Map // map[string]*chunkState
	loginAttempts    sync.Map
)

type loginAttempt struct {
	count int
	last  time.Time
}

const csrfCookieName = "csrf_token"
const csrfHeaderName = "X-CSRF-Token"

// generateCSRFToken creates a new random CSRF token
func generateCSRFToken() string {
	return uuid.New().String()
}

// isSecure checks if the application is running on HTTPS based on SITE_URL.
func isSecure() bool {
	siteURL := database.GetSetting("site_url")
	return strings.HasPrefix(siteURL, "https://")
}

// setCSRFCookie sets the CSRF cookie on a response.
// HttpOnly=false so JavaScript can read it to include in request headers.
func setCSRFCookie(c *gin.Context) string {
	token, err := c.Cookie(csrfCookieName)
	if err != nil || token == "" {
		token = generateCSRFToken()
	}
	c.SetCookie(csrfCookieName, token, 3600*24*7, "/", "", isSecure(), false)
	return token
}

// csrfMiddleware validates the X-CSRF-Token header against the csrf_token cookie.
// Applies to all state-changing methods: POST, PUT, PATCH, DELETE.
func csrfMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		method := c.Request.Method
		if method == http.MethodGet || method == http.MethodHead || method == http.MethodOptions {
			c.Next()
			return
		}

		// Bypass CSRF for Basic Auth / API requests (since they use Authorization header, not ambient cookie session)
		if c.GetHeader("Authorization") != "" {
			c.Next()
			return
		}

		cookieToken, err := c.Cookie(csrfCookieName)
		if err != nil || cookieToken == "" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "csrf token missing"})
			return
		}

		headerToken := c.GetHeader(csrfHeaderName)
		if headerToken == "" || headerToken != cookieToken {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "csrf token invalid"})
			return
		}

		c.Next()
	}
}

// securityHeadersMiddleware adds standard security headers to prevent common web attacks.
func securityHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Referrer-Policy", "strict-origin-when-cross-origin")
		c.Header("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		// TODO(security): Enforcing script-src without 'unsafe-eval'/'unsafe-inline'
		// requires migrating templates from Alpine.js runtime expressions to @alpinejs/csp
		// and per-request script nonces in a later phase.
		c.Header("Content-Security-Policy", "object-src 'none'; base-uri 'self'; frame-ancestors 'self'")

		path := c.Request.URL.Path
		isEpubResource := strings.Contains(path, "/epub/resource/")
		isComicPage := strings.Contains(path, "/cbz/page")
		if !isEpubResource && !isComicPage {
			c.Header("X-Frame-Options", "SAMEORIGIN")
		}

		c.Header("Cross-Origin-Resource-Policy", "cross-origin")
		c.Header("Cross-Origin-Opener-Policy", "same-origin-allow-popups")
		c.Next()
	}
}

// setupCheckMiddleware checks if the system needs initial configuration.
func setupCheckMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		path := c.Request.URL.Path
		adminUser := database.GetSetting("admin_username")

		// Always accessible
		if strings.HasPrefix(path, "/static") || path == "/api/system/status" {
			c.Next()
			return
		}

		// If setup not finished, redirect all non-setup pages to /setup
		if adminUser == "" {
			if strings.HasPrefix(path, "/setup") || strings.HasPrefix(path, "/api/setup") {
				c.Next()
				return
			}
			c.Redirect(http.StatusFound, "/setup")
			c.Abort()
			return
		}

		// If already setup, /login and /reset-admin are accessible
		if strings.HasPrefix(path, "/login") || strings.HasPrefix(path, "/reset-admin") {
			c.Next()
			return
		}

		isSetupEndpoint := strings.HasPrefix(path, "/api/setup") || strings.HasPrefix(path, "/setup")

		if isSetupEndpoint {
			token, _ := c.Cookie("session_token")
			sessionUsername := database.LookupSessionUser(token)

			// Only admin can access setup once it's configured
			if sessionUsername != adminUser {
				if strings.HasPrefix(path, "/api/") {
					c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "unauthorized"})
				} else {
					c.Redirect(http.StatusFound, "/login")
					c.Abort()
				}
				return
			}

			// Optimization: If admin is logged in and system is already ready,
			// redirect to dashboard instead of showing setup wizard again
			if path == "/setup" && tgclient.IsSystemReady() {
				c.Redirect(http.StatusFound, "/")
				c.Abort()
				return
			}

			c.Next()
			return
		}

		// If admin exists but Telegram system is not ready, handle accordingly
		if !tgclient.IsSystemReady() {
			// Programmatic upload clients must never be handed an HTML page or a
			// redirect (a "200 OK" here would be mistaken for an acknowledged
			// chunk). Answer with an explicit, retryable error instead.
			if strings.HasPrefix(path, "/api/uploads") {
				c.Header("Retry-After", "3")
				c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "telegram_not_ready"})
				return
			}

			// If the system is currently initializing, show a loading message instead of redirecting to setup
			if tgclient.IsRunning() && !tgclient.IsInitializationDone() {
				fmt.Println("[TeleCloud] Telegram client is initializing. Serving 'TeleCloud is starting up' page to:", c.Request.URL.Path)
				c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(`
						<!DOCTYPE html><html><head><meta http-equiv="refresh" content="3"><title>Starting up...</title>
						<style>body{font-family:system-ui,-apple-system,sans-serif;display:flex;align-items:center;justify-content:center;height:100vh;margin:0;background:#f8fafc;color:#334155;text-align:center;} h2{margin-bottom:8px;} p{color:#64748b;}</style>
						</head><body><div><h2>TeleCloud is starting up</h2><p>Please wait a few seconds...</p></div></body></html>
					`))
				c.Abort()
				return
			}

			token, _ := c.Cookie("session_token")
			sessionUsername := database.LookupSessionUser(token)

			if sessionUsername == "" {
				c.Redirect(http.StatusFound, "/login")
				c.Abort()
				return
			}

			if sessionUsername != adminUser {
				c.String(http.StatusForbidden, "System is in maintenance mode. Only admin can access.")
				c.Abort()
				return
			}

			// If admin is logged in, redirect to setup to fix Telegram
			if path != "/setup" {
				c.Redirect(http.StatusFound, "/setup")
				c.Abort()
				return
			}
		}

		c.Next()
	}
}

// authMiddleware handles user authentication and session management.
func authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		var sessionUsername string
		var isAdmin bool
		var forceChange bool

		token, _ := c.Cookie("session_token")
		sessionUsername = database.LookupSessionUser(token)
		if sessionUsername != "" {
			adminUser := database.GetSetting("admin_username")
			isAdmin = sessionUsername == adminUser

			if !isAdmin {
				database.RODB.Get(&forceChange, "SELECT force_password_change FROM child_accounts WHERE username = ?", sessionUsername)
			}
		}

		// Fallback to Basic Auth
		if sessionUsername == "" {
			user, password, hasAuth := c.Request.BasicAuth()
			if hasAuth {
				// Apply the same IP-based rate limiting as the login form
				ip := c.ClientIP()
				val, _ := loginAttempts.Load(ip)
				var att loginAttempt
				if val != nil {
					att = val.(loginAttempt)
					if att.count >= 5 && time.Since(att.last) < 15*time.Minute {
						c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too_many_requests"})
						return
					}
				}

				var authOK bool
				adminUser := database.GetSetting("admin_username")
				adminPassHash := database.GetSetting("admin_password_hash")
				if user == adminUser && bcrypt.CompareHashAndPassword([]byte(adminPassHash), []byte(password)) == nil {
					sessionUsername = user
					isAdmin = true
					authOK = true
				} else {
					var child struct {
						Hash        string `db:"password_hash"`
						ForceChange bool   `db:"force_password_change"`
					}
					err := database.RODB.Get(&child, "SELECT password_hash, force_password_change FROM child_accounts WHERE username = ?", user)
					if err == nil && bcrypt.CompareHashAndPassword([]byte(child.Hash), []byte(password)) == nil {
						sessionUsername = user
						isAdmin = false
						forceChange = child.ForceChange
						authOK = true
					}
				}

				if authOK {
					loginAttempts.Delete(ip)
				} else {
					att.count++
					att.last = time.Now()
					loginAttempts.Store(ip, att)
				}
			}
		}

		if sessionUsername == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}

		// If password change is forced, only allow the password change API
		if forceChange && c.Request.URL.Path != "/api/settings/password" {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "force_password_change", "username": sessionUsername})
			return
		}

		c.Set("username", sessionUsername)
		c.Set("is_admin", isAdmin)
		c.Next()
	}
}

type gzipResponseWriter struct {
	gin.ResponseWriter
	writer io.Writer
}

func (g *gzipResponseWriter) Write(data []byte) (int, error) {
	return g.writer.Write(data)
}

func (g *gzipResponseWriter) WriteString(s string) (int, error) {
	return g.writer.Write([]byte(s))
}

// Hijack implements http.Hijacker to support WebSockets, WebDAV, and proxy protocols
func (g *gzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hijacker, ok := g.ResponseWriter.(http.Hijacker); ok {
		return hijacker.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not implement http.Hijacker")
}

// Flush implements http.Flusher to support SSE, chunked streaming, and keep-alive responses
func (g *gzipResponseWriter) Flush() {
	if flusher, ok := g.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
	if gzw, ok := g.writer.(*gzip.Writer); ok {
		gzw.Flush()
	}
}

func gzipMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		// Only compress when client accepts gzip
		if !strings.Contains(c.GetHeader("Accept-Encoding"), "gzip") {
			c.Next()
			return
		}

		// Avoid compressing when Telegram is starting up
		if !tgclient.IsSystemReady() && tgclient.IsRunning() {
			c.Next()
			return
		}

		// Avoid compressing stream, download, WebDAV, S3, WebSocket, and large comic/epub page binary data
		path := c.Request.URL.Path
		if strings.Contains(path, "/stream") ||
			strings.Contains(path, "/dl") ||
			strings.Contains(path, "/download/") ||
			strings.Contains(path, "/thumb") ||
			strings.Contains(path, "/proxy/image") ||
			strings.Contains(path, "/cbz/page") ||
			strings.Contains(path, "/epub/resource") ||
			strings.HasPrefix(path, "/webdav") ||
			strings.HasPrefix(path, "/s3") ||
			strings.HasPrefix(path, "/api/ws") {
			c.Next()
			return
		}

		gz, err := gzip.NewWriterLevel(c.Writer, gzip.BestSpeed)
		if err != nil {
			c.Next()
			return
		}
		defer gz.Close()

		c.Header("Content-Encoding", "gzip")
		c.Header("Vary", "Accept-Encoding")

		c.Writer = &gzipResponseWriter{c.Writer, gz}
		c.Next()
	}
}
