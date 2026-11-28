package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"gitpit/internal/auth"
	"gitpit/internal/git"
	"gitpit/internal/repo"
)

// Browse pages: add one with s.RepoMux.HandleFunc("GET /x/{rest...}", s.browse(h)) in browseRoutes;
// h gets a *bctx with the resolved ref/path already validated (404 otherwise).

const maxHighlight = 1 << 20 // files above this (or binary) are not highlighted

type crumb struct{ Name, URL string }

// bctx is one resolved browse request.
type bctx struct {
	s    *Server
	rp   *repo.Repo
	g    git.Repo
	ref  string // as written in the URL
	kind string // branch, tag or sha
	path string
	refs []git.Ref
	base string // /owner/name
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// splitRef splits "<ref>/<path>" where ref may contain slashes: the longest existing
// branch/tag prefix wins, then a leading sha.
func splitRef(ctx context.Context, g git.Repo, refs []git.Ref, rest string) (ref, kind, p string, ok bool) {
	for _, r := range refs {
		if (rest == r.Name || strings.HasPrefix(rest, r.Name+"/")) && len(r.Name) > len(ref) {
			ref, kind = r.Name, r.Kind
		}
	}
	if ref == "" {
		first, _, _ := strings.Cut(rest, "/")
		if !shaRe.MatchString(first) {
			return "", "", "", false
		}
		if _, err := g.ResolveRef(ctx, first); err != nil {
			return "", "", "", false
		}
		ref, kind = first, "sha"
	}
	return ref, kind, strings.Trim(strings.TrimPrefix(rest, ref), "/"), true
}

// browse resolves {rest...} into ref+path; withPath=false means the whole rest is the ref.
func (s *Server) browse(withPath bool, h func(*bctx, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rp := RepoFrom(r)
		b := &bctx{s: s, rp: rp, g: s.Repos.Git(rp), base: "/" + rp.Owner + "/" + rp.Name}
		var err error
		if b.refs, err = b.g.Refs(r.Context()); err != nil {
			s.Fail(w, r, err)
			return
		}
		var ok bool
		b.ref, b.kind, b.path, ok = splitRef(r.Context(), b.g, b.refs, r.PathValue("rest"))
		if !ok || (!withPath && b.path != "") {
			s.NotFound(w, r)
			return
		}
		h(b, w, r)
	}
}

// fail maps git errors: not found/invalid -> 404, rest -> 500.
func (b *bctx) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, git.ErrNotFound) || errors.Is(err, git.ErrInvalid) {
		b.s.NotFound(w, r)
		return
	}
	b.s.Fail(w, r, err)
}

func esc(s string) string { return url.PathEscape(s) }

// escPath escapes each segment but keeps the slashes (refs and paths contain them).
func escPath(p string) string {
	parts := strings.Split(p, "/")
	for i := range parts {
		parts[i] = esc(parts[i])
	}
	return strings.Join(parts, "/")
}

func (b *bctx) url(kind, p string) string {
	u := b.base + "/" + kind + "/" + escPath(b.ref)
	if p != "" {
		u += "/" + escPath(p)
	}
	return u
}

// crumbs: repo root, then one entry per path segment. Only the last segment may be a
// file (kind = blob/blame); every parent is a directory and must link to tree.
func (b *bctx) crumbs(kind string) []crumb {
	out := []crumb{{b.rp.Name, b.url("tree", "")}}
	segs := strings.Split(strings.Trim(b.path, "/"), "/")
	for i, seg := range segs {
		if seg == "" {
			continue
		}
		k := "tree"
		if i == len(segs)-1 {
			k = kind
		}
		out = append(out, crumb{seg, b.url(k, strings.Join(segs[:i+1], "/"))})
	}
	return out
}

