package database

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Admin password reset tokens (`telecloud -resetpass`).
//
// Only the SHA-256 of the token is stored, so a DB dump or an automated
// backup taken while a reset is pending cannot be replayed. The token is
// single-use: CompleteAdminReset deletes the hash row with a conditional
// DELETE inside the same transaction that writes the new password, so two
// concurrent requests with the same token cannot both succeed.
const (
	AdminResetTTL = 15 * time.Minute

	adminResetHashKey   = "admin_reset_token_hash"
	adminResetExpiryKey = "admin_reset_expiry"
	// Pre-hash builds stored the raw token under this key. It is never
	// accepted any more and is removed whenever a new token is issued.
	legacyAdminResetTokenKey = "admin_reset_token"
)

var (
	ErrAdminResetInvalid = errors.New("invalid_token")
	ErrAdminResetExpired = errors.New("token_expired")
)

func settingsKeyCol() string {
	if IsPostgres() {
		return `"key"`
	}
	if IsMySQL() {
		return "`key`"
	}
	return "key"
}

func hashAdminResetToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateAdminResetToken issues a new reset token, replacing any pending one.
// The returned plaintext token is shown to the operator once and never stored.
func CreateAdminResetToken() (string, time.Time, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, fmt.Errorf("generate token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	expiresAt := time.Now().Add(AdminResetTTL)

	tx, err := RWDB.Beginx()
	if err != nil {
		return "", time.Time{}, err
	}
	defer tx.Rollback()

	col := settingsKeyCol()
	if _, err := tx.Exec("DELETE FROM settings WHERE "+col+" IN (?, ?, ?)",
		adminResetHashKey, adminResetExpiryKey, legacyAdminResetTokenKey); err != nil {
		return "", time.Time{}, err
	}
	insert := "INSERT INTO settings (" + col + ", value) VALUES (?, ?)"
	if _, err := tx.Exec(insert, adminResetHashKey, hashAdminResetToken(token)); err != nil {
		return "", time.Time{}, err
	}
	if _, err := tx.Exec(insert, adminResetExpiryKey, strconv.FormatInt(expiresAt.Unix(), 10)); err != nil {
		return "", time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return "", time.Time{}, err
	}
	return token, expiresAt, nil
}

// CheckAdminResetToken reports whether token matches the pending reset and
// has not expired. It does not consume the token.
func CheckAdminResetToken(token string) error {
	token = strings.TrimSpace(token)
	stored := strings.TrimSpace(GetSetting(adminResetHashKey))
	if token == "" || stored == "" {
		return ErrAdminResetInvalid
	}
	if subtle.ConstantTimeCompare([]byte(hashAdminResetToken(token)), []byte(stored)) != 1 {
		return ErrAdminResetInvalid
	}
	expiry, err := strconv.ParseInt(strings.TrimSpace(GetSetting(adminResetExpiryKey)), 10, 64)
	if err != nil || time.Now().Unix() > expiry {
		return ErrAdminResetExpired
	}
	return nil
}

// CompleteAdminReset consumes token and, in one transaction, sets the admin
// password hash and revokes every admin session and passkey. Whoever held the
// old credentials (including a passkey an attacker may have registered) has
// to authenticate again with the new password.
func CompleteAdminReset(token, passwordHash string) (string, error) {
	if err := CheckAdminResetToken(token); err != nil {
		return "", err
	}
	adminUser := GetSetting("admin_username")
	if adminUser == "" {
		return "", ErrAdminResetInvalid
	}

	tx, err := RWDB.Beginx()
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	col := settingsKeyCol()
	res, err := tx.Exec("DELETE FROM settings WHERE "+col+" = ? AND value = ?",
		adminResetHashKey, hashAdminResetToken(strings.TrimSpace(token)))
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n != 1 {
		// Another request consumed the token between the check and here.
		return "", ErrAdminResetInvalid
	}
	if _, err := tx.Exec("DELETE FROM settings WHERE "+col+" IN (?, ?)",
		adminResetExpiryKey, legacyAdminResetTokenKey); err != nil {
		return "", err
	}
	if _, err := tx.Exec("DELETE FROM settings WHERE "+col+" = ?", "admin_password_hash"); err != nil {
		return "", err
	}
	if _, err := tx.Exec("INSERT INTO settings ("+col+", value) VALUES (?, ?)", "admin_password_hash", passwordHash); err != nil {
		return "", err
	}
	if _, err := tx.Exec("DELETE FROM sessions WHERE username = ?", adminUser); err != nil {
		return "", err
	}
	if _, err := tx.Exec("DELETE FROM passkeys WHERE username = ?", adminUser); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return adminUser, nil
}
