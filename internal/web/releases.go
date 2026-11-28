package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gitpit/internal/auth"
	"gitpit/internal/git"
	"gitpit/internal/issue"
	"gitpit/internal/release"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

func (s *Server) releaseRoutes() {
	m := s.RepoMux
	w := func(h releaseHandler) http.HandlerFunc { return s.RequireRepo(repo.Write, h) }
	m.HandleFunc("GET /releases", s.relRead(s.relList))
	m.HandleFunc("GET /releases/new", w(s.relNewForm))
	m.HandleFunc("POST /releases", w(s.relCreate))
	m.HandleFunc("GET /releases/latest", s.relRead(s.relLatest))
	m.HandleFunc("GET /releases/tag/{tag...}", s.relRead(s.relView))
	m.HandleFunc("POST /releases/tag/{tag...}", w(s.relUpload)) // .../<tag>/assets
	m.HandleFunc("GET /releases/edit/{tag...}", w(s.relEditForm))
	m.HandleFunc("POST /releases/edit/{tag...}", w(s.relUpdate))
	m.HandleFunc("POST /releases/delete/{tag...}", w(s.relDelete))
	m.HandleFunc("POST /releases/asset-delete/{id}", w(s.relAssetDelete))
	m.HandleFunc("GET /releases/download/{rest...}", s.relRead(s.relDownload))
	m.HandleFunc("GET /archive/{ref...}", s.archive)
}

type releaseHandler func(http.ResponseWriter, *http.Request, *user.User, *repo.Repo)

// relRead: the dispatcher already checked Read on the repo.
func (s *Server) relRead(h releaseHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { h(w, r, auth.UserFrom(r.Context()), RepoFrom(r)) }
}

// ---- token-authenticated upload: curl -u user:PAT -F file=@x https://host/<o>/<r>/releases/tag/<tag>/assets

var (
	relPath    = regexp.MustCompile(`^/[^/]+/[^/]+/releases(/|$)`)
	uploadPath = regexp.MustCompile(`^/[^/]+/[^/]+/releases/tag/.+/assets$`)
)

const bodyCap = release.MaxAssetSize + 1<<20

// releaseGate (outside auth.Middleware) caps release POST bodies and lets Basic auth (PAT with repo:write,
// or account password, per-IP limited like git over HTTP) authenticate the asset upload. Requests without a
// session cookie skip CSRF in auth.Middleware, so token callers need none; a cookie still requires it.
func (s *Server) releaseGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !relPath.MatchString(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, bodyCap)
		if name, tok, ok := r.BasicAuth(); ok && uploadPath.MatchString(r.URL.Path) {
			u, scopes, err := auth.AuthenticatePAT(r.Context(), s.Pool, name, tok)
			if errors.Is(err, auth.ErrBadCredentials) {
				if !s.limit.Allow("basic:" + s.ClientIP(r)) {
					http.Error(w, "too many authentication attempts", http.StatusTooManyRequests)
					return
				}
				u, err = auth.Login(r.Context(), s.Pool, name, tok)
				scopes = []string{"repo:write"}
			}
			switch {
			case errors.Is(err, auth.ErrBadCredentials):
				w.Header().Set("WWW-Authenticate", `Basic realm="Gitpit", charset="UTF-8"`)
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			case err != nil:
				s.Fail(w, r, err)
				return
			case !slices.Contains(scopes, "repo:write"):
				http.Error(w, "token lacks scope repo:write", http.StatusForbidden)
				return
			}
			r = r.WithContext(auth.WithUser(r.Context(), u))
		}
		next.ServeHTTP(w, r)
	})
}

// ---- views

type assetView struct {
	*release.Asset
	URL string
}

type relView struct {
	*release.Release
	HTML                                 template.HTML
	Files                                []assetView
	Latest                               bool
	URL, TagURL, ZipURL, TgzURL, EditURL string
}

func tagURL(rp *repo.Repo, tag string) string { return repoURL(rp, "/releases/tag/"+escPath(tag)) }

