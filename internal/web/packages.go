package web

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"

	"gitpit/internal/auth"
	"gitpit/internal/registry"
	"gitpit/internal/repo"
	"gitpit/internal/user"
)

// Packages tab: container images pushed to the repo's registry (docs/REGISTRY.md).
func (s *Server) packageRoutes() {
	s.RepoMux.HandleFunc("GET /packages", s.packagesPage)
	s.RepoMux.HandleFunc("GET /packages/{img...}", s.packagesPage)
	s.RepoMux.HandleFunc("POST /packages/delete", s.RequireRepo(repo.Write, s.packagesDelete))
}

// registryHost is host[:port] of the instance URL: the registry name in `docker pull`.
func (s *Server) registryHost() string {
	if u, err := url.Parse(s.Opts.BaseURL); err == nil && u.Host != "" {
		return u.Host
	}
	return strings.TrimRight(s.Opts.BaseURL, "/")
}

// slug is the URL segment of an image page; "_" stands for the repo's default image (no valid
// image path component can be "_").
func slug(img string) string {
	if img == "" {
		return "_"
	}
	return img
}

func (s *Server) imageName(rp *repo.Repo, img string) string {
	n := s.registryHost() + "/" + strings.ToLower(rp.Owner+"/"+rp.Name)
	if img != "" {
		n += "/" + img
	}
	return n
}

func (s *Server) packagesPage(w http.ResponseWriter, r *http.Request) {
	rp, u := RepoFrom(r), auth.UserFrom(r.Context())
	img, one := strings.Trim(r.PathValue("img"), "/"), r.PathValue("img") != ""
	if img == "_" {
		img = ""
	}
	if one {
		if _, _, _, ok := registry.ParseName("o/r/" + img); img != "" && !ok {
			s.NotFound(w, r)
			return
		}
	}
	tags, err := s.Registry.Tags(r.Context(), rp.ID, img, one)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	used, _ := s.Registry.Usage(r.Context(), rp.ID)
	d := map[string]any{"Repo": rp, "Host": s.registryHost(), "Base": s.imageName(rp, ""), "CanWrite": repo.Can(u, rp, repo.Write), "Used": used, "Slug": slug(img)}
	if one {
		if len(tags) == 0 {
			s.NotFound(w, r)
			return
		}
		d["Image"], d["Name"], d["Tags"] = img, s.imageName(rp, img), tags
		s.Render(w, r, 200, "package", Page{Title: "Package " + img, Data: d})
		return
	}
	imgs, err := s.Registry.Images(r.Context(), rp.ID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	type row struct {
		registry.Image
		Name, Slug string
	}
	var rows []row
	for _, i := range imgs {
		rows = append(rows, row{i, s.imageName(rp, i.Path), slug(i.Path)})
	}
	d["Images"] = rows
	s.Render(w, r, 200, "packages", Page{Title: "Packages", Data: d})
}

func (s *Server) packagesDelete(w http.ResponseWriter, r *http.Request, u *user.User, rp *repo.Repo) {
	img, tag := strings.Trim(r.PostFormValue("image"), "/"), r.PostFormValue("tag")
	if img != "" {
		if _, _, _, ok := registry.ParseName("o/r/" + img); !ok {
			s.NotFound(w, r)
			return
		}
	}
	var err error
	if tag != "" {
		err = s.Registry.DeleteTag(r.Context(), rp.ID, img, tag)
	} else {
		err = s.Registry.DeleteImage(r.Context(), rp.ID, img)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.Fail(w, r, err)
		return
	}
	back := "/" + rp.Owner + "/" + rp.Name + "/packages"
	if rest, _ := s.Registry.Tags(r.Context(), rp.ID, img, true); tag != "" && len(rest) > 0 {
		back += "/" + slug(img)
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
