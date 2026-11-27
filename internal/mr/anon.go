package mr

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/mail"
	"net/netip"
	"strings"

	"github.com/jackc/pgx/v5"

	"gitpit/internal/repo"
	"gitpit/internal/settings"
	"gitpit/internal/user"
)

// Anonymous merge requests (DESIGN §8.2). The edit token is the only credential of an anonymous author:
// 32 random bytes, shown once, only its SHA-256 is stored.

// NewEditToken returns a fresh token and the hash that is stored.
func NewEditToken() (token, hash string) {
	b := make([]byte, 32)
	rand.Read(b) // never fails on supported platforms
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, tokenHash(token)
}

func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

const MaxAnonName = 64

// ValidEmail accepts a bare address (no display name) of sane length and returns it lowercased.
func ValidEmail(s string) (string, error) {
	s = strings.TrimSpace(s)
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || len(s) > 254 {
		return "", user.InvalidError("a valid email is required: git push -o email=you@example.com")
	}
	return strings.ToLower(s), nil
}

// CleanAnonName drops control characters and limits the length.
func CleanAnonName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	if r := []rune(s); len(r) > MaxAnonName {
		s = string(r[:MaxAnonName])
	}
	return s
}

// NormIP canonicalizes an IP for limits and bans; unparsable input is returned as is.
func NormIP(s string) string {
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Unmap().String()
	}
	return s
}

// OpenAnonymous creates an anonymous MR after the ban list and abuse limits. It returns the secret token.
// n.AnonEmail must already be validated. State is pending_review when the repo moderates.
func (s *Store) OpenAnonymous(ctx context.Context, rp *repo.Repo, ip string, lim settings.Settings, n NewMR) (*MR, string, error) {
	ip, n.Source, n.AuthorID = NormIP(ip), "anonymous", 0
	if err := s.CheckBans(ctx, rp.ID, ip, n.AnonEmail); err != nil {
		return nil, "", err
	}
	var open int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM merge_requests WHERE repo_id=$1 AND source='anonymous' AND state IN ('open','pending_review')`, rp.ID).Scan(&open); err != nil {
		return nil, "", err
	}
	if open >= lim.AnonMaxOpenPerRepo {
		return nil, "", user.InvalidError("this repository has too many open anonymous merge requests; try again later")
	}
	// Record the attempt first, then count: concurrent pushes cannot both slip under the limit.
	var eventID int64
	var recent int
	if _, err := s.DB.Exec(ctx, `DELETE FROM anon_mr_events WHERE created_at < now() - interval '1 day'`); err != nil {
		return nil, "", err
	}
	if err := s.DB.QueryRow(ctx, `INSERT INTO anon_mr_events (repo_id, ip) VALUES ($1,$2) RETURNING id`, rp.ID, ip).Scan(&eventID); err != nil {
		return nil, "", err
	}
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM anon_mr_events WHERE ip=$1 AND created_at > now() - interval '1 hour'`, ip).Scan(&recent); err != nil {
		return nil, "", err
	}
	fail := func(err error) (*MR, string, error) {
		s.DB.Exec(context.WithoutCancel(ctx), `DELETE FROM anon_mr_events WHERE id=$1`, eventID)
		return nil, "", err
	}
	if recent > lim.AnonMaxPerIPHour {
		return fail(user.InvalidError("too many anonymous merge requests from your address; try again in an hour"))
	}
	tok, hash := NewEditToken()
	n.EditTokenHash = hash
	if rp.AnonModeration {
		n.State = "pending_review"
	}
	m, err := s.Open(ctx, rp, n)
	if err != nil {
		return fail(err)
	}
	return m, tok, nil
}

// AuthToken returns the anonymous MR iid if token matches (constant-time hash compare); ErrForbidden otherwise,
// also for unknown iids so existence is not revealed.
func (s *Store) AuthToken(ctx context.Context, repoID, iid int64, token string) (*MR, error) {
	var stored *string
	err := s.DB.QueryRow(ctx, `SELECT edit_token_hash FROM merge_requests WHERE repo_id=$1 AND iid=$2 AND source='anonymous'`, repoID, iid).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && stored == nil) {
		return nil, ErrForbidden
	}
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(*stored), []byte(tokenHash(token))) != 1 {
		return nil, ErrForbidden
	}
	return s.Get(ctx, repoID, iid)
}

// FindByToken is the MR a push with `-o token=` updates: an open or pending one of this repo.
func (s *Store) FindByToken(ctx context.Context, repoID int64, token string) (*MR, error) {
	var iid int64
	err := s.DB.QueryRow(ctx, `SELECT iid FROM merge_requests WHERE repo_id=$1 AND edit_token_hash=$2 AND state IN ('open','pending_review')`,
		repoID, tokenHash(token)).Scan(&iid) // hash of a 256-bit secret: lookup timing reveals nothing
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.AuthToken(ctx, repoID, iid, token)
}

