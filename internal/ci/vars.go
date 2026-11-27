package ci

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var varKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,254}$`)

func (s *Store) gcm() (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, []byte(s.Secret), nil, "gitpit ci variables v1", 32)
	if err != nil {
		return nil, err
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func (s *Store) encrypt(plain string) ([]byte, error) {
	g, err := s.gcm()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, []byte(plain), nil), nil
}

func (s *Store) decrypt(enc []byte) (string, error) {
	g, err := s.gcm()
	if err != nil {
		return "", err
	}
	if len(enc) < g.NonceSize() {
		return "", errors.New("ci variable: ciphertext too short")
	}
	b, err := g.Open(nil, enc[:g.NonceSize()], enc[g.NonceSize():], nil)
	if err != nil {
		return "", fmt.Errorf("ci variable: decrypt (GITPIT_SECRET changed?): %w", err)
	}
	return string(b), nil
}

// Variable is a repo CI variable. Value is empty for masked variables when listing.
type Variable struct {
	Key               string
	Value             string
	Masked, Protected bool
	UpdatedAt         time.Time
}

// SetVariable creates or replaces a repo variable. Masked values must be maskable: single line, ≥ 8 chars.
func (s *Store) SetVariable(ctx context.Context, repoID int64, key, value string, masked, protected bool) error {
	switch {
	case !varKeyRe.MatchString(key) || strings.HasPrefix(key, "CI_"):
		return fmt.Errorf("%w: variable name must match [A-Za-z_][A-Za-z0-9_]* and not start with CI_", ErrInvalid)
	case masked && (len(value) < 8 || strings.ContainsAny(value, "\r\n")):
		return fmt.Errorf("%w: a masked value must be a single line of at least 8 characters", ErrInvalid)
	case len(value) > 64<<10:
		return fmt.Errorf("%w: value too long", ErrInvalid)
	}
	enc, err := s.encrypt(value)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO ci_variables (repo_id, key, value_enc, masked, protected) VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (repo_id, key) DO UPDATE SET value_enc=$3, masked=$4, protected=$5, updated_at=now()`, repoID, key, enc, masked, protected)
	return err
}

