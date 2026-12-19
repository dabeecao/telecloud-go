package utils

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadOrCreateMasterKeyFile(t *testing.T) {
	t.Run("creates new key and reloads identically", func(t *testing.T) {
		keyPath := filepath.Join(t.TempDir(), "sub", "master.key")
		k1, err := loadOrCreateMasterKeyFile(keyPath)
		if err != nil {
			t.Fatalf("create failed: %v", err)
		}
		if len(k1) != keyByteLen {
			t.Fatalf("got key len %d, want %d", len(k1), keyByteLen)
		}
		raw, err := os.ReadFile(keyPath)
		if err != nil {
			t.Fatalf("read key file: %v", err)
		}
		if got := hex.EncodeToString(k1); string(raw) != got {
			t.Fatalf("saved hex %q != generated hex %q", string(raw), got)
		}

		k2, err := loadOrCreateMasterKeyFile(keyPath)
		if err != nil {
			t.Fatalf("reload failed: %v", err)
		}
		if hex.EncodeToString(k1) != hex.EncodeToString(k2) {
			t.Fatalf("reloaded key differs from created key")
		}
	})

	t.Run("refuses to overwrite invalid existing file", func(t *testing.T) {
		keyPath := filepath.Join(t.TempDir(), "master.key")
		const orig = "corrupted-key-content"
		if err := os.WriteFile(keyPath, []byte(orig), 0600); err != nil {
			t.Fatal(err)
		}

		if _, err := loadOrCreateMasterKeyFile(keyPath); err == nil {
			t.Fatalf("expected error for invalid existing master.key, got nil")
		}

		after, err := os.ReadFile(keyPath)
		if err != nil {
			t.Fatalf("read after error: %v", err)
		}
		if string(after) != orig {
			t.Fatalf("existing master.key was modified: got %q, want %q", string(after), orig)
		}
	})

	t.Run("returns error on unreadable path", func(t *testing.T) {
		dirPath := t.TempDir()
		if _, err := loadOrCreateMasterKeyFile(dirPath); err == nil {
			t.Fatalf("expected error when key path is a directory, got nil")
		}
	})
}