// AnonComment adds a comment on behalf of the token holder.
func (s *Store) AnonComment(ctx context.Context, rp *repo.Repo, iid int64, token, body string) error {
	if !rp.MergeRequestsEnabled || rp.Archived {
		return ErrForbidden
	}
	m, err := s.AuthToken(ctx, rp.ID, iid, token)
	if err != nil {
		return err
	}
	if strings.TrimSpace(body) == "" {
		return user.InvalidError("comment is empty")
	}
	if len(body) > maxBody {
		return user.InvalidError("text is too long")
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO mr_comments (mr_id, anon_name, body, commit_sha) VALUES ($1,$2,$3,$4)`, m.ID, m.Author, body, m.HeadSHA)
	return err
}

// ---- moderation (writers)

// Pending lists the MRs waiting for review, oldest first.
func (s *Store) Pending(ctx context.Context, u *user.User, rp *repo.Repo) ([]*MR, error) {
	if !canUse(u, rp) || !repo.Can(u, rp, repo.Write) {
		return nil, ErrForbidden
	}
	rows, err := s.DB.Query(ctx, `SELECT `+mrCols+mrFrom+` WHERE m.repo_id=$1 AND m.state='pending_review' ORDER BY m.iid`, rp.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*MR
	for rows.Next() {
		m, err := scanMR(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Moderate approves (pending_review -> open) or rejects (deletes) a pending MR. Writers only.
func (s *Store) Moderate(ctx context.Context, u *user.User, rp *repo.Repo, iid int64, approve bool) error {
	if !canUse(u, rp) || !repo.Can(u, rp, repo.Write) {
		return ErrForbidden
	}
	m, err := s.Get(ctx, rp.ID, iid)
	if err != nil {
		return err
	}
	if m.State != "pending_review" {
		return user.InvalidError("merge request is not waiting for review")
	}
	if approve {
		_, err = s.DB.Exec(ctx, `UPDATE merge_requests SET state='open', updated_at=now() WHERE id=$1 AND state='pending_review'`, m.ID)
		return err
	}
	return s.deleteMRs(ctx, rp, []int64{iid})
}

func (s *Store) deleteMRs(ctx context.Context, rp *repo.Repo, iids []int64) error {
	for _, iid := range iids {
		if _, err := s.DB.Exec(ctx, `DELETE FROM merge_requests WHERE repo_id=$1 AND iid=$2`, rp.ID, iid); err != nil {
			return err
		}
		s.Git(rp).DeleteRef(ctx, HeadRef(iid), "") // best effort: the ref may already be gone
	}
	return nil
}

// BulkAnonymous closes (open and pending) or deletes (everything not merged) all anonymous MRs. Repo admins only.
func (s *Store) BulkAnonymous(ctx context.Context, u *user.User, rp *repo.Repo, del bool) (int, error) {
	if !repo.Can(u, rp, repo.Admin) {
		return 0, ErrForbidden
	}
	if !del {
		tag, err := s.DB.Exec(ctx, `UPDATE merge_requests SET state='closed', updated_at=now() WHERE repo_id=$1 AND source='anonymous' AND state IN ('open','pending_review')`, rp.ID)
		return int(tag.RowsAffected()), err
	}
	rows, err := s.DB.Query(ctx, `SELECT iid FROM merge_requests WHERE repo_id=$1 AND source='anonymous' AND state<>'merged'`, rp.ID)
	if err != nil {
		return 0, err
	}
	iids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, err
	}
	return len(iids), s.deleteMRs(ctx, rp, iids)
}

// ---- bans

type Ban struct{ Kind, Value string }

// CheckBans rejects a banned IP or email of this repo.
func (s *Store) CheckBans(ctx context.Context, repoID int64, ip, email string) error {
	var n int
	if err := s.DB.QueryRow(ctx, `SELECT count(*) FROM repo_anon_bans WHERE repo_id=$1 AND ((kind='ip' AND value=$2) OR (kind='email' AND value=$3))`,
		repoID, NormIP(ip), strings.ToLower(email)).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return user.InvalidError("you are banned from sending anonymous merge requests to this repository")
	}
	return nil
}

func (s *Store) Bans(ctx context.Context, u *user.User, rp *repo.Repo) ([]Ban, error) {
	if !repo.Can(u, rp, repo.Admin) {
		return nil, ErrForbidden
	}
	rows, err := s.DB.Query(ctx, `SELECT kind, value FROM repo_anon_bans WHERE repo_id=$1 ORDER BY created_at`, rp.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Ban])
}

// SetBan bans (on) or unbans an email or an IP for the repo. Repo admins only.
func (s *Store) SetBan(ctx context.Context, u *user.User, rp *repo.Repo, kind, value string, on bool) error {
	if !repo.Can(u, rp, repo.Admin) {
		return ErrForbidden
	}
	value = strings.TrimSpace(value)
	switch kind {
	case "ip":
		a, err := netip.ParseAddr(value)
		if err != nil {
			return user.InvalidError("not a valid IP address")
		}
		value = a.Unmap().String()
	case "email":
		var err error
		if value, err = ValidEmail(value); err != nil {
			return err
		}
	default:
		return user.InvalidError("ban an email or an ip")
	}
	var err error
	if on {
		_, err = s.DB.Exec(ctx, `INSERT INTO repo_anon_bans (repo_id, kind, value) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, rp.ID, kind, value)
	} else {
		_, err = s.DB.Exec(ctx, `DELETE FROM repo_anon_bans WHERE repo_id=$1 AND kind=$2 AND value=$3`, rp.ID, kind, value)
	}
	return err
}
