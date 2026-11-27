package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"gitpit/internal/user"
)

const (
	CookieName = "gitpit_session"
	SessionTTL = 30 * 24 * time.Hour
	slideEvery = time.Hour // don't write to the DB on every request
)

type Session struct {
	ID                             int64
	CSRF                           string
	CreatedAt, LastSeen, ExpiresAt time.Time
	IP, UserAgent                  string
	Current                        bool
}

type ctxKey int

const (
	userKey ctxKey = iota
	sessionKey
)

// UserFrom returns the authenticated user, or nil for anonymous requests.
func UserFrom(ctx context.Context) *user.User { u, _ := ctx.Value(userKey).(*user.User); return u }

// SessionFrom returns the current session (carries the CSRF token), or nil.
func SessionFrom(ctx context.Context) *Session { s, _ := ctx.Value(sessionKey).(*Session); return s }

// WithUser is for tests of handlers that only need a user in context.
func WithUser(ctx context.Context, u *user.User) context.Context {
	return context.WithValue(ctx, userKey, u)
}

func CreateSession(ctx context.Context, db user.DBTX, userID int64, ua, ip string) (string, error) {
	token, hash := newToken("")
	csrf, _ := newToken("")
	if len(ua) > 200 {
		ua = ua[:200]
	}
	_, err := db.Exec(ctx, `INSERT INTO sessions (token_hash, user_id, csrf, expires_at, ip, user_agent)
		VALUES ($1,$2,$3, now()+make_interval(secs => $4), $5,$6)`, hash, userID, csrf, SessionTTL.Seconds(), ip, ua)
	return token, err
}

func SetCookie(w http.ResponseWriter, token string, secure bool) {
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: token, Path: "/", MaxAge: int(SessionTTL.Seconds()),
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
}

func ClearCookie(w http.ResponseWriter, secure bool) {
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
}

func lookupSession(ctx context.Context, db user.DBTX, token string) (*user.User, *Session, error) {
	s := &Session{Current: true}
	row := db.QueryRow(ctx, `SELECT s.id, s.csrf, s.created_at, s.last_seen, s.expires_at, s.ip, s.user_agent, `+user.Cols+`
		FROM sessions s JOIN users u ON u.id=s.user_id
		WHERE s.token_hash=$1 AND s.expires_at>now() AND NOT u.disabled`, hashToken(token))
	u := &user.User{}
	err := row.Scan(&s.ID, &s.CSRF, &s.CreatedAt, &s.LastSeen, &s.ExpiresAt, &s.IP, &s.UserAgent,
		&u.ID, &u.Username, &u.Email, &u.PasswordHash, &u.Role, &u.Disabled, &u.CreatedAt)
	return u, s, err
}

// preSession: POSTs that run before (or instead of) a session. The form has no CSRF token, so
// a leftover cookie (valid, other user's, or stale) must not turn them into a 403.
// Login CSRF is left to SameSite=Lax. shortcut: no pre-session double-submit token, add if that proves insufficient.
func preSession(p string) bool {
	return p == "/login" || p == "/setup" || strings.HasPrefix(p, "/invite/") || strings.HasPrefix(p, "/reset/")
}

// Middleware resolves the session cookie, slides its expiry, and enforces CSRF on
// unsafe methods when a session is present. Anonymous requests pass through (user nil).
func Middleware(pool *pgxpool.Pool, secure bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := r.Cookie(CookieName)
			if err != nil {
				next.ServeHTTP(w, r)
				return
			}
			u, s, err := lookupSession(r.Context(), pool, c.Value)
			if errors.Is(err, pgx.ErrNoRows) {
				ClearCookie(w, secure)
				next.ServeHTTP(w, r)
				return
			}
			if err != nil {
				slog.Error("session lookup", "err", err)
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			if time.Since(s.LastSeen) > slideEvery {
				if _, err := pool.Exec(r.Context(), `UPDATE sessions SET last_seen=now(), expires_at=now()+make_interval(secs => $2) WHERE id=$1`,
					s.ID, SessionTTL.Seconds()); err == nil {
					SetCookie(w, c.Value, secure) // refresh the browser-side expiry too
				}
			}
			switch {
			case r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions:
			case preSession(r.URL.Path): // credential/token-bearing forms; their own secret is the CSRF defence
			default:
				got := r.Header.Get("X-CSRF-Token")
				if got == "" {
					got = r.PostFormValue("csrf")
				}
				if subtle.ConstantTimeCompare([]byte(got), []byte(s.CSRF)) != 1 {
					http.Error(w, "invalid CSRF token", http.StatusForbidden)
					return
				}
			}
			ctx := context.WithValue(context.WithValue(r.Context(), userKey, u), sessionKey, s)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func ListSessions(ctx context.Context, db user.DBTX, userID, currentID int64) ([]Session, error) {
	rows, err := db.Query(ctx, `SELECT id, created_at, last_seen, expires_at, ip, user_agent FROM sessions
		WHERE user_id=$1 AND expires_at>now() ORDER BY last_seen DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var s Session
		if err := rows.Scan(&s.ID, &s.CreatedAt, &s.LastSeen, &s.ExpiresAt, &s.IP, &s.UserAgent); err != nil {
			return nil, err
		}
		s.Current = s.ID == currentID
		out = append(out, s)
	}
	return out, rows.Err()
}

func RevokeSession(ctx context.Context, db user.DBTX, userID, id int64) error {
	_, err := db.Exec(ctx, `DELETE FROM sessions WHERE id=$1 AND user_id=$2`, id, userID)
	return err
}

func RevokeOtherSessions(ctx context.Context, db user.DBTX, userID, keepID int64) error {
	_, err := db.Exec(ctx, `DELETE FROM sessions WHERE user_id=$1 AND id<>$2`, userID, keepID)
	return err
}
