package service

import (
	"context"
	"errors"
	"testing"

	"github.com/obra/edition/internal/db"
)

func TestOIDCLocalUsername(t *testing.T) {
	cases := map[string]string{
		"shawn@idm.s8i.ca":   "shawn",
		"Jesse":              "jesse",
		"first last":         "firstlast",
		"@nobody":            "nobody",
		"!!!":                "owner",
		"dots.and-dash_ok@x": "dots.and-dash_ok",
	}
	for in, want := range cases {
		if got := OIDCLocalUsername(in); got != want {
			t.Errorf("OIDCLocalUsername(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveOIDCOwner(t *testing.T) {
	ctx := context.Background()
	s := NewAuthService(db.NewTestDB(t))

	first, err := s.ResolveOIDCOwner(ctx, "shawn@idm.s8i.ca")
	if err != nil {
		t.Fatalf("first sign-in: %v", err)
	}
	if first.Username != "shawn" {
		t.Fatalf("created username = %q, want shawn", first.Username)
	}

	again, err := s.ResolveOIDCOwner(ctx, "someone-else@idm.s8i.ca")
	if err != nil {
		t.Fatalf("second sign-in: %v", err)
	}
	if again.ID != first.ID {
		t.Fatalf("single-user install mapped to user %d, want owner %d", again.ID, first.ID)
	}

	if _, err := s.db.Exec(ctx, `INSERT INTO users (username, password_hash, role, session_version) VALUES ('second', 'x', 'member', 1)`); err != nil {
		t.Fatalf("insert second user: %v", err)
	}
	if _, err := s.ResolveOIDCOwner(ctx, "nobody@idm.s8i.ca"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unknown identity with several users: err = %v, want ErrUnauthorized", err)
	}
	byName, err := s.ResolveOIDCOwner(ctx, "second@idm.s8i.ca")
	if err != nil || byName.Username != "second" {
		t.Fatalf("named identity with several users: %+v, %v", byName, err)
	}
}