func (s *Store) ListVariables(ctx context.Context, repoID int64) ([]Variable, error) {
	rows, err := s.DB.Query(ctx, `SELECT key, value_enc, masked, protected, updated_at FROM ci_variables WHERE repo_id=$1 ORDER BY key`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Variable
	for rows.Next() {
		var v Variable
		var enc []byte
		if err := rows.Scan(&v.Key, &enc, &v.Masked, &v.Protected, &v.UpdatedAt); err != nil {
			return nil, err
		}
		if !v.Masked {
			if v.Value, err = s.decrypt(enc); err != nil {
				return nil, err
			}
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) DeleteVariable(ctx context.Context, repoID int64, key string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM ci_variables WHERE repo_id=$1 AND key=$2`, repoID, key)
	return err
}

// secretVars returns the masked/protected variables a pipeline may see: nothing for untrusted
// pipelines, protected ones only on a protected ref. It also returns the values to mask in logs
// (every masked variable that is exposed).
func (s *Store) secretVars(ctx context.Context, repoID int64, untrusted, protectedRef bool) (vars map[string]string, mask []string, err error) {
	vars = map[string]string{}
	if untrusted {
		return vars, nil, nil
	}
	rows, err := s.DB.Query(ctx, `SELECT key, value_enc, masked, protected FROM ci_variables WHERE repo_id=$1 AND (masked OR protected)`, repoID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var enc []byte
		var masked, protected bool
		if err := rows.Scan(&k, &enc, &masked, &protected); err != nil {
			return nil, nil, err
		}
		if protected && !protectedRef {
			continue
		}
		v, err := s.decrypt(enc)
		if err != nil {
			return nil, nil, err
		}
		vars[k] = v
		if masked {
			mask = append(mask, v)
		}
	}
	return vars, mask, rows.Err()
}

// JobEnv is the resolved environment of a claimed job.
type JobEnv struct {
	Vars        map[string]string
	Secrets     []string // values to mask in the log (masked variables + job token)
	Ref, SHA    string
	ProjectPath string
	CloneURL    string // contains the job token
}

// BuildEnv resolves placeholders and injects secret variables for a job that was just claimed with token.
func (s *Store) BuildEnv(ctx context.Context, j *JobRun, token string) (*JobEnv, error) {
	var untrusted, protectedRef bool
	var owner, name string
	e := &JobEnv{}
	err := s.DB.QueryRow(ctx, `SELECT p.ref, p.sha, p.untrusted, p.protected_ref, o.username, r.name
		FROM pipelines p JOIN repos r ON r.id=p.repo_id JOIN users o ON o.id=r.owner_id WHERE p.id=$1`, j.PipelineID).
		Scan(&e.Ref, &e.SHA, &untrusted, &protectedRef, &owner, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	e.ProjectPath = owner + "/" + name
	base, err := url.Parse(s.BaseURL)
	if err != nil {
		return nil, err
	}
	base.User = url.UserPassword("gitpit-ci-token", token)
	base.Path = strings.TrimRight(base.Path, "/") + "/" + owner + "/" + name + ".git"
	e.CloneURL = base.String()

	secrets, mask, err := s.secretVars(ctx, j.RepoID, untrusted, protectedRef)
	if err != nil {
		return nil, err
	}
	repl := []string{placeholder("CI_JOB_ID"), fmt.Sprint(j.ID), placeholder("CI_JOB_TOKEN"), token, placeholder("CI_REPOSITORY_URL"), e.CloneURL}
	var unavailable []string
	rows, err := s.DB.Query(ctx, `SELECT key FROM ci_variables WHERE repo_id=$1 AND (masked OR protected)`, j.RepoID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return nil, err
		}
		if v, ok := secrets[k]; ok {
			repl = append(repl, placeholder(k), v)
		} else {
			unavailable = append(unavailable, k)
		}
	}
	rows.Close()
	for _, k := range unavailable {
		repl = append(repl, placeholder(k), "")
	}
	r := strings.NewReplacer(repl...)
	e.Vars = map[string]string{}
	for k, v := range j.Spec.Variables {
		e.Vars[k] = r.Replace(v)
	}
	for _, k := range unavailable {
		delete(e.Vars, k) // a protected/masked variable this job may not see is simply absent
	}
	for k, v := range secrets {
		e.Vars[k] = v
	}
	e.Vars["CI_JOB_ID"], e.Vars["CI_JOB_TOKEN"], e.Vars["CI_REPOSITORY_URL"] = fmt.Sprint(j.ID), token, e.CloneURL
	e.Secrets = append(mask, token)
	return e, nil
}

// traceSecrets returns the masked variable values for server-side log masking (cached per job).
func (s *Store) traceSecrets(ctx context.Context, jobID int64) []string {
	s.secMu.Lock()
	m, ok := s.secs[jobID]
	s.secMu.Unlock()
	if ok {
		return m
	}
	var repoID int64
	var untrusted, prot bool
	err := s.DB.QueryRow(ctx, `SELECT j.repo_id, p.untrusted, p.protected_ref FROM jobs j JOIN pipelines p ON p.id=j.pipeline_id WHERE j.id=$1`, jobID).Scan(&repoID, &untrusted, &prot)
	if err == nil {
		_, m, err = s.secretVars(ctx, repoID, untrusted, prot)
	}
	if err != nil {
		return nil // runner masks too; do not fail the trace
	}
	s.secMu.Lock()
	s.secs[jobID] = m
	s.secMu.Unlock()
	return m
}

func (s *Store) forgetSecrets(jobID int64) {
	s.secMu.Lock()
	delete(s.secs, jobID)
	s.secMu.Unlock()
}
