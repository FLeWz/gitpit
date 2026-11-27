// Package auth: passwords, sessions, CSRF, invites, PATs, rate limiting, bootstrap.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"

	"gitpit/internal/user"
)

// OWASP argon2id minimum profile; 19 MiB keeps RAM low.
const (
	argonTime    = 2
	argonMem     = 19 * 1024
	argonThreads = 1
)

var ErrBadCredentials = errors.New("invalid credentials")

var b64 = base64.RawStdEncoding

func HashPassword(pw string) (string, error) {
	if len(pw) < 8 {
		return "", user.InvalidError("password must be at least 8 characters")
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMem, argonThreads, 32)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMem, argonTime, argonThreads,
		b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

func CheckPassword(hash, pw string) bool {
	p := strings.Split(hash, "$") // "", argon2id, v=, params, salt, key
	if len(p) != 6 || p[1] != "argon2id" {
		return false
	}
	var m, t uint32
	var th uint8
	if _, err := fmt.Sscanf(p[3], "m=%d,t=%d,p=%d", &m, &t, &th); err != nil {
		return false
	}
	salt, err1 := b64.DecodeString(p[4])
	want, err2 := b64.DecodeString(p[5])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, t, m, th, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// dummyHash burns the same CPU for unknown users so timing doesn't reveal them.
var dummyHash, _ = HashPassword("dummy-password")

// Login verifies username-or-email + password. Disabled users fail like bad passwords.
func Login(ctx context.Context, db user.DBTX, login, password string) (*user.User, error) {
	u, err := user.ByLogin(ctx, db, login)
	if errors.Is(err, user.ErrNotFound) {
		CheckPassword(dummyHash, password)
		return nil, ErrBadCredentials
	}
	if err != nil {
		return nil, err
	}
	if !CheckPassword(u.PasswordHash, password) || u.Disabled {
		return nil, ErrBadCredentials
	}
	return u, nil
}

// newToken returns a random URL-safe token and its storage hash.
func newToken(prefix string) (token, hash string) {
	b := make([]byte, 32)
	rand.Read(b)
	token = prefix + hex.EncodeToString(b)
	return token, hashToken(token)
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}
