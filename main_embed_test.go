package main

import (
	"bytes"
	"html/template"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"telecloud/api"
	"telecloud/config"
	"telecloud/database"

	"github.com/gin-gonic/gin"
)

func TestEmbeddedTemplatesIncludeViewerPartials(t *testing.T) {
	sub, err := fs.Sub(contentFS, "web")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"templates/viewer_lightbox.html",
		"templates/viewer_media.html",
		"templates/viewer_comic.html",
		"templates/viewer_epub.html",
		"templates/viewer_pdf.html",
		"templates/modal_privacy.html",
	} {
		if _, err := fs.Stat(sub, want); err != nil {
			t.Fatalf("embedded contentFS missing %s: %v", want, err)
		}
	}

	tmpl, err := template.ParseFS(sub, "templates/*")
	if err != nil {
		t.Fatalf("ParseFS embedded templates/*: %v", err)
	}

	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "index.html", gin.H{
		"version":   "test",
		"bootstrap": gin.H{"is_logged_in": true, "is_admin": true},
	}); err != nil {
		t.Fatalf("ExecuteTemplate(index.html) from embedded FS failed: %v", err)
	}
	if !strings.Contains(buf.String(), "pdfViewer.show") {
		t.Fatal("rendered index.html from embedded FS missing viewer_pdf")
	}
}

func TestAssetVersioningAndCacheControl(t *testing.T) {
	t.Setenv("TELECLOUD_MASTER_KEY", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if err := database.InitDB("sqlite", t.TempDir()+"/t.db", ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		database.RWDB.Close()
		database.RODB.Close()
	})
	gin.SetMode(gin.TestMode)

	sub, err := fs.Sub(contentFS, "web")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Version: "v3.9.2", TempDir: t.TempDir()}
	h := api.NewHandler(cfg, sub, nil, nil)
	av := h.AssetVersion()
	if !strings.HasPrefix(av, "v3.9.2-") || len(av) <= len("v3.9.2-") {
		t.Fatalf("AssetVersion() = %q, want v3.9.2-<hash>", av)
	}

	r := api.SetupRouter(cfg, sub, nil, nil)

	reqCSS := httptest.NewRequest(http.MethodGet, "/static/css/tailwind.css?v="+av, nil)
	wCSS := httptest.NewRecorder()
	r.ServeHTTP(wCSS, reqCSS)
	ccCSS := wCSS.Header().Get("Cache-Control")
	if !strings.Contains(ccCSS, "must-revalidate") || strings.Contains(ccCSS, "immutable") {
		t.Fatalf("tailwind.css Cache-Control = %q, want must-revalidate (not immutable)", ccCSS)
	}

	chunks, _ := fs.Glob(sub, "static/js/chunk-*.min.js")
	if len(chunks) == 0 {
		t.Fatal("expected at least one hashed chunk-*.min.js in embedded FS")
	}
	reqChunk := httptest.NewRequest(http.MethodGet, "/"+chunks[0], nil)
	wChunk := httptest.NewRecorder()
	r.ServeHTTP(wChunk, reqChunk)
	if cc := wChunk.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("%s Cache-Control = %q, want immutable", chunks[0], cc)
	}
}
