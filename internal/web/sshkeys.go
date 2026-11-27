package web

import (
	"net/http"
	"strconv"

	"gitpit/internal/auth"
	"gitpit/internal/user"
)

func (s *Server) sshKeyRoutes() {
	s.Mux.HandleFunc("GET /settings/ssh-keys", s.RequireUser(func(w http.ResponseWriter, r *http.Request, u *user.User) {
		s.sshKeysRender(w, r, u, Page{Title: "SSH keys"})
	}))
	s.Mux.HandleFunc("POST /settings/ssh-keys", s.RequireUser(s.sshKeyAdd))
	s.Mux.HandleFunc("POST /settings/ssh-keys/{id}/delete", s.RequireUser(s.sshKeyDelete))
}

func (s *Server) sshKeysRender(w http.ResponseWriter, r *http.Request, u *user.User, p Page) {
	keys, err := auth.ListSSHKeys(r.Context(), s.Pool, u.ID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	p.Data = keys
	status := 200
	if p.Error != "" {
		status = http.StatusUnprocessableEntity
	}
	s.Render(w, r, status, "settings_ssh_keys", p)
}

func (s *Server) sshKeyAdd(w http.ResponseWriter, r *http.Request, u *user.User) {
	err := auth.AddSSHKey(r.Context(), s.Pool, u.ID, r.PostFormValue("title"), r.PostFormValue("key"))
	if msg, ok := inputErr(err); ok {
		s.sshKeysRender(w, r, u, Page{Title: "SSH keys", Error: msg})
		return
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/settings/ssh-keys", http.StatusSeeOther)
}

func (s *Server) sshKeyDelete(w http.ResponseWriter, r *http.Request, u *user.User) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := auth.DeleteSSHKey(r.Context(), s.Pool, u.ID, id); err != nil {
		s.Fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/settings/ssh-keys", http.StatusSeeOther)
}
