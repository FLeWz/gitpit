package auth

import (
	"context"
	"crypto/subtle"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/user"
)

const SetupTTL = time.Hour

// Setup is the in-memory one-time bootstrap token (regenerated on each start).
type Setup struct {
	token   string
	expires time.Time
}

// NewSetup returns nil when users already exist; otherwise logs the setup URL.
func NewSetup(ctx context.Context, db user.DBTX, baseURL string) (*Setup, error) {
	n, err := user.Count(ctx, db)
	if err != nil || n > 0 {
		return nil, err
	}
	tok, _ := newToken("")
	slog.Info("no users yet: open this URL within 1 hour to create the first admin", "url", baseURL+"/setup?token="+tok)
	return &Setup{token: tok, expires: time.Now().Add(SetupTTL)}, nil
}

// Valid is nil-safe.
func (s *Setup) Valid(tok string) bool {
	return s != nil && time.Now().Before(s.expires) && subtle.ConstantTimeCompare([]byte(tok), []byte(s.token)) == 1
}

// CompleteSetup creates the first admin; it fails once any user exists.
func CompleteSetup(ctx context.Context, pool *pgxpool.Pool, s *Setup, tok, username, email, password string) (*user.User, error) {
	if !s.Valid(tok) {
		return nil, ErrInvalidToken
	}
	hash, err := HashPassword(password)
	if err != nil {
		return nil, err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return nil, err
	}
	if n, err := user.Count(ctx, tx); err != nil || n > 0 {
		if err == nil {
			err = ErrInvalidToken
		}
		return nil, err
	}
	u, err := user.Create(ctx, tx, username, email, "admin", hash)
	if err != nil {
		return nil, err
	}
	return u, tx.Commit(ctx)
}

// Token exposes the raw token (for tests; production only logs it at startup).
func (s *Setup) Token() string { return s.token }
