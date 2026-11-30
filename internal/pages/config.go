// Package pages publishes a repo's branch/folder as static files straight from git (no build step) at
// <BASE_URL>/pages/<owner>/<repo>/ or, with GITPIT_PAGES_DOMAIN, https://<owner>.<domain>/<repo>/.
// Content is user-controlled and PUBLIC: see docs/PAGES.md for the security model.
package pages

import (
	"context"
	"strings"
	"time"

	"gitpit/internal/git"
	"gitpit/internal/user"
)

// Config is one repo's Pages settings (table repo_pages).
type Config struct {
	Enabled      bool
	Branch       string
	Folder       string // "/" or "/docs/site": always a clean absolute-looking directory
	IndexFile    string
	NotFoundFile string // "" = plain 404
	HTTPSAck     bool   // admin confirmed the "private repo becomes public" warning
	UpdatedAt    time.Time
}

// Defaults for a repo that never configured Pages; branch is the caller's pick (gh-pages or the default branch).
func Defaults(branch string) Config {
	return Config{Branch: branch, Folder: "/", IndexFile: "index.html", NotFoundFile: "404.html"}
}

// Get returns the stored config (ok=false if the repo never saved one) and whether the instance switch is on.
func Get(ctx context.Context, db user.DBTX, repoID int64) (c Config, ok, instanceOn bool, err error) {
	var en, ack *bool
	var br, fo, ix, nf *string
	var at *time.Time
	err = db.QueryRow(ctx, `SELECT COALESCE((SELECT value='true' FROM settings WHERE key='pages_enabled'), false),
		p.enabled, p.branch, p.folder, p.index_file, p.not_found_file, p.https_ack, p.updated_at
		FROM (SELECT 1) x LEFT JOIN repo_pages p ON p.repo_id=$1`, repoID).Scan(&instanceOn, &en, &br, &fo, &ix, &nf, &ack, &at)
	if err != nil || en == nil {
		return c, false, instanceOn, err
	}
	return Config{*en, *br, *fo, *ix, *nf, *ack, *at}, true, instanceOn, nil
}

// Validate normalises c in place (folder gets a leading slash, names are trimmed) and rejects unusable values.
func (c *Config) Validate() error {
	c.Branch = strings.TrimSpace(c.Branch)
	if git.ValidRef(c.Branch) != nil || strings.HasPrefix(c.Branch, "/") || strings.HasSuffix(c.Branch, "/") {
		return user.InvalidError("source branch is not a valid branch name")
	}
	f := strings.Trim(strings.TrimSpace(c.Folder), "/")
	if f != "" {
		if len(f) > 200 || strings.ContainsAny(f, "\\") {
			return user.InvalidError("folder must be / or a relative directory like /docs")
		}
		for _, seg := range strings.Split(f, "/") {
			if seg == "" || strings.HasPrefix(seg, ".") || hasCtl(seg) {
				return user.InvalidError("folder must be / or a relative directory like /docs (no empty, dot or .. segments)")
			}
		}
	}
	c.Folder = "/" + f
	c.IndexFile, c.NotFoundFile = strings.TrimSpace(c.IndexFile), strings.TrimSpace(c.NotFoundFile)
	if !validFileName(c.IndexFile) || (c.NotFoundFile != "" && !validFileName(c.NotFoundFile)) {
		return user.InvalidError("index and 404 files must be plain file names (no slashes, no leading dot)")
	}
	return nil
}

func validFileName(s string) bool {
	return s != "" && len(s) <= 100 && !strings.ContainsAny(s, "/\\") && !strings.HasPrefix(s, ".") && !hasCtl(s)
}

func hasCtl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// Save validates and upserts the config of repoID. Enabling Pages on a private repo needs ack=true the
// first time (afterwards the stored acknowledgement counts).
func Save(ctx context.Context, db user.DBTX, repoID, userID int64, private bool, c Config, ack bool) error {
	if err := c.Validate(); err != nil {
		return err
	}
	prev, _, _, err := Get(ctx, db, repoID)
	if err != nil {
		return err
	}
	if c.Enabled && private && !prev.HTTPSAck && !ack {
		return user.InvalidError("confirm that the published files will be public even though this repository is private")
	}
	_, err = db.Exec(ctx, `INSERT INTO repo_pages (repo_id, enabled, branch, folder, index_file, not_found_file, https_ack, updated_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (repo_id) DO UPDATE SET enabled=$2, branch=$3, folder=$4, index_file=$5, not_found_file=$6,
		https_ack=repo_pages.https_ack OR $7, updated_at=now(), updated_by=$8`,
		repoID, c.Enabled, c.Branch, c.Folder, c.IndexFile, c.NotFoundFile, ack && private && c.Enabled, userID)
	return err
}