func (s *Server) relViews(rp *repo.Repo, rels []*release.Release, latest int64) []relView {
	out := make([]relView, len(rels))
	for i, x := range rels {
		v := relView{Release: x, HTML: issue.RenderMarkdownIn(x.Body, repoURL(rp, "/issues")), Latest: x.ID == latest,
			URL: tagURL(rp, x.Tag), TagURL: repoURL(rp, "/tree/"+escPath(x.Tag)),
			ZipURL: repoURL(rp, "/archive/"+escPath(x.Tag)+".zip"), TgzURL: repoURL(rp, "/archive/"+escPath(x.Tag)+".tar.gz"),
			EditURL: repoURL(rp, "/releases/edit/"+escPath(x.Tag))}
		for _, a := range x.Assets {
			v.Files = append(v.Files, assetView{a, repoURL(rp, "/releases/download/"+escPath(x.Tag)+"/"+url.PathEscape(a.Name))})
		}
		out[i] = v
	}
	return out
}

// canDrafts: drafts are for writers (admins keep access on archived repos).
func canDrafts(u *user.User, rp *repo.Repo) bool {
	return repo.Can(u, rp, repo.Write) || repo.Can(u, rp, repo.Admin)
}

func (s *Server) relFail(w http.ResponseWriter, r *http.Request, err error) bool {
	switch msg, ok := inputErr(err); {
	case err == nil:
		return false
	case errors.Is(err, release.ErrNotFound):
		s.NotFound(w, r)
	case ok:
		s.Render(w, r, http.StatusUnprocessableEntity, "error", Page{Title: "Invalid input", Error: msg})
	default:
		s.Fail(w, r, err)
	}
	return true
}

// load finds the release for tag; drafts look missing to non-writers.
func (s *Server) relLoad(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo, tag string) *release.Release {
	rel, err := s.Releases.Get(r.Context(), rp.ID, tag)
	if err == nil && rel.Draft && !canDrafts(u, rp) {
		err = release.ErrNotFound
	}
	if s.relFail(w, r, err) {
		return nil
	}
	return rel
}

func (s *Server) relList(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	res, err := s.Releases.List(r.Context(), rp.ID, canDrafts(u, rp), page)
	if s.relFail(w, r, err) {
		return
	}
	base := repoURL(rp, "/releases")
	s.Render(w, r, 200, "releases", Page{Title: "Releases · " + rp.Owner + "/" + rp.Name, Data: map[string]any{
		"Repo": rp, "Releases": s.relViews(rp, res.Releases, res.LatestID), "CanWrite": u != nil && repo.Can(u, rp, repo.Write),
		"HasNext": res.HasNext, "Page": res.Page, "PrevURL": base + "?page=" + strconv.Itoa(res.Page-1), "NextURL": base + "?page=" + strconv.Itoa(res.Page+1)}})
}

func (s *Server) relView(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	rel := s.relLoad(w, r, u, rp, r.PathValue("tag"))
	if rel == nil {
		return
	}
	var latest int64
	if l, err := s.Releases.Latest(r.Context(), rp.ID); err == nil {
		latest = l.ID
	}
	s.Render(w, r, 200, "releases", Page{Title: rel.Title + " · " + rp.Owner + "/" + rp.Name, Data: map[string]any{
		"Repo": rp, "Releases": s.relViews(rp, []*release.Release{rel}, latest), "Single": true, "CanWrite": u != nil && repo.Can(u, rp, repo.Write)}})
}

func (s *Server) relLatest(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	rel, err := s.Releases.Latest(r.Context(), rp.ID)
	if !s.relFail(w, r, err) {
		http.Redirect(w, r, tagURL(rp, rel.Tag), http.StatusSeeOther)
	}
}

// ---- forms

type relForm struct {
	Tag, Target, Title, Body string
	Existing, Draft, Pre     bool
}

func formOf(r *http.Request) relForm {
	return relForm{Tag: strings.TrimSpace(r.PostFormValue("tag")), Target: strings.TrimSpace(r.PostFormValue("target")), Title: r.PostFormValue("title"),
		Body: r.PostFormValue("body"), Existing: r.PostFormValue("existing") != "", Draft: r.PostFormValue("draft") != "", Pre: r.PostFormValue("prerelease") != ""}
}