// page is the data shared by all browse templates.
func (b *bctx) page(r *http.Request, nav string, extra map[string]any) map[string]any {
	var branches, tags []git.Ref
	for _, x := range b.refs {
		if x.Kind == "branch" {
			branches = append(branches, x)
		} else {
			tags = append(tags, x)
		}
	}
	ref := b.ref
	if ref == "" {
		ref = b.rp.DefaultBranch
	}
	d := map[string]any{"Repo": b.rp, "Ref": ref, "RefURL": escPath(ref), "Path": b.path, "Base": b.base, "Nav": nav,
		"CanAdmin": repo.Can(auth.UserFrom(r.Context()), b.rp, repo.Admin),
		"Branches": branches, "Tags": tags, "Crumbs": b.crumbs("tree")}
	for k, v := range extra {
		d[k] = v
	}
	return d
}

type refOpt struct {
	Name, URL string
	Sel       bool
}

// refSelect: the selector lists refs; picking one goes to <what>/<ref>.
func (b *bctx) refSelect(what string) []refOpt {
	var out []refOpt
	for _, x := range b.refs {
		out = append(out, refOpt{x.Kind + ": " + x.Name, b.base + "/" + what + "/" + escPath(x.Name), x.Name == b.ref})
	}
	return out
}

func (s *Server) browseRoutes() {
	m := s.RepoMux
	m.HandleFunc("GET /{$}", s.repoHome)
	m.HandleFunc("GET /tree/{rest...}", s.browse(true, (*bctx).tree))
	m.HandleFunc("GET /blob/{rest...}", s.browse(true, (*bctx).blob))
	m.HandleFunc("GET /tree-fragment/{rest...}", s.browse(true, (*bctx).treeFragment))
	m.HandleFunc("GET /raw/{rest...}", s.browse(true, (*bctx).raw))
	m.HandleFunc("GET /blame/{rest...}", s.browse(true, (*bctx).blame))
	m.HandleFunc("GET /commits/{rest...}", s.browse(false, (*bctx).commits))
	m.HandleFunc("GET /commit/{sha}", s.commit)
	m.HandleFunc("GET /branches", s.refsPage("Branches", "branch"))
	m.HandleFunc("GET /tags", s.refsPage("Tags", "tag"))
	m.HandleFunc("GET /compare/{$}", s.compareForm)
	m.HandleFunc("GET /compare/{spec...}", s.compare)
	s.Mux.HandleFunc("GET /static/chroma.css", serveChromaCSS)
}

// repoHome: default-branch tree + README, clone URLs; empty repos get push instructions.
func (s *Server) repoHome(w http.ResponseWriter, r *http.Request) {
	rp := RepoFrom(r)
	b := &bctx{s: s, rp: rp, g: s.Repos.Git(rp), base: "/" + rp.Owner + "/" + rp.Name}
	var err error
	if b.refs, err = b.g.Refs(r.Context()); err != nil {
		s.Fail(w, r, err)
		return
	}
	clone := s.Opts.BaseURL + b.base + ".git"
	home := map[string]any{"Home": true, "Empty": len(b.refs) == 0, "HTTPURL": clone,
		"SSHURL": "ssh://git@" + s.Opts.SSHHost + ":" + s.Opts.SSHPort + b.base + ".git"}
	if len(b.refs) == 0 {
		home["Side"] = b.sidebar(r, nil, "")
		s.Render(w, r, 200, "browse_tree", Page{Title: rp.Owner + "/" + rp.Name, Data: b.page(r, "code", home)})
		return
	}
	// the configured default branch may not exist (yet): fall back to the first ref
	b.ref, b.kind = b.refs[0].Name, b.refs[0].Kind
	for _, x := range b.refs {
		if x.Kind == "branch" && x.Name == rp.DefaultBranch {
			b.ref, b.kind = x.Name, x.Kind
		}
	}
	b.treeWith(w, r, home)
}

func (b *bctx) tree(w http.ResponseWriter, r *http.Request) { b.treeWith(w, r, nil) }

