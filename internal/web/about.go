package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"gitpit/internal/auth"
	"gitpit/internal/codenav"
	"gitpit/internal/git"
	"gitpit/internal/repo"
)

// The "About" sidebar of the repo home and /tree/<ref> root (docs/UI.md). Everything is bounded: a constant number
// of DB queries, git work is streamed and cached per commit SHA, and the whole thing runs under one timeout.

const (
	sideTimeout      = 4 * time.Second
	maxLangFiles     = 100000 // more files than this: no language bar
	maxContribScan   = 20000  // commits scanned for contributors
	sideContributors = 8
	sidePackages     = 3
)

type (
	sideTopic struct{ Name, URL string }
	sideLang  struct{ Name, Color, Pct, Width string }
	sideUser  struct {
		Name, URL, Initial string
		Commits            int
	}
	sidePkg struct {
		Name, URL, Pull string
		Tags            int
	}
	sideRel struct {
		Title, Tag, URL, Date string
		Latest, Pre           bool
	}
)

type side struct {
	Desc, Website, WebsiteText  string
	Topics                      []sideTopic
	SettingsURL                 string // "" = viewer is not a repo admin
	Git                         bool   // repo has commits: the rows below need git data
	ReadmeURL, ReadmeName       string
	License, LicenseURL         string // License "" with LicenseURL set = unknown text
	ActivityURL, Branch         string
	Commits                     int
	Rel                         *sideRel
	RelCount, MoreRel, MorePkgs int
	RelURL, NewRelURL           string
	Pkgs                        []sidePkg
	PkgCount                    int
	PkgURL                      string
	Contribs                    []sideUser
	MoreContribs, ContribTotal  int
	Langs                       []sideLang
	LangNote                    string
	PagesURL                    string // "" = Pages not live
}

type langResult struct {
	Shares []codenav.LangShare
	TooBig bool
}
type contribResult struct {
	Top   []git.Contributor
	Total int
}

var (
	langCache    = newMemo[langResult](512)
	licenseCache = newMemo[string](512)
	contribCache = newMemo[contribResult](512)
	countCache   = newMemo[int](512)
)

func pct(tenths int) string { return fmt.Sprintf("%d.%d", tenths/10, tenths%10) }

// sidebar builds the sidebar for b.ref. es are the root tree entries and readme the README path ("" = none);
// both are ignored (and no git work is done) for an empty repo (b.ref == "").
func (b *bctx) sidebar(r *http.Request, es []git.TreeEntry, readme string) *side {
	ctx, cancel := context.WithTimeout(r.Context(), sideTimeout)
	defer cancel()
	rp := b.rp
	s := &side{Desc: rp.Description, Website: rp.Website, Git: b.ref != "", Branch: b.ref,
		ActivityURL: b.base + "/commits/" + escPath(b.ref), RelURL: b.base + "/releases", PkgURL: b.base + "/packages",
		NewRelURL: b.base + "/releases/new", RelCount: rp.Releases}
	if rp.ViewerAdmin {
		s.SettingsURL = b.base + "/settings"
	}
	s.PagesURL = b.s.pagesURL(r, rp)
	if !repo.Can(auth.UserFrom(r.Context()), rp, repo.Write) {
		s.NewRelURL = ""
	}
	if u, err := url.Parse(rp.Website); err == nil && rp.Website != "" {
		s.WebsiteText = strings.TrimSuffix(u.Host+u.Path, "/")
	}
	for _, t := range rp.Topics {
		s.Topics = append(s.Topics, sideTopic{t, "/search?q=topic:" + t + "&type=repos"})
	}
	var wg sync.WaitGroup
	var contribs contribResult
	run := func(f func()) { wg.Add(1); go func() { defer wg.Done(); f() }() }
	if s.Git {
		if readme != "" {
			s.ReadmeURL, s.ReadmeName = b.url("blob", readme), readme
		}
		sha, err := b.g.ResolveRef(ctx, b.ref)
		if err == nil {
			run(func() { s.Commits = b.commitCount(ctx, sha) })
			run(func() { contribs = b.contributors(ctx, sha) })
			run(func() { b.languages(ctx, s, sha) })
			run(func() { b.license(ctx, s, es) })
		}
	}
	run(func() {
		if rel, err := b.s.Releases.Newest(ctx, rp.ID); err == nil {
			v := &sideRel{Title: rel.Title, Tag: rel.Tag, URL: tagURL(rp, rel.Tag), Pre: rel.Prerelease, Latest: !rel.Prerelease}
			if v.Title == "" {
				v.Title = rel.Tag
			}
			if rel.PublishedAt != nil {
				v.Date = rel.PublishedAt.Format("Jan 2, 2006")
			}
			s.Rel = v
		}
	})
	run(func() {
		if imgs, n, err := b.s.Registry.Summary(ctx, rp.ID, sidePackages); err == nil {
			s.PkgCount = n
			for _, i := range imgs {
				name := b.s.imageName(rp, i.Path)
				s.Pkgs = append(s.Pkgs, sidePkg{Name: strings.TrimPrefix(name, b.s.registryHost()+"/"), URL: b.base + "/packages/" + slug(i.Path), Pull: "docker pull " + name + ":" + i.Tag, Tags: i.Tags})
			}
		}
	})
	wg.Wait()
	s.MoreRel, s.MorePkgs = max(0, s.RelCount-1), max(0, s.PkgCount-len(s.Pkgs))
	b.fillContributors(ctx, s, contribs)
	return s
}

