package api

import (
	"bytes"
	"encoding/json"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"telecloud/config"
	"telecloud/database"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

func initSecurityTestDB(t *testing.T) {
	t.Helper()
	t.Setenv("TELECLOUD_MASTER_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")

	driver, dsn := testDriverEnv()
	if driver == "sqlite" {
		if err := database.InitDB("sqlite", t.TempDir()+"/t.db", ""); err != nil {
			t.Fatal(err)
		}
	} else if err := database.InitDB(driver, "", dsn); err != nil {
		t.Fatalf("InitDB(%s): %v", driver, err)
	}
	t.Cleanup(func() {
		database.RWDB.Close()
		database.RODB.Close()
	})
	if driver != "sqlite" {
		for _, tbl := range []string{"file_parts", "files", "sessions", "child_accounts", "settings"} {
			database.DB.Exec("DELETE FROM " + tbl)
		}
		t.Cleanup(func() {
			for _, tbl := range []string{"file_parts", "files", "sessions", "child_accounts", "settings"} {
				database.DB.Exec("DELETE FROM " + tbl)
			}
		})
	}
}

func TestSetupCheckMiddlewareAbortsNonAdmin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSecurityTestDB(t)

	database.SetSetting("admin_username", "admin")
	database.SetSetting("api_id", "999999")
	database.SetSetting("api_hash", "supersecretapihash")

	r := gin.New()
	r.Use(setupCheckMiddleware())
	r.GET("/setup", func(c *gin.Context) {
		c.String(http.StatusOK, "setupWizard api_id=999999 api_hash=supersecretapihash log_group_id=-100123")
	})

	req := httptest.NewRequest(http.MethodGet, "/setup", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/login" {
		t.Fatalf("Location = %q, want /login", loc)
	}
	body := w.Body.String()
	for _, leak := range []string{"setupWizard", "999999", "supersecretapihash", "-100123"} {
		if strings.Contains(body, leak) {
			t.Fatalf("redirect response leaked %q in body: %s", leak, body)
		}
	}
}

