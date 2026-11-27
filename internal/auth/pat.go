package auth

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"gitpit/internal/user"
)

var Scopes = []string{"repo:read", "repo:write", "ci", "admin"}

type PAT struct {
	ID        int64
	Name      string
	Scopes    []string
	CreatedAt time.Time
	LastUsed  *time.Time
}

// CreatePAT returns the raw token; only its SHA-256 is stored, so it is shown once.
func CreatePAT(ctx context.Context, db user.DBTX, userID int64, name string, scopes []string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(scopes) == 0 {
		return "", user.InvalidError("name and at least one scope are required")
	}
	for _, s := range scopes {
		if !slices.Contains(Scopes, s) {
			return "", user.InvalidError("unknown scope " + s)
		}
	}
	token, hash := newToken("gpt_")
	_, err := db.Exec(ctx, `INSERT INTO pats (user_id, name, token_hash, scopes) VALUES ($1,$2,$3,$4)`, userID, name, hash, scopes)
	return token, err
}

func ListPATs(ctx context.Context, db user.DBTX, userID int64) ([]PAT, error) {
	rows, err := db.Query(ctx, `SELECT id, name, scopes, created_at, last_used FROM pats WHERE user_id=$1 ORDER BY id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PAT
	for rows.Next() {
		var p PAT
		if err := rows.Scan(&p.ID, &p.Name, &p.Scopes, &p.CreatedAt, &p.LastUsed); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func DeletePAT(ctx context.Context, db user.DBTX, userID, id int64) error {
	_, err := db.Exec(ctx, `DELETE FROM pats WHERE id=$1 AND user_id=$2`, id, userID)
	return err
}

// AuthenticatePAT is for git HTTP Basic auth: username + PAT. Returns the user and
// the token's scopes, or ErrBadCredentials (also for disabled users / wrong username).
func AuthenticatePAT(ctx context.Context, db user.DBTX, username, token string) (*user.User, []string, error) {
	var scopes []string
	var patID int64
	u := &user.User{}
	err := db.QueryRow(ctx, `SELECT p.id, p.scopes, `+user.Cols+` FROM pats p JOIN users u ON u.id=p.user_id WHERE p.token_hash=$1`,
		hashToken(token)).Scan(&patID, &scopes, &u.ID, &u.Username, &u.Email, &u.PasswordHash, &u.Role, &u.Disabled, &u.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, ErrBadCredentials
	}
	if err != nil {
		return nil, nil, err
	}
	if u.Disabled || !strings.EqualFold(u.Username, username) {
		return nil, nil, ErrBadCredentials
	}
	db.Exec(ctx, `UPDATE pats SET last_used=now() WHERE id=$1`, patID) // best effort
	return u, scopes, nil
}
