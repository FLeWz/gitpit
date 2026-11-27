package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"gitpit/internal/db"
	"gitpit/internal/user"
)

func TestPasswordHash(t *testing.T) {
	h, err := HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	if !CheckPassword(h, "correct horse") || CheckPassword(h, "wrong") || CheckPassword("garbage", "x") {
		t.Fatal("password check wrong")
	}
	if _, err := HashPassword("short"); err == nil {
		t.Fatal("short password accepted")
	}
}

func TestLimiter(t *testing.T) {
	now := time.Unix(0, 0)
	l := NewLimiter(1, 3)
	l.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if !l.Allow("a") {
			t.Fatalf("burst %d denied", i)
		}
	}
	if l.Allow("a") {
		t.Fatal("over burst allowed")
	}
	if !l.Allow("b") {
		t.Fatal("keys must be independent")
	}
	now = now.Add(2 * time.Second)
	a1, a2, a3 := l.Allow("a"), l.Allow("a"), l.Allow("a")
	if !a1 || !a2 || a3 {
		t.Fatal("refill wrong")
	}
}

func TestPAT(t *testing.T) {
	pool := db.TestPool(t)
	ctx := context.Background()
	hash, _ := HashPassword("password123")
	u, _ := user.Create(ctx, pool, "alice", "", "user", hash)
	tok, err := CreatePAT(ctx, pool, u.ID, "ci", []string{"repo:read", "ci"})
	if err != nil {
		t.Fatal(err)
	}
	got, scopes, err := AuthenticatePAT(ctx, pool, "Alice", tok)
	if err != nil || got.ID != u.ID || len(scopes) != 2 {
		t.Fatalf("auth: %v %v %v", got, scopes, err)
	}
	var stored int
	pool.QueryRow(ctx, `SELECT count(*) FROM pats WHERE token_hash=$1`, tok).Scan(&stored)
	if stored != 0 {
		t.Fatal("raw token stored")
	}
	if _, _, err := AuthenticatePAT(ctx, pool, "bob", tok); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("wrong user: %v", err)
	}
	if _, _, err := AuthenticatePAT(ctx, pool, "alice", "gpt_nope"); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("wrong token: %v", err)
	}
	if _, err := CreatePAT(ctx, pool, u.ID, "x", []string{"root"}); err == nil {
		t.Fatal("bad scope accepted")
	}
	user.SetDisabled(ctx, pool, u.ID, true)
	if _, _, err := AuthenticatePAT(ctx, pool, "alice", tok); !errors.Is(err, ErrBadCredentials) {
		t.Fatalf("disabled: %v", err)
	}
}

func TestLoadSecret(t *testing.T) {
	pool := db.TestPool(t)
	ctx := context.Background()
	a, err := LoadSecret(ctx, pool, "")
	b, _ := LoadSecret(ctx, pool, "")
	if err != nil || a == "" || a != b {
		t.Fatalf("generated secret not stable: %q %q %v", a, b, err)
	}
	if c, _ := LoadSecret(ctx, pool, "env"); c != "env" {
		t.Fatal("configured secret ignored")
	}
}