func (s *Server) relFormPage(w http.ResponseWriter, r *http.Request, status int, rp *repo.Repo, f relForm, rel *release.Release, errMsg string) {
	d := map[string]any{"Repo": rp, "F": f, "Edit": rel != nil, "Rel": rel}
	if rel != nil {
		d["Files"] = s.relViews(rp, []*release.Release{rel}, 0)[0].Files
		d["URL"] = tagURL(rp, rel.Tag)
	} else if refs, err := s.Repos.Git(rp).Refs(r.Context()); err == nil {
		var branches, tags []string
		for _, x := range refs {
			if x.Kind == "branch" {
				branches = append(branches, x.Name)
			} else {
				tags = append(tags, x.Name)
			}
		}
		d["Branches"], d["Tags"] = branches, tags
	}
	title := "New release"
	if rel != nil {
		title = "Edit release " + rel.Tag
	}
	s.Render(w, r, status, "release_form", Page{Title: title, Error: errMsg, Data: d})
}

func (s *Server) relNewForm(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	q := r.URL.Query()
	s.relFormPage(w, r, 200, rp, relForm{Tag: q.Get("tag"), Existing: q.Get("existing") != "", Target: rp.DefaultBranch}, nil, "")
}

func (s *Server) relEditForm(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	if rel := s.relLoad(w, r, u, rp, r.PathValue("tag")); rel != nil {
		s.relFormPage(w, r, 200, rp, relForm{Tag: rel.Tag, Title: rel.Title, Body: rel.Body, Draft: rel.Draft, Pre: rel.Prerelease}, rel, "")
	}
}

func (s *Server) relCreate(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	f := formOf(r)
	rel, err := s.Releases.Create(r.Context(), rp, u.ID, release.Input{Tag: f.Tag, Target: f.Target, Title: f.Title, Body: f.Body,
		UseExisting: f.Existing, Draft: f.Draft, Prerelease: f.Pre})
	if msg, ok := inputErr(err); ok {
		s.relFormPage(w, r, http.StatusUnprocessableEntity, rp, f, nil, msg)
		return
	}
	if s.relFail(w, r, err) {
		return
	}
	if _, err := s.uploadAll(r, rel, u); s.relFail(w, r, err) { // release exists already; the user can retry on its edit page
		return
	}
	http.Redirect(w, r, tagURL(rp, rel.Tag), http.StatusSeeOther)
}

func (s *Server) relUpdate(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	rel := s.relLoad(w, r, u, rp, r.PathValue("tag"))
	if rel == nil {
		return
	}
	f := formOf(r)
	if err := s.Releases.Update(r.Context(), rel, release.Input{Title: f.Title, Body: f.Body, Draft: f.Draft, Prerelease: f.Pre}); s.relFail(w, r, err) {
		return
	}
	if _, err := s.uploadAll(r, rel, u); s.relFail(w, r, err) {
		return
	}
	http.Redirect(w, r, tagURL(rp, rel.Tag), http.StatusSeeOther)
}

func (s *Server) relDelete(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	rel := s.relLoad(w, r, u, rp, r.PathValue("tag"))
	if rel == nil {
		return
	}
	if err := s.Releases.Delete(r.Context(), rp, rel, r.PostFormValue("delete_tag") != ""); s.relFail(w, r, err) {
		return
	}
	http.Redirect(w, r, repoURL(rp, "/releases"), http.StatusSeeOther)
}

