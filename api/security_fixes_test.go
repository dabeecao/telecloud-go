package api

import (
	"bytes"
	"encoding/json"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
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
