// Package user is the user model and its queries.
package user

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DBTX is satisfied by *pgxpool.Pool and pgx.Tx.
type DBTX interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type User struct {
	ID           int64
	Username     string
	Email        string
	PasswordHash string
	Role         string // "admin" | "user"
	Disabled     bool
	CreatedAt    time.Time
}

func (u *User) IsAdmin() bool { return u != nil && u.Role == "admin" }

// InvalidError is a user-input problem that is safe to show verbatim.
type InvalidError string

func (e InvalidError) Error() string { return string(e) }

var (
	ErrExists   = InvalidError("username or email is already taken")
	ErrNotFound = errors.New("user not found")
)

// Cols/Scan expect the users table aliased as "u".
const Cols = "u.id, u.username, u.email, u.password_hash, u.role, u.disabled, u.created_at"

func Scan(row pgx.Row) (*User, error) {
	u := &User{}
	err := row.Scan(&u.ID, &u.Username, &u.Email, &u.PasswordHash, &u.Role, &u.Disabled, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,39}$`)

// reserved top-level paths: /<user> is a profile route.
var reserved = map[string]bool{"login": true, "logout": true, "setup": true, "invite": true, "reset": true,
	"settings": true, "admin": true, "static": true, "healthz": true, "api": true, "new": true, "explore": true, "search": true, "v2": true, "pages": true}

// IsReserved reports whether s is a top-level route name that can't be a username.
func IsReserved(s string) bool { return reserved[strings.ToLower(s)] }

func ValidUsername(s string) error {
	if !nameRe.MatchString(s) || reserved[strings.ToLower(s)] {
		return InvalidError("username must be 1-39 characters of letters, digits, - or _ and not a reserved word")
	}
	return nil
}

func ValidEmail(s string) error {
	if s == "" {
		return nil
	}
	if a, err := mail.ParseAddress(s); err != nil || a.Address != s {
		return InvalidError("invalid email address")
	}
	return nil
}

func Create(ctx context.Context, db DBTX, username, email, role, hash string) (*User, error) {
	email = strings.TrimSpace(email)
	if err := ValidUsername(username); err != nil {
		return nil, err
	}
	if err := ValidEmail(email); err != nil {
		return nil, err
	}
	u, err := Scan(db.QueryRow(ctx, `WITH u AS (INSERT INTO users (username, email, password_hash, role) VALUES ($1,$2,$3,$4) RETURNING *)
		SELECT `+Cols+` FROM u`, username, email, hash, role))
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return nil, ErrExists
	}
	if err != nil {
		return nil, fmt.Errorf("create user %s: %w", username, err)
	}
	return u, nil
}

func ByID(ctx context.Context, db DBTX, id int64) (*User, error) {
	return Scan(db.QueryRow(ctx, `SELECT `+Cols+` FROM users u WHERE u.id=$1`, id))
}

func ByUsername(ctx context.Context, db DBTX, username string) (*User, error) {
	return Scan(db.QueryRow(ctx, `SELECT `+Cols+` FROM users u WHERE lower(u.username)=lower($1)`, username))
}

// ByLogin matches username or email, case-insensitively.
func ByLogin(ctx context.Context, db DBTX, login string) (*User, error) {
	return Scan(db.QueryRow(ctx, `SELECT `+Cols+` FROM users u
		WHERE lower(u.username)=lower($1) OR (u.email<>'' AND lower(u.email)=lower($1)) LIMIT 1`, login))
}

func List(ctx context.Context, db DBTX) ([]*User, error) {
	rows, err := db.Query(ctx, `SELECT `+Cols+` FROM users u ORDER BY u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := Scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func Count(ctx context.Context, db DBTX) (n int, err error) {
	err = db.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&n)
	return
}

func SetRole(ctx context.Context, db DBTX, id int64, role string) error {
	_, err := db.Exec(ctx, `UPDATE users SET role=$2 WHERE id=$1`, id, role)
	return err
}

// SetDisabled also drops the user's sessions so a disable takes effect at once.
func SetDisabled(ctx context.Context, db DBTX, id int64, disabled bool) error {
	if _, err := db.Exec(ctx, `UPDATE users SET disabled=$2 WHERE id=$1`, id, disabled); err != nil {
		return err
	}
	if disabled {
		_, err := db.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1`, id)
		return err
	}
	return nil
}

func SetPassword(ctx context.Context, db DBTX, id int64, hash string) error {
	_, err := db.Exec(ctx, `UPDATE users SET password_hash=$2 WHERE id=$1`, id, hash)
	return err
}

func Delete(ctx context.Context, db DBTX, id int64) error {
	_, err := db.Exec(ctx, `DELETE FROM users WHERE id=$1`, id)
	return err
}