func (b *bctx) key(sha, kind string) string { return b.g.Dir + "\x00" + sha + "\x00" + kind }

func (b *bctx) commitCount(ctx context.Context, sha string) int {
	k := b.key(sha, "count")
	if n, ok := countCache.get(k); ok {
		return n
	}
	n, err := b.g.CountCommits(ctx, sha)
	if err != nil {
		return 0
	}
	countCache.put(k, n)
	return n
}

func (b *bctx) languages(ctx context.Context, s *side, sha string) {
	k := b.key(sha, "langs")
	res, ok := langCache.get(k)
	if !ok {
		bytes, n := map[string]int64{}, 0
		err := b.g.WalkBlobs(ctx, sha, func(f git.TreeFile) error {
			if n++; n > maxLangFiles {
				return errTooBig
			}
			if name, _, ok := codenav.LangOf(f.Path); ok {
				bytes[name] += f.Size
			}
			return nil
		})
		switch {
		case errors.Is(err, errTooBig):
			res = langResult{TooBig: true}
		case err != nil:
			return // timeout or git failure: show nothing, cache nothing
		default:
			res = langResult{Shares: codenav.LangShares(bytes, 6)}
		}
		langCache.put(k, res)
	}
	if res.TooBig {
		s.LangNote = "Language statistics are skipped for repositories with more than 100,000 files."
	}
	for _, l := range res.Shares {
		s.Langs = append(s.Langs, sideLang{Name: l.Name, Color: l.Color, Pct: pct(l.Tenths), Width: pct(l.Tenths)})
	}
}

var errTooBig = errors.New("too many files")

func (b *bctx) license(ctx context.Context, s *side, es []git.TreeEntry) {
	for _, e := range es {
		if e.Type != "blob" || !licenseFiles[strings.ToLower(e.Name)] {
			continue
		}
		k := b.key(e.SHA, "license")
		name, ok := licenseCache.get(k)
		if !ok {
			rc, _, bin, err := b.g.Blob(ctx, b.ref, e.Name)
			if err != nil {
				return
			}
			data, _ := io.ReadAll(io.LimitReader(rc, 64<<10))
			rc.Close()
			if !bin {
				name = detectLicense(string(data))
			}
			licenseCache.put(k, name)
		}
		s.License, s.LicenseURL = name, b.url("blob", e.Name)
		return
	}
}

func (b *bctx) contributors(ctx context.Context, sha string) contribResult {
	k := b.key(sha, "contrib")
	if c, ok := contribCache.get(k); ok {
		return c
	}
	all, err := b.g.Contributors(ctx, sha, maxContribScan)
	if err != nil {
		return contribResult{}
	}
	c := contribResult{Top: all[:min(len(all), sideContributors)], Total: len(all)}
	contribCache.put(k, c)
	return c
}

// fillContributors links an avatar to /<username> when the author's email (or name) matches a Gitpit user: one query
// for all shown authors. Emails never reach the HTML.
func (b *bctx) fillContributors(ctx context.Context, s *side, c contribResult) {
	if len(c.Top) == 0 {
		return
	}
	var emails, names []string
	for _, a := range c.Top {
		emails, names = append(emails, strings.ToLower(a.Email)), append(names, strings.ToLower(a.Name))
	}
	byEmail, byName := map[string]string{}, map[string]string{}
	if rows, err := b.s.Pool.Query(ctx, `SELECT username, lower(email) FROM users WHERE NOT disabled AND (lower(email)=ANY($1) OR lower(username)=ANY($2))`, emails, names); err == nil {
		for rows.Next() {
			var u, e string
			if rows.Scan(&u, &e) == nil {
				byEmail[e], byName[strings.ToLower(u)] = u, u
			}
		}
		rows.Close()
	}
	for _, a := range c.Top {
		v := sideUser{Name: a.Name, Initial: initial(a.Name), Commits: a.Commits}
		u := byEmail[strings.ToLower(a.Email)]
		if u == "" {
			u = byName[strings.ToLower(a.Name)]
		}
		if u != "" {
			v.URL = "/" + u
		}
		s.Contribs = append(s.Contribs, v)
	}
	s.ContribTotal, s.MoreContribs = c.Total, max(0, c.Total-len(c.Top))
}
