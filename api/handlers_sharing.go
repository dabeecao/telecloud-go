package api

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"telecloud/database"
	"telecloud/tgclient"
	"telecloud/utils"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

const shareSessionTTL = 24 * time.Hour

// checkShareAuth returns true if either the share has no password or the
// request carries a still-valid share_sessions row referenced by the cookie.
// The bcrypt hash itself is never sent to the client.
func (h *Handler) checkShareAuth(c *gin.Context, item database.File) bool {
	if item.SharePassword == nil || *item.SharePassword == "" {
		return true
	}
	token := c.Param("token")
	authCookie, err := c.Cookie("share_auth_" + token)
	if err != nil || authCookie == "" {
		return false
	}
	var expiresAt time.Time
	err = database.RODB.Get(&expiresAt,
		"SELECT expires_at FROM share_sessions WHERE token = ? AND share_token = ?",
		authCookie, token)
	if err != nil {
		return false
	}
	if time.Now().After(expiresAt) {
		database.DB.Exec("DELETE FROM share_sessions WHERE token = ?", authCookie)
		return false
	}
	return true
}

func (h *Handler) handleVerifySharePassword(c *gin.Context) {
	token := c.Param("token")
	password := c.PostForm("password")

	var item database.File
	if err := database.RODB.Get(&item, "SELECT share_password FROM files WHERE share_token = ? AND deleted_at IS NULL", token); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
		return
	}

	if item.SharePassword == nil || *item.SharePassword == "" {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(*item.SharePassword), []byte(password)); err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "incorrect_password"})
		return
	}

	// Mint a single-purpose, opaque session token. The bcrypt hash never
	// leaves the server, so an attacker who somehow obtains the password
	// hash from the DB still cannot forge a cookie.
	sessionToken := utils.GenerateRandomString(32)
	if sessionToken == "" {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "token_generation_failed"})
		return
	}
	expiresAt := time.Now().Add(shareSessionTTL)
	if _, err := database.DB.Exec(
		"INSERT INTO share_sessions (token, share_token, expires_at) VALUES (?, ?, ?)",
		sessionToken, token, expiresAt,
	); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "session_create_failed"})
		return
	}
	c.SetCookie("share_auth_"+token, sessionToken, int(shareSessionTTL.Seconds()), "/", "", isSecure(), true)
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

func (h *Handler) handleGetSharedFile(c *gin.Context) {
	token := c.Param("token")
	var item database.File
	if err := database.RODB.Get(&item, "SELECT id, filename, size, created_at, thumb_path, is_folder, path, share_password, share_views, share_downloads FROM files WHERE share_token = ? AND deleted_at IS NULL AND (is_folder = TRUE OR message_id IS NOT NULL)", token); err != nil {
		c.HTML(http.StatusNotFound, "error.html", gin.H{
			"error_message": "File not found or link has been revoked.",
			"version":       h.cfg.Version,
			"asset_v":       h.AssetVersion(),
		})
		return
	}

	if !h.checkShareAuth(c, item) {
		c.HTML(http.StatusOK, "share_login.html", gin.H{
			"filename": item.Filename,
			"token":    token,
			"version":  h.cfg.Version,
			"asset_v":  h.AssetVersion(),
		})
		return
	}

	// Increment views count
	database.DB.Exec("UPDATE files SET share_views = share_views + 1 WHERE id = ?", item.ID)
	item.ShareViews++ // Update in-memory struct for template rendering

	if item.IsFolder {
		c.HTML(http.StatusOK, "share_folder.html", gin.H{
			"filename":        item.Filename,
			"created_at":      item.CreatedAt.Format("2006-01-02 15:04:05"),
			"token":           token,
			"version":         h.cfg.Version,
			"asset_v":         h.AssetVersion(),
			"share_views":     item.ShareViews,
			"share_downloads": item.ShareDownloads,
		})
		return
	}

	hasThumb := false
	if item.ThumbPath != nil {
		if _, err := os.Stat(*item.ThumbPath); err == nil {
			hasThumb = true
		}
	}

	c.HTML(http.StatusOK, "share.html", gin.H{
		"id":              item.ID,
		"filename":        item.Filename,
		"size":            item.Size,
		"formatted_size":  formatBytes(item.Size),
		"created_at":      item.CreatedAt.Format("2006-01-02 15:04:05"),
		"token":           token,
		"has_thumb":       hasThumb,
		"version":         h.cfg.Version,
		"asset_v":         h.AssetVersion(),
		"share_views":     item.ShareViews,
		"share_downloads": item.ShareDownloads,
	})
}