func TestHandleGetIndexDoesNotLeakAdminSecretsToChild(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSecurityTestDB(t)

	database.SetSetting("admin_username", "admin")
	database.SetSetting("upload_api_enabled", "true")
	database.SetSetting("upload_api_key", "ADMIN_SECRET_API_KEY")
	database.SetSetting("bot_tokens", "111:SECRET_BOT_A,222:SECRET_BOT_B")
	database.SetSetting("bot_admin_ids", "42424242")
	database.SetSetting("webdav_enabled", "true")
	database.SetSetting("s3_enabled", "true")

	hash, err := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.DB.Exec(
		`INSERT INTO child_accounts (username, password_hash, webdav_enabled, api_enabled, s3_enabled, force_password_change)
		 VALUES ('alice', ?, TRUE, TRUE, TRUE, FALSE)`, string(hash)); err != nil {
		t.Fatal(err)
	}

	// Seed files: admin active (100), admin trashed (200), alice active (300), alice trashed (400).
	ins := func(name, owner string, size int64, msg, deleted interface{}) {
		if _, err := database.DB.Exec(
			`INSERT INTO files (filename, path, size, is_folder, owner, message_id, deleted_at)
			 VALUES (?, '/', ?, FALSE, ?, ?, ?)`, name, size, owner, msg, deleted); err != nil {
			t.Fatal(err)
		}
	}
	ins("a.bin", "admin", 100, 1, nil)
	ins("a_del.bin", "admin", 200, 2, "2024-01-01 00:00:00")
	ins("c.bin", "alice", 300, 3, nil)
	ins("c_del.bin", "alice", 400, 4, "2024-01-01 00:00:00")

	adminSess, err := database.CreateSession("admin")
	if err != nil {
		t.Fatal(err)
	}
	childSess, err := database.CreateSession("alice")
	if err != nil {
		t.Fatal(err)
	}

	h := &Handler{cfg: &config.Config{Version: "test", LogGroupID: "-100999888"}}
	tmpl := template.Must(template.New("index.html").Parse(
		`{"upload_api_key":"{{.upload_api_key}}","log_group_id":"{{.log_group_id}}","bot_tokens":"{{.bot_tokens}}","bot_statuses":{{.bot_statuses}},"bot_admin_ids":"{{.bot_admin_ids}}","storage_used":{{.storage_used}},"webdav_enabled":{{.webdav_enabled}},"upload_api_enabled":{{.upload_api_enabled}},"s3_enabled":{{.s3_enabled}}}`,
	))
	r := gin.New()
	r.SetHTMLTemplate(tmpl)
	r.GET("/", h.handleGetIndex)

	fetch := func(sess string) map[string]interface{} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.AddCookie(&http.Cookie{Name: "session_token", Value: sess})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
		}
		var out map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal %q: %v", w.Body.String(), err)
		}
		return out
	}

	child := fetch(childSess)
	if child["upload_api_key"] != "" {
		t.Fatalf("child got upload_api_key=%q, want empty", child["upload_api_key"])
	}
	if child["log_group_id"] != "" {
		t.Fatalf("child got log_group_id=%q, want empty", child["log_group_id"])
	}
	if child["bot_admin_ids"] != "" {
		t.Fatalf("child got bot_admin_ids=%q, want empty", child["bot_admin_ids"])
	}
	if child["bot_tokens"] != "configured" {
		t.Fatalf("child got bot_tokens=%q, want sentinel \"configured\"", child["bot_tokens"])
	}
	if statuses, ok := child["bot_statuses"].(map[string]interface{}); !ok || len(statuses) != 0 {
		t.Fatalf("child got bot_statuses=%v, want empty object", child["bot_statuses"])
	}
	if child["storage_used"] != float64(300) {
		t.Fatalf("child storage_used=%v, want 300", child["storage_used"])
	}
	if child["webdav_enabled"] != true || child["upload_api_enabled"] != true || child["s3_enabled"] != true {
		t.Fatalf("child bool flags mismatch: %+v", child)
	}

	// Verify sentinel becomes empty when no bot tokens are configured.
	database.SetSetting("bot_tokens", "")
	childNoBot := fetch(childSess)
	if childNoBot["bot_tokens"] != "" {
		t.Fatalf("child got bot_tokens=%q with no bots configured, want empty", childNoBot["bot_tokens"])
	}

	database.SetSetting("bot_tokens", "111:SECRET_BOT_A,222:SECRET_BOT_B")
	admin := fetch(adminSess)
	if admin["upload_api_key"] != "ADMIN_SECRET_API_KEY" {
		t.Fatalf("admin upload_api_key=%q", admin["upload_api_key"])
	}
	if admin["log_group_id"] != "-100999888" {
		t.Fatalf("admin log_group_id=%q", admin["log_group_id"])
	}
	if admin["bot_tokens"] != "111:SECRET_BOT_A,222:SECRET_BOT_B" {
		t.Fatalf("admin bot_tokens=%q", admin["bot_tokens"])
	}
	if admin["storage_used"] != float64(100) {
		t.Fatalf("admin storage_used=%v, want 100 (excluding child & trashed)", admin["storage_used"])
	}
}

