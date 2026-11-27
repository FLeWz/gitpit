package repo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitpit/internal/db"
	"gitpit/internal/user"
)

func TestValidName(t *testing.T) {
	for name, ok := range map[string]bool{
		"a": true, "my-repo_1.x": true, strings.Repeat("a", 100): true,
		"": false, ".": false, "..": false, "x.git": false, "X.GIT": false, "a b": false, "a/b": false,
		"é": false, "a;b": false, strings.Repeat("a", 101): false, "-rf": true,
	} {
		if err := ValidName(name); (err == nil) != ok {
			t.Errorf("ValidName(%q) = %v, want ok=%v", name, err, ok)
		}
	}
}

// want is "RWAO" letters for allowed actions, '-' for denied.
func TestCanMatrix(t *testing.T) {
	const ownerID, collabID = 1, 50
	person := map[string]*user.User{
		"stranger":  {ID: 10, Role: "user"},
		"reader":    {ID: collabID, Role: "user"},
		"writer":    {ID: collabID, Role: "user"},
		"repoadmin": {ID: collabID, Role: "user"},
		"owner":     {ID: ownerID, Role: "user"},
		"siteadmin": {ID: 99, Role: "admin"},
		"disabled":  {ID: ownerID, Role: "user", Disabled: true},
	}
	level := map[string]string{"reader": "read", "writer": "write", "repoadmin": "admin"}
	// persona -> {private, public} with anonymous read OFF
	want := map[string][2]string{
		"anon": {"----", "----"}, "stranger": {"----", "R---"}, "reader": {"R---", "R---"},
		"writer": {"RW--", "RW--"}, "repoadmin": {"RWA-", "RWA-"}, "owner": {"RWAO", "RWAO"},
		"siteadmin": {"RWAO", "RWAO"}, "disabled": {"----", "----"},
	}
	for who, w := range want {
		for i, vis := range []string{"private", "public"} {
			for _, archived := range []bool{false, true} {
				for _, anonRead := range []bool{false, true} {
					exp := w[i]
					if who == "anon" && vis == "public" && anonRead {
						exp = "R---" // the only way anonymous gets in
					}
					if archived {
						exp = strings.Replace(exp, "W", "-", 1) // read-only
					}
					u := person[who]
					r := &Repo{OwnerID: ownerID, Visibility: vis, Archived: archived, AnonRead: anonRead}
					if lv, ok := level[who]; ok {
						r.CollabUserID, r.CollabLevel = u.ID, lv
					}
					got := ""
					for j, a := range []Action{Read, Write, Admin, Owner} {
						if Can(u, r, a) {
							got += string("RWAO"[j])
						} else {
							got += "-"
						}
					}
					if got != exp {
						t.Errorf("%s vis=%s archived=%v anonRead=%v: got %s want %s", who, vis, archived, anonRead, got, exp)
					}
				}
			}
		}
	}
	// A collaborator level loaded for one viewer never applies to another.
	r := &Repo{OwnerID: ownerID, Visibility: "private", CollabUserID: collabID, CollabLevel: "admin"}
	if Can(&user.User{ID: 77}, r, Read) || Can(nil, nil, Read) {
		t.Error("collab level leaked to another user / nil repo")
	}
}

