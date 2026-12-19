package api

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"telecloud/config"
	"telecloud/uploadsession"
)

type Handler struct {
	cfg        *config.Config
	contentFS  fs.FS
	assetHash  string
	startTG    func(cfg *config.Config)
	restartApp func()
	uploads    *uploadsession.Manager
}

func computeAssetHash(contentFS fs.FS) string {
	if contentFS == nil {
		return ""
	}
	h := sha256.New()
	wrote := false
	for _, p := range []string{
		"static/css/tailwind.css",
		"static/css/style.min.css",
		"static/js/script.min.js",
		"static/js/share.min.js",
		"static/js/auth.min.js",
		"static/js/common.min.js",
	} {
		data, err := fs.ReadFile(contentFS, p)
		if err != nil {
			continue
		}
		h.Write([]byte(p))
		h.Write(data)
		wrote = true
	}
	if !wrote {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:8]
}

// AssetVersion returns a cache-busting version string that changes whenever
// compiled frontend assets change, even if cfg.Version stays the same.
func (h *Handler) AssetVersion() string {
	if h.cfg == nil {
		return h.assetHash
	}
	if h.assetHash == "" {
		return h.cfg.Version
	}
	return h.cfg.Version + "-" + h.assetHash
}

func NewHandler(cfg *config.Config, contentFS fs.FS, startTG func(cfg *config.Config), restartApp func()) *Handler {
	h := &Handler{
		cfg:        cfg,
		contentFS:  contentFS,
		assetHash:  computeAssetHash(contentFS),
		startTG:    startTG,
		restartApp: restartApp,
		uploads:    uploadsession.New(cfg, uploadsession.TelegramBridge{Cfg: cfg}),
	}
	h.uploads.OnPublished = h.regenerateThumbAsync
	h.uploads.Resume()
	h.uploads.StartCleanup()
	return h
}
