package tgclient

import (
	"archive/zip"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"telecloud/config"
	"telecloud/database"

	_ "modernc.org/sqlite"
)

func buildTestBackupDB(t *testing.T, dir string) []byte {
	t.Helper()
	dbPath := filepath.Join(dir, "backup.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE settings ("key" TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func writeTestZip(t *testing.T, zipPath string, entries map[string][]byte) {
	t.Helper()
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	zw := zip.NewWriter(f)
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPerformRestoreWindowsBackslashEntries(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "active.db")
	if err := database.InitDB("sqlite", dbPath, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })

	cfg := &config.Config{
		DatabasePath: dbPath,
		TempDir:      filepath.Join(root, "tmp"),
		ThumbsDir:    filepath.Join(root, "thumbs"),
	}
	if err := os.MkdirAll(cfg.ThumbsDir, 0755); err != nil {
		t.Fatal(err)
	}

	zipPath := filepath.Join(root, "win-backup.zip")
	writeTestZip(t, zipPath, map[string][]byte{
		`backup\database.db`:    buildTestBackupDB(t, root),
		`thumbnails\sub\a.jpg`:  []byte("thumb-data"),
	})

	if err := PerformRestore(cfg, zipPath); err != nil {
		t.Fatalf("PerformRestore failed: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(cfg.ThumbsDir, "sub", "a.jpg"))
	if err != nil {
		t.Fatalf("expected restored thumbnail: %v", err)
	}
	if string(got) != "thumb-data" {
		t.Fatalf("thumbnail content = %q, want %q", string(got), "thumb-data")
	}
}

func TestPerformRestoreRejectsThumbnailTraversal(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "active.db")
	if err := database.InitDB("sqlite", dbPath, ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.CloseDB() })

	cfg := &config.Config{
		DatabasePath: dbPath,
		TempDir:      filepath.Join(root, "tmp"),
		ThumbsDir:    filepath.Join(root, "thumbs"),
	}
	if err := os.MkdirAll(cfg.ThumbsDir, 0755); err != nil {
		t.Fatal(err)
	}

	backupDB := buildTestBackupDB(t, root)
	for _, badName := range []string{
		"thumbnails/../../evil.jpg",
		`thumbnails\..\..\evil.jpg`,
		"thumbnails//etc/evil.jpg",
	} {
		t.Run(badName, func(t *testing.T) {
			zipPath := filepath.Join(t.TempDir(), "bad.zip")
			writeTestZip(t, zipPath, map[string][]byte{
				"database.db": backupDB,
				badName:       []byte("malicious"),
			})

			err := PerformRestore(cfg, zipPath)
			if err == nil {
				t.Fatalf("expected error for traversal entry %q, got nil", badName)
			}
			if !strings.Contains(err.Error(), "invalid thumbnail path") {
				t.Fatalf("unexpected error for %q: %v", badName, err)
			}
			for _, candidate := range []string{
				filepath.Join(cfg.ThumbsDir, "evil.jpg"),
				filepath.Join(root, "evil.jpg"),
				filepath.Join(filepath.Dir(root), "evil.jpg"),
			} {
				if _, statErr := os.Stat(candidate); !os.IsNotExist(statErr) {
					t.Fatalf("traversal entry created file at %s", candidate)
				}
			}
		})
	}
}