func TestHandleGetFilesStorageUsedOwnerAndTrashScoped(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSecurityTestDB(t)

	ins := func(name, p, owner string, size int64, msg, deleted interface{}) {
		if _, err := database.DB.Exec(
			`INSERT INTO files (filename, path, size, is_folder, owner, message_id, deleted_at)
			 VALUES (?, ?, ?, FALSE, ?, ?, ?)`, name, p, size, owner, msg, deleted); err != nil {
			t.Fatal(err)
		}
	}
	ins("a.bin", "/", "admin", 111, 1, nil)
	ins("a_del.bin", "/", "admin", 222, 2, "2024-01-01 00:00:00")
	ins("c.bin", "/alice", "alice", 333, 3, nil)
	ins("c_del.bin", "/alice", "alice", 444, 4, "2024-01-01 00:00:00")
	ins("c_pending.bin", "/alice", "alice", 555, nil, nil)

	h := &Handler{}
	queryUsed := func(user string, isAdmin bool) int64 {
		r := gin.New()
		r.GET("/api/files", func(c *gin.Context) {
			c.Set("username", user)
			c.Set("is_admin", isAdmin)
		}, h.handleGetFiles)
		req := httptest.NewRequest(http.MethodGet, "/api/files?path=/", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var out struct {
			StorageUsed int64 `json:"storage_used"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.StorageUsed
	}

	if got := queryUsed("admin", true); got != 111 {
		t.Fatalf("admin storage_used=%d, want 111", got)
	}
	if got := queryUsed("alice", false); got != 333 {
		t.Fatalf("alice storage_used=%d, want 333", got)
	}
}

func TestHandlePublicShareAPIFiltersInvisibleRows(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSecurityTestDB(t)

	database.SetSetting("upload_api_enabled", "true")
	database.SetSetting("upload_api_key", "test-api-key")
	database.SetSetting("admin_username", "admin")

	ins := func(name string, msg, deleted interface{}) {
		if _, err := database.DB.Exec(
			`INSERT INTO files (filename, path, size, is_folder, owner, message_id, deleted_at)
			 VALUES (?, '/', 10, FALSE, 'admin', ?, ?)`, name, msg, deleted); err != nil {
			t.Fatal(err)
		}
	}
	ins("active.bin", 10, nil)
	ins("trashed.bin", 11, "2024-01-01 00:00:00")
	ins("placeholder.bin", nil, nil)

	h := &Handler{}
	r := gin.New()
	r.POST("/api/upload-api/share", h.handlePublicShareAPI)

	call := func(p string) int {
		body, _ := json.Marshal(map[string]string{"path": p})
		req := httptest.NewRequest(http.MethodPost, "/api/upload-api/share", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-api-key")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}

	if code := call("/trashed.bin"); code != http.StatusNotFound {
		t.Fatalf("trashed.bin status=%d, want 404", code)
	}
	if code := call("/placeholder.bin"); code != http.StatusNotFound {
		t.Fatalf("placeholder.bin status=%d, want 404", code)
	}
	if code := call("/active.bin"); code != http.StatusOK {
		t.Fatalf("active.bin status=%d, want 200", code)
	}
}

func TestChildAccountBooleanTogglesAndLogin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSecurityTestDB(t)

	database.SetSetting("admin_username", "admin")
	database.SetSetting("webdav_enabled", "true")
	database.SetSetting("upload_api_enabled", "true")
	database.SetSetting("s3_enabled", "true")

	hash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.DB.Exec(
		`INSERT INTO child_accounts (username, password_hash, webdav_enabled, api_enabled, s3_enabled, force_password_change)
		 VALUES ('bob', ?, TRUE, TRUE, TRUE, TRUE)`, string(hash)); err != nil {
		t.Fatal(err)
	}

	h := &Handler{}
	r := gin.New()
	r.POST("/login", h.handlePostLogin)
	auth := r.Group("/api", func(c *gin.Context) {
		c.Set("username", "bob")
		c.Set("is_admin", false)
	})
	auth.POST("/settings/child/s3", h.handlePostChildS3)
	auth.POST("/settings/child/webdav", h.handlePostChildWebDAV)
	auth.POST("/settings/child/api", h.handlePostChildAPI)

	// Login must detect force_password_change=true cleanly via bool scan.
	form := url.Values{"username": {"bob"}, "password": {"secret"}}
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "force_password_change") {
		t.Fatalf("login body=%q code=%d, want force_password_change", w.Body.String(), w.Code)
	}

	// Toggle all three child flags off and verify persisted bool values.
	for _, ep := range []string{"/api/settings/child/s3", "/api/settings/child/webdav", "/api/settings/child/api"} {
		f := url.Values{"enabled": {"false"}}
		rq := httptest.NewRequest(http.MethodPost, ep, strings.NewReader(f.Encode()))
		rq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rw := httptest.NewRecorder()
		r.ServeHTTP(rw, rq)
		if rw.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", ep, rw.Code, rw.Body.String())
		}
	}

	var flags struct {
		S3     bool `db:"s3_enabled"`
		WebDAV bool `db:"webdav_enabled"`
		API    bool `db:"api_enabled"`
	}
	if err := database.RODB.Get(&flags, "SELECT s3_enabled, webdav_enabled, api_enabled FROM child_accounts WHERE username = 'bob'"); err != nil {
		t.Fatal(err)
	}
	if flags.S3 || flags.WebDAV || flags.API {
		t.Fatalf("expected all flags false after toggle, got %+v", flags)
	}
}

func TestSecurityHeadersMiddlewareCSPAndCompanionHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(securityHeadersMiddleware())
	r.GET("/test", func(c *gin.Context) { c.String(http.StatusOK, "ok") })

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	checks := map[string]string{
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "strict-origin-when-cross-origin",
		"Permissions-Policy":     "camera=(), microphone=(), geolocation=()",
		"X-Frame-Options":        "SAMEORIGIN",
	}
	for h, want := range checks {
		if got := w.Header().Get(h); got != want {
			t.Fatalf("header %s = %q, want %q", h, got, want)
		}
	}
	csp := w.Header().Get("Content-Security-Policy")
	for _, dir := range []string{"object-src 'none'", "base-uri 'self'", "frame-ancestors 'self'"} {
		if !strings.Contains(csp, dir) {
			t.Fatalf("CSP %q missing %q", csp, dir)
		}
	}
}

func TestTemplatesPreventAttributeAndScriptBreakout(t *testing.T) {
	gin.SetMode(gin.TestMode)
	hostile := `a');alert(1);//</script><img src=x>`

	tmpl, err := template.ParseGlob("../web/templates/*.html")
	if err != nil {
		t.Fatalf("ParseGlob templates: %v", err)
	}

	render := func(name string, data gin.H) string {
		var buf bytes.Buffer
		if err := tmpl.ExecuteTemplate(&buf, name, data); err != nil {
			t.Fatalf("ExecuteTemplate(%s): %v", name, err)
		}
		return buf.String()
	}

	indexHTML := render("index.html", gin.H{
		"version": "test",
		"bootstrap": gin.H{
			"is_logged_in":           true,
			"is_admin":               true,
			"storage_used":           123,
			"webdav_enabled":         false,
			"webdav_user":            hostile,
			"upload_api_enabled":     false,
			"upload_api_key":         "",
			"global_webdav_enabled":  true,
			"global_api_enabled":     true,
			"webauthn_rpid":          "localhost",
			"webauthn_rporigin":      "http://localhost",
			"theme":                  "system",
			"s3_enabled":             false,
			"s3_access_key":          "",
			"s3_secret_key":          "",
			"global_s3_enabled":      true,
			"force_change":           false,
			"log_group_id":           "",
			"bot_tokens":             "",
			"bot_statuses":           "{}",
			"telegram_user_id":       "",
			"bot_pool_upload_folder": hostile,
		},
	})
	if strings.Contains(indexHTML, "<no value>") {
		t.Fatalf("index.html contains <no value>")
	}
	if strings.Contains(indexHTML, "user-scalable=no") {
		t.Fatalf("index.html still contains user-scalable=no")
	}
	if strings.Contains(indexHTML, `x-html="modal.message"`) {
		t.Fatalf("index.html still uses x-html for modal.message")
	}
	if strings.Contains(indexHTML, hostile) {
		t.Fatalf("index.html contains unescaped hostile payload")
	}

	shareLoginHTML := render("share_login.html", gin.H{
		"version":  "test",
		"token":    "tok-123",
		"filename": hostile,
	})
	if strings.Contains(shareLoginHTML, "user-scalable=no") {
		t.Fatalf("share_login.html still contains user-scalable=no")
	}
	if strings.Contains(shareLoginHTML, hostile) {
		t.Fatalf("share_login.html contains unescaped hostile payload")
	}

	setupHTML := render("setup.html", gin.H{
		"version":         "test",
		"api_id":          "12345",
		"api_hash":        hostile,
		"has_default_api": false,
		"log_group_id":    hostile,
		"admin_exists":    false,
	})
	if strings.Contains(setupHTML, "user-scalable=no") {
		t.Fatalf("setup.html still contains user-scalable=no")
	}
	if strings.Contains(setupHTML, hostile) {
		t.Fatalf("setup.html contains unescaped hostile payload")
	}

	for _, name := range []string{"login.html", "reset-admin.html"} {
		out := render(name, gin.H{"version": "test"})
		if strings.Contains(out, `cloudApp(false, 'system'`) {
			t.Fatalf("%s still passes 'system' as isAdmin", name)
		}
		if strings.Contains(out, "user-scalable=no") {
			t.Fatalf("%s still contains user-scalable=no", name)
		}
		if strings.Contains(out, `x-html="modal.message"`) {
			t.Fatalf("%s still uses x-html for modal.message", name)
		}
	}
}

func TestServeThumbnailFileCachingHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tmpFile := filepath.Join(t.TempDir(), "abc123.jpg")
	if err := os.WriteFile(tmpFile, []byte("fake-jpeg"), 0644); err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.GET("/thumb", func(c *gin.Context) {
		serveThumbnailFile(c, tmpFile)
	})

	req := httptest.NewRequest(http.MethodGet, "/thumb", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status=%d, want 200", w.Code)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "private, max-age=86400" {
		t.Fatalf("Cache-Control=%q, want private, max-age=86400", cc)
	}
	etag := w.Header().Get("ETag")
	if etag != `"thumb-abc123.jpg"` {
		t.Fatalf("ETag=%q, want \"thumb-abc123.jpg\"", etag)
	}

	// Conditional request must yield 304 Not Modified
	req304 := httptest.NewRequest(http.MethodGet, "/thumb", nil)
	req304.Header.Set("If-None-Match", etag)
	w304 := httptest.NewRecorder()
	r.ServeHTTP(w304, req304)
	if w304.Code != http.StatusNotModified {
		t.Fatalf("conditional status=%d, want 304", w304.Code)
	}
}

func TestHandleSearchFilesIsolationAndVisibility(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSecurityTestDB(t)

	database.SetSetting("admin_username", "admin")
	if _, err := database.DB.Exec(
		`INSERT INTO child_accounts (username, password_hash, webdav_enabled, api_enabled, s3_enabled, force_password_change)
		 VALUES ('alice', 'hash', TRUE, TRUE, TRUE, FALSE)`); err != nil {
		t.Fatal(err)
	}

	ins := func(name, p, owner string, isFolder bool, msg, deleted interface{}) {
		if _, err := database.DB.Exec(
			`INSERT INTO files (filename, path, size, is_folder, owner, message_id, deleted_at)
			 VALUES (?, ?, 10, ?, ?, ?, ?)`, name, p, isFolder, owner, msg, deleted); err != nil {
			t.Fatal(err)
		}
	}
	ins("report_admin.pdf", "/docs", "admin", false, 1, nil)
	ins("report_admin_trash.pdf", "/docs", "admin", false, 2, "2024-01-01 00:00:00")
	ins("report_admin_pending.pdf", "/docs", "admin", false, nil, nil)
	ins("report_alice.pdf", "/alice/work", "alice", false, 3, nil)
	ins("report_alice_trash.pdf", "/alice/work", "alice", false, 4, "2024-01-01 00:00:00")
	ins("report_alice_pending.pdf", "/alice/work", "alice", false, nil, nil)

	h := &Handler{}
	searchAs := func(user string, isAdmin bool, q string) []database.File {
		r := gin.New()
		r.GET("/api/files/search", func(c *gin.Context) {
			c.Set("username", user)
			c.Set("is_admin", isAdmin)
		}, h.handleSearchFiles)
		req := httptest.NewRequest(http.MethodGet, "/api/files/search?q="+url.QueryEscape(q), nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
		}
		var out struct {
			Files []database.File `json:"files"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.Files
	}

	adminResults := searchAs("admin", true, "REPORT")
	if len(adminResults) != 1 || adminResults[0].Filename != "report_admin.pdf" {
		t.Fatalf("admin search returned %+v, want only report_admin.pdf", adminResults)
	}

	aliceResults := searchAs("alice", false, "report")
	if len(aliceResults) != 1 || aliceResults[0].Filename != "report_alice.pdf" || aliceResults[0].Path != "/work" {
		t.Fatalf("alice search returned %+v, want report_alice.pdf at /work", aliceResults)
	}
}

func TestViewerPartialsEmbeddableAndRender(t *testing.T) {
	entries, err := os.ReadDir("../web/templates")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") {
			t.Fatalf("template %q starts with '_' or '.' and will be skipped by //go:embed", name)
		}
	}

	tmpl, err := template.ParseFS(os.DirFS("../web"), "templates/*")
	if err != nil {
		t.Fatalf("ParseFS templates/*: %v", err)
	}

	cases := []struct {
		name string
		data gin.H
		want []string
	}{
		{
			name: "index.html",
			data: gin.H{"version": "test", "bootstrap": gin.H{"is_logged_in": true, "is_admin": true}},
			want: []string{"pdfViewer.show", "epubViewer.show", "comicViewer.show", "mediaPlayerModal.show", "imageViewer.show"},
		},
		{
			name: "share_folder.html",
			data: gin.H{"version": "test", "token": "t", "filename": "f", "share_views": 1, "share_downloads": 2},
			want: []string{"pdfViewer.show", "epubViewer.show", "comicViewer.show", "mediaPlayerModal.show", "imageViewer.show"},
		},
		{
			name: "share.html",
			data: gin.H{"version": "test", "token": "t", "id": 1, "size": 10, "has_thumb": false, "filename": "f", "formatted_size": "10 B", "created_at": "2026-01-01", "share_views": 1, "share_downloads": 2},
			want: []string{"pdfViewer.show", "epubViewer.show", "comicViewer.show"},
		},
	}

	for _, tc := range cases {
		var buf bytes.Buffer
		if err := tmpl.ExecuteTemplate(&buf, tc.name, tc.data); err != nil {
			t.Fatalf("ExecuteTemplate(%s): %v", tc.name, err)
		}
		out := buf.String()
		for _, w := range tc.want {
			if !strings.Contains(out, w) {
				t.Fatalf("%s missing expanded viewer marker %q", tc.name, w)
			}
		}
	}
}