func (b *bctx) treeWith(w http.ResponseWriter, r *http.Request, extra map[string]any) {
	ctx := r.Context()
	es, err := b.g.ListTree(ctx, b.ref, b.path)
	if err != nil {
		b.fail(w, r, err)
		return
	}
	last, err := b.g.LastCommitForPaths(ctx, b.ref, b.path)
	if err != nil {
		b.fail(w, r, err)
		return
	}
	type row struct {
		Name, URL string
		Dir       bool
		Size      int64
		Commit    *git.Commit
	}
	rows := make([]row, 0, len(es))
	for _, e := range es {
		p := path.Join(b.path, e.Name)
		x := row{Name: e.Name, Dir: e.Type == "tree", Size: e.Size}
		switch e.Type {
		case "tree":
			x.URL = b.url("tree", p)
		case "blob":
			x.URL = b.url("blob", p)
		}
		if c, ok := last[e.Name]; ok {
			x.Commit = &c
		}
		rows = append(rows, x)
	}
	d := b.page(r, "code", map[string]any{"Rows": rows, "RefSelect": b.refSelect("tree"), "RefKind": b.kind,
		"CommitsURL": b.url("commits", "")})
	if latest, err := b.g.Log(ctx, b.ref, b.path, 0, 1); err == nil && len(latest) == 1 {
		d["Latest"] = latest[0]
	}
	var readmePath string
	if rd, err := b.g.ReadmeFinder(ctx, b.ref, b.path); err == nil {
		readmePath = rd
		if rc, size, bin, err := b.g.Blob(ctx, b.ref, rd); err == nil {
			data, _ := io.ReadAll(io.LimitReader(rc, 512<<10))
			rc.Close()
			if !bin && size > 0 {
				d["ReadmeName"], d["Readme"] = path.Base(rd), b.renderReadme(rd, data)
			}
		}
	}
	for k, v := range extra {
		d[k] = v
	}
	if b.path == "" { // repo home and /tree/<ref> root get the About sidebar
		d["Side"] = b.sidebar(r, es, readmePath)
	}
	title := b.rp.Owner + "/" + b.rp.Name
	if b.path != "" {
		title = b.path + " · " + title
	}
	b.s.Render(w, r, 200, "browse_tree", Page{Title: title, Data: d})
}

func (b *bctx) commits(w http.ResponseWriter, r *http.Request) {
	const per = 30
	page := max(1, atoi(r.URL.Query().Get("page")))
	fpath := r.URL.Query().Get("path") // optional file/dir history; Log validates it
	cs, err := b.g.Log(r.Context(), b.ref, fpath, (page-1)*per, per+1)
	if err != nil {
		b.fail(w, r, err)
		return
	}
	more := len(cs) > per
	cs = cs[:min(len(cs), per)]
	d := b.page(r, "commits", map[string]any{"Commits": cs, "RefSelect": b.refSelect("commits"), "RefKind": b.kind,
		"Prev": page - 1, "Next": page + 1, "More": more, "Page": page, "CommitsURL": b.url("commits", ""), "Path": fpath})
	b.s.Render(w, r, 200, "browse_commits", Page{Title: "Commits · " + b.rp.Owner + "/" + b.rp.Name, Data: d})
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// refsPage lists branches or tags.
func (s *Server) refsPage(title, kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rp := RepoFrom(r)
		b := &bctx{s: s, rp: rp, g: s.Repos.Git(rp), base: "/" + rp.Owner + "/" + rp.Name}
		refs, err := b.g.Refs(r.Context())
		if err != nil {
			s.Fail(w, r, err)
			return
		}
		var list []git.Ref
		for _, x := range refs {
			if x.Kind == kind {
				list = append(list, x)
			}
		}
		b.refs = refs
		prot := map[string]bool{}
		if rules, err := repo.ListProtections(r.Context(), s.Repos.DB, rp.ID); err == nil && kind == "branch" {
			for _, x := range list {
				for _, ru := range rules {
					prot[x.Name] = prot[x.Name] || ru.Match(x.Name)
				}
			}
		}
		u := auth.UserFrom(r.Context())
		rel := map[string]bool{}
		if kind == "tag" {
			if rel, err = s.Releases.Tags(r.Context(), rp.ID, canDrafts(u, rp)); err != nil {
				s.Fail(w, r, err)
				return
			}
		}
		d := b.page(r, kind, map[string]any{"Title": title, "List": list, "Kind": kind, "Protected": prot, "Rel": rel, "CanWrite": repo.Can(u, rp, repo.Write)})
		s.Render(w, r, 200, "browse_refs", Page{Title: title + " · " + rp.Owner + "/" + rp.Name, Data: d})
	}
}