func mkUser(t *testing.T, s *Store, name string) *user.User {
	t.Helper()
	u, err := user.Create(context.Background(), s.DB, name, name+"@x.test", "user", "h")
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	s := &Store{DB: db.TestPool(t), Root: t.TempDir()}
	alice, bob := mkUser(t, s, "alice"), mkUser(t, s, "bob")

	r, err := s.Create(ctx, alice, "proj", CreateOpts{Readme: true, Gitignore: true, Description: "d"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Visibility != "private" || !r.MergeRequestsEnabled || r.DefaultBranch != "master" {
		t.Fatalf("defaults: %+v", r)
	}
	dir := filepath.Join(s.Root, "repos", "alice", "proj.git")
	if s.Dir(r) != dir {
		t.Fatalf("dir %s", s.Dir(r))
	}
	if b, _ := gitRun(ctx, dir, nil, nil, "config", "receive.procReceiveRefs"); b != "refs/for" {
		t.Fatalf("procReceiveRefs = %q", b)
	}
	for _, h := range hookNames {
		if st, err := os.Stat(filepath.Join(dir, "hooks", h)); err != nil || st.Mode()&0o100 == 0 {
			t.Fatalf("hook %s: %v", h, err)
		}
	}
	if out, err := gitRun(ctx, dir, nil, nil, "ls-tree", "--name-only", "master"); err != nil || out != ".gitignore\nREADME.md" {
		t.Fatalf("ls-tree: %q %v", out, err)
	}
	if _, err := s.Create(ctx, alice, "PROJ", CreateOpts{}); err != ErrExists {
		t.Fatalf("duplicate (case-insensitive): %v", err)
	}
	if _, err := s.Create(ctx, alice, "bad.git", CreateOpts{}); err == nil {
		t.Fatal("bad name accepted")
	}
	empty, err := s.Create(ctx, alice, "empty", CreateOpts{Visibility: "public"})
	if err != nil {
		t.Fatal(err)
	}
	if refs, _ := s.Git(empty).Refs(ctx); len(refs) != 0 {
		t.Fatal("empty repo has refs")
	}

	// list: bob sees only the public one until added as collaborator
	list := func(v *user.User, o ListOpts) []string {
		rs, err := s.ListForUser(ctx, v, alice.ID, o)
		if err != nil {
			t.Fatal(err)
		}
		var n []string
		for _, r := range rs {
			n = append(n, r.Name)
		}
		return n
	}
	eq := func(got []string, want ...string) {
		t.Helper()
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	eq(list(bob, ListOpts{}), "empty")
	eq(list(nil, ListOpts{}))
	eq(list(alice, ListOpts{Sort: "name"}), "empty", "proj")
	eq(list(alice, ListOpts{Visibility: "private"}), "proj")
	eq(list(alice, ListOpts{Search: "PRO"}), "proj")
	if err := s.SetCollaborator(ctx, r, "bob", "write"); err != nil {
		t.Fatal(err)
	}
	eq(list(bob, ListOpts{Sort: "name"}), "empty", "proj")
	if err := s.SetCollaborator(ctx, r, "alice", "read"); err == nil {
		t.Fatal("owner as collaborator")
	}
	if err := s.SetCollaborator(ctx, r, "nobody", "read"); err == nil {
		t.Fatal("unknown user")
	}
	got, _ := s.Get(ctx, bob, "ALICE", "Proj")
	if !Can(bob, got, Write) || Can(bob, got, Admin) {
		t.Fatalf("collab level not applied: %+v", got)
	}

	// settings: default branch must exist once there are branches
	st := Settings{Description: "x", Visibility: "public", DefaultBranch: "nope", MergeRequestsEnabled: false, IssuesEnabled: true, MRMergeStrategy: "squash"}
	if err := s.UpdateSettings(ctx, r, st); err == nil {
		t.Fatal("nonexistent default branch accepted")
	}
	st.DefaultBranch = "master"
	if err := s.UpdateSettings(ctx, r, st); err != nil || r.MergeRequestsEnabled || r.MRMergeStrategy != "squash" {
		t.Fatalf("update: %v %+v", err, r)
	}

	// rename + transfer move the directory
	if err := s.Rename(ctx, r, "proj2"); err != nil {
		t.Fatal(err)
	}
	if err := s.Rename(ctx, r, "empty"); err != ErrExists {
		t.Fatalf("rename onto existing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Root, "repos/alice/proj.git")); !os.IsNotExist(err) {
		t.Fatal("old dir remains")
	}
	if err := s.Transfer(ctx, r, bob); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Root, "repos/bob/proj2.git/HEAD")); err != nil {
		t.Fatal("transferred dir missing")
	}
	if cs, _ := s.Collaborators(ctx, r); len(cs) != 0 {
		t.Fatalf("new owner still collaborator: %v", cs)
	}
	if _, err := s.Get(ctx, nil, "alice", "proj2"); err != ErrNotFound {
		t.Fatalf("old path: %v", err)
	}

	// delete removes row and disk; the name is reusable
	if err := s.Delete(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.Dir(r)); !os.IsNotExist(err) {
		t.Fatal("dir not deleted")
	}
	if _, err := s.Get(ctx, nil, "bob", "proj2"); err != ErrNotFound {
		t.Fatal("row not deleted")
	}
	if _, err := s.Create(ctx, bob, "proj2", CreateOpts{}); err != nil {
		t.Fatal(err)
	}
}
