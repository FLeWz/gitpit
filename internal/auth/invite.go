package auth

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/user"
)

const (
	InviteTTL = 7 * 24 * time.Hour
	ResetTTL  = 24 * time.Hour
)

// ErrInvalidToken covers unknown, used, revoked and expired invite/reset/setup tokens.
var ErrInvalidToken = errors.New("invalid or expired link")

type Invite struct {
	ID        int64
	Email     string
	CreatedBy string
	CreatedAt time.Time
	ExpiresAt time.Time
	Used      bool
	Revoked   bool
}

func (i Invite) Status() string {
	switch {
	case i.Used:
		return "used"
	case i.Revoked:
		return "revoked"
	case time.Now().After(i.ExpiresAt):
		return "expired"
	}
	return "active"
}

func CreateInvite(ctx context.Context, db user.DBTX, createdBy int64, email string) (string, error) {
	email = strings.TrimSpace(email)
	if err := user.ValidEmail(email); err != nil {
		return "", err
	}
	token, hash := newToken("")
	_, err := db.Exec(ctx, `INSERT INTO invites (token_hash, email, created_by, expires_at) VALUES ($1,$2,$3, now()+make_interval(secs => $4))`,
		hash, email, createdBy, InviteTTL.Seconds())
	return token, err
}

// ListInvites returns all invites (createdBy==0) or one user's.
func ListInvites(ctx context.Context, db user.DBTX, createdBy int64) ([]Invite, error) {
	rows, err := db.Query(ctx, `SELECT i.id, i.email, u.username, i.created_at, i.expires_at, i.used_at IS NOT NULL, i.revoked
		FROM invites i JOIN users u ON u.id=i.created_by WHERE ($1=0 OR i.created_by=$1) ORDER BY i.id DESC`, createdBy)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Invite
	for rows.Next() {
		var i Invite
		if err := rows.Scan(&i.ID, &i.Email, &i.CreatedBy, &i.CreatedAt, &i.ExpiresAt, &i.Used, &i.Revoked); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// RevokeInvite revokes an unused invite; createdBy==0 means any owner (admin).
func RevokeInvite(ctx context.Context, db user.DBTX, id, createdBy int64) error {
	_, err := db.Exec(ctx, `UPDATE invites SET revoked=true WHERE id=$1 AND used_at IS NULL AND ($2=0 OR created_by=$2)`, id, createdBy)
	return err
}

// InviteEmail checks the token is usable and returns the pre-filled email.
func InviteEmail(ctx context.Context, db user.DBTX, token string) (string, error) {
	var email string
	err := db.QueryRow(ctx, `SELECT email FROM invites WHERE token_hash=$1 AND used_at IS NULL AND NOT revoked AND expires_at>now()`,
		hashToken(token)).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrInvalidToken
	}
	return email, err
}

// RedeemInvite atomically consumes the invite and creates the user; a failed
// create (e.g. name taken) leaves the invite usable.
func RedeemInvite(ctx context.Context, pool *pgxpool.Pool, token, username, email, password string) (*user.User, error) {
	hash, err := HashPassword(password)
	if err != nil {
		return nil, err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var id int64
	err = tx.QueryRow(ctx, `UPDATE invites SET used_at=now() WHERE token_hash=$1 AND used_at IS NULL AND NOT revoked AND expires_at>now() RETURNING id`,
		hashToken(token)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInvalidToken
	}
	if err != nil {
		return nil, err
	}
	u, err := user.Create(ctx, tx, username, email, "user", hash)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE invites SET used_by=$2 WHERE id=$1`, id, u.ID); err != nil {
		return nil, err
	}
	return u, tx.Commit(ctx)
}

// CreateReset returns a one-time password reset token for userID.
func CreateReset(ctx context.Context, db user.DBTX, userID int64) (string, error) {
	token, hash := newToken("")
	_, err := db.Exec(ctx, `INSERT INTO password_resets (token_hash, user_id, expires_at) VALUES ($1,$2, now()+make_interval(secs => $3))`,
		hash, userID, ResetTTL.Seconds())
	return token, err
}

func ResetValid(ctx context.Context, db user.DBTX, token string) error {
	var ok bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM password_resets WHERE token_hash=$1 AND expires_at>now())`,
		hashToken(token)).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return ErrInvalidToken
	}
	return nil
}

// ResetPassword consumes the token, sets the password and revokes all sessions.
func ResetPassword(ctx context.Context, pool *pgxpool.Pool, token, password string) error {
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var uid int64
	err = tx.QueryRow(ctx, `DELETE FROM password_resets WHERE token_hash=$1 AND expires_at>now() RETURNING user_id`, hashToken(token)).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvalidToken
	}
	if err != nil {
		return err
	}
	if err := user.SetPassword(ctx, tx, uid, hash); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1`, uid); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Settings (instance key/value table).

func Setting(ctx context.Context, db user.DBTX, key string) (string, error) {
	var v string
	err := db.QueryRow(ctx, `SELECT value FROM settings WHERE key=$1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func SetSetting(ctx context.Context, db user.DBTX, key, value string) error {
	_, err := db.Exec(ctx, `INSERT INTO settings (key,value) VALUES ($1,$2) ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, key, value)
	return err
}

func AllowUserInvites(ctx context.Context, db user.DBTX) (bool, error) {
	v, err := Setting(ctx, db, "allow_user_invites")
	return v == "true", err
}

// LoadSecret returns GITPIT_SECRET, or a generated one persisted in settings.
func LoadSecret(ctx context.Context, db user.DBTX, configured string) (string, error) {
	if configured != "" {
		return configured, nil
	}
	gen, _ := newToken("")
	if _, err := db.Exec(ctx, `INSERT INTO settings (key,value) VALUES ('secret',$1) ON CONFLICT DO NOTHING`, gen); err != nil {
		return "", err
	}
	return Setting(ctx, db, "secret")
}
