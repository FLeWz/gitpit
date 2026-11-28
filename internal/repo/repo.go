// Package repo is the repo model, its queries, on-disk bare repos and the one
// permission function, Can.
package repo

import (
	"errors"
	"regexp"
	"strings"
	"time"

	"gitpit/internal/user"
)

var ErrNotFound = errors.New("repo not found")

// Repo carries the viewer-specific permission context loaded by Get/ListForUser
// (collaborator level, instance allow_anonymous_read), so Can stays a pure function.
type Repo struct {
	ID                     int64
	OwnerID                int64
	Owner                  string // owner username
	Name                   string
	Description            string
	Website                string   // http(s) URL or ""
	Topics                 []string // lowercase, see TopicRe
	Visibility             string   // "public" | "private"
	DefaultBranch          string
	Archived               bool
	MergeRequestsEnabled   bool
	IssuesEnabled          bool
	AnonymousMergeRequests bool
	AnonModeration         bool   // anonymous MRs wait in pending_review until a writer approves
	MRMergeStrategy        string // "merge" | "squash" | "rebase"
	CreatedAt, UpdatedAt   time.Time
	PushedAt               *time.Time
	ImportStatus           string // none|pending|running|done|failed ("" = none)
	ImportError            string

	CollabUserID int64  // the viewer the next two fields were loaded for (0 = anonymous)
	CollabLevel  string // viewer's collaborator level, "" if none
	AnonRead     bool   // instance setting allow_anonymous_read

	// Filled by Store.LoadHeader for the repo tabs (zero elsewhere).
	ViewerAdmin         bool
	OpenIssues, OpenMRs int
	Releases            int    // published (non-draft) releases
	SettingsTab         string // second path segment under /settings ("" = general)
	ActiveTab           string // set by web.dispatch from the URL: code|issues|mrs|releases|pipelines|search|settings
}

func (r *Repo) Public() bool { return r.Visibility == "public" }

// Importing is true while the bare repo is not usable: queued, running or failed import.
func (r *Repo) Importing() bool {
	return r.ImportStatus == "pending" || r.ImportStatus == "running" || r.ImportStatus == "failed"
}

type Action int

const (
	Read  Action = iota + 1 // view / clone / fetch
	Write                   // push, issues, MRs
	Admin                   // settings, collaborators
	Owner                   // rename, transfer, delete: the owner (or a site admin) only
)

var levelRank = map[string]int{"read": 1, "write": 2, "admin": 3}

// Can is the single permission check. u == nil means anonymous. Archived repos are
// read-only for everyone (Admin/Owner still work so they can be unarchived or deleted).
func Can(u *user.User, r *Repo, a Action) bool {
	if r == nil {
		return false
	}
	if u == nil {
		return a == Read && r.Public() && r.AnonRead
	}
	if u.Disabled {
		return false
	}
	isOwner := u.IsAdmin() || u.ID == r.OwnerID
	rank := 0
	switch {
	case isOwner:
		rank = 3
	case r.CollabUserID == u.ID: // level only counts for the user it was loaded for
		rank = levelRank[r.CollabLevel]
	}
	if rank == 0 && r.Public() {
		rank = 1
	}
	switch a {
	case Read:
		return rank >= 1
	case Write:
		return rank >= 2 && !r.Archived && !r.Importing()
	case Admin:
		return rank >= 3
	case Owner:
		return isOwner
	}
	return false
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

func ValidName(s string) error {
	if !nameRe.MatchString(s) || s == "." || s == ".." || strings.HasSuffix(strings.ToLower(s), ".git") {
		return user.InvalidError("repository name must be 1-100 characters of letters, digits, . - or _, not . or .. and not end in .git")
	}
	return nil
}