func (s *Server) relAssetDelete(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if s.relFail(w, r, s.Releases.DeleteAsset(r.Context(), rp.ID, id)) {
		return
	}
	dest := repoURL(rp, "/releases")
	if tag := r.PostFormValue("tag"); release.ValidTag(tag) == nil {
		dest = repoURL(rp, "/releases/edit/"+escPath(tag))
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

// ---- uploads

// eachUpload feeds fn every uploaded file: from the form auth.Middleware already parsed (cookie sessions
// need their CSRF field read), from a streamed multipart body, or the raw body named by ?name=.
func eachUpload(r *http.Request, fn func(name, ctype string, body io.Reader) error) error {
	if mf := r.MultipartForm; mf != nil {
		for _, fhs := range mf.File {
			for _, fh := range fhs {
				f, err := fh.Open()
				if err != nil {
					return err
				}
				err = fn(fh.Filename, fh.Header.Get("Content-Type"), f)
				f.Close()
				if err != nil {
					return err
				}
			}
		}
		return nil
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt == "multipart/form-data" {
		mr, err := r.MultipartReader()
		if err != nil {
			return user.InvalidError("malformed multipart body")
		}
		for {
			p, err := mr.NextPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if p.FileName() == "" {
				continue
			}
			name := p.FileName()
			if q := r.URL.Query().Get("name"); q != "" {
				name = q
			}
			if err := fn(name, p.Header.Get("Content-Type"), p); err != nil {
				return err
			}
		}
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		return user.InvalidError("send multipart form data, or a raw body with ?name=<file name>")
	}
	return fn(name, "", r.Body)
}

func (s *Server) uploadAll(r *http.Request, rel *release.Release, u *user.User) (out []*release.Asset, err error) {
	err = eachUpload(r, func(name, ctype string, body io.Reader) error {
		a, err := s.Releases.AddAsset(r.Context(), rel, u.ID, name, ctype, body)
		if a != nil {
			out = append(out, a)
		}
		return err
	})
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		err = user.InvalidError("upload is too large")
	}
	return out, err
}

// relUpload is POST /releases/tag/<tag>/assets (browser form or curl with Basic auth).
func (s *Server) relUpload(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	tag, ok := strings.CutSuffix(r.PathValue("tag"), "/assets")
	if !ok {
		s.NotFound(w, r)
		return
	}
	rel := s.relLoad(w, r, u, rp, tag)
	if rel == nil {
		return
	}
	assets, err := s.uploadAll(r, rel, u)
	if auth.SessionFrom(r.Context()) != nil { // browser
		if !s.relFail(w, r, err) {
			http.Redirect(w, r, repoURL(rp, "/releases/edit/"+escPath(tag)), http.StatusSeeOther)
		}
		return
	}
	if msg, ok := inputErr(err); ok {
		http.Error(w, msg, http.StatusUnprocessableEntity)
		return
	} else if err != nil {
		s.relFail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	type outAsset struct {
		Name   string `json:"name"`
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}
	list := []outAsset{}
	for _, a := range assets {
		list = append(list, outAsset{a.Name, a.Size, a.SHA256})
	}
	json.NewEncoder(w).Encode(list)
}

// attachment builds a Content-Disposition value that cannot be broken out of by the file name.
func attachment(name string) string {
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' || r == '/' {
			return '_'
		}
		return r
	}, name)
	if v := mime.FormatMediaType("attachment", map[string]string{"filename": name}); v != "" {
		return v
	}
	return "attachment"
}

func (s *Server) relDownload(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	rest := r.PathValue("rest")
	i := strings.LastIndex(rest, "/")
	if i < 0 {
		s.NotFound(w, r)
		return
	}
	rel := s.relLoad(w, r, u, rp, rest[:i])
	if rel == nil {
		return
	}
	a, f, err := s.Releases.OpenAsset(r.Context(), rel, rest[i+1:], r.Method == http.MethodGet && r.Header.Get("Range") == "")
	if s.relFail(w, r, err) {
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", a.ContentType)
	h.Set("Content-Disposition", attachment(a.Name))
	h.Set("Cache-Control", "private")
	http.ServeContent(w, r, "", a.CreatedAt, f)
}

// archive serves GET /archive/<ref>.zip|.tar.gz: git archive of a branch, tag or commit, streamed.
func (s *Server) archive(w http.ResponseWriter, r *http.Request) {
	rp := RepoFrom(r)
	ref, format := r.PathValue("ref"), ""
	for _, ext := range []string{"zip", "tar.gz"} {
		if x, ok := strings.CutSuffix(ref, "."+ext); ok {
			ref, format = x, ext
		}
	}
	g := s.Repos.Git(rp)
	sha, err := archiveRef(r.Context(), g, ref, format)
	if err != nil {
		s.NotFound(w, r)
		return
	}
	safe := strings.ReplaceAll(ref, "/", "-")
	ctype := "application/zip"
	if format == "tar.gz" {
		ctype = "application/gzip"
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Disposition", attachment(rp.Name+"-"+safe+"."+format))
	if r.Method == http.MethodHead {
		return
	}
	rc, err := g.Archive(r.Context(), format, rp.Name+"-"+safe+"/", sha)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	defer rc.Close()
	io.Copy(w, rc) // headers are out: a git failure now just truncates the stream
}

func archiveRef(ctx context.Context, g git.Repo, ref, format string) (string, error) {
	if format == "" {
		return "", git.ErrInvalid
	}
	sha, err := g.ResolveRef(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("archive %q: %w", ref, err)
	}
	return sha, nil
}
