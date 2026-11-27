package auth

import (
	"context"
	"crypto/rsa"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/ssh"

	"gitpit/internal/user"
)

type SSHKey struct {
	ID          int64
	Title       string
	Fingerprint string
	KeyType     string
	CreatedAt   time.Time
	LastUsed    *time.Time
}

// ParseSSHKey validates an authorized_keys line (options and extra lines are rejected)
// and returns the canonical "type base64" form, fingerprint and key type.
func ParseSSHKey(line string) (canonical, fingerprint, keyType string, err error) {
	line = strings.TrimSpace(line)
	if line == "" || strings.ContainsAny(line, "\r\n") {
		return "", "", "", user.InvalidError("paste exactly one public key")
	}
	pk, _, opts, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil || len(opts) > 0 {
		return "", "", "", user.InvalidError("not a valid SSH public key")
	}
	if cp, ok := pk.(ssh.CryptoPublicKey); ok {
		if k, ok := cp.CryptoPublicKey().(*rsa.PublicKey); ok && k.N.BitLen() < 2048 {
			return "", "", "", user.InvalidError("RSA keys must be at least 2048 bits")
		}
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk))), ssh.FingerprintSHA256(pk), pk.Type(), nil
}

func AddSSHKey(ctx context.Context, db user.DBTX, userID int64, title, line string) error {
	title = strings.TrimSpace(title)
	if title == "" || len(title) > 100 {
		return user.InvalidError("title is required (max 100 characters)")
	}
	pub, fp, kt, err := ParseSSHKey(line)
	if err != nil {
		return err
	}
	var id int64
	err = db.QueryRow(ctx, `INSERT INTO ssh_keys (user_id, title, fingerprint, public_key, key_type) VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (fingerprint) DO NOTHING RETURNING id`, userID, title, fp, pub, kt).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return user.InvalidError("this key is already registered")
	}
	return err
}

func ListSSHKeys(ctx context.Context, db user.DBTX, userID int64) ([]SSHKey, error) {
	rows, err := db.Query(ctx, `SELECT id, title, fingerprint, key_type, created_at, last_used_at FROM ssh_keys WHERE user_id=$1 ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SSHKey
	for rows.Next() {
		var k SSHKey
		if err := rows.Scan(&k.ID, &k.Title, &k.Fingerprint, &k.KeyType, &k.CreatedAt, &k.LastUsed); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func DeleteSSHKey(ctx context.Context, db user.DBTX, userID, id int64) error {
	_, err := db.Exec(ctx, `DELETE FROM ssh_keys WHERE id=$1 AND user_id=$2`, id, userID)
	return err
}

var ErrUnknownKey = errors.New("unknown ssh key")

// UserBySSHKey maps a presented key to its owner; disabled users are ErrUnknownKey.
func UserBySSHKey(ctx context.Context, db user.DBTX, pk ssh.PublicKey) (*user.User, error) {
	var uid int64
	err := db.QueryRow(ctx, `SELECT user_id FROM ssh_keys WHERE fingerprint=$1
		AND user_id IN (SELECT id FROM users WHERE NOT disabled)`, ssh.FingerprintSHA256(pk)).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrUnknownKey
	}
	if err != nil {
		return nil, err
	}
	return user.ByID(ctx, db, uid)
}

func TouchSSHKey(ctx context.Context, db user.DBTX, pk ssh.PublicKey) error {
	_, err := db.Exec(ctx, `UPDATE ssh_keys SET last_used_at=now() WHERE fingerprint=$1`, ssh.FingerprintSHA256(pk))
	return err
}
