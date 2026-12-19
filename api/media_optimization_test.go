package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestGzipMiddlewareSkipsThumbnails(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(gzipMiddleware())
	r.GET("/api/files/:id/thumb", func(c *gin.Context) {
		c.Data(http.StatusOK, "image/jpeg", []byte("fake-jpeg-bytes"))
	})
	r.GET("/s/:token/thumb", func(c *gin.Context) {
		c.Data(http.StatusOK, "image/jpeg", []byte("fake-jpeg-bytes"))
	})
	r.GET("/api/proxy/image", func(c *gin.Context) {
		c.Data(http.StatusOK, "image/webp", []byte("fake-webp-bytes"))
	})
	r.GET("/api/files", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"files": []string{"a.txt"}})
	})

	for _, path := range []string{"/api/files/1/thumb", "/s/tok/thumb", "/api/proxy/image"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Encoding"); got == "gzip" {
			t.Fatalf("%s unexpectedly gzip-encoded", path)
		}
	}

	// Non-media JSON route should still be gzip-compressed.
	req := httptest.NewRequest(http.MethodGet, "/api/files", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("/api/files Content-Encoding = %q, want gzip", got)
	}
}
