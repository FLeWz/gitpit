package web

import (
	"errors"
	"net/http"
	"strconv"

	"gitpit/internal/auth"
	"gitpit/internal/user"
)

func (s *Server) authRoutes() {
	m := s.Mux
	m.HandleFunc("GET /{$}", s.home)
	m.HandleFunc("GET /login", s.loginForm)
	m.HandleFunc("POST /login", s.loginSubmit)
	m.HandleFunc("POST /logout", s.logout)
	m.HandleFunc("GET /setup", s.setupForm)
	m.HandleFunc("POST /setup", s.setupSubmit)
	m.HandleFunc("GET /invite/{token}", s.inviteForm)
	m.HandleFunc("POST /invite/{token}", s.inviteSubmit)
	m.HandleFunc("GET /reset/{token}", s.resetForm)
	m.HandleFunc("POST /reset/{token}", s.resetSubmit)

	m.HandleFunc("GET /settings", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/settings/password", http.StatusSeeOther)
	})
	m.HandleFunc("GET /settings/password", s.RequireUser(s.passwordForm))
	m.HandleFunc("POST /settings/password", s.RequireUser(s.passwordSubmit))
	m.HandleFunc("GET /settings/tokens", s.RequireUser(s.tokensPage))
	m.HandleFunc("POST /settings/tokens", s.RequireUser(s.tokenCreate))
	m.HandleFunc("POST /settings/tokens/{id}/delete", s.RequireUser(s.tokenDelete))
	m.HandleFunc("GET /settings/sessions", s.RequireUser(s.sessionsPage))
	m.HandleFunc("POST /settings/sessions/{id}/revoke", s.RequireUser(s.sessionRevoke))

	m.HandleFunc("GET /admin/users", s.RequireAdmin(func(w http.ResponseWriter, r *http.Request, u *user.User) { s.usersPage(w, r, u, "", "") }))
	m.HandleFunc("POST /admin/users/{id}/{action}", s.RequireAdmin(s.userAction))
	m.HandleFunc("GET /admin/invites", s.RequireUser(func(w http.ResponseWriter, r *http.Request, u *user.User) { s.invitesPage(w, r, u, "", "") }))
	m.HandleFunc("POST /admin/invites", s.RequireUser(s.inviteCreate))
	m.HandleFunc("POST /admin/invites/allow", s.RequireAdmin(s.inviteAllow))
	m.HandleFunc("POST /admin/invites/{id}/revoke", s.RequireUser(s.inviteRevoke))
}

// inputErr extracts a user-safe message from err; ok=false means it's an internal error.
func inputErr(err error) (string, bool) {
	var ie user.InvalidError
	if errors.As(err, &ie) {
		return ie.Error(), true
	}
	if errors.Is(err, auth.ErrInvalidToken) {
		return auth.ErrInvalidToken.Error(), true
	}
	return "", false
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u *user.User) error {
	if old := auth.SessionFrom(r.Context()); old != nil { // rotate: drop the session this cookie held
		if err := auth.RevokeSession(r.Context(), s.Pool, auth.UserFrom(r.Context()).ID, old.ID); err != nil {
			return err
		}
	}
	tok, err := auth.CreateSession(r.Context(), s.Pool, u.ID, r.UserAgent(), s.ClientIP(r))
	if err != nil {
		return err
	}
	auth.SetCookie(w, tok, s.secure())
	return nil
}

// home: logged in = your profile, logged out = login.
func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	s.RequireUser(func(w http.ResponseWriter, r *http.Request, u *user.User) {
		s.profile(w, r, u.Username)
	})(w, r)
}