func (h *Handler) handleGetSharedFolderFiles(c *gin.Context) {
	token := c.Param("token")
	var item database.File
	if err := database.RODB.Get(&item, "SELECT filename, path, is_folder, share_password FROM files WHERE share_token = ? AND deleted_at IS NULL", token); err != nil || !item.IsFolder {
		c.JSON(http.StatusNotFound, gin.H{"error": "Folder not found"})
		return
	}

	if !h.checkShareAuth(c, item) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "password_required"})
		return
	}

	reqPath := c.Query("path")
	if reqPath == "" {
		reqPath = "/"
	}

	basePrefix := item.Path + "/" + item.Filename
	if item.Path == "/" {
		basePrefix = "/" + item.Filename
	}

	targetPath := basePrefix
	if reqPath != "/" {
		if !strings.HasPrefix(reqPath, "/") {
			reqPath = "/" + reqPath
		}
		targetPath = basePrefix + reqPath
	}

	var files []database.File
	err := database.RODB.Select(&files, "SELECT id, filename, path, size, created_at, is_folder, mime_type, thumb_path FROM files WHERE path = ? AND deleted_at IS NULL AND (is_folder = TRUE OR message_id IS NOT NULL) ORDER BY is_folder DESC, id DESC", targetPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	var totalSize int64
	database.RODB.Get(&totalSize, "SELECT COALESCE(SUM(size), 0) FROM files WHERE (path = ? OR path LIKE ?) AND is_folder = FALSE AND message_id IS NOT NULL AND deleted_at IS NULL", targetPath, targetPath+"/%")

	for i := range files {
		if files[i].ThumbPath != nil {
			if _, err := os.Stat(*files[i].ThumbPath); err == nil {
				files[i].HasThumb = true
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"files": files, "total_size": totalSize})
}

func (h *Handler) handleStreamSharedFile(c *gin.Context) {
	token := c.Param("token")
	var item database.File
	if err := database.RODB.Get(&item, "SELECT * FROM files WHERE share_token = ? AND deleted_at IS NULL", token); err != nil || item.IsFolder {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}

	if !h.checkShareAuth(c, item) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}

	if err := tgclient.ServeTelegramFile(c.Request, c.Writer, item, h.cfg); err != nil {
		serveTelegramStreamError(c, fmt.Sprintf("SharedStream %s", token), err)
	}

}

func (h *Handler) handleDownloadSharedFile(c *gin.Context) {
	token := c.Param("token")
	var item database.File
	if err := database.RODB.Get(&item, "SELECT * FROM files WHERE share_token = ? AND deleted_at IS NULL", token); err != nil {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}

	if !h.checkShareAuth(c, item) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}

	// Only increment download count for initial download request (no Range or Range starting at 0)
	rangeHeader := strings.ToLower(strings.TrimSpace(c.Request.Header.Get("Range")))
	if rangeHeader == "" || strings.HasPrefix(rangeHeader, "bytes=0-") {
		database.DB.Exec("UPDATE files SET share_downloads = share_downloads + 1 WHERE id = ?", item.ID)
	}

	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, item.Filename))
	if item.MimeType != nil && *item.MimeType != "" && *item.MimeType != "application/octet-stream" {
		c.Header("Content-Type", *item.MimeType)
	}
	c.SetCookie("dl_started", "1", 15, "/", "", false, false)

	if err := tgclient.ServeTelegramFile(c.Request, c.Writer, item, h.cfg); err != nil {
		serveTelegramStreamError(c, fmt.Sprintf("SharedDownload %s", token), err)
	}
}

