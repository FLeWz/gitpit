package user

import "testing"

// Every top-level route (see web mux) must be unusable as a username; there is no user rename.
func TestReservedUsernames(t *testing.T) {
	for _, n := range []string{"settings", "admin", "new", "login", "logout", "setup", "invite", "reset", "api", "healthz", "static", "search", "v2", "pages", "Pages", "V2", "Admin", "SETTINGS"} {
		if ValidUsername(n) == nil || !IsReserved(n) {
			t.Errorf("%q accepted", n)
		}
	}
	if ValidUsername("alice") != nil {
		t.Error("alice rejected")
	}
}