func (s *Server) loginForm(w http.ResponseWriter, r *http.Request) {
	if auth.UserFrom(r.Context()) != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.Render(w, r, 200, "login", Page{Title: "Sign in"})
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.limit.Allow(s.ClientIP(r)) {
		s.Render(w, r, http.StatusTooManyRequests, "login", Page{Title: "Sign in", Error: "Too many attempts, try again shortly."})
		return
	}
	u, err := auth.Login(r.Context(), s.Pool, r.PostFormValue("login"), r.PostFormValue("password"))
	if errors.Is(err, auth.ErrBadCredentials) {
		s.Render(w, r, http.StatusUnauthorized, "login", Page{Title: "Sign in", Error: "Invalid username or password."})
		return
	}
	if err == nil {
		err = s.startSession(w, r, u)
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if sess := auth.SessionFrom(r.Context()); sess != nil {
		if err := auth.RevokeSession(r.Context(), s.Pool, auth.UserFrom(r.Context()).ID, sess.ID); err != nil {
			s.Fail(w, r, err)
			return
		}
	}
	auth.ClearCookie(w, s.secure())
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// registerForm is shared by setup / invite: fields username, email, password.
func (s *Server) register(w http.ResponseWriter, r *http.Request, page, title, errMsg string, status int, email string) {
	s.Render(w, r, status, page, Page{Title: title, Error: errMsg, Data: map[string]any{
		"Token": r.FormValue("token") + r.PathValue("token"), "Username": r.PostFormValue("username"), "Email": email}})
}

func (s *Server) setupForm(w http.ResponseWriter, r *http.Request) {
	if !s.Opts.Setup.Valid(r.URL.Query().Get("token")) {
		s.NotFound(w, r)
		return
	}
	s.register(w, r, "setup", "Create admin", "", 200, "")
}

func (s *Server) setupSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.limit.Allow(s.ClientIP(r)) {
		s.register(w, r, "setup", "Create admin", "Too many attempts, try again shortly.", http.StatusTooManyRequests, r.PostFormValue("email"))
		return
	}
	u, err := auth.CompleteSetup(r.Context(), s.Pool, s.Opts.Setup, r.PostFormValue("token"),
		r.PostFormValue("username"), r.PostFormValue("email"), r.PostFormValue("password"))
	if errors.Is(err, auth.ErrInvalidToken) {
		s.NotFound(w, r)
		return
	}
	s.finishRegister(w, r, u, err, "setup", "Create admin")
}

func (s *Server) finishRegister(w http.ResponseWriter, r *http.Request, u *user.User, err error, page, title string) {
	if err == nil {
		err = s.startSession(w, r, u)
	}
	if msg, ok := inputErr(err); ok {
		s.register(w, r, page, title, msg, http.StatusUnprocessableEntity, r.PostFormValue("email"))
		return
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) inviteForm(w http.ResponseWriter, r *http.Request) {
	if !s.limit.Allow(s.ClientIP(r)) {
		s.Render(w, r, http.StatusTooManyRequests, "error", Page{Title: "Slow down", Error: "Too many attempts, try again shortly."})
		return
	}
	email, err := auth.InviteEmail(r.Context(), s.Pool, r.PathValue("token"))
	if errors.Is(err, auth.ErrInvalidToken) {
		s.NotFound(w, r)
		return
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.register(w, r, "invite", "Accept invite", "", 200, email)
}

func (s *Server) inviteSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.limit.Allow(s.ClientIP(r)) {
		s.register(w, r, "invite", "Accept invite", "Too many attempts, try again shortly.", http.StatusTooManyRequests, r.PostFormValue("email"))
		return
	}
	u, err := auth.RedeemInvite(r.Context(), s.Pool, r.PathValue("token"), r.PostFormValue("username"),
		r.PostFormValue("email"), r.PostFormValue("password"))
	if errors.Is(err, auth.ErrInvalidToken) {
		s.NotFound(w, r)
		return
	}
	s.finishRegister(w, r, u, err, "invite", "Accept invite")
}

func (s *Server) resetForm(w http.ResponseWriter, r *http.Request) {
	if !s.limit.Allow(s.ClientIP(r)) {
		s.Render(w, r, http.StatusTooManyRequests, "error", Page{Title: "Slow down", Error: "Too many attempts, try again shortly."})
		return
	}
	if err := auth.ResetValid(r.Context(), s.Pool, r.PathValue("token")); err != nil {
		if errors.Is(err, auth.ErrInvalidToken) {
			s.NotFound(w, r)
		} else {
			s.Fail(w, r, err)
		}
		return
	}
	s.Render(w, r, 200, "reset", Page{Title: "Reset password"})
}

func (s *Server) resetSubmit(w http.ResponseWriter, r *http.Request) {
	if !s.limit.Allow(s.ClientIP(r)) {
		s.Render(w, r, http.StatusTooManyRequests, "reset", Page{Title: "Reset password", Error: "Too many attempts, try again shortly."})
		return
	}
	err := auth.ResetPassword(r.Context(), s.Pool, r.PathValue("token"), r.PostFormValue("password"))
	if err == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if errors.Is(err, auth.ErrInvalidToken) {
		s.NotFound(w, r)
	} else if msg, ok := inputErr(err); ok {
		s.Render(w, r, http.StatusUnprocessableEntity, "reset", Page{Title: "Reset password", Error: msg})
	} else {
		s.Fail(w, r, err)
	}
}

// ---- /settings/*

func (s *Server) passwordForm(w http.ResponseWriter, r *http.Request, u *user.User) {
	s.Render(w, r, 200, "settings_password", Page{Title: "Password"})
}

func (s *Server) passwordSubmit(w http.ResponseWriter, r *http.Request, u *user.User) {
	p := Page{Title: "Password"}
	status := 200
	hash, err := auth.HashPassword(r.PostFormValue("new"))
	switch {
	case !auth.CheckPassword(u.PasswordHash, r.PostFormValue("current")):
		p.Error, status = "Current password is wrong.", http.StatusForbidden
	case r.PostFormValue("new") != r.PostFormValue("confirm"):
		p.Error, status = "New passwords don't match.", http.StatusUnprocessableEntity
	case err != nil:
		p.Error, status = err.Error(), http.StatusUnprocessableEntity
	default:
		if err = user.SetPassword(r.Context(), s.Pool, u.ID, hash); err == nil {
			err = auth.RevokeOtherSessions(r.Context(), s.Pool, u.ID, auth.SessionFrom(r.Context()).ID)
		}
		if err != nil {
			s.Fail(w, r, err)
			return
		}
		p.Flash = "Password updated; other sessions were signed out."
	}
	s.Render(w, r, status, "settings_password", p)
}

func (s *Server) tokensPage(w http.ResponseWriter, r *http.Request, u *user.User) {
	s.tokensRender(w, r, u, Page{Title: "Access tokens"}, "")
}

func (s *Server) tokensRender(w http.ResponseWriter, r *http.Request, u *user.User, p Page, newToken string) {
	pats, err := auth.ListPATs(r.Context(), s.Pool, u.ID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	p.Data = map[string]any{"PATs": pats, "Scopes": auth.Scopes, "New": newToken}
	status := 200
	if p.Error != "" {
		status = http.StatusUnprocessableEntity
	}
	s.Render(w, r, status, "settings_tokens", p)
}

func (s *Server) tokenCreate(w http.ResponseWriter, r *http.Request, u *user.User) {
	r.ParseForm()
	tok, err := auth.CreatePAT(r.Context(), s.Pool, u.ID, r.PostFormValue("name"), r.PostForm["scope"])
	if msg, ok := inputErr(err); ok {
		s.tokensRender(w, r, u, Page{Title: "Access tokens", Error: msg}, "")
		return
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.tokensRender(w, r, u, Page{Title: "Access tokens", Flash: "Token created. Copy it now; it won't be shown again."}, tok)
}

func (s *Server) tokenDelete(w http.ResponseWriter, r *http.Request, u *user.User) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := auth.DeletePAT(r.Context(), s.Pool, u.ID, id); err != nil {
		s.Fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/settings/tokens", http.StatusSeeOther)
}

func (s *Server) sessionsPage(w http.ResponseWriter, r *http.Request, u *user.User) {
	list, err := auth.ListSessions(r.Context(), s.Pool, u.ID, auth.SessionFrom(r.Context()).ID)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.Render(w, r, 200, "settings_sessions", Page{Title: "Sessions", Data: list})
}

func (s *Server) sessionRevoke(w http.ResponseWriter, r *http.Request, u *user.User) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := auth.RevokeSession(r.Context(), s.Pool, u.ID, id); err != nil {
		s.Fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/settings/sessions", http.StatusSeeOther)
}

// ---- /admin/*

func (s *Server) usersPage(w http.ResponseWriter, r *http.Request, me *user.User, flash, link string) {
	users, err := user.List(r.Context(), s.Pool)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	type row struct {
		User    *user.User
		Actions []string
	}
	rows := make([]row, len(users))
	for i, t := range users {
		a := []string{"reset"}
		if t.ID != me.ID { // can't lock yourself out
			a = append(a, map[bool]string{true: "enable", false: "disable"}[t.Disabled],
				map[bool]string{true: "demote", false: "promote"}[t.IsAdmin()], "delete")
		}
		rows[i] = row{t, a}
	}
	s.Render(w, r, 200, "admin_users", Page{Title: "Users", Flash: flash, Data: map[string]any{"Rows": rows, "Link": link}})
}

func (s *Server) userAction(w http.ResponseWriter, r *http.Request, me *user.User) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	target, err := user.ByID(r.Context(), s.Pool, id)
	if errors.Is(err, user.ErrNotFound) {
		s.NotFound(w, r)
		return
	}
	action, link, ctx := r.PathValue("action"), "", r.Context()
	switch {
	case err != nil:
	case target.ID == me.ID && action != "reset":
		s.Render(w, r, http.StatusForbidden, "error", Page{Title: "Forbidden", Error: "You can't do that to your own account."})
		return
	case action == "disable":
		err = user.SetDisabled(ctx, s.Pool, id, true)
	case action == "enable":
		err = user.SetDisabled(ctx, s.Pool, id, false)
	case action == "delete":
		err = user.Delete(ctx, s.Pool, id)
	case action == "promote":
		err = user.SetRole(ctx, s.Pool, id, "admin")
	case action == "demote":
		err = user.SetRole(ctx, s.Pool, id, "user")
	case action == "reset":
		var tok string
		if tok, err = auth.CreateReset(ctx, s.Pool, id); err == nil {
			link = s.Opts.BaseURL + "/reset/" + tok
		}
	default:
		s.NotFound(w, r)
		return
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.usersPage(w, r, me, action+" done for "+target.Username, link)
}

// canInvite: admins always; other users only when allow_user_invites is on.
func (s *Server) canInvite(r *http.Request, u *user.User) (bool, bool, error) {
	allow, err := auth.AllowUserInvites(r.Context(), s.Pool)
	return u.IsAdmin() || allow, allow, err
}

func (s *Server) invitesPage(w http.ResponseWriter, r *http.Request, u *user.User, flash, link string) {
	ok, allow, err := s.canInvite(r, u)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	if !ok {
		s.Forbidden(w, r)
		return
	}
	var owner int64 = u.ID
	if u.IsAdmin() {
		owner = 0
	}
	list, err := auth.ListInvites(r.Context(), s.Pool, owner)
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.Render(w, r, 200, "admin_invites", Page{Title: "Invites", Flash: flash, Data: map[string]any{
		"Invites": list, "Link": link, "Allow": allow, "TTL": int(auth.InviteTTL.Hours() / 24)}})
}

func (s *Server) inviteCreate(w http.ResponseWriter, r *http.Request, u *user.User) {
	if ok, _, err := s.canInvite(r, u); err != nil || !ok {
		if err != nil {
			s.Fail(w, r, err)
		} else {
			s.Forbidden(w, r)
		}
		return
	}
	tok, err := auth.CreateInvite(r.Context(), s.Pool, u.ID, r.PostFormValue("email"))
	if msg, ok := inputErr(err); ok {
		s.invitesPage(w, r, u, msg, "")
		return
	}
	if err != nil {
		s.Fail(w, r, err)
		return
	}
	s.invitesPage(w, r, u, "Invite created. Copy the link now; it won't be shown again.", s.Opts.BaseURL+"/invite/"+tok)
}

func (s *Server) inviteRevoke(w http.ResponseWriter, r *http.Request, u *user.User) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var owner int64 = u.ID
	if u.IsAdmin() {
		owner = 0
	}
	if err := auth.RevokeInvite(r.Context(), s.Pool, id, owner); err != nil {
		s.Fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin/invites", http.StatusSeeOther)
}

func (s *Server) inviteAllow(w http.ResponseWriter, r *http.Request, u *user.User) {
	v := "false"
	if r.PostFormValue("allow") == "on" {
		v = "true"
	}
	if err := auth.SetSetting(r.Context(), s.Pool, "allow_user_invites", v); err != nil {
		s.Fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin/invites", http.StatusSeeOther)
}