func (h *Handler) handleGetSharedThumb(c *gin.Context) {
	token := c.Param("token")
	var item database.File
	if err := database.RODB.Get(&item, "SELECT thumb_path, share_password FROM files WHERE share_token = ? AND deleted_at IS NULL", token); err != nil || item.ThumbPath == nil {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}

	if !h.checkShareAuth(c, item) {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	serveThumbnailFile(c, *item.ThumbPath)
}

// resolveSharedFileInFolder resolves a file by ID under a shared token.
// It supports both shared folders and single file shares requesting via the /file/:id path prefix.
func (h *Handler) resolveSharedFileInFolder(c *gin.Context, token string, id int) (database.File, error) {
	var shareItem database.File
	if err := database.RODB.Get(&shareItem, "SELECT * FROM files WHERE share_token = ? AND deleted_at IS NULL", token); err != nil {
		return shareItem, fmt.Errorf("not_found")
	}

	if !shareItem.IsFolder {
		// Single shared file case: verify ID match to prevent unauthorized indexing
		if id != shareItem.ID {
			return shareItem, fmt.Errorf("forbidden")
		}
		if !h.checkShareAuth(c, shareItem) {
			return shareItem, fmt.Errorf("unauthorized")
		}
		return shareItem, nil
	}

	// Folder share case
	if !h.checkShareAuth(c, shareItem) {
		return shareItem, fmt.Errorf("unauthorized")
	}

	basePrefix := shareItem.Path + "/" + shareItem.Filename
	if shareItem.Path == "/" {
		basePrefix = "/" + shareItem.Filename
	}

	var item database.File
	if err := database.RODB.Get(&item, "SELECT * FROM files WHERE id = ? AND deleted_at IS NULL", id); err != nil {
		return item, fmt.Errorf("not_found")
	}

	if item.Path != basePrefix && !strings.HasPrefix(item.Path, basePrefix+"/") {
		return item, fmt.Errorf("forbidden")
	}

	return item, nil
}

func (h *Handler) handleStreamSharedFileInFolder(c *gin.Context) {
	token := c.Param("token")
	id, _ := strconv.Atoi(c.Param("id"))

	item, err := h.resolveSharedFileInFolder(c, token, id)
	if err != nil {
		switch err.Error() {
		case "unauthorized", "forbidden":
			c.AbortWithStatus(http.StatusForbidden)
		default:
			c.AbortWithStatus(http.StatusNotFound)
		}
		return
	}

	if err := tgclient.ServeTelegramFile(c.Request, c.Writer, item, h.cfg); err != nil {
		serveTelegramStreamError(c, fmt.Sprintf("SharedFolderStream %s/%d", token, id), err)
	}
}

func (h *Handler) handleDownloadSharedFileInFolder(c *gin.Context) {
	token := c.Param("token")
	id, _ := strconv.Atoi(c.Param("id"))

	item, err := h.resolveSharedFileInFolder(c, token, id)
	if err != nil {
		switch err.Error() {
		case "unauthorized", "forbidden":
			c.AbortWithStatus(http.StatusForbidden)
		default:
			c.AbortWithStatus(http.StatusNotFound)
		}
		return
	}

	// Only increment download count for initial download request (no Range or Range starting at 0)
	rangeHeader := strings.ToLower(strings.TrimSpace(c.Request.Header.Get("Range")))
	if rangeHeader == "" || strings.HasPrefix(rangeHeader, "bytes=0-") {
		database.DB.Exec("UPDATE files SET share_downloads = share_downloads + 1 WHERE share_token = ? AND deleted_at IS NULL", token)
	}

	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, item.Filename))
	if item.MimeType != nil && *item.MimeType != "" && *item.MimeType != "application/octet-stream" {
		c.Header("Content-Type", *item.MimeType)
	}
	c.SetCookie("dl_started", "1", 15, "/", "", false, false)

	if err := tgclient.ServeTelegramFile(c.Request, c.Writer, item, h.cfg); err != nil {
		serveTelegramStreamError(c, fmt.Sprintf("SharedFolderDownload %s/%d", token, id), err)
	}
}

func (h *Handler) handleGetSharedFileThumbInFolder(c *gin.Context) {
	token := c.Param("token")
	id, _ := strconv.Atoi(c.Param("id"))

	item, err := h.resolveSharedFileInFolder(c, token, id)
	if err != nil || item.ThumbPath == nil {
		if err != nil && (err.Error() == "unauthorized" || err.Error() == "forbidden") {
			c.AbortWithStatus(http.StatusForbidden)
		} else {
			c.AbortWithStatus(http.StatusNotFound)
		}
		return
	}

	serveThumbnailFile(c, *item.ThumbPath)
}

func (h *Handler) handleGetDirectDownload(c *gin.Context) {
	directToken := c.Param("token")
	shareToken := utils.VerifyDirectToken(directToken)
	if shareToken == nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "Invalid token"})
		return
	}

	var item database.File
	if err := database.RODB.Get(&item, "SELECT * FROM files WHERE share_token = ? AND deleted_at IS NULL", *shareToken); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Not found"})
		return
	}

	// Direct links cannot present a password prompt, so block access entirely
	// if the share is password-protected.
	if item.SharePassword != nil && *item.SharePassword != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": "password_required"})
		return
	}

	// Only increment download count for initial download request (no Range or Range starting at 0)
	rangeHeader := strings.ToLower(strings.TrimSpace(c.Request.Header.Get("Range")))
	if rangeHeader == "" || strings.HasPrefix(rangeHeader, "bytes=0-") {
		database.DB.Exec("UPDATE files SET share_downloads = share_downloads + 1 WHERE id = ?", item.ID)
	}

	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, item.Filename))
	if item.MimeType != nil && *item.MimeType != "" && *item.MimeType != "application/octet-stream" {
		c.Header("Content-Type", *item.MimeType)
	}

	if err := tgclient.ServeTelegramFile(c.Request, c.Writer, item, h.cfg); err != nil {
		serveTelegramStreamError(c, fmt.Sprintf("DirectDownload %d", item.ID), err)
	}
}

func (h *Handler) handleShareFile(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_id"})
		return
	}
	password := c.PostForm("password")
	var item database.File
	username := c.GetString("username")
	if err := database.RODB.Get(&item, "SELECT path, is_folder FROM files WHERE id = ? AND owner = ?", id, username); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}

	var hashedPass *string
	if password != "" {
		h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err == nil {
			s := string(h)
			hashedPass = &s
		}
	}

	token := uuid.New().String()
	database.DB.Exec("UPDATE files SET share_token = ?, share_password = ?, share_views = 0, share_downloads = 0 WHERE id = ?", token, hashedPass, id)

	resp := gin.H{"share_token": token}
	if !item.IsFolder {
		resp["direct_token"] = utils.GenerateDirectToken(token)
	}
	c.JSON(http.StatusOK, resp)
}

func (h *Handler) handleRevokeShare(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_id"})
		return
	}
	var item database.File
	username := c.GetString("username")
	if err := database.RODB.Get(&item, "SELECT path, share_token FROM files WHERE id = ? AND owner = ?", id, username); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	if item.ShareToken != nil {
		database.DB.Exec("DELETE FROM share_sessions WHERE share_token = ?", *item.ShareToken)
	}
	database.DB.Exec("UPDATE files SET share_token = NULL, share_password = NULL, share_views = 0, share_downloads = 0 WHERE id = ?", id)
	c.JSON(http.StatusOK, gin.H{"status": "revoked"})
}

func (h *Handler) handleGetShares(c *gin.Context) {
	username := c.GetString("username")
	isAdmin := c.GetBool("is_admin")

	var files []database.File
	query := "SELECT * FROM files WHERE owner = ? AND share_token IS NOT NULL AND deleted_at IS NULL ORDER BY is_folder DESC, id DESC"
	err := database.RODB.Select(&files, query, username)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	for i := range files {
		decorateFileForResponse(&files[i], username, isAdmin)
	}

	c.JSON(http.StatusOK, gin.H{
		"files": files,
	})
}
